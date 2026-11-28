package transfer

import (
	"bytes"
	"fmt"
	"sort"

	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

// MaxHandshakeRecords caps how many of its own records a device presents in a handshake.
const MaxHandshakeRecords = 200

// PresentedHistory is a peer's verified view of its own chain from its handshake.
type PresentedHistory struct {
	Records   []*pb.ShareRecord // sorted by the peer's chain index
	HeadIndex uint64
	HeadID    []byte
}

// VerifyPresentedHistory checks the records a peer presents about itself: each must be
// fully co-signed and involve the peer, together they must form one contiguous chain
// segment, the segment must start at the chain origin or link to the presented
// checkpoint, and the peer must not be hiding records we already know about.
func VerifyPresentedHistory(store *storage.Store, peerPub []byte, cp *pb.Checkpoint, records []*pb.ShareRecord) (*PresentedHistory, error) {
	if len(records) > MaxHandshakeRecords {
		return nil, fmt.Errorf("too many presented records: %d > %d", len(records), MaxHandshakeRecords)
	}
	if cp != nil {
		if !bytes.Equal(cp.GetDevicePubkey(), peerPub) {
			return nil, fmt.Errorf("checkpoint belongs to another device")
		}
		if err := dag.ValidateCheckpoint(cp); err != nil {
			return nil, err
		}
	}
	sorted := make([]*pb.ShareRecord, 0, len(records))
	for _, r := range records {
		if r == nil {
			continue
		}
		if !dag.IsParty(r, peerPub) {
			return nil, fmt.Errorf("presented record does not involve peer")
		}
		if err := dag.ValidateShareRecord(r); err != nil {
			return nil, fmt.Errorf("presented record invalid: %w", err)
		}
		sorted = append(sorted, r)
	}
	sort.Slice(sorted, func(i, j int) bool {
		_, a, _ := dag.ChainPosition(sorted[i], peerPub)
		_, b, _ := dag.ChainPosition(sorted[j], peerPub)
		return a < b
	})
	if err := dag.VerifyChainSegment(sorted, peerPub); err != nil {
		return nil, err
	}

	h := &PresentedHistory{Records: sorted}
	if cp != nil {
		h.HeadIndex = cp.GetRecordIndex()
		h.HeadID = cp.GetChainHead()
	}
	if len(sorted) > 0 {
		firstPrev, firstIdx, _ := dag.ChainPosition(sorted[0], peerPub)
		switch {
		case firstIdx == 0:
			return nil, fmt.Errorf("chain index 0 is invalid")
		case firstIdx == 1:
			if len(firstPrev) != 0 {
				return nil, fmt.Errorf("first record has a prev hash")
			}
		case cp != nil && cp.GetRecordIndex()+1 == firstIdx:
			if !bytes.Equal(cp.GetChainHead(), firstPrev) {
				return nil, fmt.Errorf("records do not link to checkpoint")
			}
		default:
			// A window of recent records without a linking checkpoint is accepted; the
			// balance is then computed over that window only.
		}
		last := sorted[len(sorted)-1]
		_, h.HeadIndex, _ = dag.ChainPosition(last, peerPub)
		h.HeadID = last.GetId()
	}

	if store != nil {
		known, err := store.GetLatestChainIndex(peerPub)
		if err != nil {
			return nil, err
		}
		// Records we already hold beyond the presented head (e.g. an earlier transfer
		// with us on this same connection) must extend the presented chain; a gap means
		// the peer is withholding history.
		for idx := h.HeadIndex + 1; idx <= known; idx++ {
			r, err := store.GetRecordAtIndex(peerPub, idx)
			if err != nil {
				return nil, fmt.Errorf("peer presented chain head %d but index %d is known", h.HeadIndex, known)
			}
			prev, _, _ := dag.ChainPosition(r, peerPub)
			if !bytes.Equal(prev, h.HeadID) {
				return nil, fmt.Errorf("known record %d does not extend presented chain", idx)
			}
			h.Records = append(h.Records, r)
			h.HeadIndex = idx
			h.HeadID = r.GetId()
		}
	}
	return h, nil
}
