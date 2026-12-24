// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// Two commits are above the marker: one without its header, and one of a later view with a
// gap below it. The first one's header comes and it becomes the marker. The gap is open
// still, so nothing that stands on the later one is signed for, also after a start in that
// state. When the gap is closed the member goes on, or it halts if the first one is not on
// the later one's chain.
func TestHoldGoesOnAfterTheLowerCommitIsCarriedOut(t *testing.T) {
	for _, restarts := range []bool{false, true} {
		for _, onChain := range []bool{true, false} {
			t.Run(fmt.Sprintf("restarts %v/on one chain %v", restarts, onChain), func(t *testing.T) {
				setup := newTestSetup(t, 4)
				base, _ := newTestServiceWithDB(t, setup)
				update := func(f func(tx kv.RwTx) error) {
					t.Helper()
					if err := base.db.Update(context.Background(), f); err != nil {
						t.Fatal(err)
					}
				}
				put := func(h *block.Header) {
					update(func(tx kv.RwTx) error { rawdb.WriteHeader(tx, h); return nil })
				}
				carryOut := func(h *block.Header) {
					update(func(tx kv.RwTx) error {
						rawdb.WriteHeadBlockHash(tx, h.Hash())
						if err := rawdb.WriteCanonicalHash(tx, h.Hash(), h.Number.Uint64()); err != nil {
							return err
						}
						return rawdb.WriteHotStuffCommittedHead(tx, h.Hash())
					})
				}
				g := ffHeader(t, 0, types.Hash{0xEE}, 0, nil)
				marker := ffHeader(t, 1, g.Hash(), 10, nil)
				lower := ffHeader(t, 2, marker.Hash(), 20, nil)
				beside := ffHeader(t, 2, marker.Hash(), 21, nil)
				below := lower
				if !onChain {
					below = beside
				}
				gap := ffHeader(t, 3, below.Hash(), 30, nil)
				later := ffHeader(t, 4, gap.Hash(), 40, nil)
				child := ffHeader(t, 5, later.Hash(), 50, nil)
				for _, h := range []*block.Header{g, marker, beside, later, child} {
					put(h)
				}
				carryOut(marker)

				var (
					e     *ConsensusEngine
					halts int
				)
				start := func() {
					t.Helper()
					var s *Service
					s, e = v14P1Service(t, setup, base, newV14Net("p3"))
					e.mu.Lock()
					e.outputCh = make(chan EngineOutput, 256)
					e.mu.Unlock()
					e.SetCommittedChain(NewDBCommittedChain(context.Background(), base.db))
					e.setForkHalt(func(string) { halts++ })
					if err := s.recoverState(); err != nil {
						t.Fatal(err)
					}
				}
				held := func(when string) {
					t.Helper()
					_, need, _ := e.WaitsForCommit()
					for _, h := range []*block.Header{child, later, lower} {
						if h == lower && when != "with both missing" {
							continue // the marker by then
						}
						if v := chVerdict(e, h.Hash()); v != headWait {
							t.Fatalf("%s: verdict %v for number %d", when, v, h.Number.Uint64())
						}
					}
					if !slices.Contains(need, gap.Hash()) {
						t.Fatalf("%s: asked for %x", when, need)
					}
					if halts != 0 {
						t.Fatalf("%s: halted", when)
					}
				}

				start()
				for _, h := range []*block.Header{lower, later} {
					view := ViewNumber(h.Extra[4])
					qc := p1CommitQC(t, setup, p1TestIdentity, view, h.Hash())
					if err := e.TakeCommitQC(&qc, "test"); err != nil {
						t.Fatal(err)
					}
				}
				held("with both missing")

				put(lower)
				if err := e.commitPlace(lower.Hash()); err != nil {
					t.Fatalf("the lower commit has its place: %v", err)
				}
				carryOut(lower)
				e.NoteCommittedOnOwnChain(lower.Hash())
				held("the lower one is carried out")
				if restarts {
					st := e.SnapshotState()
					update(func(tx kv.RwTx) error { return SaveConsensusState(tx, st) })
					start()
					held("after the start")
				}

				put(gap)
				_, _, _ = e.WaitsForCommit()
				v := chVerdict(e, child.Hash())
				if onChain && (v != headAllow || halts != 0) {
					t.Fatalf("the gap is closed: verdict %v, %d halts", v, halts)
				}
				if !onChain && (v != headWait || halts != 1) {
					t.Fatalf("the later one leaves the marker out: verdict %v, %d halts", v, halts)
				}
			})
		}
	}
}
