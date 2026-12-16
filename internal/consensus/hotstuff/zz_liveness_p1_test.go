// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// T1 (body withheld 20 s) and T3 (restart from behind, restarted leader)
// under PROFILE 1: every engine is set up as newP1Engine does (H2-v4
// domain, fixed genesis set: SetProfile1), the honest members see each
// block as p1Smoke.imported delivers it (header view, EventBlockChecked,
// executed EventBlockImported), and M's service runs on a profile-1 chain
// config, so its own notices take the production profile-1 paths:
// NotifyBlockChecked (deferred check) once the parent is applied,
// NotifyBlockExecuted (early, pre-persist) and NotifyBlockImported
// (durable, the AM35 commit-vote gate). The header-view note stands in for
// VoteGateHeaderCheck, which needs a sealed profile-1 header. M's leader
// views go through ProductionRefused, the service's production gate.
//
// Harness: zz_liveness_harness_test.go.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// TestLivenessP1T1BodyWithheld: M's commit output for block 5 is lost and
// block 5 is withheld from M (push and fetch) for 20 s.
func TestLivenessP1T1BodyWithheld(t *testing.T) {
	ltSkipShort(t)
	n := newLTNetP1(t, 4, ltMemberIx)
	n.dropFirstCommitOf(ltHoleNum)
	n.withholdPush = func(b *ltBlock) bool { return b.number == ltHoleNum }
	var release time.Time
	released := false
	n.net.mu.Lock()
	n.net.unserved = func(b *ltBlock) bool { return b.number == ltHoleNum && !released }
	n.net.mu.Unlock()
	t0 := time.Now()
	n.run(50*time.Second, ltGap, func(*ltBlock) {
		n.mu.Lock()
		var at time.Time
		if len(n.droppedAt) == 1 {
			at = n.droppedAt[0]
		}
		n.mu.Unlock()
		if !at.IsZero() && !released && time.Since(at) >= 20*time.Second {
			n.net.mu.Lock()
			released, release = true, time.Now()
			n.net.mu.Unlock()
		}
	})
	drop := n.dropTime(t)
	if !released {
		t.Fatal("block 5 was never released")
	}
	base1, baseC := 0, 0
	r1, rc := 0, 0
	for _, s := range n.memberSignedSince(t0) {
		during := !s.at.Before(drop) && s.at.Before(release)
		switch {
		case s.at.Before(drop) && s.kind == MsgVote:
			base1++
		case s.at.Before(drop):
			baseC++
		case during && s.kind == MsgVote:
			r1++
		case during:
			rc++
		}
	}
	un1, unC := n.memberUnexecutedVotes(t0)
	canon, applied := n.chain.heads()
	hole := n.net.byNum[ltHoleNum]
	appliedAt, ok := n.chain.appliedTime(hole.hash)
	canonAt, ok2 := n.chain.canonicalReachedAt(ltHoleNum)
	var firstVote time.Duration = -1
	for _, s := range n.memberSignedSince(release) {
		if s.kind == MsgVote {
			firstVote = s.at.Sub(release)
			break
		}
	}
	t.Logf("P1 T1: before the drop M signed %d Round-1 and %d commit votes; during the 20 s outage %d Round-1 and %d commit votes; whole run: %d Round-1 and %d commit votes for blocks M had not applied when it signed",
		base1, baseC, r1, rc, un1, unC)
	t.Logf("P1 T1: drop at +%.3fs, release at +%.3fs; block 5 arrived by %q, applied %v after the release, canonical passed it %v after the release; first Round-1 vote %v after the release; M led-view refusals %v; timed-out views %d; end: M canonical %d applied %d, network %d",
		drop.Sub(t0).Seconds(), release.Sub(t0).Seconds(), n.chain.arrivalPath(hole.hash),
		appliedAt.Sub(release).Round(time.Millisecond), canonAt.Sub(release).Round(time.Millisecond), firstVote.Round(time.Millisecond),
		n.refusedLead, n.timeoutsBetween(t0, time.Now()), canon, applied, n.honestHeight())
	if base1 == 0 || baseC == 0 {
		t.Fatalf("M did not vote on profile 1 before the drop (Round-1 %d, commit %d): harness wiring", base1, baseC)
	}
	if !ok || !ok2 {
		t.Fatalf("STALL: after the release block 5 applied=%v canonical=%v (canonical %d, applied %d, network %d)", ok, ok2, canon, applied, n.honestHeight())
	}
	if un1 != 0 || unC != 0 {
		t.Fatalf("profile 1 signed votes for unexecuted blocks: Round-1 %d, commit %d", un1, unC)
	}
	if r1 != 0 || rc != 0 {
		t.Fatalf("M voted during the outage (Round-1 %d, commit %d)", r1, rc)
	}
	if d := canonAt.Sub(release); d > ltTickInterval+2*time.Second {
		t.Fatalf("recovery after release took %v", d)
	}
	if firstVote < 0 {
		t.Fatal("STALL: M never voted again after the release")
	}
	if lag := n.honestHeight() - canon; lag > 3 {
		t.Fatalf("M ends %d blocks behind the network", lag)
	}
}

