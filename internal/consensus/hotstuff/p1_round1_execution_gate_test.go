// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Profile-1 Round-1 execution gate (p1Round1Executed): a member sends its
// prepare vote only once the includability check passed AND it executed and
// imported the block itself. P1 backstop: a block that passes the check but
// fails execution must never collect a PrepareQC.

package hotstuff

import (
	"fmt"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

const (
	r1xView        ViewNumber = 5
	r1xJustifyView ViewNumber = 4
)

// r1xFollower is profile-1 member idx at view r1xView with the proposal of
// blk (justified by QC(r1xJustifyView, parent), signed by the view's leader)
// delivered and the parent durably imported.
func r1xFollower(t *testing.T, setup *testSetup, idx int, blk, parent types.Hash) (*ConsensusEngine, chan EngineOutput) {
	t.Helper()
	e, out := newP1Engine(t, setup, idx)
	e.mu.Lock()
	if err := e.advanceToView(r1xView); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(out)
	leader := int(e.LeaderForView(r1xView, setup.vs))
	justify := p1VoteQC(t, setup, p1TestIdentity, r1xJustifyView, parent)
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, r1xView, blk, justify, leader)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	return e, out
}

func r1xEarlyImport(t *testing.T, e *ConsensusEngine, hash, parent types.Hash) {
	t.Helper()
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: hash, ParentHash: parent, PrePersist: true, Executed: true}); err != nil {
		t.Fatalf("early import: %v", err)
	}
}

// r1xAppliedOnly is an import notice derived from the applied marker, not
// from execution here: the recovery mark plus the durable notice the
// stored-block paths send (block push / gossip for a block already applied,
// e.g. a snapshot-joined pivot or a header below it).
func r1xAppliedOnly(t *testing.T, e *ConsensusEngine, hash, parent types.Hash) {
	t.Helper()
	e.MarkImportedOnRecovery(hash, parent)
	p1Event(t, e, EventBlockImported, hash, parent)
}

// The five block shapes the old pre-vote includability check passes but
// execution refuses (test/p1-includability-soundness: a credit to a fresh
// account that is not delivered, a credit from a halted set-code
// transaction, an authorization that bumps the sender nonce, the calldata
// floor, the floor above the transaction gas cap). At the engine level each
// is the same thing: the block is "checked", and its import fails. Each is
// run with every way a failed import reaches the engine.
func TestP1Round1MustRefuseShapesGetNoPrepareVote(t *testing.T) {
	shapes := []string{
		"credit_to_fresh_account_not_delivered",
		"credit_from_halted_set_code_tx",
		"authorization_bumps_sender_nonce",
		"calldata_floor_not_checked",
		"floor_above_tx_gas_cap",
	}
	failures := []struct {
		name string
		// fail delivers the failed import; checked delivers the passing check.
		run func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash)
	}{
		{"insert_failed_no_notice", func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash) {
			p1Event(t, e, EventBlockChecked, blk, parent)
		}},
		{"bad_block_rejected_after_check", func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash) {
			p1Event(t, e, EventBlockChecked, blk, parent)
			p1Event(t, e, EventBlockRejected, blk, types.Hash{})
			p1Event(t, e, EventBlockChecked, blk, parent) // a re-check of the re-proposed hash
		}},
		{"rejected_before_check", func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash) {
			p1Event(t, e, EventBlockRejected, blk, types.Hash{})
			p1Event(t, e, EventBlockChecked, blk, parent)
		}},
		{"applied_marker_only", func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash) {
			r1xAppliedOnly(t, e, blk, parent)
			p1Event(t, e, EventBlockChecked, blk, parent)
		}},
		{"early_notice_then_rejected", func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash) {
			// Defense in depth: an early executed notice whose write then
			// fails and is rejected leaves no execution evidence.
			r1xEarlyImport(t, e, blk, parent)
			p1Event(t, e, EventBlockRejected, blk, types.Hash{})
			p1Event(t, e, EventBlockChecked, blk, parent)
		}},
	}
	for si, shape := range shapes {
		for _, f := range failures {
			t.Run(shape+"/"+f.name, func(t *testing.T) {
				setup := newTestSetup(t, 4)
				blk, parent := types.Hash{0xE0, byte(si)}, types.Hash{0xEF}
				leader := int(LeaderForView(r1xView, setup.vs))
				votes := 1 // the leader's own self-vote
				for idx := 0; idx < int(setup.vs.Len()); idx++ {
					if idx == leader {
						continue
					}
					e, out := r1xFollower(t, setup, idx, blk, parent)
					f.run(t, e, blk, parent)
					n := p1Votes(out, MsgVote)
					if n != 0 {
						t.Fatalf("member %d: %d prepare votes for a block whose import failed", idx, n)
					}
					votes += n
					if l := e.LockedQC(); l.BlockHash == blk {
						t.Fatalf("member %d: lock moved to the failed block (view %d)", idx, l.View)
					}
					if err := timeoutNow(e); err != nil {
						t.Fatalf("member %d: timeout: %v", idx, err)
					}
					if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
						t.Fatalf("member %d: %d timeouts broadcast, want 1 (the view times out)", idx, n)
					}
					// A late notice after the timeout changes nothing (E7a).
					p1Event(t, e, EventBlockImported, blk, parent)
					if n := p1Votes(out, MsgVote); n != 0 {
						t.Fatalf("member %d: voted after its timeout: %d", idx, n)
					}
					if l := e.LockedQC(); l.BlockHash == blk {
						t.Fatalf("member %d: lock moved to the failed block after the timeout", idx)
					}
				}
				if q := setup.vs.QuorumSize(); votes >= q {
					t.Fatalf("%d prepare votes reach the quorum %d: a PrepareQC could form", votes, q)
				}
			})
		}
	}
}

