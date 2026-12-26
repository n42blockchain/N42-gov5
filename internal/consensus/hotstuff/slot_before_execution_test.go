package hotstuff

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/params"
)

// The leader runs its transactions on the header Prepare returns, the others on
// the finished one: SLOTNUM has to be the same in both.
func TestPrepareSetsTheSlotForExecution(t *testing.T) {
	cfg := *params.TestChainConfig
	zero := big.NewInt(0)
	cfg.CancunBlock, cfg.GlamsterdamTime = zero, big.NewInt(1005)
	h := New(nil, &cfg)
	seen := func(header *block.Header) uint64 {
		return internal.NewEVMBlockContext(header, func(uint64) types.Hash { return types.Hash{} }, h, &cfg, nil).Slot
	}
	for _, c := range []struct {
		parentTime uint64
		slot       *uint64
	}{
		{1000, nil}, // the child is before the fork
		{2000, func() *uint64 { n := uint64(6); return &n }()},
	} {
		chain := &fakeChain{parent: &block.Header{Number: uint256.NewInt(5), Time: c.parentTime}}
		child := &block.Header{Number: uint256.NewInt(6), Time: c.parentTime + 3}
		if err := h.Prepare(chain, child); err != nil {
			t.Fatal(err)
		}
		if c.slot == nil {
			if child.SlotNumber != nil || seen(child) != 0 {
				t.Fatalf("a slot before the fork: %v", child.SlotNumber)
			}
			continue
		}
		if child.SlotNumber == nil || *child.SlotNumber != *c.slot || seen(child) != *c.slot {
			t.Fatalf("the leader's transactions see slot %d, want %d", seen(child), *c.slot)
		}
	}
}
