package gossip

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

// IngestRecord validates a co-signed ShareRecord learned from a peer and stores it.
// If the record conflicts with a stored record at the same chain index for either
// party, fork evidence is stored and returned. Records already known are ignored.
func IngestRecord(store *storage.Store, record *pb.ShareRecord) (*pb.ForkEvidence, error) {
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if record == nil {
		return nil, fmt.Errorf("record is nil")
	}
	if err := dag.ValidateShareRecord(record); err != nil {
		return nil, err
	}
	known, err := store.HasRecord(record.GetId())
	if err != nil {
		return nil, err
	}
	if known {
		return nil, nil
	}

	var evidence *pb.ForkEvidence
	for _, party := range [][]byte{record.GetSenderPubkey(), record.GetReceiverPubkey()} {
		_, idx, _ := dag.ChainPosition(record, party)
		existing, err := store.GetRecordAtIndex(party, idx)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if fe := dag.DetectFork(existing, record, party); fe != nil {
			fe.DetectedAt = time.Now().Unix()
			if id, err := store.GetIdentity(); err == nil {
				fe.ReporterPubkey = id.Pubkey
			}
			if err := StoreForkEvidence(store, fe); err != nil {
				return nil, err
			}
			evidence = fe
		}
	}

	if err := store.InsertRecord(record); err != nil {
		return evidence, err
	}
	return evidence, nil
}

// StoreForkEvidence verifies fe and stores it unless evidence against the same
// device is already held. Invalid evidence is rejected with an error.
func StoreForkEvidence(store *storage.Store, fe *pb.ForkEvidence) error {
	if err := dag.VerifyForkEvidence(fe); err != nil {
		return err
	}
	has, err := store.HasForkEvidence(fe.GetDevicePubkey())
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	// Reporter fields are informational (the evidence is self-proving); the schema
	// requires them non-null.
	if fe.ReporterPubkey == nil {
		fe.ReporterPubkey = []byte{}
	}
	if fe.ReporterSig == nil {
		fe.ReporterSig = []byte{}
	}
	return store.InsertForkEvidence(fe)
}

// IngestFileMeta stores a peer-advertised FileMeta if its origin signature is valid
// and it is not already known.
func IngestFileMeta(store *storage.Store, meta *pb.FileMeta) error {
	if meta == nil {
		return fmt.Errorf("file meta is nil")
	}
	if len(meta.GetFileHash()) == 0 {
		return fmt.Errorf("file meta missing hash")
	}
	if err := dag.ValidateFileMeta(meta); err != nil {
		return err
	}
	if existing, err := store.GetFileMeta(meta.GetFileHash()); err == nil && existing != nil {
		return nil
	}
	return store.InsertFileMeta(meta)
}

// IngestCheckpoint stores a peer checkpoint if it is signed by its device and does
// not contradict a record we hold at the checkpointed index.
func IngestCheckpoint(store *storage.Store, cp *pb.Checkpoint) error {
	if err := dag.ValidateCheckpoint(cp); err != nil {
		return err
	}
	if cp.GetRecordIndex() > 0 {
		local, err := store.GetRecordAtIndex(cp.GetDevicePubkey(), cp.GetRecordIndex())
		if err == nil && local != nil && !bytes.Equal(local.GetId(), cp.GetChainHead()) {
			return fmt.Errorf("checkpoint chain head contradicts stored record")
		}
	}
	if existing, err := store.GetCheckpointAtIndex(cp.GetDevicePubkey(), cp.GetRecordIndex()); err == nil && existing != nil {
		return nil
	}
	return store.InsertCheckpoint(cp)
}
