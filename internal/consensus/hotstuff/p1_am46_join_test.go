// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM46 and the weak-sync join (coordinator ruling on n42-26's gap 2): a
// member that enters view v on f + 1 Timeouts and signs its own
// Timeout(v) on joining arms now + base_eff, unanchored; a join that
// signs nothing keeps the entry's anchored arm (AM46a's formula).

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// am46OwnTimeouts returns the views of the Timeouts validator 0 broadcast.
func am46OwnTimeouts(outs []EngineOutput) []ViewNumber {
	var views []ViewNumber
	for _, o := range outs {
		if o.Type != OutputBroadcast || o.Message == nil || o.Message.Type != MsgTimeout {
			continue
		}
		if tm := o.Message.Payload.(*TimeoutMessage); tm.Sender == 0 {
			views = append(views, tm.View)
		}
	}
	return views
}

// TestProfile1AM46JoinSignsUnanchored: f + 1 = 2 future Timeouts (views 5
// and 7, n = 4) make validator 0 join view 5 and sign Timeout(5) at once.
// The arm is then now + base_eff on the real clock, whatever c is, and
// not the anchored arm the entry armed. When the Timeout(5) cannot be
// journalled, nothing is signed and the entry's anchored arm, AM46a's
// max(entry + timeout(c), anchor + m(c)) with the entry's c, stands
// exactly (c = 2: T = 12000, m = 8000, max(1700000813500, 1700000816000)). AM46 constants: G =
// 1700000000, I = 8000, base_eff 6000, max_eff 30000, g = 2; the lock is
// the genesis QC (P = 0), entry 1700000801500: anchor 1700000808000.
func TestProfile1AM46JoinSignsUnanchored(t *testing.T) {
	v := loadAM46(t)
	const (
		g    = uint64(1700000000)
		iv   = uint64(8000)
		base = 6000 * time.Millisecond
	)
	cases := []struct {
		name            string
		entryMs         uint64
		c               uint32 // at entry; the join's Timeout makes it c + 1
		anchorMs        uint64
		anchoredWouldBe uint64 // AM46's anchor + timeout(c)
		am46aArm        uint64 // AM46a's max(entry + timeout(c), anchor + m(c))
		failJournal     bool   // the Timeout(5) journal write fails: nothing signed
	}{
		{"join at c = 0", 1700000801500, 0, 1700000808000, 1700000814000, 1700000812000, false},
		{"join in back-off, c = 2", 1700000801500, 2, 1700000808000, 1700000820000, 1700000816000, false},
		{"join, vector row, c = 4", 1700000801500, 4, 1700000808000, 1700000832000, 1700000825500, false},
		{"join, Timeout journal fails, c = 2", 1700000801500, 2, 1700000808000, 1700000820000, 1700000816000, true},
	}
	for _, tc := range cases {
		if got := params.Profile1ViewAnchorMs(g, iv, 0, tc.entryMs); got != tc.anchorMs {
			t.Fatalf("%s: anchor %d, want %d", tc.name, got, tc.anchorMs)
		}
		setup := newTestSetup(t, v.Constants.N)
		svc, _ := newTestServiceWithDB(t, setup)
		_, e, out, _ := jcJournalLessNode(t, setup, svc)
		p := NewPacemaker(v.Constants.EffectiveBaseMs, v.Constants.EffectiveMaxMs)
		p.SetFixedBase(true)
		e.mu.Lock()
		e.pacemaker = p
		e.mu.Unlock()
		e.syncPacemakerCommittee()
		if want := tc.anchorMs + uint64(p.TimeoutDuration(tc.c).Milliseconds()); want != tc.anchoredWouldBe {
			t.Fatalf("%s: anchor + timeout(c) = %d, row says %d", tc.name, want, tc.anchoredWouldBe)
		}
		if want, _, _ := params.Profile1AM46aDeadlineMs(tc.entryMs, tc.anchorMs, uint64(p.TimeoutDuration(tc.c).Milliseconds()), iv,
			v.Constants.EffectiveBaseMs); want != tc.am46aArm {
			t.Fatalf("%s: AM46a arm = %d, row says %d", tc.name, want, tc.am46aArm)
		}
		e.SetProfile1ViewTimer(g, iv, func(types.Hash) (uint64, bool) { return 0, false })
		now := time.UnixMilli(int64(tc.entryMs))
		e.p1Timer.now = func() time.Time { return now }
		e.mu.Lock()
		e.roundState.consecutiveTimeouts = tc.c
		e.mu.Unlock()
		if tc.failJournal {
			e.SetVoteJournal(failingVoteJournal{})
		}
		drainOutputs(out)

		before := time.Now()
		for i, tm := range []*TimeoutMessage{p1FutureTimeout(setup, 1, 5), p1FutureTimeout(setup, 3, 7)} {
			err := p1Deliver(e, MsgTimeout, tm)
			if joining := i == 1; tc.failJournal && joining {
				if err == nil {
					t.Fatalf("%s: the join did not report the journal failure", tc.name)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
		}
		after := time.Now()
		if view := e.CurrentView(); view != 5 || !e.roundState.TimedOutInView(5) {
			t.Fatalf("%s: view %d (timed out in 5: %v), want a join of view 5", tc.name, view, e.roundState.TimedOutInView(5))
		}
		if c := e.roundState.ConsecutiveTimeouts(); c != tc.c+1 {
			t.Fatalf("%s: c = %d, want %d", tc.name, c, tc.c+1)
		}
		sent := am46OwnTimeouts(drainOutputs(out))
		d := e.Pacemaker().Deadline()
		if tc.failJournal {
			if len(sent) != 0 {
				t.Fatalf("%s: own Timeouts %v sent without a journal", tc.name, sent)
			}
			if got := uint64(d.UnixMilli()); got != tc.am46aArm {
				t.Errorf("%s: deadline %d, want the anchored AM46a arm %d", tc.name, got, tc.am46aArm)
			}
			continue
		}
		if len(sent) != 1 || sent[0] != 5 {
			t.Fatalf("%s: own Timeouts %v, want [5]", tc.name, sent)
		}
		if d.Before(before.Add(base)) || d.After(after.Add(base)) {
			t.Errorf("%s: deadline %v, want now + base_eff in [%v, %v]", tc.name, d, before.Add(base), after.Add(base))
		}
		if got := uint64(d.UnixMilli()); got == tc.anchoredWouldBe || got == tc.am46aArm {
			t.Errorf("%s: deadline is the anchored %d", tc.name, got)
		}
	}
}
