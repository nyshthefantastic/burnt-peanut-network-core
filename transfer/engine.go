package transfer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/nyshthefantastic/burnt-peanut-network-core/crypto"
	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/gossip"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
	"google.golang.org/protobuf/proto"
)

type TransferState string

const (
	StateIdle         TransferState = "IDLE"
	StateHandshake    TransferState = "HANDSHAKE"
	StateVerifying    TransferState = "VERIFYING"
	StateTransferring TransferState = "TRANSFERRING"
	StateCoSigning    TransferState = "CO_SIGNING"
	StateGossiping    TransferState = "GOSSIPING"
	StateComplete     TransferState = "COMPLETE"
	StateRejected     TransferState = "REJECTED"
	StateFailed       TransferState = "FAILED"
)

const maxVerificationPayloadBytes = 512 * 1024

// MaxBatchBytes bounds the chunk payload of a single ChunkBatch envelope so large
// files are streamed as many batches instead of one oversized message.
const MaxBatchBytes = 1 << 20

// DefaultRecvTimeout bounds how long a session waits for the next message from its
// peer before failing (and releasing the chain lock if it holds it).
const DefaultRecvTimeout = 30 * time.Second

type SessionDirection string

const (
	// DirectionOutbound: we requested the file and receive chunks (receiver in the record).
	DirectionOutbound SessionDirection = "OUTBOUND"
	// DirectionInbound: we received a TransferRequest and serve chunks (sender in the record).
	DirectionInbound SessionDirection = "INBOUND"
)

// contextReceiver is implemented by transports that support cancellable receives.
type contextReceiver interface {
	RecvContext(ctx context.Context) (*pb.Envelope, error)
}

// chunkDeleter is optionally implemented by FileStorage so corrupt downloads can be discarded.
type chunkDeleter interface {
	DeleteChunk(fileHash []byte, chunkIndex uint32) error
}

type TransferSession struct {
	ID        string
	PeerID    string
	Direction SessionDirection
	FileHash  []byte

	State TransferState

	transport   Transport
	chain       ChainAppender
	balance     BalanceChecker
	signer      Signer
	storage     FileStorage
	policyStore *storage.Store

	localPubKey    []byte
	localPolicy    pb.ServicePolicy
	pendingRequest *pb.TransferRequest
	recvTimeout    time.Duration

	// Inbound (server): source of the requester's handshake.
	handshakeProvider func() *pb.HandshakeMsg
	peerHistory       *PresentedHistory
	bytesSent         uint64

	// Outbound (requester).
	expectedPeerPub []byte
	originalIndices []uint32
	sentRequest     *pb.TransferRequest
	receivedIndices map[uint32]struct{}
	bytesReceived   uint64

	mu         sync.Mutex
	cancelFunc context.CancelFunc
	err        error
}

func NewSession(
	peerID string,
	direction SessionDirection,
	fileHash []byte,
	transport Transport,
	chain ChainAppender,
	balance BalanceChecker,
	signer Signer,
) *TransferSession {
	return &TransferSession{
		ID:          peerID,
		PeerID:      peerID,
		Direction:   direction,
		FileHash:    append([]byte(nil), fileHash...),
		State:       StateIdle,
		transport:   transport,
		chain:       chain,
		balance:     balance,
		signer:      signer,
		localPolicy: pb.ServicePolicy_POLICY_NONE,
	}
}

func (s *TransferSession) SetLocalPubKey(pubKey []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.localPubKey = append([]byte(nil), pubKey...)
}

func (s *TransferSession) SetFileStorage(storage FileStorage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storage = storage
}

func (s *TransferSession) SetPendingRequest(req *pb.TransferRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingRequest = req
}

// SetPolicyStore sets the node store used for policy checks, file metadata lookups,
// peer-history ingestion and post-transfer gossip.
func (s *TransferSession) SetPolicyStore(store *storage.Store) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policyStore = store
}

