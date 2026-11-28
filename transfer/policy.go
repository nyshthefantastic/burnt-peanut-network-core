package transfer

import (
	"bytes"
	"fmt"
	"time"

	"github.com/nyshthefantastic/burnt-peanut-network-core/credit"
	"github.com/nyshthefantastic/burnt-peanut-network-core/dag"
	"github.com/nyshthefantastic/burnt-peanut-network-core/storage"
	pb "github.com/nyshthefantastic/burnt-peanut-network-core/wire/gen"
)

const (
	MinStrictWitnesses = 5
	MinStrictClusters  = 3
	MinStrictFresh     = 2
)

// PolicyInput is everything the serving side knows about a requester when it decides
// whether to serve a TransferRequest.
type PolicyInput struct {
	PeerPubkey     []byte
	Policy         pb.ServicePolicy
	Checkpoint     *pb.Checkpoint
	RecentRecords  []*pb.ShareRecord
	PeerCreatedAt  int64 // self-reported identity age; drives drip allowance
	RequestedBytes int64 // bytes the requester is asking for
	Now            int64
}

// EvaluatePolicy keeps the original API: it approves when the peer passes the policy
// checks and has a positive balance (RequestedBytes = 1).
func EvaluatePolicy(
	store *storage.Store,
	peerPubkey []byte,
	policy pb.ServicePolicy,
	checkpoint *pb.Checkpoint,
	recentRecords []*pb.ShareRecord,
) (approved bool, reason string) {
	return EvaluateRequestPolicy(store, PolicyInput{
		PeerPubkey:     peerPubkey,
		Policy:         policy,
		Checkpoint:     checkpoint,
		RecentRecords:  recentRecords,
		PeerCreatedAt:  checkpoint.GetTimestamp(),
		RequestedBytes: 1,
		Now:            time.Now().Unix(),
	})
}

// EvaluateRequestPolicy decides whether to serve a request.
//
//   - Every policy rejects peers with stored fork evidence.
//   - NONE serves anyone (free mode).
//   - LIGHT verifies the presented record chain and requires the requester's
//     effective balance (drip + diversity-weighted earnings - received - decay) to
//     cover the requested bytes. Brand-new devices are judged on drip alone.
//   - STRICT additionally requires a high-confidence witnessed checkpoint and
//     non-zero diversity and capped credit.
func EvaluateRequestPolicy(store *storage.Store, in PolicyInput) (approved bool, reason string) {
	peerPubkey := in.PeerPubkey
	if len(peerPubkey) == 0 {
		return false, "peer public key is required"
	}
	if store == nil {
		return false, "store is required"
	}
	now := in.Now
	if now == 0 {
		now = time.Now().Unix()
	}
	createdAt := in.PeerCreatedAt
	if createdAt <= 0 || createdAt > now {
		createdAt = now
	}
	requested := in.RequestedBytes
	if requested < 1 {
		requested = 1
	}

	hasForkEvidence, err := store.HasForkEvidence(peerPubkey)
	if err != nil {
		return false, fmt.Sprintf("fork evidence check failed: %v", err)
	}
	if hasForkEvidence {
		return false, "peer has fork evidence"
	}

	params := credit.DefaultParams()
	checkpoint := in.Checkpoint
	recentRecords := in.RecentRecords

	switch in.Policy {
	case pb.ServicePolicy_POLICY_NONE:
		return true, "approved: policy none"

	case pb.ServicePolicy_POLICY_LIGHT:
		if err := dag.VerifyChainSegment(recentRecords, peerPubkey); err != nil {
			return false, fmt.Sprintf("light chain verification failed: %v", err)
		}
		balance := credit.ComputeEffectiveBalance(recentRecords, peerPubkey, createdAt, now, params)
		if balance < requested {
			return false, fmt.Sprintf("insufficient balance: have %d, need %d", balance, requested)
		}
		return true, "approved: policy light"

	case pb.ServicePolicy_POLICY_STRICT:
		if checkpoint == nil {
			return false, "strict policy requires checkpoint"
		}
		if checkpoint.GetConfidence() != pb.ConfidenceLevel_CONFIDENCE_HIGH {
			return false, "strict policy requires high confidence checkpoint"
		}
		if len(checkpoint.GetWitnesses()) < MinStrictWitnesses {
			return false, "strict policy requires at least 5 witnesses"
		}
		if distinctClusters(checkpoint.GetWitnesses()) < MinStrictClusters {
			return false, "strict policy requires at least 3 witness clusters"
		}
		if freshWitnessCount(checkpoint.GetWitnesses(), recentRecords, peerPubkey) < MinStrictFresh {
			return false, "strict policy requires at least 2 fresh witnesses"
		}
		if err := dag.VerifyChainSegment(recentRecords, peerPubkey); err != nil {
			return false, fmt.Sprintf("strict chain verification failed: %v", err)
		}

		diversity := credit.DiversityWeightedCredit(recentRecords, peerPubkey, params.WindowSize)
		capped := credit.ApplyPerPeerCaps(recentRecords, peerPubkey, params)
		effective := credit.ComputeEffectiveBalance(recentRecords, peerPubkey, createdAt, now, params)
		if effective < requested {
			return false, fmt.Sprintf("insufficient balance: have %d, need %d", effective, requested)
		}
		if diversity <= 0 {
			return false, "strict policy requires non-zero diversity credit"
		}
		if capped <= 0 {
			return false, "strict policy requires non-zero capped credit"
		}
		return true, "approved: policy strict"

	default:
		return false, fmt.Sprintf("unknown service policy: %v", in.Policy)
	}
}

func distinctClusters(witnesses []*pb.CheckpointWitness) int {
	clusters := map[string]struct{}{}
	for _, w := range witnesses {
		if w == nil {
			continue
		}
		if w.GetEncounterCluster() == "" {
			continue
		}
		clusters[w.GetEncounterCluster()] = struct{}{}
	}
	return len(clusters)
}

func freshWitnessCount(witnesses []*pb.CheckpointWitness, recentRecords []*pb.ShareRecord, devicePubkey []byte) int {
	recentPeers := map[string]struct{}{}
	for _, r := range recentRecords {
		if r == nil {
			continue
		}
		if bytes.Equal(r.GetSenderPubkey(), devicePubkey) {
			recentPeers[string(r.GetReceiverPubkey())] = struct{}{}
		} else if bytes.Equal(r.GetReceiverPubkey(), devicePubkey) {
			recentPeers[string(r.GetSenderPubkey())] = struct{}{}
		}
	}

	fresh := 0
	for _, w := range witnesses {
		if w == nil || len(w.GetWitnessPubkey()) == 0 {
			continue
		}
		if _, seen := recentPeers[string(w.GetWitnessPubkey())]; !seen {
			fresh++
		}
	}
	return fresh
}
