//go:build cgo

package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/nyshthefantastic/burnt-peanut-network-core/identity"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	"github.com/nyshthefantastic/burnt-peanut-network-core/transfer"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

func testNodeContext(t *testing.T) *NodeContext {
	t.Helper()
	db, err := storage.OpenDatabase(filepath.Join(t.TempDir(), "cabi-flow.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	dev, err := identity.NewIdentity(db)
	if err != nil {
		t.Fatalf("new identity: %v", err)
	}
	return &NodeContext{
		Store:          db,
		Identity:       dev,
		Transfer:       transfer.NewSessionManager(4),
		SessionKeys:    make(map[uintptr][]byte),
		SharedSecrets:  make(map[uintptr][]byte),
		PeerTransports: make(map[uintptr]*cabiPeerTransport),
	}
}

func TestEnsurePeerTransportReuse(t *testing.T) {
	node := testNodeContext(t)
	first := ensurePeerTransport(node, 7)
	second := ensurePeerTransport(node, 7)
	if first == nil || second == nil {
		t.Fatalf("expected non-nil transport")
	}
	if first != second {
		t.Fatalf("expected transport reuse for same peer")
	}
}

func TestLinkDelegateForwardsRecv(t *testing.T) {
	cb := &NativeCallbacks{}
	a := newCabiPeerTransport(10, cb)
	b := newCabiPeerTransport(20, cb)
	a.linkDelegate(b)
	done := make(chan struct{})
	go func() {
		env, err := a.Recv()
		if err != nil {
			t.Errorf("recv: %v", err)
			done <- struct{}{}
			return
		}
		if env.GetHandshake() == nil {
			t.Errorf("expected handshake envelope")
		}
		done <- struct{}{}
	}()
	b.enqueue(&pb.Envelope{Payload: &pb.Envelope_Handshake{Handshake: &pb.HandshakeMsg{}}})
	<-done
}

func TestStartSessionAddsTransferSession(t *testing.T) {
	node := testNodeContext(t)
	req := &pb.TransferRequest{
		RequesterPubkey: node.Identity.Pubkey,
		FileHash:        []byte("file-hash"),
		ChunkIndices:    nil,
		Nonce:           []byte("nonce"),
		Timestamp:       time.Now().Unix(),
	}
	if err := startSession(node, 42, req, transfer.DirectionOutbound); err != nil {
		t.Fatalf("start session: %v", err)
	}
	if node.Transfer.ActiveCount() != 1 {
		t.Fatalf("expected exactly one active session, got %d", node.Transfer.ActiveCount())
	}
}

func TestHandlePeerHandshakeRecordsPeerIdentity(t *testing.T) {
	node := testNodeContext(t)
	peer, err := identity.NewIdentity(testStoreForPeer(t))
	if err != nil {
		t.Fatalf("peer identity: %v", err)
	}
	hs := &pb.HandshakeMsg{SessionId: []byte("s"), IdentityPubkey: peer.Pubkey, Policy: pb.ServicePolicy_POLICY_NONE}
	if err := handlePeerHandshake(node, 9, hs); err != nil {
		t.Fatalf("handle handshake: %v", err)
	}
	if got := peerHandshakeFor(node, peer.Pubkey); got != hs {
		t.Fatalf("handshake not stored by identity")
	}
	if got := peerIdentityFor(node, 9); string(got) != string(peer.Pubkey) {
		t.Fatalf("peer identity not bound to link")
	}
	// Our own identity echoed back must be refused.
	self := &pb.HandshakeMsg{SessionId: []byte("s"), IdentityPubkey: node.Identity.Pubkey}
	if err := handlePeerHandshake(node, 10, self); err == nil {
		t.Fatalf("expected own identity to be rejected")
	}
}

func TestBuildLocalHandshakeCarriesIdentityAge(t *testing.T) {
	node := testNodeContext(t)
	hs := buildLocalHandshake(node, []byte("eph"))
	if _, _, err := transfer.ProcessHandshake(hs); err != nil {
		t.Fatalf("local handshake must be valid: %v", err)
	}
	if hs.GetCreatedAt() != node.Identity.CreatedAt {
		t.Fatalf("handshake created_at=%d want %d", hs.GetCreatedAt(), node.Identity.CreatedAt)
	}
}

func testStoreForPeer(t *testing.T) *storage.Store {
	t.Helper()
	db, err := storage.OpenDatabase(filepath.Join(t.TempDir(), "peer.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