// Both arrival orders, and the proposal arriving last, vote exactly once,
// at the event that completes check AND own execution; with the early
// (not yet durable) and the durable notice alike.
func TestP1Round1ArrivalOrdersVoteOnce(t *testing.T) {
	type step struct {
		name string
		do   func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash)
	}
	checked := step{"checked", func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash) {
		p1Event(t, e, EventBlockChecked, blk, parent)
	}}
	for _, early := range []bool{false, true} {
		imported := step{"imported", func(t *testing.T, e *ConsensusEngine, blk, parent types.Hash) {
			if early {
				r1xEarlyImport(t, e, blk, parent) // executed, write not durable yet
			} else {
				p1Executed(t, e, blk, parent) // executed, then the durable notice
			}
		}}
		for _, order := range [][]step{{checked, imported}, {imported, checked}} {
			t.Run(fmt.Sprintf("%s_then_%s/early=%v", order[0].name, order[1].name, early), func(t *testing.T) {
				setup := newTestSetup(t, 4)
				blk, parent := types.Hash{0xE1}, types.Hash{0xEF}
				idx := (int(LeaderForView(r1xView, setup.vs)) + 1) % 4
				e, out := r1xFollower(t, setup, idx, blk, parent)
				order[0].do(t, e, blk, parent)
				if n := p1Votes(out, MsgVote); n != 0 {
					t.Fatalf("after %s alone: %d votes, want 0", order[0].name, n)
				}
				order[1].do(t, e, blk, parent)
				if n := p1Votes(out, MsgVote); n != 1 {
					t.Fatalf("after both: %d votes, want 1", n)
				}
				// Repeats and the durable notice never vote again.
				checked.do(t, e, blk, parent)
				imported.do(t, e, blk, parent)
				p1Event(t, e, EventBlockImported, blk, parent)
				if n := p1Votes(out, MsgVote); n != 0 {
					t.Fatalf("repeated notices: %d further votes, want 0", n)
				}
			})
		}
		t.Run(fmt.Sprintf("proposal_after_both/early=%v", early), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			blk, parent := types.Hash{0xE2}, types.Hash{0xEF}
			leader := int(LeaderForView(r1xView, setup.vs))
			e, out := newP1Engine(t, setup, (leader+1)%4)
			e.mu.Lock()
			if err := e.advanceToView(r1xView); err != nil {
				t.Fatal(err)
			}
			e.mu.Unlock()
			drainOutputs(out)
			p1Event(t, e, EventBlockImported, parent, types.Hash{})
			checked.do(t, e, blk, parent)
			imported.do(t, e, blk, parent)
			if n := p1Votes(out, MsgVote); n != 0 {
				t.Fatalf("voted without a proposal: %d", n)
			}
			justify := p1VoteQC(t, setup, p1TestIdentity, r1xJustifyView, parent)
			if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, r1xView, blk, justify, leader)); err != nil {
				t.Fatal(err)
			}
			if n := p1Votes(out, MsgVote); n != 1 {
				t.Fatalf("proposal after check and import: %d votes, want 1", n)
			}
		})
	}
}