// SetLocalPolicy sets the service policy this node applies when serving (inbound).
func (s *TransferSession) SetLocalPolicy(policy pb.ServicePolicy) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.localPolicy = policy
}

// SetPeerHandshakeProvider lets an inbound session obtain the requester's handshake
// from the node (handshakes arrive once per connection, before any request). When
// unset, the session reads the handshake from the transport instead.
func (s *TransferSession) SetPeerHandshakeProvider(fn func() *pb.HandshakeMsg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handshakeProvider = fn
}

// SetExpectedPeerPubKey pins the identity the outbound session expects to co-sign with.
func (s *TransferSession) SetExpectedPeerPubKey(pub []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expectedPeerPub = append([]byte(nil), pub...)
}

func (s *TransferSession) SetRecvTimeout(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recvTimeout = d
}

// RebindPeer updates the logical peer id after a BLE link migrates (e.g. central GATT drops but
// peripheral link remains, mapped to a different numeric peer id on the same device).
func (s *TransferSession) RebindPeer(newPeerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.PeerID = newPeerID
}

func (s *TransferSession) TransitionTo(next TransferState) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !isValidTransition(s.State, next) {
		return fmt.Errorf("invalid state transition: %s -> %s", s.State, next)
	}

	s.State = next
	return nil
}

func isValidTransition(current TransferState, next TransferState) bool {
	switch current {
	case StateIdle:
		return next == StateHandshake
	case StateHandshake:
		return next == StateVerifying || next == StateRejected || next == StateFailed
	case StateVerifying:
		return next == StateTransferring || next == StateRejected || next == StateFailed
	case StateTransferring:
		return next == StateTransferring || next == StateCoSigning || next == StateComplete || next == StateRejected || next == StateFailed
	case StateCoSigning:
		return next == StateGossiping || next == StateRejected || next == StateFailed
	case StateGossiping:
		return next == StateComplete || next == StateFailed
	default:
		return false
	}
}

func (s *TransferSession) RunSession(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)

	s.mu.Lock()
	s.cancelFunc = cancel
	s.err = nil
	s.mu.Unlock()

	defer cancel()

	if err := s.TransitionTo(StateHandshake); err != nil {
		s.setErr(err)
		return err
	}
	// The requester has nothing to verify about the server before asking: the server
	// is the one extending credit. It goes straight to requesting chunks.
	if s.Direction == DirectionOutbound && s.pendingRequest != nil {
		for _, st := range []TransferState{StateVerifying, StateTransferring} {
			if err := s.TransitionTo(st); err != nil {
				s.setErr(err)
				return err
			}
		}
	}

	for {
		if err := runCtx.Err(); err != nil {
			s.setErr(err)
			_ = s.TransitionTo(StateFailed)
			return err
		}

		current := s.getState()
		var (
			next TransferState
			err  error
		)
		switch current {
		case StateHandshake:
			next, err = StateVerifying, nil
		case StateVerifying:
			next, err = s.handleVerifying(runCtx)
		case StateTransferring:
			next, err = s.handleTransferring(runCtx)
		case StateCoSigning:
			next, err = s.handleCoSigning(runCtx)
		case StateGossiping:
			next, err = s.handleGossiping(runCtx)
		case StateComplete, StateRejected, StateFailed:
			return s.getErr()
		default:
			err = fmt.Errorf("unhandled session state: %s", current)
			next = StateFailed
		}

		if err != nil {
			s.setErr(err)
			if next != StateRejected {
				next = StateFailed
			}
			if terr := s.TransitionTo(next); terr != nil {
				_ = s.TransitionTo(StateFailed)
			}
			return err
		}
		if err := s.TransitionTo(next); err != nil {
			s.setErr(err)
			_ = s.TransitionTo(StateFailed)
			return err
		}
	}
}

// ─── Receive helper ───

func (s *TransferSession) timeout() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recvTimeout > 0 {
		return s.recvTimeout
	}
	return DefaultRecvTimeout
}