func ltCheckAboveJournal(t *testing.T, journal *ConsensusState, after []ltSigned) {
	t.Helper()
	for _, s := range after {
		floor := journal.LastVotedView
		if s.kind == MsgCommitVote {
			floor = journal.LastCommitVotedView
		}
		if s.view <= floor || s.view <= journal.HighestTimeoutView {
			t.Fatalf("restarted M signed %v in view %d, at or below its journal (vote %d, commit vote %d, timeout %d)",
				s.kind, s.view, journal.LastVotedView, journal.LastCommitVotedView, journal.HighestTimeoutView)
		}
	}
}

func ltCheckNoDoubleVote(t *testing.T, all []ltSigned) {
	t.Helper()
	seen := map[[2]uint64]types.Hash{}
	for _, s := range all {
		k := [2]uint64{uint64(s.kind), uint64(s.view)}
		if h, ok := seen[k]; ok && h != s.hash {
			t.Fatalf("M double-signed %v in view %d: %x and %x", s.kind, s.view, h[:4], s.hash[:4])
		}
		seen[k] = s.hash
	}
}

// TestLivenessP1T3RestartBehind: M runs 8 s, is killed, the network runs
// 12 s without it, and M restarts on the same store.
func TestLivenessP1T3RestartBehind(t *testing.T) {
	ltSkipShort(t)
	n := newLTNetP1(t, 4, ltMemberIx)
	t0 := time.Now()
	n.run(8*time.Second, ltGap, nil)
	n.stopMember()
	time.Sleep(50 * time.Millisecond)
	journal := loadState(t, n.db)
	before := n.memberSignedSince(t0)
	canonAtStop, _ := n.chain.heads()
	n.run(12*time.Second, ltGap, nil)
	netAtRestart := n.honestHeight()
	restart := time.Now()
	if err := n.startMember(nil); err != nil {
		t.Fatalf("restart: %v", err)
	}
	e, _ := n.member()
	startView, honestAtRestart := e.CurrentView(), n.honestView()
	var caughtUp time.Duration = -1
	n.run(30*time.Second, ltGap, func(*ltBlock) {
		if c, _ := n.chain.heads(); caughtUp < 0 && c+2 >= n.honestHeight() && c > netAtRestart {
			caughtUp = time.Since(restart)
		}
	})
	after := n.memberSignedSince(restart)
	canon, applied := n.chain.heads()
	var firstVote time.Duration = -1
	var firstVoteView ViewNumber
	for _, s := range after {
		if s.kind == MsgVote {
			firstVote, firstVoteView = s.at.Sub(restart), s.view
			break
		}
	}
	un1, unC := n.memberUnexecutedVotes(t0)
	t.Logf("P1 T3: journal at stop: view %d, last vote %d, last commit vote %d, highest timeout %d; M canonical %d at stop, network %d at restart; M restarted in view %d (honest view %d)",
		journal.View, journal.LastVotedView, journal.LastCommitVotedView, journal.HighestTimeoutView, canonAtStop, netAtRestart, startView, honestAtRestart)
	t.Logf("P1 T3: caught up %v after restart; first Round-1 vote %v after restart in view %d; votes after restart %d; votes for unexecuted blocks: Round-1 %d, commit %d; M led-view refusals %v; end: M canonical %d applied %d, network %d",
		caughtUp.Round(time.Millisecond), firstVote.Round(time.Millisecond), firstVoteView, len(after), un1, unC, n.refusedLead, canon, applied, n.honestHeight())
	if caughtUp < 0 {
		t.Fatalf("STALL: M did not reach the network head within 30 s (canonical %d, network %d)", canon, n.honestHeight())
	}
	if firstVote < 0 {
		t.Fatal("STALL: M did not vote within 30 s after restart")
	}
	ltCheckAboveJournal(t, journal, after)
	ltCheckNoDoubleVote(t, append(before, after...))
	if un1 != 0 || unC != 0 {
		t.Fatalf("profile 1 signed votes for unexecuted blocks: Round-1 %d, commit %d", un1, unC)
	}
}

