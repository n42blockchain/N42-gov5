// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// CP1 snapshot start: the pacemaker starts at max(q + 1, floor), q being the
// bundle's anchor QC view, so a wiped key signs no message of any kind at a
// view <= q (mxb2 Q4: m0 started at view 1 and re-signed Timeout(1)).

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
		{"minimum operator floor", &minFloor, ViewNumber(minFloor)},
		{"high operator floor", func() *uint64 { v := uint64(200); return &v }(), 200},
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
				t.Fatalf("start view %d, want max(q + 1, floor) = %d", v, tc.want)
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
			if countOutputs(outs, OutputBroadcast, MsgTimeout) == 0 {
				t.Fatalf("no Timeout sent at all (%d signed messages)", signed)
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
