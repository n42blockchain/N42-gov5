//go:build n42el

// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package cl

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/depshim/ssz"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/utils"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
)

// vectorCase is one official fork choice case under testdata/forkchoice.
type vectorCase struct {
	t   *testing.T
	dir string
	cfg *clparams.BeaconChainConfig
}

type vectorStep struct {
	Tick               *uint64
	Block, Attestation string
	Checks             struct {
		Head *struct {
			Slot uint64
			Root string
		}
	}
}

func (c vectorCase) yaml(name string, out any) {
	c.t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.dir, name+".yaml"))
	if err == nil {
		err = yaml.Unmarshal(raw, out)
	}
	if err != nil {
		c.t.Fatal(err)
	}
}

func (c vectorCase) ssz(name string, out ssz.Unmarshaler) {
	c.t.Helper()
	raw, err := os.ReadFile(filepath.Join(c.dir, name+".ssz_snappy"))
	if err == nil {
		err = utils.DecodeSSZSnappy(out, raw, int(clparams.FuluVersion))
	}
	if err != nil {
		c.t.Fatal(name, err)
	}
}

func (c vectorCase) block(name string) *cltypes.SignedBeaconBlock {
	blk := cltypes.NewSignedBeaconBlock(c.cfg, clparams.FuluVersion)
	c.ssz(name, blk)
	return blk
}

// openVectorCase returns the case, a fork choice store at its anchor and its steps.
func openVectorCase(t *testing.T, name, dir string) (vectorCase, *forkchoice.ForkChoiceStore, []vectorStep) {
	t.Helper()
	cfg := clparams.MainnetBeaconConfig
	clparams.ApplyMinimalPreset(&cfg)
	c := vectorCase{t: t, dir: filepath.Join("testdata", "forkchoice", name), cfg: &cfg}
	cfg.BlobSchedule = nil
	c.yaml("config", &cfg)
	var steps []vectorStep
	c.yaml("steps", &steps)

	anchor := state.New(&cfg)
	c.ssz("anchor_state", anchor)
	clock := eth_clock.NewEthereumClock(anchor.GenesisTime(), anchor.GenesisValidatorsRoot(), &cfg)
	fc, err := newForkChoice(dir, anchor, &cfg, clock, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, fc, steps
}

// The head has to follow the votes and slashings that blocks carry.
func TestImportedBlocksMoveTheHead(t *testing.T) {
	for _, name := range []string{"votes", "slashing"} {
		t.Run(name, func(t *testing.T) {
			dir, epochs := t.TempDir(), map[uint64]bool{0: true}
			c, fc, steps := openVectorCase(t, name, dir)
			importer := &blockImporter{store: fc, slotsPerEpoch: c.cfg.SlotsPerEpoch}
			for i, s := range steps {
				switch {
				case s.Tick != nil:
					fc.OnTick(*s.Tick)
				case s.Block != "":
					blk := c.block(s.Block)
					if err := importer.importBlock(context.Background(), blk, nil); err != nil {
						t.Fatalf("step %d: %v", i, err)
					}
					if blk.Block.Slot%4 == 0 {
						epochs[blk.Block.Slot/c.cfg.SlotsPerEpoch] = true
					}
				case s.Attestation != "":
					vote := new(solid.Attestation)
					c.ssz(s.Attestation, vote)
					if err := fc.OnAttestation(vote, false, true); err != nil {
						t.Fatalf("step %d: %v", i, err)
					}
				case s.Checks.Head != nil:
					root, slot, err := fc.GetHead(nil)
					if want := s.Checks.Head; err != nil || root != common.HexToHash(want.Root) || slot != want.Slot {
						t.Fatalf("step %d: head %v at slot %d, want %s at %d: %v", i, root, slot, want.Root, want.Slot, err)
					}
				}
			}
			if kept, _ := filepath.Glob(filepath.Join(dir, "*.snappy_ssz")); len(kept) != len(epochs) {
				t.Fatalf("%d states on disk, want one for each of %d epochs", len(kept), len(epochs))
			}
		})
	}
}

// lowFinal is a store whose final block lies at a later epoch than it does.
type lowFinal struct {
	*forkchoice.ForkChoiceStore
	epoch uint64
}

func (l lowFinal) FinalizedCheckpoint() solid.Checkpoint { return solid.Checkpoint{Epoch: l.epoch} }

func sizes(blocks []*cltypes.SignedBeaconBlock) (n int) {
	for _, blk := range blocks {
		n += blk.EncodingSizeSSZ()
	}
	return n
}

// A block whose parents were never seen is taken once they are fetched by root.
func TestImportBranchWalksBackToAKnownParent(t *testing.T) {
	c, _, steps := openVectorCase(t, "votes", t.TempDir())
	var blocks []*cltypes.SignedBeaconBlock // slots 9 to 36, one chain
	var roots []common.Hash
	for _, s := range steps {
		if s.Block != "" && len(blocks) < 28 {
			blk := c.block(s.Block)
			root, err := blk.Block.HashSSZ()
			if err != nil {
				t.Fatal(err)
			}
			blocks, roots = append(blocks, blk), append(roots, root)
		}
	}
	const taken = 12 // blocks known before the walk, up to slot 20
	for name, tc := range map[string]struct {
		give   int // index of the block given
		epoch  uint64
		bytes  int
		answer func(i int) []*cltypes.SignedBeaconBlock
		asked  int
		ok     bool
	}{
		"walks back":      {give: 19, asked: 7, ok: true},
		"parent known":    {give: 12, ok: true},
		"far above":       {give: 21},
		"below the final": {give: 19, epoch: 3, asked: 4},
		"too many bytes":  {give: 19, bytes: sizes(blocks[17:19]), asked: 3},
		"just in size":    {give: 19, bytes: sizes(blocks[12:19]), asked: 7, ok: true},
		"wrong block":     {give: 19, answer: func(int) []*cltypes.SignedBeaconBlock { return []*cltypes.SignedBeaconBlock{nil, blocks[0]} }, asked: 3},
		"no answer":       {give: 19, answer: func(int) []*cltypes.SignedBeaconBlock { return nil }, asked: 3},
	} {
		t.Run(name, func(t *testing.T) {
			_, fc, _ := openVectorCase(t, "votes", t.TempDir())
			fc.OnTick(blocks[len(blocks)-1].Block.Slot * c.cfg.SecondsPerSlot)
			asked := 0
			if tc.bytes == 0 {
				tc.bytes = maxWalkBackBytes
			}
			b := &blockImporter{maxBytes: tc.bytes, slotsPerEpoch: c.cfg.SlotsPerEpoch, store: lowFinal{fc, tc.epoch}, blocksByRoot: func(_ context.Context, root common.Hash) ([]*cltypes.SignedBeaconBlock, error) {
				asked++
				i := slices.Index(roots, root)
				if tc.answer != nil {
					return tc.answer(i), nil
				}
				return blocks[i : i+1], nil
			}}
			for _, blk := range blocks[:taken] {
				if err := b.importBranch(context.Background(), blk, nil); err != nil {
					t.Fatal(err)
				}
			}
			err := b.importBranch(context.Background(), blocks[tc.give], nil)
			if (err == nil) != tc.ok || asked != tc.asked {
				t.Fatalf("asked %d times, want %d: %v", asked, tc.asked, err)
			}
			if head, _, err := fc.GetHead(nil); tc.ok && (err != nil || head != roots[tc.give]) {
				t.Fatalf("head %v, want %v: %v", head, roots[tc.give], err)
			}
			if tc.asked > 0 && !tc.ok {
				// No new walk right after one that failed.
				if err := b.importBranch(context.Background(), blocks[tc.give], nil); err == nil || asked != tc.asked {
					t.Fatalf("asked %d times, want %d: %v", asked, tc.asked, err)
				}
			}
		})
	}
}

func TestBadSignatureDoesNotPoisonBlockRoot(t *testing.T) {
	c, fc, steps := openVectorCase(t, "votes", t.TempDir())
	importer := &blockImporter{store: fc, slotsPerEpoch: c.cfg.SlotsPerEpoch}
	for _, step := range steps {
		if step.Tick != nil {
			fc.OnTick(*step.Tick)
		}
		if step.Block == "" {
			continue
		}
		bad := c.block(step.Block)
		bad.Signature[0] ^= 1
		if err := importer.importBlock(context.Background(), bad, nil); err == nil {
			t.Fatal("accepted a wrong signature")
		}
		if err := importer.importBlock(context.Background(), c.block(step.Block), nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatal("missing block")
}

func TestForkChoiceTickAtSecondBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		time.Sleep(750 * time.Millisecond)
		var last uint64
		go (&Service{ctx: ctx}).forkChoiceTickLoop(func(now uint64) { last = now })
		synctest.Wait()
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		if last != uint64(time.Now().Unix()) {
			t.Fatal("fork choice still on the previous second")
		}
	})
}

