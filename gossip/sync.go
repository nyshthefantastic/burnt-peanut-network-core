package gossip

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

const defaultPeerSummaryLimit = 256
const defaultGossipMaxItems = 256

func BuildGossipPayload(store *storage.Store) (*pb.GossipPayload, error) {
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}

	payload := &pb.GossipPayload{}

	selfSummary, err := buildSelfSummary(store)
	if err != nil {
		return nil, err
	}
	payload.SelfSummary = selfSummary

	peers, err := store.GetAllPeers(defaultPeerSummaryLimit)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load peer summaries: %w", err)
	}
	payload.PeerSummaries = peers

	if selfSummary != nil {
		latest, err := store.GetLatestCheckpoint(selfSummary.GetPubkey())
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("load latest checkpoint: %w", err)
		}
		// Only gossip checkpoints we can vouch for (signed by us).
		if latest != nil && len(latest.GetDeviceSig()) > 0 {
			payload.LatestCheckpoint = latest
		}
	}

	// Fork evidence against any device is the highest-priority gossip item.
	forks, err := store.ListForkEvidence(defaultGossipMaxItems)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load fork evidence: %w", err)
	}
	payload.ForkEvidence = forks

	files, err := store.ListFiles(defaultPeerSummaryLimit, 0)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load seeding files: %w", err)
	}
	payload.SeedingFiles = files

	return ApplyByteBudget(payload, defaultGossipMaxItems), nil
}

// ProcessGossipPayload ingests a peer's gossip. Every item is validated before it
// is stored: fork evidence must prove a fork, checkpoints must carry a valid device
// signature, and file metadata must carry a valid origin signature. Invalid items
// are dropped individually; the call only fails on missing inputs or store errors.
func ProcessGossipPayload(store *storage.Store, payload *pb.GossipPayload) error {
	_, err := ProcessGossipPayloadReport(store, payload)
	return err
}

// GossipReport summarises what ProcessGossipPayloadReport accepted and rejected.
type GossipReport struct {
	NewForkEvidence []*pb.ForkEvidence
	Rejected        int
}

func ProcessGossipPayloadReport(store *storage.Store, payload *pb.GossipPayload) (*GossipReport, error) {
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if payload == nil {
		return nil, fmt.Errorf("gossip payload is required")
	}
	report := &GossipReport{}

	// Peer summaries are unsigned hints; never let them describe our own identity.
	var localPub []byte
	if id, err := store.GetIdentity(); err == nil {
		localPub = id.Pubkey
	}
	upsert := func(peer *pb.PeerInfo) error {
		if peer == nil || len(peer.GetPubkey()) == 0 {
			return nil
		}
		if len(localPub) > 0 && bytes.Equal(peer.GetPubkey(), localPub) {
			return nil
		}
		if err := store.UpsertPeer(peer); err != nil {
			return fmt.Errorf("upsert peer summary: %w", err)
		}
		return nil
	}
	if err := upsert(payload.GetSelfSummary()); err != nil {
		return report, err
	}
	for _, peer := range payload.GetPeerSummaries() {
		if err := upsert(peer); err != nil {
			return report, err
		}
	}

	for _, fe := range payload.GetForkEvidence() {
		if fe == nil {
			continue
		}
		had, err := store.HasForkEvidence(fe.GetDevicePubkey())
		if err != nil {
			report.Rejected++
			continue
		}
		if err := StoreForkEvidence(store, fe); err != nil {
			report.Rejected++
			continue
		}
		if !had {
			report.NewForkEvidence = append(report.NewForkEvidence, fe)
		}
	}

	if cp := payload.GetLatestCheckpoint(); cp != nil {
		if err := IngestCheckpoint(store, cp); err != nil {
			report.Rejected++
		}
	}

	for _, meta := range payload.GetSeedingFiles() {
		if meta == nil {
			continue
		}
		if err := IngestFileMeta(store, meta); err != nil {
			report.Rejected++
		}
	}

	return report, nil
}

func buildSelfSummary(store *storage.Store) (*pb.PeerInfo, error) {
	id, err := store.GetIdentity()
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load local identity: %w", err)
	}

	hasFork, err := store.HasForkEvidence(id.Pubkey)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("check local fork evidence: %w", err)
	}

	return &pb.PeerInfo{
		Pubkey:    id.Pubkey,
		ChainHead: id.ChainHead,
		RecordIndex: id.ChainIndex,
		Totals: &pb.CumulativeTotals{
			CumulativeSent:     id.CumulativeSent,
			CumulativeReceived: id.CumulativeReceived,
		},
		LastSeen:        time.Now().Unix(),
		HasForkEvidence: hasFork,
		TransportType:   "unknown",
	}, nil
}
