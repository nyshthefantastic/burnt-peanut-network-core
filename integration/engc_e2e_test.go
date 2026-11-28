package integration

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	mlcrypto "github.com/nyshthefantastic/burnt-peanut-network-core/crypto"
	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/discovery"
	"github.com/nyshthefantastic/burnt-peanut-network-core/gossip"
	"github.com/nyshthefantastic/burnt-peanut-network-core/internal/memtransport"
	"github.com/nyshthefantastic/burnt-peanut-network-core/internal/testkit"
	"github.com/nyshthefantastic/burnt-peanut-network-core/node"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	"github.com/nyshthefantastic/burnt-peanut-network-core/transfer"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
	"google.golang.org/protobuf/proto"
)

type testTransport struct {
	peerID  string
	recv    []*pb.Envelope
	preRecv []*pb.Envelope
	sent    []*pb.Envelope
	closed  bool
}

func (t *testTransport) takePre() (*pb.Envelope, bool) {
	if len(t.preRecv) == 0 {
		return nil, false
	}
	env := t.preRecv[0]
	t.preRecv = t.preRecv[1:]
	return env, true
}

func (t *testTransport) Send(env *pb.Envelope) error {
	t.sent = append(t.sent, env)
	return nil
}

func (t *testTransport) Recv() (*pb.Envelope, error) {
	if env, ok := t.takePre(); ok {
		return env, nil
	}
	if len(t.recv) == 0 {
		time.Sleep(2 * time.Millisecond)
		return nil, nil
	}
	env := t.recv[0]
	t.recv = t.recv[1:]
	return env, nil
}

func (t *testTransport) TryRecv() (*pb.Envelope, bool) {
	if env, ok := t.takePre(); ok {
		return env, true
	}
	if len(t.recv) == 0 {
		return nil, false
	}
	env := t.recv[0]
	t.recv = t.recv[1:]
	return env, true
}

func (t *testTransport) PutBack(env *pb.Envelope) {
	if env == nil {
		return
	}
	t.preRecv = append([]*pb.Envelope{env}, t.preRecv...)
}

func (t *testTransport) PeerID() string { return t.peerID }

func (t *testTransport) Close() error {
	t.closed = true
	return nil
}

type testSigner struct {
	priv []byte
}

func (s *testSigner) Sign(message []byte) ([]byte, error) {
	return mlcrypto.Sign(s.priv, message)
}

type testBalance struct {
	value int64
}

func (b *testBalance) EffectiveBalance(_ []*pb.ShareRecord, _ []byte, _ int64) int64 {
	return b.value
}

type testChainAppender struct {
	records []*pb.ShareRecord
}

func (c *testChainAppender) AppendRecord(record *pb.ShareRecord) error {
	c.records = append(c.records, record)
	return nil
}

type testFileStorage struct {
	chunks map[string][]byte
}

func newTestFileStorage() *testFileStorage {
	return &testFileStorage{chunks: make(map[string][]byte)}
}

func chunkKey(fileHash []byte, idx uint32) string {
	return fmt.Sprintf("%x:%d", fileHash, idx)
}

func (s *testFileStorage) ReadChunk(fileHash []byte, chunkIndex uint32) ([]byte, error) {
	v, ok := s.chunks[chunkKey(fileHash, chunkIndex)]
	if !ok {
		return nil, fmt.Errorf("missing chunk")
	}
	return append([]byte(nil), v...), nil
}

func (s *testFileStorage) WriteChunk(fileHash []byte, chunkIndex uint32, data []byte) error {
	s.chunks[chunkKey(fileHash, chunkIndex)] = append([]byte(nil), data...)
	return nil
}

func (s *testFileStorage) HasChunk(fileHash []byte, chunkIndex uint32) (bool, error) {
	_, ok := s.chunks[chunkKey(fileHash, chunkIndex)]
	return ok, nil
}

func openStore(t *testing.T, name string) *storage.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	store, err := storage.OpenDatabase(path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	return store
}