// recv returns the next envelope from the peer, honouring ctx and the receive timeout.
func (s *TransferSession) recv(ctx context.Context) (*pb.Envelope, error) {
	if s.transport == nil {
		return nil, fmt.Errorf("transport is required")
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout())
	defer cancel()
	if cr, ok := s.transport.(contextReceiver); ok {
		env, err := cr.RecvContext(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("timed out waiting for peer")
			}
			return nil, err
		}
		return env, nil
	}
	for {
		env, err := s.transport.Recv()
		if err != nil {
			return nil, err
		}
		if env != nil {
			return env, nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("timed out waiting for peer")
		}
	}
}

// ─── Verifying (server side) ───

func (s *TransferSession) handleVerifying(ctx context.Context) (TransferState, error) {
	if s.Direction != DirectionInbound || s.pendingRequest == nil {
		// Legacy/handshake-only session: just consume and validate the peer handshake.
		hs, err := s.peerHandshake(ctx)
		if err != nil {
			return StateFailed, err
		}
		if _, _, err := ProcessHandshake(hs); err != nil {
			return StateRejected, fmt.Errorf("invalid handshake payload: %w", err)
		}
		return StateTransferring, nil
	}

	req := s.pendingRequest
	reject := func(reason string) (TransferState, error) {
		s.sendResponse(false, reason)
		return StateRejected, fmt.Errorf("transfer rejected: %s", reason)
	}

	if err := dag.ValidateTransferRequest(req); err != nil {
		return reject(fmt.Sprintf("invalid request signature: %v", err))
	}
	if err := ValidateTransferRequestWindow(req, time.Now().Unix(), DefaultTransferRequestTTLSeconds); err != nil {
		return reject(err.Error())
	}
	if len(req.GetChunkIndices()) == 0 {
		return reject("request has no chunks")
	}

	hs, err := s.peerHandshake(ctx)
	if err != nil {
		return reject(fmt.Sprintf("no handshake from requester: %v", err))
	}
	if size := proto.Size(hs); size > maxVerificationPayloadBytes {
		return reject(fmt.Sprintf("handshake too large: %d > %d", size, maxVerificationPayloadBytes))
	}
	peerPub, _, err := ProcessHandshake(hs)
	if err != nil {
		return reject(fmt.Sprintf("invalid handshake: %v", err))
	}
	if !bytes.Equal(peerPub, req.GetRequesterPubkey()) {
		return reject("handshake identity does not match requester")
	}

	history, err := VerifyPresentedHistory(s.policyStore, peerPub, hs.GetLatestCheckpoint(), hs.GetRecordsSinceCheckpoint())
	if err != nil {
		return reject(fmt.Sprintf("requester history invalid: %v", err))
	}
	s.peerHistory = history
	if s.policyStore != nil {
		for _, r := range history.Records {
			_, _ = gossip.IngestRecord(s.policyStore, r)
		}
	}

	requested, err := s.requestedBytes(req)
	if err != nil {
		return reject(err.Error())
	}

	approved, reason := EvaluateRequestPolicy(s.policyStore, PolicyInput{
		PeerPubkey:     peerPub,
		Policy:         s.localPolicy,
		Checkpoint:     hs.GetLatestCheckpoint(),
		RecentRecords:  history.Records,
		PeerCreatedAt:  hs.GetCreatedAt(),
		RequestedBytes: int64(requested),
		Now:            time.Now().Unix(),
	})
	if !approved {
		return reject(reason)
	}
	return StateTransferring, nil
}

