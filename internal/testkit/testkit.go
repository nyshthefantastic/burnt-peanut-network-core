// Package testkit builds real, storage-backed peers and runs full two-party transfers
// over an in-memory pipe. It is used by tests across packages.
package testkit

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	mlcrypto "github.com/nyshthefantastic/burnt-peanut-network-core/crypto"
	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/internal/memtransport"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	"github.com/nyshthefantastic/burnt-peanut-network-core/transfer"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
	"google.golang.org/protobuf/proto"
)

// MemFiles is an in-memory chunk store implementing transfer.FileStorage.
type MemFiles struct {
	mu     sync.Mutex
	chunks map[string][]byte
}

func NewMemFiles() *MemFiles { return &MemFiles{chunks: make(map[string][]byte)} }

func key(fileHash []byte, idx uint32) string { return fmt.Sprintf("%x:%d", fileHash, idx) }

func (m *MemFiles) ReadChunk(fileHash []byte, idx uint32) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.chunks[key(fileHash, idx)]
	if !ok {
		return nil, fmt.Errorf("missing chunk %d", idx)
	}
	return append([]byte(nil), v...), nil
}

func (m *MemFiles) WriteChunk(fileHash []byte, idx uint32, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chunks[key(fileHash, idx)] = append([]byte(nil), data...)
	return nil
}

func (m *MemFiles) HasChunk(fileHash []byte, idx uint32) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.chunks[key(fileHash, idx)]
	return ok, nil
}

func (m *MemFiles) DeleteChunk(fileHash []byte, idx uint32) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.chunks, key(fileHash, idx))
	return nil
}

// Signer signs with an in-memory Ed25519 key.
type Signer struct{ Priv []byte }

func (s Signer) Sign(msg []byte) ([]byte, error) { return mlcrypto.Sign(s.Priv, msg) }

// Peer is one device: its own database, identity, chunk store and chain.
type Peer struct {
	Name      string
	Store     *storage.Store
	Pub, Priv []byte
	CreatedAt int64
	Files     *MemFiles
	Chain     *transfer.StoreChain
}

