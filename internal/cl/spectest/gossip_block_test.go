//go:build n42el

package spectest

import (
	"bytes"
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/fork"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2"
	"github.com/n42blockchain/N42/internal/cl/utils"
)

func (c vector) blockGossip() (string, string) {
	var meta gossipMeta
	c.yaml("meta", &meta)
	g := c.gossipChain(meta)
	seen := make(map[[2]uint64]bool)
	if len(meta.Messages) == 0 {
		return "fail", "missing messages"
	}
	for i, msg := range meta.Messages {
		x := cltypes.NewSignedBeaconBlock(c.cfg, c.v)
		c.decode(x, c.ssz(msg.Message))
		result := g.blockResult(x, msg.CurrentTimeMS, seen)
		if result != msg.Expected {
			return "fail", gossipResultError(i, msg, result).Error()
		}
	}
	return "pass", ""
}

func (g *gossipChain) blockResult(x *cltypes.SignedBeaconBlock, now uint64, seen map[[2]uint64]bool) string {
	b := x.Block
	key := [2]uint64{b.Slot, b.ProposerIndex}
	if seen[key] {
		return "ignore"
	}
	cfg := g.head.BeaconConfig()
	epoch := b.Slot / cfg.SlotsPerEpoch
	if epoch >= cfg.AttesterSlashingsDisabledEpoch && b.Body.AttesterSlashings.Len() != 0 {
		return "reject"
	}
	latest, _ := gossipCurrentSlot(g.head, now+500)
	finalized := g.finalized.Epoch * cfg.SlotsPerEpoch
	parent, ok := g.nodes[b.ParentRoot]
	if b.Slot > latest || b.Slot <= finalized || !ok {
		return "ignore"
	}
	bid := b.Body.GetSignedExecutionPayloadBid()
	if bid == nil {
		if parent.Status == "INVALIDATED" || parent.post == nil && parent.Status == "VALID" {
			return "ignore"
		}
	}
	if parent.post == nil || b.ProposerIndex >= uint64(g.head.ValidatorLength()) {
		return "reject"
	}
	if valid, err := eth2.VerifyBlockSignature(g.head, x); err != nil || !valid {
		return "reject"
	}
	full := false
	if bid != nil {
		full = bid.Message.ParentBlockHash == parent.block.Body.GetSignedExecutionPayloadBid().Message.BlockHash
		if full && parent.Payload == "" {
			return "ignore"
		}
		if bid.Message.ParentBlockRoot != b.ParentRoot {
			return "reject"
		}
	} else if b.Body.ExecutionPayload.Time != g.head.GenesisTime()+b.Slot*cfg.SecondsPerSlot {
		return "reject"
	}
	if b.Slot <= parent.block.Slot || g.ancestor(b.ParentRoot, finalized) != g.finalized.Root {
		return "reject"
	}
	if uint64(x.GetBlobKzgCommitments().Len()) > cfg.GetBlobParameters(epoch).MaxBlobsPerBlock {
		return "reject"
	}
	s := must(parent.post.Copy())
	if err := (&eth2.Impl{}).ProcessSlots(s, b.Slot); err != nil {
		panic(err)
	}
	if b.ProposerIndex != must(s.GetBeaconProposerIndex()) {
		return "reject"
	}
	if bid != nil && !full && bid.Message.ParentBlockHash != s.GetLatestBlockHash() {
		return "reject"
	}
	seen[key] = true
	return "valid"
}

func gossipDomain(s *state.CachingBeaconState, kind common.Bytes4, epoch uint64) ([]byte, error) {
	cfg := s.BeaconConfig()
	version := cfg.GetForkVersionByVersion(cfg.GetCurrentStateVersion(epoch))
	return fork.ComputeDomain(kind[:], utils.Uint32ToBytes4(version), s.GenesisValidatorsRoot())
}

func TestFirstGloasGossipDomain(t *testing.T) {
	cfg := clparams.MainnetBeaconConfig
	cfg.GloasForkEpoch = cfg.FuluForkEpoch + 1
	s := state.New(&cfg)
	s.SetVersion(clparams.FuluVersion)
	s.SetFork(&cltypes.Fork{CurrentVersion: utils.Uint32ToBytes4(uint32(cfg.FuluForkVersion)), Epoch: cfg.FuluForkEpoch})
	for _, kind := range []common.Bytes4{cfg.DomainBeaconProposer, cfg.DomainSyncCommittee, cfg.DomainSyncCommitteeSelectionProof, cfg.DomainContributionAndProof} {
		got := must(gossipDomain(s, kind, cfg.GloasForkEpoch))
		want := must(fork.ComputeDomain(kind[:], utils.Uint32ToBytes4(uint32(cfg.GloasForkVersion)), s.GenesisValidatorsRoot()))
		if !bytes.Equal(got, want) {
			t.Errorf("stale fork domain for %x", kind)
		}
	}
}
