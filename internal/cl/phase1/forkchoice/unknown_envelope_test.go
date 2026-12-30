//go:build n42el

package forkchoice

import (
	"context"
	"errors"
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
