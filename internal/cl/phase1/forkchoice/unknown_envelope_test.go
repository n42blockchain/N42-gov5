//go:build n42el

package forkchoice

import (
	"context"
	"errors"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"testing"

	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/fork_graph"
)

type missingEnvelopeBlock struct{ fork_graph.ForkGraph }

func (missingEnvelopeBlock) HasEnvelope(common.Hash) bool { return false }
func (missingEnvelopeBlock) GetBlock(common.Hash) (*cltypes.SignedBeaconBlock, bool) {
	return nil, false
}

func TestUnknownEnvelopeIgnoredBeforeStateLookup(t *testing.T) {
	// Neither a state reader nor a pending queue should be needed for unknown roots.
	fc := &ForkChoiceStore{forkGraph: missingEnvelopeBlock{}}
	env := &cltypes.SignedExecutionPayloadEnvelope{Message: &cltypes.ExecutionPayloadEnvelope{BeaconBlockRoot: common.Hash{1}}}
	if err := fc.OnExecutionPayload(context.Background(), env, false, true); !errors.Is(err, ErrIgnore) {
		t.Fatalf("unknown block: %v", err)
	}
}

type knownEnvelopeBlock struct {
	missingEnvelopeBlock
	block *cltypes.SignedBeaconBlock
	t     *testing.T
}

func (g knownEnvelopeBlock) GetBlock(common.Hash) (*cltypes.SignedBeaconBlock, bool) {
	return g.block, true
}
func (g knownEnvelopeBlock) EnvelopeSigner(common.Hash) (common.Bytes48, bool) {
	return common.Bytes48{1}, true
}
func (g knownEnvelopeBlock) GetState(common.Hash, bool) (*state.CachingBeaconState, error) {
	g.t.Fatal("state lookup before signature verification")
	return nil, nil
}

func TestBadEnvelopeSignatureBeforeStateLookup(t *testing.T) {
	cfg := clparams.MainnetBeaconConfig
	block := cltypes.NewSignedBeaconBlock(&cfg, clparams.GloasVersion)
	env := &cltypes.SignedExecutionPayloadEnvelope{Message: cltypes.NewExecutionPayloadEnvelope(&cfg)}
	bid := block.Block.Body.GetSignedExecutionPayloadBid().Message
	root, err := env.Message.ExecutionRequests.HashSSZ()
	if err != nil {
		t.Fatal(err)
	}
	bid.ExecutionRequestsRoot = root
	env.Message.BuilderIndex = bid.BuilderIndex
	fc := &ForkChoiceStore{forkGraph: knownEnvelopeBlock{block: block, t: t}, beaconCfg: &cfg}
	if err := fc.OnExecutionPayload(context.Background(), env, false, true); err == nil || errors.Is(err, ErrIgnore) {
		t.Fatalf("expected rejection, got %v", err)
	}
}
