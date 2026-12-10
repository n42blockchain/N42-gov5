// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Design lesson 5: the AM50 latch gates EVERY signing path, not only the
// event loop. Each test drives one path up to its signature, sets the latch
// and calls the path directly (bypassing ProcessEvent and OnTimeout, which
// refuse on their own), then checks nothing was signed. A control run
// without the latch shows the same call does sign.

package hotstuff

import (
	"errors"
	"fmt"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

func am50Latch(e *ConsensusEngine) {
	e.restoreHalt = fmt.Errorf("%w: test", ErrRestoreLatched)
}

// am50Sent counts outputs carrying a message of type mt (broadcast or
// point to point).
func am50Sent(ch chan EngineOutput, mt ConsensusMsgType) int {
	n := 0
	for _, o := range drainOutputs(ch) {
		if o.Message != nil && o.Message.Type == mt {
			n++
		}
	}
	return n
}

// am50Follower is validator 0 at view v (a view it does not lead), past
// a proposal for block B with justify QC(v-1) that it imported.
func am50Follower(t *testing.T, setup *testSetup) (*ConsensusEngine, chan EngineOutput, ViewNumber) {
	t.Helper()
	v := am48Base(t, setup)
	e, out := newTestEngine(t, setup, 0)
	e.SetSelfAddress(setup.validators[0].Address)
	e.mu.Lock()
	if err := e.advanceToView(v); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	am48Imported(e, "legacy", v-1, am48Q, am48Genesis)
	if err := p1Deliver(e, MsgProposal, am48Proposal(setup, e, "legacy", v, am48B, am48QC(t, setup, "legacy", v-1, am48Q))); err != nil {
		t.Fatal(err)
	}
	am48Imported(e, "legacy", v, am48B, am48Q)
	return e, out, v
}

func TestAM50LatchGatesRound1Vote(t *testing.T) {
	for _, latched := range []bool{false, true} {
		t.Run(fmt.Sprint("latched=", latched), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, out := newTestEngine(t, setup, 0)
			v := am48Base(t, setup)
			e.mu.Lock()
			if err := e.advanceToView(v); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
			if latched {
				am50Latch(e)
			}
			if err := e.sendVote(v, am48B); err != nil {
				t.Fatal(err)
			}
			e.mu.Unlock()
			if n := am50Sent(out, MsgVote); (n > 0) == latched {
				t.Fatalf("latched %v: %d votes", latched, n)
			}
		})
	}
}

func TestAM50LatchGatesCommitVote(t *testing.T) {
	for _, latched := range []bool{false, true} {
		t.Run(fmt.Sprint("latched=", latched), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, out, v := am50Follower(t, setup)
			drainOutputs(out)
			pqc := &PrepareQCMsg{View: v, BlockHash: am48B, QC: am48QC(t, setup, "legacy", v, am48B)}
			e.mu.Lock()
			if latched {
				am50Latch(e)
			}
			if err := e.processPrepareQC(pqc, msgTiming{}); err != nil {
				t.Fatal(err)
			}
			e.mu.Unlock()
			if n := am50Sent(out, MsgCommitVote); (n > 0) == latched {
				t.Fatalf("latched %v: %d commit votes", latched, n)
			}
		})
	}
}

func TestAM50LatchGatesProposal(t *testing.T) {
	for _, latched := range []bool{false, true} {
		t.Run(fmt.Sprint("latched=", latched), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, out := newTestEngine(t, setup, 0)
			var v ViewNumber
			for v = 2; LeaderForView(v, setup.vs) != 0; v++ {
			}
			e.mu.Lock()
			if err := e.advanceToView(v); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
			if latched {
				am50Latch(e)
			}
			if err := e.onBlockReady(types.Hash{0xB1}, types.Hash{}); err != nil {
				t.Fatal(err)
			}
			e.mu.Unlock()
			if n := am50Sent(out, MsgProposal); (n > 0) == latched {
				t.Fatalf("latched %v: %d proposals", latched, n)
			}
		})
	}
}

func TestAM50LatchGatesTimeout(t *testing.T) {
	for _, latched := range []bool{false, true} {
		t.Run(fmt.Sprint("latched=", latched), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, out := newTestEngine(t, setup, 0)
			e.mu.Lock()
			if err := e.advanceToView(5); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
			if latched {
				am50Latch(e)
			}
			if err := e.sendTimeout(5, timeoutCauseTimer); err != nil {
				t.Fatal(err)
			}
			// The repeat (re-broadcast) path signs too.
			if err := e.sendTimeout(5, timeoutCauseTimer); err != nil {
				t.Fatal(err)
			}
			e.mu.Unlock()
			if n := am50Sent(out, MsgTimeout); (n > 0) == latched {
				t.Fatalf("latched %v: %d timeouts", latched, n)
			}
		})
	}
}

func TestAM50LatchGatesNewView(t *testing.T) {
	for _, latched := range []bool{false, true} {
		t.Run(fmt.Sprint("latched=", latched), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			const v ViewNumber = 6
			next := int(LeaderForView(v+1, setup.vs))
			e, out := am33bEngine(t, setup, next, v, false)
			drainOutputs(out)
			e.mu.Lock()
			if latched {
				am50Latch(e)
			}
			for s := 0; s < 4 && e.roundState.CurrentView() == v; s++ {
				if s == next {
					continue
				}
				if err := e.processTimeout(am38Timeout(setup, e, v, s, GenesisQC())); err != nil {
					t.Fatal(err)
				}
			}
			moved := e.roundState.CurrentView() == v+1
			e.mu.Unlock()
			if !moved {
				t.Fatal("no TC formed")
			}
			if n := am50Sent(out, MsgNewView); (n > 0) == latched {
				t.Fatalf("latched %v: %d NewView messages", latched, n)
			}
		})
	}
}