// The votes vector skips the start of epoch one (slot 8). Restart from
// the state after slot 9 and follow the next three blocks.
func TestHeadFromMidEpochAnchor(t *testing.T) {
	c, fc, steps := openVectorCase(t, "votes", t.TempDir())
	importer := &blockImporter{store: fc, slotsPerEpoch: c.cfg.SlotsPerEpoch}
	for _, s := range steps {
		if s.Tick != nil {
			fc.OnTick(*s.Tick)
		}
		if s.Block == "" {
			continue
		}
		blk := c.block(s.Block)
		if err := importer.importBlock(context.Background(), blk, nil); err != nil {
			t.Fatal(err)
		}
		root, err := blk.Block.HashSSZ()
		if err != nil {
			t.Fatal(err)
		}
		switch blk.Block.Slot {
		case 9:
			anchor, err := fc.GetStateAtBlockRoot(root, true)
			if err != nil {
				t.Fatal(err)
			}
			clock := eth_clock.NewEthereumClock(anchor.GenesisTime(), anchor.GenesisValidatorsRoot(), c.cfg)
			fc, err = newForkChoice(t.TempDir(), anchor, c.cfg, clock, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			importer = &blockImporter{store: fc, slotsPerEpoch: c.cfg.SlotsPerEpoch}
		case 12:
			got, slot, err := fc.GetHead(nil)
			if err != nil || slot != 12 || got != root || fc.AnchorSlot() != 9 {
				t.Fatalf("anchor %d, head %d %x, want 12 %x: %v", fc.AnchorSlot(), slot, got, root, err)
			}
			return
		}
	}
	t.Fatal("missing blocks")
}