// TestLivenessP1T3RestartedLeaderRejected: M proposes a block in a view it
// leads, the proposal is journalled (its self-vote) but M crashes before
// anything leaves the node. On restart, M must refuse to produce a
// different block for that view (already_voted_view), never propose one,
// catch up, and vote only above its journal.
func TestLivenessP1T3RestartedLeaderRejected(t *testing.T) {
	ltSkipShort(t)
	n := newLTNetP1(t, 4, ltMemberIx)
	var crashed *ltBlock
	n.crashOnLead = func(b *ltBlock) bool {
		if crashed == nil && b.number >= 6 {
			crashed = b
			return true
		}
		return false
	}
	t0 := time.Now()
	n.run(8*time.Second, ltGap, nil)
	if crashed == nil {
		t.Fatal("M never led a view")
	}
	before := n.memberSignedSince(t0)
	journal := loadState(t, n.db)
	V := crashed.view
	t.Logf("P1 leader: M crashed after proposing block %d in view %d (nothing sent); journal: view %d, last vote %d (%x), last commit vote %d, highest timeout %d, seal reserved %d",
		crashed.number, V, journal.View, journal.LastVotedView, journal.LastVotedHash[:4], journal.LastCommitVotedView, journal.HighestTimeoutView, journal.SealReservedView)
	n.run(4*time.Second, ltGap, nil)

	n.muteM.Store(false)
	restart := time.Now()
	if err := n.startMember(nil); err != nil {
		t.Fatalf("restart: %v", err)
	}
	e, _ := n.member()
	other := ltRandHash()
	refused := e.ProductionRefused(V)
	refusedOther := e.ProductionRefusedForBlock(V, other)
	refusedSame := e.ProductionRefusedForBlock(V, crashed.hash)
	t.Logf("P1 leader: M restarted in view %d; ProductionRefused(%d)=%q, for another block %q, for the journalled block %q",
		e.CurrentView(), V, refused, refusedOther, refusedSame)
	// Force the engine itself: a different block for V, whatever the gate says.
	forcedIn := e.CurrentView()
	errOther := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: other})
	time.Sleep(50 * time.Millisecond)
	var caughtUp time.Duration = -1
	netAtRestart := n.honestHeight()
	n.run(30*time.Second, ltGap, func(*ltBlock) {
		if c, _ := n.chain.heads(); caughtUp < 0 && c+2 >= n.honestHeight() && c > netAtRestart {
			caughtUp = time.Since(restart)
		}
	})
	after := n.memberSignedSince(restart)
	n.mu.Lock()
	props := append([]ltSigned(nil), n.mProposals...)
	n.mu.Unlock()
	secondInV := 0
	for _, p := range props {
		if p.view == V && p.hash != crashed.hash {
			secondInV++
		}
	}
	var firstVote time.Duration = -1
	var firstVoteView ViewNumber
	for _, s := range after {
		if s.kind == MsgVote {
			firstVote, firstVoteView = s.at.Sub(restart), s.view
			break
		}
	}
	canon, applied := n.chain.heads()
	t.Logf("P1 leader: forced EventBlockReady(other) in view %d -> err=%v; proposals by M for view %d with another block: %d (all M proposals after restart: %d); caught up %v after restart; first Round-1 vote %v in view %d; votes after restart %d; led-view refusals %v; end: M canonical %d applied %d, network %d",
		forcedIn, errOther, V, secondInV, len(props), caughtUp.Round(time.Millisecond), firstVote.Round(time.Millisecond), firstVoteView, len(after), n.refusedLead, canon, applied, n.honestHeight())
	if journal.LastVotedView != V || journal.LastVotedHash != crashed.hash {
		t.Fatalf("the crashed proposal was not journalled as M's Round-1 commitment in view %d", V)
	}
	if refusedOther == "" {
		t.Fatalf("restarted leader may produce another block for its journalled view %d", V)
	}
	if secondInV != 0 {
		t.Fatalf("restarted leader proposed %d other blocks for view %d", secondInV, V)
	}
	if caughtUp < 0 || firstVote < 0 {
		t.Fatalf("STALL: caught up %v, first vote %v", caughtUp, firstVote)
	}
	ltCheckAboveJournal(t, journal, after)
	ltCheckNoDoubleVote(t, append(before, after...))
}