func TestAM50LatchGatesViewReportAndSeal(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newP1Engine(t, setup, 0)
	if _, err := e.BuildViewReport(types.Hash{1}); err != nil {
		t.Fatalf("control: %v", err)
	}
	e.mu.Lock()
	am50Latch(e)
	e.mu.Unlock()
	if _, err := e.BuildViewReport(types.Hash{1}); !errors.Is(err, ErrRestoreLatched) {
		t.Fatalf("view report signed while latched: %v", err)
	}

	h := New(nil, params.TestChainConfig)
	h.Authorize(setup.validators[0].Address, setup.keys[0])
	h.engine = e
	extra, err := buildHeaderExtra(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := block.NewBlockFromReceipt(&block.Header{Number: uint256.NewInt(1), Extra: extra}, nil, nil, nil, nil)
	if err := h.Seal(nil, b, make(chan block.IBlock, 1), nil); !errors.Is(err, ErrRestoreLatched) {
		t.Fatalf("sealed while latched: %v", err)
	}
}

func TestAM50LatchStopsTheEventLoopEntries(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.mu.Lock()
	am50Latch(e)
	e.mu.Unlock()
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockRejected}); !errors.Is(err, ErrRestoreLatched) {
		t.Fatalf("ProcessEvent: %v", err)
	}
	if err := e.OnTimeout(); !errors.Is(err, ErrRestoreLatched) {
		t.Fatalf("OnTimeout: %v", err)
	}
}

// The leader's own CommitVote, both the immediate path (block already
// durable when the PrepareQC forms, voting.go tryFormPrepareQC) and the held
// path (released on the durable import, castLeaderSelfCommitVote).
func TestAM50LatchGatesLeaderSelfCommitVote(t *testing.T) {
	for _, latched := range []bool{false, true} {
		t.Run(fmt.Sprint("immediate/latched=", latched), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			const view ViewNumber = 5
			block, parent := types.Hash{0x62}, types.Hash{0x60}
			e, out := p1LeaderAt(t, setup, view, 1)
			p1Event(t, e, EventBlockImported, block, parent)
			p1LockOnParent(t, setup, e, parent)
			p1NoteOwnSeal(e, block, view)
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
			e.mu.Lock()
			if latched {
				am50Latch(e)
			}
			for i := 0; i < int(setup.vs.Len()) && e.prepareQC == nil; i++ {
				if ValidatorIndex(i) == e.myIndex {
					continue
				}
				v := &Vote{View: view, BlockHash: block, Voter: ValidatorIndex(i),
					Signature: setup.keys[i].Sign(e.voteSigningMessage(view, block)).Marshal()}
				if err := e.processVote(v, msgTiming{}); err != nil {
					t.Fatal(err)
				}
			}
			formed := e.prepareQC != nil
			n := 0
			if e.commitCollector != nil {
				n = e.commitCollector.VoteCount()
			}
			e.mu.Unlock()
			if !formed {
				t.Fatal("no PrepareQC")
			}
			if (n > 0) == latched {
				t.Fatalf("latched %v: %d self commit votes", latched, n)
			}
		})
		t.Run(fmt.Sprint("held/latched=", latched), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			const view ViewNumber = 5
			block := types.Hash{0x61}
			e, _, _ := v131LeaderWithPrepareQC(t, setup, view, block)
			e.mu.Lock()
			held := e.pendingCommitQC
			e.pendingCommitQC = nil
			if held == nil {
				e.mu.Unlock()
				t.Fatal("leader CommitVote not held")
			}
			if latched {
				am50Latch(e)
			}
			if err := e.castLeaderSelfCommitVote(held); err != nil {
				t.Fatal(err)
			}
			n := e.commitCollector.VoteCount()
			e.mu.Unlock()
			if (n > 0) == latched {
				t.Fatalf("latched %v: %d self commit votes", latched, n)
			}
		})
	}
}

// The f+1 future-Timeout join (handleFutureViewTimeout) signs its own
// Timeout for the joined view.
func TestAM50LatchGatesJoinTimeout(t *testing.T) {
	for _, latched := range []bool{false, true} {
		t.Run(fmt.Sprint("latched=", latched), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, out := newP1Engine(t, setup, 0)
			drainOutputs(out)
			e.mu.Lock()
			if latched {
				am50Latch(e)
			}
			for _, tm := range []*TimeoutMessage{p1FutureTimeout(setup, 1, 5), p1FutureTimeout(setup, 3, 7)} {
				if err := e.processTimeout(tm); err != nil {
					t.Fatal(err)
				}
			}
			joined := e.roundState.CurrentView() == 5
			e.mu.Unlock()
			if !joined {
				t.Fatal("no join")
			}
			if n := am50Sent(out, MsgTimeout); (n > 0) == latched {
				t.Fatalf("latched %v: %d timeouts", latched, n)
			}
		})
	}
}
