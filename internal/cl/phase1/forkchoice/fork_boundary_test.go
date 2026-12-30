//go:build n42el

package forkchoice

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/fork_graph"
)

type markedGraph struct {
	fork_graph.ForkGraph
	blocks map[common.Hash]*cltypes.SignedBeaconBlock
}

func (g markedGraph) GetBlock(r common.Hash) (*cltypes.SignedBeaconBlock, bool) {
	b, ok := g.blocks[r]
	return b, ok
}
func (g markedGraph) IsInvalidExecution(r common.Hash) bool { return g.blocks[r] != nil }
func (g markedGraph) HasEnvelope(common.Hash) bool          { return false }

func TestInvalidFuluParentAtGloas(t *testing.T) {
	cfg := clparams.MainnetBeaconConfig
	clparams.ApplyMinimalPreset(&cfg)
	cfg.AltairForkEpoch, cfg.BellatrixForkEpoch, cfg.CapellaForkEpoch, cfg.DenebForkEpoch, cfg.ElectraForkEpoch, cfg.FuluForkEpoch, cfg.GloasForkEpoch = 0, 0, 0, 0, 0, 0, 1
	fulu, gloas := common.Hash{1}, common.Hash{2}
	g := markedGraph{blocks: map[common.Hash]*cltypes.SignedBeaconBlock{fulu: cltypes.NewSignedBeaconBlock(&cfg, clparams.FuluVersion), gloas: cltypes.NewSignedBeaconBlock(&cfg, clparams.GloasVersion)}}
	g.blocks[fulu].Block.Slot = cfg.SlotsPerEpoch - 1
	g.blocks[gloas].Block.Slot = cfg.SlotsPerEpoch
	fc := &ForkChoiceStore{forkGraph: g, beaconCfg: &cfg}
	fc.justifiedCheckpoint.Store(solid.Checkpoint{})
	fc.finalizedCheckpoint.Store(solid.Checkpoint{})
	fc.time.Store(cfg.SecondsPerSlot * cfg.SlotsPerEpoch)
	fc.updateChildren(0, common.Hash{}, fulu)
	fc.updateChildren(0, common.Hash{}, gloas)
	children := fc.getNodeChildren(ForkChoiceNode{PayloadStatus: cltypes.PayloadStatusEmpty})
	if len(children) != 1 || children[0].Root != gloas {
		t.Fatalf("unexpected children %v", children)
	}
	variants := fc.getNodeChildren(children[0])
	if len(variants) != 1 || variants[0].PayloadStatus != cltypes.PayloadStatusEmpty {
		t.Fatal("lost empty Gloas variant")
	}
	child := cltypes.NewSignedBeaconBlock(&cfg, clparams.GloasVersion)
	child.Block.Slot = cfg.SlotsPerEpoch
	child.Block.ParentRoot = fulu
	if err := fc.OnBlock(context.Background(), child, false, false, false); err == nil || err.Error() != "invalid execution branch" {
		t.Fatalf("got %v", err)
	}
}
