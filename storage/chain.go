package storage

import (
	"database/sql"
	"errors"

	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

const recordColumns = "id, sender_pubkey, receiver_pubkey, prev_sender, prev_receiver, sender_record_index, receiver_record_index, sender_cumulative_sent, sender_cumulative_received, receiver_cumulative_sent, receiver_cumulative_received, request_hash, chunk_hashes, bytes_total, timestamp, sender_sig, receiver_sig, file_hash, visibility"

// HasRecord reports whether a record with this id is already stored.
func (s *Store) HasRecord(id []byte) (bool, error) {
	if len(id) == 0 {
		return false, errors.New("record id is required")
	}
	var count int
	if err := s.reader.QueryRow("SELECT COUNT(1) FROM share_records WHERE id = ?", id).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// GetRecordAtIndex returns the stored record that occupies position index in the
// chain of devicePubkey (as sender or receiver). Returns sql.ErrNoRows when none.
func (s *Store) GetRecordAtIndex(devicePubkey []byte, index uint64) (*pb.ShareRecord, error) {
	if len(devicePubkey) == 0 {
		return nil, errors.New("device public key is required")
	}
	row := s.reader.QueryRow(
		"SELECT "+recordColumns+" FROM share_records WHERE (sender_pubkey = ? AND sender_record_index = ?) OR (receiver_pubkey = ? AND receiver_record_index = ?) LIMIT 1",
		devicePubkey, index, devicePubkey, index,
	)
	return scanRecord(row)
}

// GetLatestChainIndex returns the highest chain index known locally for devicePubkey,
// or 0 when no record involving the device is stored.
func (s *Store) GetLatestChainIndex(devicePubkey []byte) (uint64, error) {
	if len(devicePubkey) == 0 {
		return 0, errors.New("device public key is required")
	}
	var idx sql.NullInt64
	err := s.reader.QueryRow(
		"SELECT MAX(CASE WHEN sender_pubkey = ? THEN sender_record_index ELSE receiver_record_index END) FROM share_records WHERE sender_pubkey = ? OR receiver_pubkey = ?",
		devicePubkey, devicePubkey, devicePubkey,
	).Scan(&idx)
	if err != nil {
		return 0, err
	}
	if !idx.Valid || idx.Int64 < 0 {
		return 0, nil
	}
	return uint64(idx.Int64), nil
}

// ListForkEvidence returns up to limit stored fork evidence entries, newest first.
func (s *Store) ListForkEvidence(limit int) ([]*pb.ForkEvidence, error) {
	if limit <= 0 {
		return nil, errors.New("limit must be positive")
	}
	rows, err := s.reader.Query(`
		SELECT device_pubkey, record_a, record_b, reporter_pubkey, reporter_sig, detected_at
		FROM fork_evidence ORDER BY detected_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*pb.ForkEvidence, 0)
	for rows.Next() {
		fe, err := scanForkEvidence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, fe)
	}
	return out, rows.Err()
}

// ReplaceIdentityPubkey swaps the local identity public key. Only allowed while the
// local chain is empty, so no co-signed record refers to the old key.
func (s *Store) ReplaceIdentityPubkey(pubkey []byte) error {
	if len(pubkey) == 0 {
		return errors.New("pubkey is required")
	}
	res, err := s.writer.Exec("UPDATE identity SET pubkey = ? WHERE id = 1 AND chain_index = 0", pubkey)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("identity chain is not empty; refusing to replace pubkey")
	}
	return nil
}
