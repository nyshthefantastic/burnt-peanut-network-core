package node

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/nyshthefantastic/burnt-peanut-network-core/internal/memtransport"

	"github.com/nyshthefantastic/burnt-peanut-network-core/credit"
	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/discovery"
	"github.com/nyshthefantastic/burnt-peanut-network-core/gossip"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	"github.com/nyshthefantastic/burnt-peanut-network-core/transfer"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

type Transport interface {
	Send(env *pb.Envelope) error
	Recv() (*pb.Envelope, error)
	TryRecv() (*pb.Envelope, bool)
	PutBack(env *pb.Envelope)
	PeerID() string
	Close() error
}

type Signer interface {
	Sign(message []byte) ([]byte, error)
}

type Node struct {
	store     *storage.Store
	identity  *storage.Identity
	transfer  *transfer.SessionManager
	gossip    *gossip.GossipSession
	discovery *discovery.FileIndex

	transport Transport
	signer    Signer
	chain     *transfer.StoreChain
	files     transfer.FileStorage

	mu            sync.Mutex
	policy        pb.ServicePolicy
	peerHandshake *pb.HandshakeMsg
	activeInbox   *memtransport.Endpoint

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	checkpointInterval int
	lastCheckpointAt   int64
}

func New(store *storage.Store, transport Transport, maxConcurrentTransfers int, signer ...Signer) (*Node, error) {
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if transport == nil {
		return nil, fmt.Errorf("transport is required")
	}

	identity, err := store.GetIdentity()
	if err != nil {
		return nil, fmt.Errorf("load identity: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	var s Signer
	if len(signer) > 0 {
		s = signer[0]
	}

	return &Node{
		store:              store,
		identity:           identity,
		transfer:           transfer.NewSessionManager(maxConcurrentTransfers),
		gossip:             gossip.NewGossipSession(store),
		discovery:          discovery.NewFileIndex(),
		transport:          transport,
		signer:             s,
		chain:              transfer.NewStoreChain(store),
		ctx:                ctx,
		cancel:             cancel,
		checkpointInterval: 100,
	}, nil
}

func (n *Node) Start() error {
	if n == nil {
		return fmt.Errorf("node is nil")
	}

	n.wg.Add(1)
	go n.eventLoop()
	n.wg.Add(1)
	go n.checkpointLoop()
	return nil
}

func (n *Node) Stop() error {
	if n == nil {
		return fmt.Errorf("node is nil")
	}
	n.cancel()
	n.wg.Wait()
	if n.transport != nil {
		return n.transport.Close()
	}
	return nil
}

func (n *Node) eventLoop() {
	defer n.wg.Done()

	for {
		select {
		case <-n.ctx.Done():
			return
		default:
		}

		var (
			env *pb.Envelope
			err error
		)
		if cr, ok := n.transport.(interface {
			RecvContext(context.Context) (*pb.Envelope, error)
		}); ok {
			env, err = cr.RecvContext(n.ctx)
		} else {
			env, err = n.transport.Recv()
		}
		if err != nil {
			// Back off briefly so a closed/broken transport does not spin the CPU.
			select {
			case <-n.ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		if env == nil {
			continue
		}
		n.dispatch(env)
	}
}

// dispatch routes one incoming envelope. Session traffic (chunks, record co-signing,
// transfer responses) goes to the active session's inbox so the event loop never
// steals it; everything else is handled here.
func (n *Node) dispatch(env *pb.Envelope) {
	switch payload := env.Payload.(type) {
	case *pb.Envelope_Handshake:
		if _, _, err := transfer.ProcessHandshake(payload.Handshake); err == nil {
			n.mu.Lock()
			n.peerHandshake = payload.Handshake
			n.mu.Unlock()
		}
	case *pb.Envelope_Gossip:
		_ = gossip.ProcessGossipPayload(n.store, payload.Gossip)
	case *pb.Envelope_ForkEvidence:
		_ = gossip.StoreForkEvidence(n.store, payload.ForkEvidence)
	case *pb.Envelope_TransferRequest:
		_ = n.handleTransferRequest(payload.TransferRequest)
	case *pb.Envelope_ShareRecord, *pb.Envelope_ChunkBatch, *pb.Envelope_TransferResponse:
		if inbox := n.inbox(); inbox != nil {
			inbox.Push(env)
			return
		}
		if rec := env.GetShareRecord(); rec != nil {
			_ = n.handleShareRecord(rec)
		}
	default:
		// Unknown or unhandled payload type.
	}
}

func (n *Node) inbox() *memtransport.Endpoint {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.activeInbox
}

// SetServicePolicy sets the policy applied to incoming transfer requests.
func (n *Node) SetServicePolicy(p pb.ServicePolicy) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.policy = p
}

// SetFileStorage sets the chunk store used to serve files.
func (n *Node) SetFileStorage(fs transfer.FileStorage) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.files = fs
}

func (n *Node) checkpointLoop() {
	defer n.wg.Done()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
			records, err := n.store.GetRecordsByDevice(n.identity.Pubkey, 0, 500)
			if err != nil {
				continue
			}
			if len(records) == 0 {
				continue
			}
			lastRecord := records[len(records)-1]
			if !credit.ShouldCheckpoint(n.lastCheckpointAt, lastRecord.GetTimestamp(), len(records), n.checkpointInterval) {
				continue
			}
			cp, _, err := credit.ComputeCheckpoint(records, n.identity.Pubkey, time.Now().Unix(), credit.DefaultParams(), nil)
			if err != nil {
				continue
			}
			if n.signer != nil {
				if sig, err := n.signer.Sign(dag.CheckpointSignableBytes(cp)); err == nil {
					cp.DeviceSig = sig
				}
			}
			if err := n.store.InsertCheckpoint(cp); err == nil {
				n.lastCheckpointAt = cp.GetTimestamp()
			}
		}
	}
}