// A block that is marked applied without being executed here -- a
// snapshot-joined pivot, or a header below it in the applied lineage --
// gets no Round-1 vote when it is proposed again, although the stored-block
// paths report it imported and the check passes. Service level, so the
// notices take the production route: NotifyBlockImported (applied probe)
// for the stored block, NotifyBlockExecuted for an execution here, which
// still opens the gate when it loses the race to the post-write notice.
func TestP1Round1AppliedMarkerIsNotExecution(t *testing.T) {
	s, setup, _, fetcher := hsTNewNotifyService(t)
	s.engine.chainConfig = &params.ChainConfig{N42Profile: params.N42Profile1}
	e := s.engine.Engine()
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	out := s.engine.outputCh

	header := &block.Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), ParentHash: p1TestIdentity.GenesisHash}
	pivot := hsTWriteHeader(t, s, header)
	fetcher.applied = true // WriteQMDBApplied by the snapshot join, no execution
	e.MarkImportedOnRecovery(pivot, header.ParentHash)
	s.NotifyBlockImported(pivot, types.Hash{}) // the stored-block path
	e.mu.Lock()
	imported, executed := e.importedBlocks[pivot], e.executedBlocks[pivot]
	e.mu.Unlock()
	if !imported || executed {
		t.Fatalf("test setup: imported=%v executed=%v, want an applied, unexecuted block", imported, executed)
	}

	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, 1, pivot, GenesisQC(), 1)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockChecked, pivot, header.ParentHash)
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("Round-1 vote for an applied but unexecuted block: %d", n)
	}
	s.NotifyBlockImported(pivot, types.Hash{}) // re-gossip: still nothing
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("Round-1 vote on a repeated stored-block notice: %d", n)
	}

	// Executed here after all (the executed hook, arriving after the
	// durable notice already stamped the dedup set): the gate opens.
	s.NotifyBlockExecuted(pivot, types.Hash{}, header.ParentHash, 1, nil)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("after the executed notice: %d votes, want 1", n)
	}
}

// The leader's own block: the self-vote in onBlockReady follows the seal
// (the block was executed while it was built) and needs no import record.
func TestP1Round1LeaderOwnBlockStillSelfVotes(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out := p1LeaderAt(t, setup, r1xView, 1)
	own := types.Hash{0xE3}
	p1NoteOwnSeal(e, own, r1xView) // Seal records the leader's own block
	e.mu.Lock()
	imported := e.importedBlocks[own]
	e.mu.Unlock()
	if imported {
		t.Fatal("test setup: the own block is already recorded as imported")
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own}); err != nil {
		t.Fatal(err)
	}
	if p := am38RecertProposal(drainOutputs(out)); p == nil || p.BlockHash != own {
		t.Fatal("the leader did not propose its own block")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.roundState.HasVotedInView(r1xView) {
		t.Fatal("the leader's self-vote was not recorded")
	}
	if e.voteCollector == nil || e.voteCollector.BlockHash() != own || e.voteCollector.VoteCount() != 1 {
		t.Fatal("the leader's self-vote is not in its collector")
	}
}