// NewPeer creates a peer whose identity was created at createdAt (unix seconds).
func NewPeer(t testing.TB, name string, createdAt int64) *Peer {
	t.Helper()
	store, err := storage.OpenDatabase(filepath.Join(t.TempDir(), name+".db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	pub, priv, err := mlcrypto.GenerateKeyPair()
	if err != nil {
		t.Fatalf("keys: %v", err)
	}
	if err := store.InitIdentity(pub, priv, createdAt); err != nil {
		t.Fatalf("init identity: %v", err)
	}
	return &Peer{Name: name, Store: store, Pub: pub, Priv: priv, CreatedAt: createdAt, Files: NewMemFiles(), Chain: transfer.NewStoreChain(store)}
}

func (p *Peer) Signer() Signer { return Signer{Priv: p.Priv} }

// Head returns the peer's current chain index.
func (p *Peer) Head(t testing.TB) *storage.Identity {
	t.Helper()
	id, err := p.Store.GetIdentity()
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	return id
}

// ShareFile chunks data into the peer's store and records signed FileMeta.
func (p *Peer) ShareFile(t testing.TB, name string, data []byte, chunkSize int) *pb.FileMeta {
	t.Helper()
	h := mlcrypto.Hash(data)
	fileHash := h[:]
	var hashes [][]byte
	for i := 0; i < len(data); i += chunkSize {
		end := i + chunkSize
		if end > len(data) {
			end = len(data)
		}
		ch := mlcrypto.Hash(data[i:end])
		hashes = append(hashes, ch[:])
		_ = p.Files.WriteChunk(fileHash, uint32(i/chunkSize), data[i:end])
	}
	meta := &pb.FileMeta{
		FileHash: fileHash, FileName: name, FileSize: uint64(len(data)), ChunkSize: uint64(chunkSize),
		ChunkHashes: hashes, OriginPubkey: p.Pub, CreatedAt: time.Now().Unix(),
	}
	sig, err := mlcrypto.Sign(p.Priv, dag.FileMetaSignableBytes(meta))
	if err != nil {
		t.Fatalf("sign meta: %v", err)
	}
	meta.OriginSig = sig
	if err := p.Store.InsertFileMeta(meta); err != nil {
		t.Fatalf("insert meta: %v", err)
	}
	return meta
}

// Handshake builds the handshake this peer would send on connect.
func (p *Peer) Handshake(t testing.TB, policy pb.ServicePolicy) *pb.HandshakeMsg {
	t.Helper()
	hs := &pb.HandshakeMsg{SessionId: []byte("s-" + p.Name), IdentityPubkey: p.Pub, Policy: policy, CreatedAt: p.CreatedAt}
	id := p.Head(t)
	for idx := uint64(1); idx <= id.ChainIndex; idx++ {
		r, err := p.Store.GetRecordAtIndex(p.Pub, idx)
		if err != nil {
			t.Fatalf("record %d: %v", idx, err)
		}
		hs.RecordsSinceCheckpoint = append(hs.RecordsSinceCheckpoint, r)
	}
	return hs
}

// Options tune a test transfer.
type Options struct {
	ServerPolicy pb.ServicePolicy
	Indices      []uint32 // defaults to every chunk in meta
	ClientMeta   bool     // give the client the FileMeta (as gossip would)
	// Tamper, if set, rewrites envelopes travelling server -> client.
	Tamper func(*pb.Envelope) *pb.Envelope
}

// Result of a test transfer.
type Result struct {
	Server, Client       *transfer.TransferSession
	ServerErr, ClientErr error
	ServerSent           []*pb.Envelope
}

// Transfer runs a full request -> verify -> chunks -> co-sign -> gossip exchange
// between server (serving meta) and client.
func Transfer(t testing.TB, server, client *Peer, meta *pb.FileMeta, opt Options) Result {
	t.Helper()
	var sEnd, cEnd *memtransport.Endpoint
	sEnd = memtransport.NewInbox("client", func(env *pb.Envelope) error {
		if opt.Tamper != nil {
			env = opt.Tamper(cloneEnv(env))
			if env == nil {
				return nil
			}
		}
		cEnd.Push(cloneEnv(env))
		return nil
	})
	cEnd = memtransport.NewInbox("server", func(env *pb.Envelope) error { sEnd.Push(cloneEnv(env)); return nil })

	if opt.ClientMeta {
		if _, err := client.Store.GetFileMeta(meta.GetFileHash()); err != nil {
			if err := client.Store.InsertFileMeta(meta); err != nil {
				t.Fatalf("client meta: %v", err)
			}
		}
	}
	indices := opt.Indices
	if indices == nil {
		for i := range meta.GetChunkHashes() {
			indices = append(indices, uint32(i))
		}
	}
	clientHS := client.Handshake(t, pb.ServicePolicy_POLICY_NONE)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var res Result
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var req *pb.TransferRequest
		for req == nil {
			env, err := sEnd.RecvContext(ctx)
			if err != nil {
				res.ServerErr = err
				return
			}
			req = env.GetTransferRequest()
		}
		s := transfer.NewSession("client", transfer.DirectionInbound, req.GetFileHash(), sEnd, server.Chain, nil, server.Signer())
		s.SetPendingRequest(req)
		s.SetPolicyStore(server.Store)
		s.SetFileStorage(server.Files)
		s.SetLocalPubKey(server.Pub)
		s.SetLocalPolicy(opt.ServerPolicy)
		s.SetRecvTimeout(3 * time.Second)
		s.SetPeerHandshakeProvider(func() *pb.HandshakeMsg { return clientHS })
		res.Server = s
		res.ServerErr = s.RunSession(ctx)
	}()

	nonce := make([]byte, 16)
	copy(nonce, []byte(client.Name+fmt.Sprint(time.Now().UnixNano())))
	req := &pb.TransferRequest{
		RequesterPubkey: client.Pub, FileHash: meta.GetFileHash(), ChunkIndices: indices,
		Nonce: nonce, Timestamp: time.Now().Unix(),
	}
	c := transfer.NewSession("server", transfer.DirectionOutbound, meta.GetFileHash(), cEnd, client.Chain, nil, client.Signer())
	c.SetPendingRequest(req)
	c.SetPolicyStore(client.Store)
	c.SetFileStorage(client.Files)
	c.SetLocalPubKey(client.Pub)
	c.SetExpectedPeerPubKey(server.Pub)
	c.SetRecvTimeout(3 * time.Second)
	res.Client = c
	res.ClientErr = c.RunSession(ctx)
	if res.ClientErr != nil {
		// Unblock a server still waiting on us.
		_ = sEnd.Close()
	}
	wg.Wait()
	res.ServerSent = sEnd.SentCopy()
	return res
}

func cloneEnv(env *pb.Envelope) *pb.Envelope {
	if env == nil {
		return nil
	}
	return proto.Clone(env).(*pb.Envelope)
}
