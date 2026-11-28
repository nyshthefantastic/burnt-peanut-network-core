package gossip

import (
	"testing"
	"time"

	mlcrypto "github.com/nyshthefantastic/burnt-peanut-network-core/crypto"
	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

func keys(t *testing.T) ([]byte, []byte) {
	t.Helper()
	pub, priv, err := mlcrypto.GenerateKeyPair()
	if err != nil {
		t.Fatalf("keys: %v", err)
	}
	return pub, priv
}

func sign(t *testing.T, priv, msg []byte) []byte {
	t.Helper()
	sig, err := mlcrypto.Sign(priv, msg)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return sig
}

// coSigned builds a fully co-signed record: sender at sIdx, receiver at rIdx.
func coSigned(t *testing.T, sPub, sPriv, rPub, rPriv []byte, sIdx, rIdx uint64, bytesTotal uint64, ts int64) *pb.ShareRecord {
	t.Helper()
	r := &pb.ShareRecord{
		SenderPubkey: sPub, ReceiverPubkey: rPub,
		SenderRecordIndex: sIdx, ReceiverRecordIndex: rIdx,
		SenderTotals:   &pb.CumulativeTotals{CumulativeSent: bytesTotal},
		ReceiverTotals: &pb.CumulativeTotals{CumulativeReceived: bytesTotal},
		RequestHash:    []byte("req"), FileHash: []byte("file"),
		BytesTotal: bytesTotal, Timestamp: ts,
	}
	dag.AttachReceiverSig(r, sign(t, rPriv, dag.SignableBytes(r)))
	dag.AttachSenderSig(r, sign(t, sPriv, dag.SignableBytes(r)))
	return r
}

// validFork: device D appears at index 1 in two different records.
func validFork(t *testing.T) *pb.ForkEvidence {
	t.Helper()
	dPub, dPriv := keys(t)
	aPub, aPriv := keys(t)
	bPub, bPriv := keys(t)
	now := time.Now().Unix()
	r1 := coSigned(t, dPub, dPriv, aPub, aPriv, 1, 1, 10, now)
	r2 := coSigned(t, dPub, dPriv, bPub, bPriv, 1, 1, 20, now)
	return &pb.ForkEvidence{DevicePubkey: dPub, RecordA: r1, RecordB: r2, DetectedAt: now}
}

func TestIngestRecordDetectsForkAgainstStoredRecord(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	fe := validFork(t)

	if ev, err := IngestRecord(store, fe.RecordA); err != nil || ev != nil {
		t.Fatalf("first record: ev=%v err=%v", ev, err)
	}
	// Re-ingesting the same record is a no-op, not a fork.
	if ev, err := IngestRecord(store, fe.RecordA); err != nil || ev != nil {
		t.Fatalf("duplicate record: ev=%v err=%v", ev, err)
	}
	ev, err := IngestRecord(store, fe.RecordB)
	if err != nil {
		t.Fatalf("second record: %v", err)
	}
	if ev == nil {
		t.Fatalf("expected fork evidence for conflicting index")
	}
	has, _ := store.HasForkEvidence(fe.GetDevicePubkey())
	if !has {
		t.Fatalf("fork evidence not stored")
	}
	if err := dag.VerifyForkEvidence(ev); err != nil {
		t.Fatalf("produced evidence does not verify: %v", err)
	}
}

func TestIngestRecordRejectsUnsignedRecord(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	r := validFork(t).RecordA
	r.SenderSig = nil
	if _, err := IngestRecord(store, r); err == nil {
		t.Fatalf("expected unsigned record to be rejected")
	}
}

func TestProcessGossipDropsInvalidItems(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()

	bogusFork := &pb.ForkEvidence{
		DevicePubkey: []byte("victim"),
		RecordA:      &pb.ShareRecord{Id: []byte("a")},
		RecordB:      &pb.ShareRecord{Id: []byte("b")},
	}
	pub, priv := keys(t)
	unsignedCkpt := &pb.Checkpoint{DevicePubkey: pub, RecordIndex: 3, Timestamp: time.Now().Unix()}
	forgedMeta := &pb.FileMeta{FileHash: []byte("fh"), FileName: "x", OriginPubkey: pub, OriginSig: []byte("nope")}
	goodMeta := &pb.FileMeta{FileHash: []byte("fh2"), FileName: "y", FileSize: 1, ChunkSize: 1, OriginPubkey: pub, CreatedAt: 1}
	goodMeta.OriginSig = sign(t, priv, dag.FileMetaSignableBytes(goodMeta))

	report, err := ProcessGossipPayloadReport(store, &pb.GossipPayload{
		ForkEvidence:     []*pb.ForkEvidence{bogusFork},
		LatestCheckpoint: unsignedCkpt,
		SeedingFiles:     []*pb.FileMeta{forgedMeta, goodMeta, goodMeta},
	})
	if err != nil {
		t.Fatalf("process: %v", err)
	}
	if report.Rejected != 3 {
		t.Fatalf("expected 3 rejected items (fork, checkpoint, forged meta), got %d", report.Rejected)
	}
	if has, _ := store.HasForkEvidence([]byte("victim")); has {
		t.Fatalf("bogus fork evidence must not be stored")
	}
	if _, err := store.GetLatestCheckpoint(pub); err == nil {
		t.Fatalf("unsigned checkpoint must not be stored")
	}
	if _, err := store.GetFileMeta([]byte("fh")); err == nil {
		t.Fatalf("forged file meta must not be stored")
	}
	if _, err := store.GetFileMeta([]byte("fh2")); err != nil {
		t.Fatalf("valid file meta should be stored: %v", err)
	}
}

func TestBuildGossipPayloadIncludesForkEvidenceAboutOthers(t *testing.T) {
	store := openTestStore(t)
	defer store.Close()
	pub, _ := keys(t)
	if err := store.InitIdentity(pub, nil, time.Now().Unix()); err != nil {
		t.Fatalf("identity: %v", err)
	}
	fe := validFork(t)
	if err := StoreForkEvidence(store, fe); err != nil {
		t.Fatalf("store fork: %v", err)
	}
	payload, err := BuildGossipPayload(store)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if len(payload.GetForkEvidence()) != 1 {
		t.Fatalf("expected fork evidence about another device to be gossiped, got %d", len(payload.GetForkEvidence()))
	}
}