// Outside profile 1 nothing changes: two-phase voting still votes on the
// check with the parent imported (the block itself not imported), and
// import-gated voting votes on the import alone.
func TestP1Round1GateNonP1Unchanged(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent := types.Hash{0xE4}, types.Hash{0xEF}
	justify := *buildPaperTestQC(t, setup, 1, parent)

	twoPhase, ch := newTestEngine(t, setup, 0)
	twoPhase.SetTwoPhaseVote(true)
	twoPhase.mu.Lock()
	if err := twoPhase.advanceToView(2); err != nil {
		t.Fatal(err)
	}
	twoPhase.mu.Unlock()
	drainOutputs(ch)
	prop := signedProposal(setup, 2, blk, justify)
	prop.Proposer = 2
	prop.Signature = setup.keys[2].Sign(SigningMessage(2, blk)).Marshal()
	if err := p1Deliver(twoPhase, MsgProposal, prop); err != nil {
		t.Fatal(err)
	}
	p1Event(t, twoPhase, EventBlockImported, parent, types.Hash{})
	p1Event(t, twoPhase, EventBlockChecked, blk, parent)
	if n := p1Votes(ch, MsgVote); n != 1 {
		t.Fatalf("legacy two-phase: %d votes on the check without the block's import, want 1", n)
	}

	gated, gch := newTestEngine(t, setup, 0)
	gated.mu.Lock()
	if err := gated.advanceToView(2); err != nil {
		t.Fatal(err)
	}
	gated.mu.Unlock()
	drainOutputs(gch)
	if err := p1Deliver(gated, MsgProposal, prop); err != nil {
		t.Fatal(err)
	}
	if n := p1Votes(gch, MsgVote); n != 0 {
		t.Fatalf("import-gated: %d votes before the import", n)
	}
	p1Event(t, gated, EventBlockImported, blk, parent)
	if n := p1Votes(gch, MsgVote); n != 1 {
		t.Fatalf("import-gated: %d votes on the import, want 1", n)
	}
}

// Restart mid-view: the import record is in memory, so a block executed
// before the crash gets no fresh notice and the member abstains in that view
// (accepted). From the next view it votes normally.
func TestP1Round1RestartAbstainsThenVotesNextView(t *testing.T) {
	setup := newTestSetup(t, 4)
	blk, parent, next := types.Hash{0xE5}, types.Hash{0xEF}, types.Hash{0xE6}
	leader := int(LeaderForView(r1xView, setup.vs))
	idx := (leader + 1) % 4
	if int(LeaderForView(r1xView+1, setup.vs)) == idx {
		idx = (idx + 1) % 4
	}
	justify := p1VoteQC(t, setup, p1TestIdentity, r1xJustifyView, parent)

	// The restarted engine: state restored at view 5, the committed head
	// (the parent) marked imported on recovery, nothing else.
	e, out := newP1Engine(t, setup, idx)
	e.RestoreState(r1xView, justify, QuorumCertificate{}, 0)
	e.MarkImportedOnRecovery(parent, types.Hash{})
	signedUpTo(e, r1xJustifyView)
	drainOutputs(out)
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, r1xView, blk, justify, leader)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockChecked, blk, parent) // stored before the crash: no import notice
	if n := p1Votes(out, MsgVote); n != 0 {
		t.Fatalf("restarted member voted without an import record in this run: %d", n)
	}
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("%d timeouts, want 1", n)
	}

	// Next view: an ordinary block, checked and executed in this run.
	e.mu.Lock()
	if err := e.advanceToView(r1xView + 1); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	drainOutputs(out)
	nextLeader := int(LeaderForView(r1xView+1, setup.vs))
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, r1xView+1, next, justify, nextLeader)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockChecked, next, parent)
	r1xEarlyImport(t, e, next, parent)
	if n := p1Votes(out, MsgVote); n != 1 {
		t.Fatalf("next view after the restart: %d votes, want 1", n)
	}
}

// The vote-time clock bound (B4, checkProfile1Clock: header.time <=
// floor(now) + 2) is the only part of the Round-1 header check that reads
// the clock, and it is an upper bound on the header time only: once it
// passes at check time it passes at every later vote time. The execution
// gate delays the vote past the check, so this is what keeps the check's
// verdict valid without re-evaluating it at send time.
func TestP1Round1ClockBoundOnlyEasesWithTime(t *testing.T) {
	base := time.Unix(1_800_000_000, 0)
	for _, off := range []int64{-100, -1, 0, 1, 2, 3, 10} {
		hdr := &block.Header{Time: uint64(base.Unix() + off)}
		passedAt := -1
		for d := 0; d <= 20; d++ {
			now := base.Add(time.Duration(d) * 500 * time.Millisecond)
			err := checkProfile1Clock(hdr, now)
			if err == nil && passedAt < 0 {
				passedAt = d
			}
			if err != nil && passedAt >= 0 {
				t.Fatalf("header time now%+d: passed at +%dx500ms, refused later at +%dx500ms", off, passedAt, d)
			}
		}
		if off <= 2 && passedAt != 0 {
			t.Fatalf("header time now%+d refused at check time", off)
		}
	}
}
