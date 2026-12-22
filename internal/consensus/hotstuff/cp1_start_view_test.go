// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// CP1 snapshot start: the pacemaker starts at q + 1, q being the bundle's
// anchor QC view, so a wiped key signs no message of any kind at a view <= q
// (mxb2 Q4: m0 started at view 1 and re-signed Timeout(1)). The AM43 floor
// is not part of the start view: the member still times out the views
// between q and its floor (mxb3 Q4: starting at the floor stalled a 3-of-4
// set that sat below it).

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

func TestCP1SnapshotStartSignsNothingAtOrBelowAnchor(t *testing.T) {
	setup := newTestSetup(t, 4)
	const q = 100
	minFloor := uint64(q + 2) // VAT(q + 1) at tenure 1, as TestCP1ViewReportFloorAtLeastQPlus2
	cases := []struct {
		name  string
		floor *uint64 // operator floor; nil = abstain until V14-1
		want  ViewNumber
	}{
		{"no floor (abstaining)", nil, q + 1},
		{"minimum operator floor", &minFloor, q + 1},
		{"high operator floor", func() *uint64 { v := uint64(200); return &v }(), q + 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, _ := newTestServiceWithDB(t, setup)
			cp1WriteQ(t, base, q)
			s, e, out := e7aService(t, setup, base)
			if tc.floor != nil {
				if err := s.SetOperatorVoteFloor(*tc.floor); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.recoverState(); err != nil {
				t.Fatal(err)
			}
			if v := e.CurrentView(); v != tc.want {
				t.Fatalf("start view %d, want q + 1 = %d", v, tc.want)
			}
			if st := am43Load(t, base); tc.floor == nil && st != nil && st.View != 0 && st.View <= q {
				t.Fatalf("journalled view %d <= q %d", st.View, q)
			}
			var outs []EngineOutput
			// A stale proposal from below the anchor must draw nothing.
			for v := ViewNumber(q); v > q-8; v-- {
				if LeaderForView(v, setup.vs) != 0 {
					e7aPropose(t, e, setup, v, types.Hash{0xC1}, true)
					break
				}
			}
			outs = append(outs, drainOutputs(out)...)
			// Local timeouts, as the AM42 start announcement and the timer fire.
			for i := 0; i < 3; i++ {
				if err := timeoutNow(e); err != nil {
					t.Fatalf("timeout %d: %v", i, err)
				}
				outs = append(outs, drainOutputs(out)...)
			}
			signed := 0
			for _, o := range outs {
				if o.Message == nil || (o.Type != OutputBroadcast && o.Type != OutputSendToValidator) {
					continue
				}
				signed++
				if v := messageView(*o.Message); v <= q {
					t.Fatalf("signed message type %d at view %d <= anchor q %d", o.Message.Type, v, q)
				}
			}
			// The first local timeout is for the start view q + 1, below any
			// floor: Timeouts there are allowed and needed for liveness.
			firstTimeout := ViewNumber(0)
			for _, o := range outs {
				if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
					firstTimeout = messageView(*o.Message)
					break
				}
			}
			if firstTimeout != q+1 {
				t.Fatalf("first Timeout at view %d, want q + 1 = %d (%d signed messages)", firstTimeout, q+1, signed)
			}
			if tc.floor != nil {
				for _, o := range outs {
					if o.Message != nil && o.Message.Type != MsgTimeout && messageView(*o.Message) <= ViewNumber(*tc.floor) {
						t.Fatalf("signed message type %d at view %d <= floor %d", o.Message.Type, messageView(*o.Message), *tc.floor)
					}
				}
			}
		})
	}
}

// A datadir not started from a bundle keeps the engine's start view.
func TestNoBundleStartViewUnchanged(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	s, e, _ := e7aService(t, setup, base)
	before := e.CurrentView()
	if err := s.SetOperatorVoteFloor(500); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if v := e.CurrentView(); v != before {
		t.Fatalf("start view %d without a bundle, want %d", v, before)
	}
}

// mxb3 Q4: three live members of four, one down; the two others sit in a
// view V between the anchor and the cold-started member's floor holding
// their two Timeout(V). The wiped member (operator floor far above V)
// reaches V and times it out: its Timeout(V) completes the TC and the set
// leaves V. Starting the pacemaker at the floor made this impossible.
func TestCP1ColdStartTimeoutBelowFloorCompletesTC(t *testing.T) {
	setup := newTestSetup(t, 4)
	const q, floor, v = 100, 248, 104
	base, _ := newTestServiceWithDB(t, setup)
	cp1WriteQ(t, base, q)
	s, e, out := e7aService(t, setup, base)
	if err := s.SetOperatorVoteFloor(floor); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if got := e.CurrentView(); got != q+1 || got >= v {
		t.Fatalf("start view %d, want q + 1 = %d (below the live view %d)", got, q+1, v)
	}
	e7aAdvance(t, e, v) // the view the live members are in
	drainOutputs(out)
	for _, sender := range []int{1, 2} {
		if err := am38Deliver(t, e, am38Timeout(setup, e, v, sender, GenesisQC())); err != nil {
			t.Fatal(err)
		}
	}
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	if n := ownTimeoutsSent(out, 0, v); n != 1 {
		t.Fatalf("own Timeout(%d) sent %d times, want 1 (below floor %d)", v, n, floor)
	}
	if got := e.CurrentView(); got <= v {
		t.Fatalf("view %d after the third Timeout(%d), want the TC to move past it", got, v)
	}
	if f, _ := e.VoteFloor(); f != floor {
		t.Fatalf("floor %d, want %d unchanged", f, floor)
	}
}

// Draft 7: a CP1 start and a journal-less start send no AM42 announce, so
// they arm R3(a) at the start view; a journalled restart leaves it to AM42.
func TestViewCertArmAtStartOnlyWithoutAnnounce(t *testing.T) {
	setup := newTestSetup(t, 4)

	cp1, _ := newTestServiceWithDB(t, setup)
	cp1WriteQ(t, cp1, 100)
	s, _, _ := e7aService(t, setup, cp1)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if !s.viewCertArmAtStart {
		t.Fatal("CP1 start did not arm R3(a) at the start view")
	}

	fresh, _ := newTestServiceWithDB(t, setup)
	s1, _, _ := e7aService(t, setup, fresh)
	if err := s1.recoverState(); err != nil {
		t.Fatal(err)
	}
	if !s1.viewCertArmAtStart {
		t.Fatal("journal-less start did not arm R3(a) at the start view")
	}
	s1.persistState()

	s2, _, _ := e7aService(t, setup, fresh)
	if err := s2.recoverState(); err != nil {
		t.Fatal(err)
	}
	if am43Load(t, fresh) == nil {
		t.Fatal("test setup: no journal after persistState")
	}
	if s2.viewCertArmAtStart {
		t.Fatal("journalled restart armed R3(a) without its AM42 announce")
	}
}
