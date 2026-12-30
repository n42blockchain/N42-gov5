//go:build n42el

package das

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/n42blockchain/N42/internal/cl/clparams"
)

var tempColumnName = regexp.MustCompile(`^\.column-[0-9]+$`)
var columnName = regexp.MustCompile(`^[0-9]+-[0-9a-f]{64}-[0-9]+\.ssz$`)

func (s *Sampler) EarliestSlot() uint64 { return s.floor.Load() }

// PruneFinalized runs on the follower's maintenance loop. Publish the new
// floor first so an overlapping download cannot put expired data back.
func (s *Sampler) PruneFinalized(ctx context.Context, finalized uint64, cfg *clparams.BeaconChainConfig) error {
	if finalized/cfg.SlotsPerEpoch < cfg.MinEpochsForDataColumnSidecarsRequests {
		return nil
	}
	floor := finalized - cfg.MinEpochsForDataColumnSidecarsRequests*cfg.SlotsPerEpoch
	if floor == 0 || floor < s.floor.Load() {
		return nil
	}
	s.floor.Store(floor)
	return removeColumnFiles(ctx, s.dir, func(name string) bool {
		prefix, _, _ := strings.Cut(name, "-")
		slot, err := strconv.ParseUint(prefix, 10, 64)
		return err == nil && slot < floor && columnName.MatchString(name)
	})
}

func removeColumnFiles(ctx context.Context, path string, match func(string) bool) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	// A full retention window can contain hundreds of thousands of files.
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := dir.ReadDir(1024)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !match(entry.Name()) {
				continue
			}
			if err := os.Remove(filepath.Join(path, entry.Name())); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
}