// TestEngC_TransferResumeCoSign_E2E drives a real node.Node as the serving side: the
// requester connects (handshake), resumes a partially downloaded file, and both sides
// end with the same co-signed record. Gossip sent after co-signing is processed by
// the node's event loop.
func TestEngC_TransferResumeCoSign_E2E(t *testing.T) {
	now := time.Now().Unix()
	server := testkit.NewPeer(t, "server", now-30*24*3600)
	client := testkit.NewPeer(t, "client", now-30*24*3600)
	data := make([]byte, 3*1024)
	for i := range data {
		data[i] = byte(i * 7)
	}
	meta := server.ShareFile(t, "doc.bin", data, 1024)
	if err := client.Store.InsertFileMeta(meta); err != nil {
		t.Fatalf("client meta: %v", err)
	}
	// Resume: the client already holds chunk 0.
	_ = client.Files.WriteChunk(meta.GetFileHash(), 0, data[:1024])

	var serverEnd, clientEnd *memtransport.Endpoint
	serverEnd = memtransport.NewInbox("client", func(env *pb.Envelope) error {
		clientEnd.Push(proto.Clone(env).(*pb.Envelope))
		return nil
	})
	clientEnd = memtransport.NewInbox("server", func(env *pb.Envelope) error {
		serverEnd.Push(proto.Clone(env).(*pb.Envelope))
		return nil
	})

	n, err := node.New(server.Store, serverEnd, 4, server.Signer())
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	n.SetFileStorage(server.Files)
	n.SetServicePolicy(pb.ServicePolicy_POLICY_LIGHT)
	if err := n.Start(); err != nil {
		t.Fatalf("start node: %v", err)
	}
	defer n.Stop()

	// Connect: the client introduces itself.
	if err := clientEnd.Send(&pb.Envelope{Payload: &pb.Envelope_Handshake{
		Handshake: client.Handshake(t, pb.ServicePolicy_POLICY_NONE),
	}}); err != nil {
		t.Fatal(err)
	}

	req := &pb.TransferRequest{
		RequesterPubkey: client.Pub,
		FileHash:        meta.GetFileHash(),
		ChunkIndices:    []uint32{0, 1, 2},
		Nonce:           []byte("nonce-123456789012"),
		Timestamp:       now,
	}
	session := transfer.NewSession("server", transfer.DirectionOutbound, meta.GetFileHash(), clientEnd, client.Chain, nil, client.Signer())
	session.SetFileStorage(client.Files)
	session.SetPendingRequest(req)
	session.SetPolicyStore(client.Store)
	session.SetLocalPubKey(client.Pub)
	session.SetExpectedPeerPubKey(server.Pub)
	session.SetRecvTimeout(3 * time.Second)

	if err := session.RunSession(t.Context()); err != nil {
		t.Fatalf("run transfer session: %v", err)
	}

	var sentReq *pb.TransferRequest
	for _, env := range clientEnd.SentCopy() {
		if env.GetTransferRequest() != nil {
			sentReq = env.GetTransferRequest()
		}
	}
	if sentReq == nil {
		t.Fatalf("expected resumed transfer request to be sent")
	}
	if got := sentReq.GetChunkIndices(); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("expected resumed chunk indices [1 2], got %v", got)
	}
	if err := dag.ValidateTransferRequest(sentReq); err != nil {
		t.Fatalf("resumed request must be re-signed: %v", err)
	}

	ch := client.Head(t)
	if ch.ChainIndex != 1 || ch.CumulativeReceived != 2048 {
		t.Fatalf("client head: index=%d received=%d", ch.ChainIndex, ch.CumulativeReceived)
	}
	rec, err := client.Store.GetRecord(ch.ChainHead)
	if err != nil {
		t.Fatalf("client record: %v", err)
	}
	if err := dag.ValidateShareRecord(rec); err != nil {
		t.Fatalf("record invalid: %v", err)
	}

	// The node appends the same record to the server chain.
	deadline := time.Now().Add(2 * time.Second)
	for {
		sh := server.Head(t)
		if sh.ChainIndex == 1 {
			if !bytes.Equal(sh.ChainHead, ch.ChainHead) {
				t.Fatalf("server and client chains disagree")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never appended the co-signed record")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := uint32(0); i < 3; i++ {
		got, err := client.Files.ReadChunk(meta.GetFileHash(), i)
		if err != nil || !bytes.Equal(got, data[i*1024:(i+1)*1024]) {
			t.Fatalf("chunk %d wrong after transfer", i)
		}
	}
}

func TestEngC_GossipDiscoveryNode_E2E(t *testing.T) {
	// discovery
	idx := discovery.NewFileIndex()
	fileHash := []byte("discovery-file")
	if err := idx.AddFile(fileHash, []uint32{0, 1}); err != nil {
		t.Fatalf("discovery add file: %v", err)
	}
	ad, err := discovery.GenerateAdvertisement(fileHash)
	if err != nil {
		t.Fatalf("generate advertisement: %v", err)
	}
	match, err := discovery.MatchAdvertisement(ad, fileHash)
	if err != nil || !match {
		t.Fatalf("expected ad match, got match=%v err=%v", match, err)
	}

	ownerPub, ownerPriv, _ := mlcrypto.GenerateKeyPair()
	reqPub, _, _ := mlcrypto.GenerateKeyPair()
	capability, err := discovery.CreateCapability(fileHash, reqPub, ownerPub, ownerPriv, time.Now().Unix()+60)
	if err != nil {
		t.Fatalf("create capability: %v", err)
	}
	if err := discovery.ValidateCapability(capability, reqPub, time.Now().Unix()); err != nil {
		t.Fatalf("validate capability: %v", err)
	}

	// gossip + node routing
	storeA := openStore(t, "a.db")
	defer storeA.Close()
	storeB := openStore(t, "b.db")
	defer storeB.Close()

	if err := storeA.InitIdentity([]byte("node-a"), nil, time.Now().Unix()); err != nil {
		t.Fatalf("init identity A: %v", err)
	}
	if err := storeB.UpsertPeer(&pb.PeerInfo{
		Pubkey:      []byte("peer-from-b"),
		ChainHead:   []byte("h"),
		RecordIndex: 1,
		Totals:      &pb.CumulativeTotals{CumulativeSent: 1, CumulativeReceived: 2},
		LastSeen:    time.Now().Unix(),
	}); err != nil {
		t.Fatalf("seed peer on B: %v", err)
	}

	payloadB, err := gossip.BuildGossipPayload(storeB)
	if err != nil {
		t.Fatalf("build gossip payload B: %v", err)
	}

	tr := &testTransport{
		peerID: "peer-b",
		recv: []*pb.Envelope{
			{Payload: &pb.Envelope_Gossip{Gossip: payloadB}},
		},
	}
	session := gossip.NewGossipSession(storeA)
	if err := session.RunGossip("peer-b", tr); err != nil {
		t.Fatalf("run gossip session: %v", err)
	}
	if _, err := storeA.GetPeer([]byte("peer-from-b")); err != nil {
		t.Fatalf("expected peer replicated from gossip: %v", err)
	}

	nodeTransport := &testTransport{
		peerID: "peer-b",
		recv: []*pb.Envelope{
			{Payload: &pb.Envelope_Gossip{Gossip: &pb.GossipPayload{
				SelfSummary: &pb.PeerInfo{
					Pubkey:      []byte("peer-via-node"),
					ChainHead:   []byte("hh"),
					RecordIndex: 3,
					Totals:      &pb.CumulativeTotals{CumulativeSent: 3, CumulativeReceived: 4},
					LastSeen:    time.Now().Unix(),
				},
			}}},
		},
	}

	n, err := node.New(storeA, nodeTransport, 4)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	if err := n.Start(); err != nil {
		t.Fatalf("start node: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := n.Stop(); err != nil {
		t.Fatalf("stop node: %v", err)
	}

	if err := n.AuthorizeFileRequest(capability, reqPub, time.Now().Unix()); err != nil {
		t.Fatalf("node capability authorization failed: %v", err)
	}

	peer, err := storeA.GetPeer([]byte("peer-via-node"))
	if err != nil {
		t.Fatalf("expected node to process incoming gossip: %v", err)
	}
	if !bytes.Equal(peer.GetPubkey(), []byte("peer-via-node")) {
		t.Fatalf("unexpected peer from node routing")
	}
}
