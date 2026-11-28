package dag

import (
	"bytes"
	"fmt"

	"github.com/nyshthefantastic/burnt-peanut-network-core/crypto"
	"github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

// IsParty reports whether devicePubkey is the sender or receiver of r.
func IsParty(r *gen.ShareRecord, devicePubkey []byte) bool {
	if r == nil || len(devicePubkey) == 0 {
		return false
	}
	return bytes.Equal(r.GetSenderPubkey(), devicePubkey) || bytes.Equal(r.GetReceiverPubkey(), devicePubkey)
}

// ChainPosition returns the prev hash, index and cumulative totals that r records
// for devicePubkey's own chain.
func ChainPosition(r *gen.ShareRecord, devicePubkey []byte) (prev []byte, index uint64, totals *gen.CumulativeTotals) {
	if bytes.Equal(r.GetSenderPubkey(), devicePubkey) {
		return r.GetPrevSender(), r.GetSenderRecordIndex(), r.GetSenderTotals()
	}
	return r.GetPrevReceiver(), r.GetReceiverRecordIndex(), r.GetReceiverTotals()
}

// VerifyForkEvidence checks that fe proves a fork: two distinct, fully co-signed
// records that both claim the same chain index for the accused device.
func VerifyForkEvidence(fe *gen.ForkEvidence) error {
	if fe == nil {
		return fmt.Errorf("fork evidence is nil")
	}
	device := fe.GetDevicePubkey()
	a, b := fe.GetRecordA(), fe.GetRecordB()
	if len(device) == 0 || a == nil || b == nil {
		return fmt.Errorf("fork evidence incomplete")
	}
	if !IsParty(a, device) || !IsParty(b, device) {
		return fmt.Errorf("accused device is not a party to both records")
	}
	if err := ValidateShareRecord(a); err != nil {
		return fmt.Errorf("record a invalid: %w", err)
	}
	if err := ValidateShareRecord(b); err != nil {
		return fmt.Errorf("record b invalid: %w", err)
	}
	if bytes.Equal(a.GetId(), b.GetId()) {
		return fmt.Errorf("records are identical")
	}
	_, ia, _ := ChainPosition(a, device)
	_, ib, _ := ChainPosition(b, device)
	if ia != ib {
		return fmt.Errorf("records occupy different chain indices (%d vs %d)", ia, ib)
	}
	return nil
}

// CheckpointSignableBytes is the byte string a device signs to publish a checkpoint.
// Witness signatures and confidence are excluded (they are added by others).
func CheckpointSignableBytes(cp *gen.Checkpoint) []byte {
	var buf []byte
	buf = append(buf, cp.GetDevicePubkey()...)
	buf = append(buf, cp.GetChainHead()...)
	buf = appendUint64(buf, cp.GetRecordIndex())
	buf = appendUint64(buf, cp.GetTotals().GetCumulativeSent())
	buf = appendUint64(buf, cp.GetTotals().GetCumulativeReceived())
	buf = appendUint64(buf, uint64(cp.GetRawBalance()))
	buf = appendUint64(buf, uint64(cp.GetTimestamp()))
	return buf
}

// ValidateCheckpoint verifies the device signature on a checkpoint.
func ValidateCheckpoint(cp *gen.Checkpoint) error {
	if cp == nil {
		return fmt.Errorf("checkpoint is nil")
	}
	if len(cp.GetDeviceSig()) == 0 {
		return fmt.Errorf("checkpoint is unsigned")
	}
	ok, err := crypto.Verify(cp.GetDevicePubkey(), CheckpointSignableBytes(cp), cp.GetDeviceSig())
	if err != nil {
		return fmt.Errorf("checkpoint signature verification failed: %w", err)
	}
	if !ok {
		return fmt.Errorf("invalid checkpoint signature")
	}
	return nil
}

// SameSenderTerms reports whether b carries exactly the sender-side and shared terms
// of a (everything except the receiver's chain position and the signatures).
func SameSenderTerms(a, b *gen.ShareRecord) bool {
	if a == nil || b == nil {
		return false
	}
	return bytes.Equal(a.GetSenderPubkey(), b.GetSenderPubkey()) &&
		bytes.Equal(a.GetReceiverPubkey(), b.GetReceiverPubkey()) &&
		bytes.Equal(a.GetPrevSender(), b.GetPrevSender()) &&
		a.GetSenderRecordIndex() == b.GetSenderRecordIndex() &&
		a.GetSenderTotals().GetCumulativeSent() == b.GetSenderTotals().GetCumulativeSent() &&
		a.GetSenderTotals().GetCumulativeReceived() == b.GetSenderTotals().GetCumulativeReceived() &&
		bytes.Equal(a.GetRequestHash(), b.GetRequestHash()) &&
		bytes.Equal(a.GetFileHash(), b.GetFileHash()) &&
		a.GetBytesTotal() == b.GetBytesTotal() &&
		a.GetTimestamp() == b.GetTimestamp() &&
		a.GetVisibility() == b.GetVisibility() &&
		sameHashes(a.GetChunkHashes(), b.GetChunkHashes())
}

func sameHashes(a, b [][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !bytes.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

// RecordID recomputes the content id of r from its signable bytes.
func RecordID(r *gen.ShareRecord) []byte {
	h := crypto.Hash(SignableBytes(r))
	return h[:]
}