func (n *Node) handleTransferRequest(req *pb.TransferRequest) error {
	if req == nil {
		return fmt.Errorf("transfer request is nil")
	}
	if err := dag.ValidateTransferRequest(req); err != nil {
		return err
	}
	if err := transfer.ValidateTransferRequestWindow(req, time.Now().Unix(), transfer.DefaultTransferRequestTTLSeconds); err != nil {
		return err
	}

	sessionID := fmt.Sprintf("%x:%x", req.GetRequesterPubkey(), req.GetFileHash())
	if _, ok := n.transfer.Get(sessionID); ok {
		return fmt.Errorf("transfer already in progress: %s", sessionID)
	}

	n.mu.Lock()
	if n.activeInbox != nil {
		n.mu.Unlock()
		return fmt.Errorf("another transfer is active on this link")
	}
	inbox := memtransport.NewInbox(n.transport.PeerID(), n.transport.Send)
	n.activeInbox = inbox
	policy := n.policy
	files := n.files
	n.mu.Unlock()

	s := transfer.NewSession(
		sessionID,
		transfer.DirectionInbound,
		req.GetFileHash(),
		inbox,
		n.chain,
		storeBalanceChecker{store: n.store},
		n.signer,
	)
	s.ID = sessionID
	s.SetPendingRequest(req)
	s.SetPolicyStore(n.store)
	s.SetLocalPubKey(n.identity.Pubkey)
	s.SetLocalPolicy(policy)
	s.SetFileStorage(files)
	s.SetPeerHandshakeProvider(func() *pb.HandshakeMsg {
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.peerHandshake
	})
	if err := n.transfer.Add(s); err != nil {
		n.mu.Lock()
		n.activeInbox = nil
		n.mu.Unlock()
		return err
	}
	go func(sess *transfer.TransferSession) {
		_ = sess.RunSession(n.ctx)
		n.mu.Lock()
		if n.activeInbox == inbox {
			n.activeInbox = nil
		}
		n.mu.Unlock()
		n.transfer.RemoveCompleted()
	}(s)
	return nil
}

// handleShareRecord ingests a co-signed record learned from a peer outside of a
// transfer. Fork detection compares it against the record we already hold at the
// same chain index for each party (not against itself).
func (n *Node) handleShareRecord(record *pb.ShareRecord) error {
	if record == nil {
		return fmt.Errorf("share record is nil")
	}
	_, err := gossip.IngestRecord(n.store, record)
	return err
}

func (n *Node) AdvertiseFile(meta *pb.FileMeta, chunkIndices []uint32) (*discovery.Advertisement, error) {
	if meta == nil {
		return nil, fmt.Errorf("file metadata is required")
	}
	if err := n.discovery.AddFile(meta.GetFileHash(), chunkIndices); err != nil {
		return nil, err
	}
	if err := n.store.InsertFileMeta(meta); err != nil {
		return nil, err
	}
	return discovery.GenerateAdvertisement(meta.GetFileHash())
}

func (n *Node) MatchIncomingAdvertisement(ad *discovery.Advertisement) ([][]byte, error) {
	if ad == nil {
		return nil, fmt.Errorf("advertisement is required")
	}
	files, err := n.store.ListFiles(256, 0)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0)
	for _, f := range files {
		ok, err := discovery.MatchAdvertisement(ad, f.GetFileHash())
		if err != nil {
			continue
		}
		if ok {
			out = append(out, f.GetFileHash())
		}
	}
	return out, nil
}

func (n *Node) AuthorizeFileRequest(capability *pb.FileCapability, requesterPubKey []byte, now int64) error {
	return discovery.ValidateCapability(capability, requesterPubKey, now)
}

type storeBalanceChecker struct {
	store *storage.Store
}

func (s storeBalanceChecker) EffectiveBalance(records []*pb.ShareRecord, peerPubKey []byte, peerCreatedAt int64) int64 {
	params := credit.DefaultParams()
	now := time.Now().Unix()
	if len(records) == 0 {
		recs, err := s.store.GetRecordsByDevice(peerPubKey, 0, 1000)
		if err == nil {
			records = recs
		}
	}
	return credit.ComputeEffectiveBalance(records, peerPubKey, peerCreatedAt, now, params)
}
