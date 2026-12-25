// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// collectOverHeaders runs the view report rounds as the service does, with
// three members that answer from genesis, until they give a floor.
func (n *opNode) collectOverHeaders() ViewNumber {
	n.t.Helper()
	net := newV14Net("p1")
	for _, i := range []int{0, 2, 3} {
		net.addEngine(fmt.Sprintf("p%d", i), v14Responder(n.t, n.setup, i, 0, GenesisQC()))
	}
	cfg := v14Cfg()
	cfg.StoredView = func() (ViewNumber, error) { view, _, err := n.s.storedHeaderView(); return view, err }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunViewReportCollection(ctx, n.e, net, cfg)
	}()
	for n.e.collected() == 0 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if n.e.collected() == 0 {
		n.t.Fatal("no floor from the reports")
	}
	return n.e.collected()
}

// TestGivenFloorAndStoredHeader: the record is lost and a header of view H is
// stored. A floor up to H is refused and not raised, and nothing is written. One
// above H is taken as it is, and the first commit above it ends the wait. A
// header that comes after the floor was taken does not stop a start with the
// same floor, but no other one up to H is taken, and a floor from the reports is
// never below H.
func TestGivenFloorAndStoredHeader(t *testing.T) {
	const F, H = 20, 40
	for _, separate := range []bool{false, true} {
		refused := func(n *opNode, floor uint64) {
			t.Helper()
			if err := n.start(&floor); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("vote-floor %d refused", floor)) ||
				!strings.Contains(err.Error(), fmt.Sprintf("blocks up to view %d", H)) {
				t.Fatalf("floor %d under a header of view %d: %v, want refused", floor, H, err)
			}
		}
		t.Run(fmt.Sprintf("header first/separate=%v", separate), func(t *testing.T) {
			n := newOpNode(t, separate)
			storeHeader(t, &Service{db: n.db}, 1, H, 1)
			for _, floor := range []uint64{0, F, H} {
				refused(n, floor)
				if st := storedState(t, n.db); st != nil {
					t.Fatalf("floor %d: a refused start wrote %+v", floor, st)
				}
			}
			n.mustStart(opFloor(H + 1))
			n.mustAbstain("with a floor above the header")
			if st := storedState(t, n.db); !st.VoteFloorGiven || st.LeastVoteFloor != H+1 {
				t.Fatalf("given %v least %d, want %d", st.VoteFloorGiven, st.LeastVoteFloor, H+1)
			}
			n.comesBack(H + 1)
		})
		for _, reports := range []bool{false, true} {
			t.Run(fmt.Sprintf("floor first/separate=%v/reports=%v", separate, reports), func(t *testing.T) {
				n := newOpNode(t, separate)
				n.mustStart(opFloor(F))
				storeHeader(t, n.s, 1, H, 1)
				refused(n, F+1)
				for _, floor := range []*uint64{opFloor(F), nil} {
					n.mustStart(floor)
					n.mustAbstain("a header came after the floor")
					if n.e.leastFloor != F || !n.e.floorGiven {
						t.Fatalf("floor %d given %v, want %d", n.e.leastFloor, n.e.floorGiven, F)
					}
				}
				if !reports {
					n.comesBack(F)
					return
				}
				if floor := n.collectOverHeaders(); floor != H {
					t.Fatalf("collected %d, want %d", floor, H)
				}
				n.commit(F + 1)
				n.mustAbstain("a commit above the given floor only")
				n.mustStart(nil) // the record keeps the higher floor
				n.comesBack(H)
			})
		}
		t.Run(fmt.Sprintf("reports only/separate=%v", separate), func(t *testing.T) {
			n := newOpNode(t, separate)
			storeHeader(t, &Service{db: n.db}, 1, H, 1)
			n.mustStart(nil)
			if floor := n.collectOverHeaders(); floor != H {
				t.Fatalf("collected %d, want %d", floor, H)
			}
			n.comesBack(H)
		})
	}
}
