//go:build cgo

package main

import (
	"bytes"
	"crypto/rand"
	"fmt"

	"github.com/nyshthefantastic/burnt-peanut-network-core/crypto"
	"github.com/nyshthefantastic/burnt-peanut-network-core/gossip"
	"github.com/nyshthefantastic/burnt-peanut-network-core/transfer"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

// buildLocalHandshake describes this device to a newly connected peer: identity,
// policy, ephemeral session key, identity age, and its most recent co-signed records
// (so the peer can evaluate our credit before serving us).
func buildLocalHandshake(node *NodeContext, ephemeralPub []byte) *pb.HandshakeMsg {
	sessionID := make([]byte, 16)
	_, _ = rand.Read(sessionID)
	hs := &pb.HandshakeMsg{
		SessionId:       sessionID,
		EphemeralPubkey: ephemeralPub,
		IdentityPubkey:  node.Identity.Pubkey,
		Policy:          pb.ServicePolicy(node.Policy),
		CreatedAt:       node.Identity.CreatedAt,
	}
	if node.Store == nil {
		return hs
	}
	if cp, err := node.Store.GetLatestCheckpoint(node.Identity.Pubkey); err == nil && cp != nil && len(cp.GetDeviceSig()) > 0 {
		hs.LatestCheckpoint = cp
	}
	if id, err := node.Store.GetIdentity(); err == nil && id.ChainIndex > 0 {
		from := uint64(1)
		if id.ChainIndex > transfer.MaxHandshakeRecords {
			from = id.ChainIndex - transfer.MaxHandshakeRecords + 1
		}
		for idx := from; idx <= id.ChainIndex; idx++ {
			r, err := node.Store.GetRecordAtIndex(node.Identity.Pubkey, idx)
			if err != nil {
				break
			}
			hs.RecordsSinceCheckpoint = append(hs.RecordsSinceCheckpoint, r)
		}
	}
	return hs
}

// handlePeerHandshake verifies and stores a peer's handshake, derives the session
// secret, ingests the peer's presented records, and replies with our gossip.
func handlePeerHandshake(node *NodeContext, peerID uintptr, hs *pb.HandshakeMsg) error {
	peerPub, _, err := transfer.ProcessHandshake(hs)
	if err != nil {
		return err
	}
	if bytes.Equal(peerPub, node.Identity.Pubkey) {
		return fmt.Errorf("peer handshake carries our own identity")
	}

	node.mu.Lock()
	if node.PeerHandshakes == nil {
		node.PeerHandshakes = make(map[string]*pb.HandshakeMsg)
	}
	if node.PeerIdentities == nil {
		node.PeerIdentities = make(map[uintptr][]byte)
	}
	node.PeerHandshakes[string(peerPub)] = hs
	firstOnLink := len(node.PeerIdentities[peerID]) == 0
	node.PeerIdentities[peerID] = append([]byte(nil), peerPub...)
	priv := node.SessionKeys[peerID]
	node.mu.Unlock()

	// Our connect-time handshake can be lost (e.g. sent before the peer subscribed
	// to notifications). Answer the first handshake seen on a link with ours; the
	// peer will not answer again because it now knows us.
	if firstOnLink {
		sendHandshake(node, peerID, nil)
	}

	if len(priv) > 0 && len(hs.GetEphemeralPubkey()) > 0 {
		if secret, err := crypto.DeriveSharedSecret(priv, hs.GetEphemeralPubkey()); err == nil {
			node.mu.Lock()
			node.SharedSecrets[peerID] = secret
			node.mu.Unlock()
		}
	}

	if node.Store != nil {
		for _, r := range hs.GetRecordsSinceCheckpoint() {
			if fe, _ := gossip.IngestRecord(node.Store, r); fe != nil && node.Callbacks != nil {
				node.Callbacks.NotifyForkDetected(fe.GetDevicePubkey())
			}
		}
	}
	sendGossip(node, peerID)
	return nil
}

// sendHandshake sends a fresh handshake (current chain state) to one peer.
func sendHandshake(node *NodeContext, peerID uintptr, ephemeralPub []byte) {
	if node.Callbacks == nil {
		return
	}
	_ = ensurePeerTransport(node, peerID).Send(&pb.Envelope{
		Payload: &pb.Envelope_Handshake{Handshake: buildLocalHandshake(node, ephemeralPub)},
	})
}

// sendGossip pushes our current gossip payload to one peer.
func sendGossip(node *NodeContext, peerID uintptr) {
	if node.Store == nil || node.Callbacks == nil {
		return
	}
	payload, err := gossip.BuildGossipPayload(node.Store)
	if err != nil {
		return
	}
	_ = ensurePeerTransport(node, peerID).Send(&pb.Envelope{Payload: &pb.Envelope_Gossip{Gossip: payload}})
}

func peerHandshakeFor(node *NodeContext, pubkey []byte) *pb.HandshakeMsg {
	node.mu.Lock()
	defer node.mu.Unlock()
	return node.PeerHandshakes[string(pubkey)]
}

func peerIdentityFor(node *NodeContext, peerID uintptr) []byte {
	node.mu.Lock()
	defer node.mu.Unlock()
	return node.PeerIdentities[peerID]
}

// alignIdentityWithNativeKey makes the identity public key match the key the native
// layer signs with (Android Keystore / Secure Enclave). Without this, every signature
// produced via the secure-key callback fails verification against the identity key.
// The swap is only allowed while the local chain is empty.
func alignIdentityWithNativeKey(node *NodeContext) {
	if node.Callbacks == nil || node.Store == nil {
		return
	}
	pub, code := node.Callbacks.GetPublicKey()
	if code != ML_OK || len(pub) != 32 || bytes.Equal(pub, make([]byte, 32)) {
		return
	}
	if bytes.Equal(pub, node.Identity.Pubkey) {
		return
	}
	probe := []byte("burnt-peanut identity probe")
	sig, code := node.Callbacks.SignWithSecureKey(probe)
	if code != ML_OK {
		return
	}
	if ok, err := crypto.Verify(pub, probe, sig); err != nil || !ok {
		return
	}
	if err := node.Store.ReplaceIdentityPubkey(pub); err != nil {
		fmt.Printf("[cabi][identity] keeping software identity: %v\n", err)
		return
	}
	node.Identity.Pubkey = append([]byte(nil), pub...)
}
