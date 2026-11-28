package transfer_test

import (
	"bytes"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/internal/testkit"
	"github.com/nyshthefantastic/burnt-peanut-network-core/transfer"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

const day = int64(24 * 3600)

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func mustComplete(t *testing.T, res testkit.Result) {
	t.Helper()
	if res.ClientErr != nil || res.ServerErr != nil {
		t.Fatalf("transfer failed: client=%v server=%v", res.ClientErr, res.ServerErr)
	}
	if res.Client.CurrentState() != transfer.StateComplete || res.Server.CurrentState() != transfer.StateComplete {
		t.Fatalf("states: client=%s server=%s", res.Client.CurrentState(), res.Server.CurrentState())
	}
}

func headRecord(t *testing.T, p *testkit.Peer) *pb.ShareRecord {
	t.Helper()
	id := p.Head(t)
	r, err := p.Store.GetRecord(id.ChainHead)
	if err != nil {
		t.Fatalf("%s head record: %v", p.Name, err)
	}
	return r
}

func reassemble(t *testing.T, p *testkit.Peer, meta *pb.FileMeta) []byte {
	t.Helper()
	var out []byte
	for i := range meta.GetChunkHashes() {
		c, err := p.Files.ReadChunk(meta.GetFileHash(), uint32(i))
		if err != nil {
			t.Fatalf("%s missing chunk %d", p.Name, i)
		}
		out = append(out, c...)
	}
	return out
}

func TestE2E_TransferProducesSameCoSignedRecordOnBothChains(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	client := testkit.NewPeer(t, "client", time.Now().Unix()-30*day)
	data := randomBytes(t, 10_000)
	meta := server.ShareFile(t, "f.bin", data, 4096)

	res := testkit.Transfer(t, server, client, meta, testkit.Options{ClientMeta: true})
	mustComplete(t, res)

	if !bytes.Equal(reassemble(t, client, meta), data) {
		t.Fatalf("client file differs from original")
	}
	sh, ch := server.Head(t), client.Head(t)
	if sh.ChainIndex != 1 || ch.ChainIndex != 1 {
		t.Fatalf("chain indices: server=%d client=%d", sh.ChainIndex, ch.ChainIndex)
	}
	if !bytes.Equal(sh.ChainHead, ch.ChainHead) {
		t.Fatalf("both chains must end in the same record")
	}
	if sh.CumulativeSent != uint64(len(data)) || ch.CumulativeReceived != uint64(len(data)) {
		t.Fatalf("totals: server sent=%d client received=%d", sh.CumulativeSent, ch.CumulativeReceived)
	}
	rec := headRecord(t, client)
	if err := dag.ValidateShareRecord(rec); err != nil {
		t.Fatalf("stored record invalid: %v", err)
	}
	if !bytes.Equal(rec.GetSenderPubkey(), server.Pub) || !bytes.Equal(rec.GetReceiverPubkey(), client.Pub) {
		t.Fatalf("record parties wrong")
	}
	if rec.GetBytesTotal() != uint64(len(data)) {
		t.Fatalf("bytes_total=%d want %d", rec.GetBytesTotal(), len(data))
	}
}

func TestE2E_SecondTransferExtendsBothChains(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	client := testkit.NewPeer(t, "client", time.Now().Unix()-30*day)
	m1 := server.ShareFile(t, "a", randomBytes(t, 3000), 1024)
	m2 := server.ShareFile(t, "b", randomBytes(t, 5000), 1024)

	mustComplete(t, testkit.Transfer(t, server, client, m1, testkit.Options{ClientMeta: true}))
	first := headRecord(t, client)
	// Second transfer under LIGHT: the server re-verifies the client's presented chain.
	mustComplete(t, testkit.Transfer(t, server, client, m2, testkit.Options{ClientMeta: true, ServerPolicy: pb.ServicePolicy_POLICY_LIGHT}))
	second := headRecord(t, client)

	if second.GetSenderRecordIndex() != 2 || second.GetReceiverRecordIndex() != 2 {
		t.Fatalf("indices: sender=%d receiver=%d", second.GetSenderRecordIndex(), second.GetReceiverRecordIndex())
	}
	if !bytes.Equal(second.GetPrevSender(), first.GetId()) || !bytes.Equal(second.GetPrevReceiver(), first.GetId()) {
		t.Fatalf("second record must link to the first on both chains")
	}
	if got := client.Head(t).CumulativeReceived; got != 8000 {
		t.Fatalf("client cumulative received=%d want 8000", got)
	}
}

func TestE2E_LargeFileIsStreamedInManyBatches(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	client := testkit.NewPeer(t, "client", time.Now().Unix()-30*day)
	// 5 MiB in 64 KiB chunks = 80 chunks: more than one 64-chunk batch and well
	// beyond the 1 MiB per-batch budget.
	data := randomBytes(t, 5<<20)
	meta := server.ShareFile(t, "big.bin", data, 64*1024)

	res := testkit.Transfer(t, server, client, meta, testkit.Options{ClientMeta: true})
	mustComplete(t, res)

	batches := 0
	for _, env := range res.ServerSent {
		if b := env.GetChunkBatch(); b != nil {
			batches++
			size := 0
			for _, c := range b.GetChunks() {
				size += len(c.GetData())
			}
			if size > transfer.MaxBatchBytes {
				t.Fatalf("batch of %d bytes exceeds budget", size)
			}
		}
	}
	if batches < 5 {
		t.Fatalf("expected the file to be split into >=5 batches, got %d", batches)
	}
	if !bytes.Equal(reassemble(t, client, meta), data) {
		t.Fatalf("client file differs from original")
	}
	if headRecord(t, client).GetBytesTotal() != uint64(len(data)) {
		t.Fatalf("record does not account for the whole file")
	}
}

func corruptFirstChunk(env *pb.Envelope) *pb.Envelope {
	if b := env.GetChunkBatch(); b != nil && len(b.GetChunks()) > 0 {
		b.Chunks[0].Data[0] ^= 0xFF
	}
	return env
}

func TestE2E_CorruptChunkIsRejectedWithMeta(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	client := testkit.NewPeer(t, "client", time.Now().Unix()-30*day)
	meta := server.ShareFile(t, "f", randomBytes(t, 9000), 4096)

	res := testkit.Transfer(t, server, client, meta, testkit.Options{ClientMeta: true, Tamper: corruptFirstChunk})
	if res.ClientErr == nil || !strings.Contains(res.ClientErr.Error(), "chunk verification failed") {
		t.Fatalf("expected chunk verification failure, got %v", res.ClientErr)
	}
	if client.Head(t).ChainIndex != 0 || server.Head(t).ChainIndex != 0 {
		t.Fatalf("no record may be created for a failed transfer")
	}
	if has, _ := client.Files.HasChunk(meta.GetFileHash(), 0); has {
		t.Fatalf("corrupt chunk must not be stored")
	}
}

func TestE2E_CorruptChunkIsRejectedWithoutMeta(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	client := testkit.NewPeer(t, "client", time.Now().Unix()-30*day)
	meta := server.ShareFile(t, "f", randomBytes(t, 9000), 4096)

	res := testkit.Transfer(t, server, client, meta, testkit.Options{Tamper: corruptFirstChunk})
	if res.ClientErr == nil || !strings.Contains(res.ClientErr.Error(), "does not match its hash") {
		t.Fatalf("expected whole-file hash failure, got %v", res.ClientErr)
	}
	if client.Head(t).ChainIndex != 0 {
		t.Fatalf("no record may be created for a failed transfer")
	}
	for i := range meta.GetChunkHashes() {
		if has, _ := client.Files.HasChunk(meta.GetFileHash(), uint32(i)); has {
			t.Fatalf("chunks of a corrupt download must be discarded (chunk %d kept)", i)
		}
	}
}

func TestE2E_ResumeRequestsOnlyMissingChunks(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	client := testkit.NewPeer(t, "client", time.Now().Unix()-30*day)
	data := randomBytes(t, 3*1024)
	meta := server.ShareFile(t, "f", data, 1024)
	_ = client.Files.WriteChunk(meta.GetFileHash(), 0, data[:1024])

	res := testkit.Transfer(t, server, client, meta, testkit.Options{ClientMeta: true})
	mustComplete(t, res)
	if got := headRecord(t, client).GetBytesTotal(); got != 2048 {
		t.Fatalf("record should cover only the resumed chunks: bytes_total=%d", got)
	}
	if !bytes.Equal(reassemble(t, client, meta), data) {
		t.Fatalf("client file differs from original")
	}
}

func TestE2E_LightPolicyRejectsRequesterWithoutCredit(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	client := testkit.NewPeer(t, "client", time.Now().Unix()) // brand new: no drip yet
	meta := server.ShareFile(t, "f", randomBytes(t, 4096), 1024)

	res := testkit.Transfer(t, server, client, meta, testkit.Options{ClientMeta: true, ServerPolicy: pb.ServicePolicy_POLICY_LIGHT})
	if res.Client.CurrentState() != transfer.StateRejected || res.Server.CurrentState() != transfer.StateRejected {
		t.Fatalf("states: client=%s server=%s (err %v)", res.Client.CurrentState(), res.Server.CurrentState(), res.ClientErr)
	}
	if res.ClientErr == nil || !strings.Contains(res.ClientErr.Error(), "insufficient balance") {
		t.Fatalf("client should learn the rejection reason, got %v", res.ClientErr)
	}
	if has, _ := client.Files.HasChunk(meta.GetFileHash(), 0); has {
		t.Fatalf("no chunks may be served to a rejected requester")
	}
}

func TestE2E_LightPolicyDebitsReceivedBytes(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	// One day old: drip allowance is ~2 MiB.
	client := testkit.NewPeer(t, "client", time.Now().Unix()-day)
	m1 := server.ShareFile(t, "a", randomBytes(t, 1500*1024), 64*1024)
	m2 := server.ShareFile(t, "b", randomBytes(t, 1024*1024), 64*1024)
	opt := testkit.Options{ClientMeta: true, ServerPolicy: pb.ServicePolicy_POLICY_LIGHT}

	mustComplete(t, testkit.Transfer(t, server, client, m1, opt))
	res := testkit.Transfer(t, server, client, m2, opt)
	if res.Client.CurrentState() != transfer.StateRejected {
		t.Fatalf("second download must exceed remaining credit; state=%s err=%v", res.Client.CurrentState(), res.ClientErr)
	}
}

func TestE2E_ServingEarnsCreditThatCanBeSpent(t *testing.T) {
	now := time.Now().Unix()
	alice := testkit.NewPeer(t, "alice", now) // new device, no drip
	bob := testkit.NewPeer(t, "bob", now-30*day)
	carol := testkit.NewPeer(t, "carol", now-30*day)
	light := pb.ServicePolicy_POLICY_LIGHT

	// Alice cannot download from Carol yet.
	cm := carol.ShareFile(t, "c", randomBytes(t, 8*1024), 1024)
	if res := testkit.Transfer(t, carol, alice, cm, testkit.Options{ClientMeta: true, ServerPolicy: light}); res.Client.CurrentState() != transfer.StateRejected {
		t.Fatalf("alice should be rejected before earning; state=%s", res.Client.CurrentState())
	}
	// Alice serves Bob, earning credit recorded in a co-signed record.
	am := alice.ShareFile(t, "a", randomBytes(t, 64*1024), 4096)
	mustComplete(t, testkit.Transfer(t, alice, bob, am, testkit.Options{ClientMeta: true}))
	// Now Carol serves Alice under LIGHT, based on the record Alice presents.
	mustComplete(t, testkit.Transfer(t, carol, alice, cm, testkit.Options{ClientMeta: true, ServerPolicy: light}))
	if alice.Head(t).ChainIndex != 2 {
		t.Fatalf("alice chain index=%d want 2", alice.Head(t).ChainIndex)
	}
}

func TestE2E_RejectsPeerWithForkEvidence(t *testing.T) {
	server := testkit.NewPeer(t, "server", time.Now().Unix()-30*day)
	client := testkit.NewPeer(t, "client", time.Now().Unix()-30*day)
	meta := server.ShareFile(t, "f", randomBytes(t, 2048), 1024)
	if err := server.Store.InsertForkEvidence(&pb.ForkEvidence{
		DevicePubkey: client.Pub, RecordA: &pb.ShareRecord{}, RecordB: &pb.ShareRecord{},
		ReporterPubkey: []byte{}, ReporterSig: []byte{},
	}); err != nil {
		t.Fatal(err)
	}
	res := testkit.Transfer(t, server, client, meta, testkit.Options{ClientMeta: true})
	if res.ClientErr == nil || !strings.Contains(res.ClientErr.Error(), "fork evidence") {
		t.Fatalf("expected fork-evidence rejection, got %v", res.ClientErr)
	}
}

func TestVerifyPresentedHistoryDetectsWithheldRecords(t *testing.T) {
	now := time.Now().Unix()
	a := testkit.NewPeer(t, "a", now-30*day)
	b := testkit.NewPeer(t, "b", now-30*day)
	c := testkit.NewPeer(t, "c", now-30*day)
	client := testkit.NewPeer(t, "client", now-30*day)

	mustComplete(t, testkit.Transfer(t, a, client, a.ShareFile(t, "x", randomBytes(t, 1000), 500), testkit.Options{ClientMeta: true}))
	mustComplete(t, testkit.Transfer(t, b, client, b.ShareFile(t, "y", randomBytes(t, 1000), 500), testkit.Options{ClientMeta: true}))

	// C learned about the client's second download (e.g. via gossip from B) but not the first.
	rec2, err := client.Store.GetRecordAtIndex(client.Pub, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Store.InsertRecord(rec2); err != nil {
		t.Fatal(err)
	}

	// Presenting nothing hides two downloads; C must notice the gap.
	if _, err := transfer.VerifyPresentedHistory(c.Store, client.Pub, nil, nil); err == nil {
		t.Fatalf("expected withheld history to be detected")
	}
	// The honest presentation passes.
	hs := client.Handshake(t, pb.ServicePolicy_POLICY_NONE)
	h, err := transfer.VerifyPresentedHistory(c.Store, client.Pub, nil, hs.GetRecordsSinceCheckpoint())
	if err != nil {
		t.Fatalf("honest history rejected: %v", err)
	}
	if h.HeadIndex != 2 {
		t.Fatalf("head index=%d want 2", h.HeadIndex)
	}
}
