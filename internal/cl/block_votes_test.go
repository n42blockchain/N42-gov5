//go:build n42el

// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package cl

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
