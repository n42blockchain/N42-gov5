//go:build n42el

package das

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
)

func TestColumnRetention(t *testing.T) {
	cfg := clparams.BeaconChainConfig{SlotsPerEpoch: 8, MinEpochsForDataColumnSidecarsRequests: 2}
	s, err := NewSampler(ColumnPlan{Custody: []uint64{3}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	status := CustodyStatus{Lowest: s.EarliestSlot}
	root := common.Hash{1}
	other := filepath.Join(s.dir, "1-not-a-column.ssz")
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte{1}, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(other)
	for _, slot := range []uint64{0, 8, 9, 10} {
		write(s.path(slot, root, 3))
	}
	for _, finalized := range []uint64{15, 16, 25} {
		if err := s.PruneFinalized(t.Context(), finalized, &cfg); err != nil {
			t.Fatal(err)
		}
		floor := uint64(0)
		if finalized == 25 {
			floor = 9
		}
		if status.GetEarliestAvailableSlot() != max(1, floor) {
			t.Fatalf("wrong advertised floor at %d", finalized)
		}
		for _, slot := range []uint64{0, 8, 9, 10} {
			_, err := os.Stat(s.path(slot, root, 3))
			if slot < floor && !errors.Is(err, os.ErrNotExist) || slot >= floor && err != nil {
				t.Fatalf("finalized %d slot %d: %v", finalized, slot, err)
			}
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
}