func (s *TransferSession) peerHandshake(ctx context.Context) (*pb.HandshakeMsg, error) {
	s.mu.Lock()
	provider := s.handshakeProvider
	s.mu.Unlock()
	if provider != nil {
		deadline := time.Now().Add(s.timeout())
		for {
			if hs := provider(); hs != nil {
				return hs, nil
			}
			if time.Now().After(deadline) {
				return nil, fmt.Errorf("timed out waiting for handshake")
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	for {
		env, err := s.recv(ctx)
		if err != nil {
			return nil, err
		}
		if hs := env.GetHandshake(); hs != nil {
			return hs, nil
		}
		// Anything else before the handshake is out of order for this session; ignore.
	}
}

// requestedBytes sizes the request from our own FileMeta, falling back to chunk reads.
func (s *TransferSession) requestedBytes(req *pb.TransferRequest) (uint64, error) {
	if meta := s.fileMeta(req.GetFileHash()); meta != nil && meta.GetChunkSize() > 0 {
		n := uint64(len(meta.GetChunkHashes()))
		var total uint64
		for _, idx := range req.GetChunkIndices() {
			if uint64(idx) >= n {
				return 0, fmt.Errorf("chunk index %d out of range", idx)
			}
			size := meta.GetChunkSize()
			if uint64(idx) == n-1 {
				size = meta.GetFileSize() - meta.GetChunkSize()*(n-1)
			}
			total += size
		}
		return total, nil
	}
	if s.storage == nil {
		return 0, fmt.Errorf("file not available")
	}
	var total uint64
	for _, idx := range req.GetChunkIndices() {
		data, err := s.storage.ReadChunk(req.GetFileHash(), idx)
		if err != nil {
			return 0, fmt.Errorf("chunk %d not available", idx)
		}
		total += uint64(len(data))
	}
	return total, nil
}

func (s *TransferSession) fileMeta(fileHash []byte) *pb.FileMeta {
	if s.policyStore == nil {
		return nil
	}
	meta, err := s.policyStore.GetFileMeta(fileHash)
	if err != nil {
		return nil
	}
	return meta
}

func (s *TransferSession) sendResponse(accepted bool, reason string) {
	if s.transport == nil {
		return
	}
	_ = s.transport.Send(&pb.Envelope{Payload: &pb.Envelope_TransferResponse{TransferResponse: &pb.TransferResponse{
		FileHash: append([]byte(nil), s.FileHash...),
		Accepted: accepted,
		Reason:   reason,
	}}})
}

// ─── Transferring ───

func (s *TransferSession) handleTransferring(ctx context.Context) (TransferState, error) {
	if s.pendingRequest == nil {
		return StateCoSigning, nil
	}
	if s.storage == nil {
		return StateFailed, fmt.Errorf("transfer requires file storage")
	}
	if s.Direction == DirectionInbound {
		return s.serveChunks(ctx)
	}
	return s.receiveChunks(ctx)
}

// serveChunks streams every requested chunk to the requester in size-bounded batches.
func (s *TransferSession) serveChunks(_ context.Context) (TransferState, error) {
	req := s.pendingRequest
	missing, err := MissingChunkIndices(s.storage, req.GetFileHash(), req.GetChunkIndices())
	if err != nil {
		return StateFailed, fmt.Errorf("chunk availability check failed: %w", err)
	}
	if len(missing) > 0 {
		s.sendResponse(false, "file not fully available")
		return StateFailed, fmt.Errorf("sender missing %d requested chunks locally", len(missing))
	}
	s.sendResponse(true, "")

	indices := req.GetChunkIndices()
	for start := 0; start < len(indices); {
		batch := &pb.ChunkBatch{FileHash: append([]byte(nil), req.GetFileHash()...)}
		size := 0
		for start < len(indices) && len(batch.Chunks) < MaxChunksPerBatch {
			idx := indices[start]
			data, err := s.storage.ReadChunk(req.GetFileHash(), idx)
			if err != nil {
				return StateFailed, fmt.Errorf("read chunk %d: %w", idx, err)
			}
			if len(batch.Chunks) > 0 && size+len(data) > MaxBatchBytes {
				break
			}
			batch.Chunks = append(batch.Chunks, &pb.ChunkData{ChunkIndex: idx, Data: data})
			size += len(data)
			s.bytesSent += uint64(len(data))
			start++
		}
		if err := s.transport.Send(&pb.Envelope{Payload: &pb.Envelope_ChunkBatch{ChunkBatch: batch}}); err != nil {
			return StateFailed, fmt.Errorf("send chunk batch: %w", err)
		}
	}
	return StateCoSigning, nil
}

// receiveChunks sends the (resumed) request, then verifies and stores every batch
// until the server's record proposal arrives.
func (s *TransferSession) receiveChunks(ctx context.Context) (TransferState, error) {
	req := s.pendingRequest
	if s.originalIndices == nil {
		s.originalIndices = append([]uint32{}, req.GetChunkIndices()...)
	}
	missing, err := MissingChunkIndices(s.storage, req.GetFileHash(), req.GetChunkIndices())
	if err != nil {
		return StateFailed, fmt.Errorf("resume chunk check failed: %w", err)
	}
	if len(missing) == 0 {
		// Nothing to fetch; no transfer happened so no record is created.
		return StateComplete, nil
	}

	req.ChunkIndices = missing
	if s.signer != nil {
		sig, err := s.signer.Sign(dag.TransferRequestSignableBytes(req))
		if err != nil {
			return StateFailed, fmt.Errorf("sign transfer request failed: %w", err)
		}
		req.Signature = sig
	}
	if err := s.transport.Send(&pb.Envelope{Payload: &pb.Envelope_TransferRequest{TransferRequest: req}}); err != nil {
		return StateFailed, fmt.Errorf("send transfer request failed: %w", err)
	}
	s.sentRequest = proto.Clone(req).(*pb.TransferRequest)
	s.receivedIndices = make(map[uint32]struct{}, len(missing))

	wanted := make(map[uint32]struct{}, len(missing))
	for _, idx := range missing {
		wanted[idx] = struct{}{}
	}
	meta := s.fileMeta(req.GetFileHash())

	for {
		env, err := s.recv(ctx)
		if err != nil {
			return StateFailed, fmt.Errorf("waiting for chunk delivery: %w", err)
		}
		switch {
		case env.GetTransferResponse() != nil:
			resp := env.GetTransferResponse()
			if !bytes.Equal(resp.GetFileHash(), req.GetFileHash()) {
				continue
			}
			if !resp.GetAccepted() {
				return StateRejected, fmt.Errorf("peer rejected transfer: %s", resp.GetReason())
			}
		case env.GetChunkBatch() != nil:
			batch := env.GetChunkBatch()
			if !bytes.Equal(batch.GetFileHash(), req.GetFileHash()) {
				continue
			}
			if err := s.storeBatch(batch, meta, wanted); err != nil {
				return StateFailed, err
			}
		case env.GetShareRecord() != nil:
			if len(s.receivedIndices) < len(wanted) {
				return StateFailed, fmt.Errorf("record proposal before all chunks arrived (%d/%d)", len(s.receivedIndices), len(wanted))
			}
			if meta == nil {
				if err := s.verifyWholeFile(req.GetFileHash()); err != nil {
					return StateFailed, err
				}
			}
			s.transport.PutBack(env)
			return StateCoSigning, nil
		default:
			// Gossip/handshake traffic is handled outside the session.
		}
	}
}

// storeBatch verifies chunk hashes against FileMeta when we have it; without FileMeta
// the whole file is verified against its hash once complete.
func (s *TransferSession) storeBatch(batch *pb.ChunkBatch, meta *pb.FileMeta, wanted map[uint32]struct{}) error {
	if len(batch.GetChunks()) > MaxChunksPerBatch {
		return fmt.Errorf("batch exceeds protocol max chunks: %d", len(batch.GetChunks()))
	}
	for _, ch := range batch.GetChunks() {
		if ch == nil {
			return fmt.Errorf("batch contains nil chunk")
		}
		if _, ok := wanted[ch.GetChunkIndex()]; !ok {
			return fmt.Errorf("peer sent unrequested chunk %d", ch.GetChunkIndex())
		}
	}
	if meta != nil {
		if _, err := VerifyAndStoreBatch(batch, meta, s.storage); err != nil {
			return fmt.Errorf("chunk verification failed: %w", err)
		}
	} else {
		for _, ch := range batch.GetChunks() {
			if err := s.storage.WriteChunk(batch.GetFileHash(), ch.GetChunkIndex(), ch.GetData()); err != nil {
				return fmt.Errorf("store received chunk: %w", err)
			}
		}
	}
	for _, ch := range batch.GetChunks() {
		if _, dup := s.receivedIndices[ch.GetChunkIndex()]; dup {
			continue
		}
		s.receivedIndices[ch.GetChunkIndex()] = struct{}{}
		s.bytesReceived += uint64(len(ch.GetData()))
	}
	return nil
}

// verifyWholeFile checks hash(chunk0 || chunk1 || ...) == fileHash. Requires the
// original request to cover the whole file (indices 0..n-1).
func (s *TransferSession) verifyWholeFile(fileHash []byte) error {
	indices := append([]uint32(nil), s.originalIndices...)
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	for i, idx := range indices {
		if idx != uint32(i) {
			return fmt.Errorf("cannot verify partial file without file metadata")
		}
	}
	var all []byte
	for _, idx := range indices {
		data, err := s.storage.ReadChunk(fileHash, idx)
		if err != nil {
			return fmt.Errorf("read chunk %d for verification: %w", idx, err)
		}
		all = append(all, data...)
	}
	sum := crypto.Hash(all)
	if !bytes.Equal(sum[:], fileHash) {
		if del, ok := s.storage.(chunkDeleter); ok {
			for idx := range s.receivedIndices {
				_ = del.DeleteChunk(fileHash, idx)
			}
		}
		return fmt.Errorf("received file does not match its hash")
	}
	return nil
}

// ─── Co-signing ───
//
// 1. Server (sender) proposes an unsigned record holding its own chain position.
// 2. Requester (receiver) fills in its chain position, signs, returns it.
// 3. Server checks its terms are unchanged, signs, returns the final record.
// Both sides append the identical, fully co-signed record to their chains.

func (s *TransferSession) handleCoSigning(ctx context.Context) (TransferState, error) {
	if s.transport == nil {
		return StateFailed, fmt.Errorf("co-signing requires transport")
	}
	if s.signer == nil {
		return StateFailed, fmt.Errorf("co-signing requires signer")
	}
	if s.chain == nil {
		return StateFailed, fmt.Errorf("co-signing requires chain appender")
	}
	if s.pendingRequest == nil {
		return StateFailed, fmt.Errorf("co-signing requires a transfer request")
	}

	head, unlock, err := s.lockChain()
	if err != nil {
		return StateFailed, err
	}
	defer unlock()

	if s.Direction == DirectionInbound {
		return s.coSignAsSender(ctx, head)
	}
	return s.coSignAsReceiver(ctx, head)
}

func (s *TransferSession) lockChain() (ChainHead, func(), error) {
	if l, ok := s.chain.(ChainLocker); ok {
		head, err := l.LockChain()
		if err != nil {
			return ChainHead{}, func() {}, fmt.Errorf("lock chain: %w", err)
		}
		return head, l.UnlockChain, nil
	}
	return ChainHead{}, func() {}, nil
}

func (s *TransferSession) recvRecord(ctx context.Context) (*pb.ShareRecord, error) {
	for {
		env, err := s.recv(ctx)
		if err != nil {
			return nil, err
		}
		if r := env.GetShareRecord(); r != nil {
			if !bytes.Equal(r.GetFileHash(), s.FileHash) {
				continue
			}
			return r, nil
		}
		if resp := env.GetTransferResponse(); resp != nil && !resp.GetAccepted() && bytes.Equal(resp.GetFileHash(), s.FileHash) {
			return nil, fmt.Errorf("peer aborted co-signing: %s", resp.GetReason())
		}
	}
}

func (s *TransferSession) coSignAsSender(ctx context.Context, head ChainHead) (TransferState, error) {
	if len(s.localPubKey) == 0 {
		return StateFailed, fmt.Errorf("co-signing requires local public key")
	}
	req := s.pendingRequest
	reqBytes, err := proto.Marshal(req)
	if err != nil {
		return StateFailed, fmt.Errorf("marshal request: %w", err)
	}
	reqHash := crypto.Hash(reqBytes)

	proposal := &pb.ShareRecord{
		SenderPubkey:      append([]byte(nil), s.localPubKey...),
		ReceiverPubkey:    append([]byte(nil), req.GetRequesterPubkey()...),
		PrevSender:        head.ID,
		SenderRecordIndex: head.Index + 1,
		SenderTotals: &pb.CumulativeTotals{
			CumulativeSent:     head.Sent + s.bytesSent,
			CumulativeReceived: head.Received,
		},
		RequestHash: reqHash[:],
		FileHash:    append([]byte(nil), req.GetFileHash()...),
		BytesTotal:  s.bytesSent,
		Timestamp:   time.Now().Unix(),
		Visibility:  pb.Visibility_VISIBILITY_PUBLIC,
	}
	if err := s.transport.Send(&pb.Envelope{Payload: &pb.Envelope_ShareRecord{ShareRecord: proposal}}); err != nil {
		return StateFailed, fmt.Errorf("send record proposal: %w", err)
	}

	signed, err := s.recvRecord(ctx)
	if err != nil {
		return StateFailed, fmt.Errorf("waiting for receiver signature: %w", err)
	}
	if !dag.SameSenderTerms(proposal, signed) {
		return StateRejected, fmt.Errorf("receiver altered record terms")
	}
	ok, err := crypto.Verify(signed.GetReceiverPubkey(), dag.SignableBytes(signed), signed.GetReceiverSig())
	if err != nil || !ok {
		return StateRejected, fmt.Errorf("invalid receiver signature")
	}
	prevR, idxR, totalsR := dag.ChainPosition(signed, signed.GetReceiverPubkey())
	if idxR == 0 || (idxR == 1 && len(prevR) != 0) {
		return StateRejected, fmt.Errorf("invalid receiver chain position")
	}
	if totalsR.GetCumulativeReceived() < signed.GetBytesTotal() {
		return StateRejected, fmt.Errorf("receiver totals do not account for this transfer")
	}
	if h := s.peerHistory; h != nil {
		if idxR <= h.HeadIndex {
			return StateRejected, fmt.Errorf("receiver reused chain index %d (head %d)", idxR, h.HeadIndex)
		}
		if idxR == h.HeadIndex+1 && !bytes.Equal(prevR, h.HeadID) {
			return StateRejected, fmt.Errorf("receiver prev hash does not match its chain head")
		}
	}

	final := proto.Clone(signed).(*pb.ShareRecord)
	sig, err := s.signer.Sign(dag.SignableBytes(final))
	if err != nil {
		return StateFailed, fmt.Errorf("sign share record failed: %w", err)
	}
	dag.AttachSenderSig(final, sig)
	final.Id = dag.RecordID(final)
	if err := dag.ValidateShareRecord(final); err != nil {
		return StateFailed, fmt.Errorf("share record validation failed: %w", err)
	}
	if err := s.transport.Send(&pb.Envelope{Payload: &pb.Envelope_ShareRecord{ShareRecord: final}}); err != nil {
		return StateFailed, fmt.Errorf("send co-signed record failed: %w", err)
	}
	if err := s.chain.AppendRecord(final); err != nil {
		return StateFailed, fmt.Errorf("append record failed: %w", err)
	}
	return StateGossiping, nil
}

func (s *TransferSession) coSignAsReceiver(ctx context.Context, head ChainHead) (TransferState, error) {
	proposal, err := s.recvRecord(ctx)
	if err != nil {
		return StateFailed, fmt.Errorf("waiting for record proposal: %w", err)
	}

	if len(proposal.GetRequestHash()) == 0 {
		return StateRejected, fmt.Errorf("share record missing request hash")
	}
	if s.sentRequest != nil {
		reqBytes, err := proto.Marshal(s.sentRequest)
		if err != nil {
			return StateFailed, fmt.Errorf("marshal sent request failed: %w", err)
		}
		reqHash := crypto.Hash(reqBytes)
		if !bytes.Equal(proposal.GetRequestHash(), reqHash[:]) {
			return StateRejected, fmt.Errorf("share record request hash does not match our request")
		}
	}
	if len(s.localPubKey) > 0 && !bytes.Equal(proposal.GetReceiverPubkey(), s.localPubKey) {
		return StateRejected, fmt.Errorf("share record receiver is not us")
	}
	if len(s.expectedPeerPub) > 0 && !bytes.Equal(proposal.GetSenderPubkey(), s.expectedPeerPub) {
		return StateRejected, fmt.Errorf("share record sender is not the connected peer")
	}
	if proposal.GetBytesTotal() != s.bytesReceived {
		return StateRejected, fmt.Errorf("share record claims %d bytes, received %d", proposal.GetBytesTotal(), s.bytesReceived)
	}
	if proposal.GetSenderRecordIndex() == 0 {
		return StateRejected, fmt.Errorf("share record has invalid sender index")
	}

	record := proto.Clone(proposal).(*pb.ShareRecord)
	record.SenderSig = nil
	record.ReceiverSig = nil
	record.PrevReceiver = head.ID
	record.ReceiverRecordIndex = head.Index + 1
	record.ReceiverTotals = &pb.CumulativeTotals{
		CumulativeSent:     head.Sent,
		CumulativeReceived: head.Received + record.GetBytesTotal(),
	}
	sig, err := s.signer.Sign(dag.SignableBytes(record))
	if err != nil {
		return StateFailed, fmt.Errorf("sign share record failed: %w", err)
	}
	dag.AttachReceiverSig(record, sig)
	if err := s.transport.Send(&pb.Envelope{Payload: &pb.Envelope_ShareRecord{ShareRecord: record}}); err != nil {
		return StateFailed, fmt.Errorf("send co-signed record failed: %w", err)
	}

	final, err := s.recvRecord(ctx)
	if err != nil {
		return StateFailed, fmt.Errorf("receive final co-signed record failed: %w", err)
	}
	if !bytes.Equal(dag.RecordID(final), record.GetId()) {
		return StateRejected, fmt.Errorf("final record differs from the one we signed")
	}
	if err := dag.ValidateShareRecord(final); err != nil {
		return StateFailed, fmt.Errorf("share record validation failed: %w", err)
	}
	if err := s.chain.AppendRecord(final); err != nil {
		return StateFailed, fmt.Errorf("append record failed: %w", err)
	}
	return StateGossiping, nil
}

// ─── Gossiping ───

// handleGossiping pushes our updated state (new chain head, fork evidence, seeding
// files) to the peer. The peer's node processes it outside this session; failures
// here never fail an already co-signed transfer.
func (s *TransferSession) handleGossiping(_ context.Context) (TransferState, error) {
	if s.policyStore == nil || s.transport == nil {
		return StateComplete, nil
	}
	payload, err := gossip.BuildGossipPayload(s.policyStore)
	if err != nil {
		return StateComplete, nil
	}
	_ = s.transport.Send(&pb.Envelope{Payload: &pb.Envelope_Gossip{Gossip: payload}})
	return StateComplete, nil
}

func (s *TransferSession) getState() TransferState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.State
}

func (s *TransferSession) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *TransferSession) getErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Err returns the error that ended the session, if any.
func (s *TransferSession) Err() error { return s.getErr() }

// CurrentState returns the session state (safe for concurrent use).
func (s *TransferSession) CurrentState() TransferState { return s.getState() }
