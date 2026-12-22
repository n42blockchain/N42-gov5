// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// E7a (MIXED_PRODUCTION_STANDARD): after sending Timeout(v) a node casts no
// Round-1 vote and no CommitVote in view v. The Timeout is journalled before
// it is sent, so the rule survives a restart.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// e7aFollowerView returns a view >= 2 in which validator 0 leads neither it
// nor the next view, so validator 0 is a plain follower in both.
func e7aFollowerView(t *testing.T, setup *testSetup) ViewNumber {
	t.Helper()
	for v := ViewNumber(2); v < 64; v++ {
		if LeaderForView(v, setup.vs) != 0 && LeaderForView(v+1, setup.vs) != 0 {
			return v
		}
	}
	t.Fatal("no follower view for validator 0")
	return 0
}

// e7aEngine is validator 0 with a real kv-backed vote journal, moved to view.
func e7aEngine(t *testing.T, setup *testSetup, view ViewNumber) (*ConsensusEngine, chan EngineOutput, *dbVoteJournal) {
	t.Helper()
	out := make(chan EngineOutput, 256)
	e := NewConsensusEngine(0, setup.keys[0], setup.vs, 1000, 10000, out)
	j := &dbVoteJournal{db: memdb.NewTestDB(t)}
	e.SetVoteJournal(j)
	e7aAdvance(t, e, view)
	drainOutputs(out)
	return e, out, j
}

func e7aAdvance(t *testing.T, e *ConsensusEngine, view ViewNumber) {
	t.Helper()
	e.mu.Lock()
	err := e.advanceToView(view)
	e.mu.Unlock()
	if err != nil {
		t.Fatalf("advanceToView(%d): %v", view, err)
	}
}

// e7aPropose delivers the view leader's proposal for blockHash, justified by
// the genesis QC (the block is pretended imported first when imported).
func e7aPropose(t *testing.T, e *ConsensusEngine, setup *testSetup, view ViewNumber, blockHash types.Hash, imported bool) {
	t.Helper()
	e7aProposeJustified(t, e, setup, view, blockHash, imported, GenesisQC())
}

func e7aProposeJustified(t *testing.T, e *ConsensusEngine, setup *testSetup, view ViewNumber, blockHash types.Hash, imported bool, justify QuorumCertificate) {
	t.Helper()
	if imported {
		// The block is built on the justify block (the extends rule needs
		// the parent).
		if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: blockHash, ParentHash: justify.BlockHash}); err != nil {
			t.Fatalf("import: %v", err)
		}
	}
	leader := LeaderForView(view, setup.vs)
	p := &Proposal{
		View: view, BlockHash: blockHash, JustifyQC: justify, Proposer: leader,
		Signature: setup.keys[leader].Sign(SigningMessage(view, blockHash)).Marshal(),
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgProposal, Payload: p}}); err != nil {
		t.Fatalf("proposal view %d: %v", view, err)
	}
}

func e7aPrepareQC(t *testing.T, e *ConsensusEngine, setup *testSetup, view ViewNumber, blockHash types.Hash) {
	t.Helper()
	qc := buildPaperTestQC(t, setup, view, blockHash)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{
		Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: view, BlockHash: blockHash, QC: *qc},
	}}); err != nil {
		t.Fatalf("prepareQC view %d: %v", view, err)
	}
}

func e7aSendTimeout(t *testing.T, e *ConsensusEngine, out chan EngineOutput, view ViewNumber) {
	t.Helper()
	if err := timeoutNow(e); err != nil {
		t.Fatalf("timeout: %v", err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("expected one Timeout(%d) broadcast, got %d", view, n)
	}
}

// (a) Timeout(v) sent, then a valid proposal for v: no Round-1 vote. The
// timeout is on disk, and a journal failure withholds the Timeout itself.
func TestE7aNoPrepareVoteAfterTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, j := e7aEngine(t, setup, v)

	e7aSendTimeout(t, e, out, v)
	if st := j.load(t); st == nil || st.HighestTimeoutView != v {
		t.Fatalf("Timeout(%d) not journalled: %+v", v, st)
	}
	e7aPropose(t, e, setup, v, types.Hash{0xA1}, true)
	if vote := findVote(drainOutputs(out)); vote != nil {
		t.Fatalf("Round-1 vote in view %d after Timeout(%d)", vote.View, v)
	}
	if e.roundState.HasVotedInView(v) {
		t.Fatal("vote commitment recorded after the timeout")
	}

	// AM35 ordering: no durable record, no Timeout on the wire.
	e2, out2, j2 := e7aEngine(t, setup, v)
	j2.fail = context.DeadlineExceeded
	if err := timeoutNow(e2); err == nil {
		t.Fatal("timeout with a failing journal returned no error")
	}
	if n := countOutputs(drainOutputs(out2), OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatalf("Timeout sent although it could not be journalled (%d)", n)
	}
	// The in-memory mark still refuses votes (the safe direction).
	j2.fail = nil
	e7aPropose(t, e2, setup, v, types.Hash{0xA2}, true)
	if vote := findVote(drainOutputs(out2)); vote != nil {
		t.Fatal("voted in a view whose timeout journal write failed")
	}
}

// (b) Round-1 vote, then Timeout(v), then a PrepareQC for v: no CommitVote,
// and the repeat timeout does not re-send the Round-1 vote. A leader that
// timed out does not form or broadcast its PrepareQC (its self CommitVote).
func TestE7aNoCommitVoteAfterTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, j := e7aEngine(t, setup, v)
	block := types.Hash{0xB1}

	e7aPropose(t, e, setup, v, block, true)
	if findVote(drainOutputs(out)) == nil {
		t.Fatal("no Round-1 vote before the timeout")
	}
	e7aSendTimeout(t, e, out, v)
	e7aPrepareQC(t, e, setup, v, block)
	got := drainOutputs(out)
	if n := countOutputs(got, OutputSendToValidator, MsgCommitVote); n != 0 {
		t.Fatalf("CommitVote in view %d after Timeout(%d)", v, v)
	}
	if e.roundState.HasCommitVotedInView(v) || e.pendingCommitQC != nil {
		t.Fatal("commit commitment recorded or held after the timeout")
	}
	if st := j.load(t); st.LastCommitVotedView == v {
		t.Fatal("commit vote journalled after the timeout")
	}
	// Repeat timeout: the Timeout is re-broadcast, the vote is not re-sent.
	if err := timeoutNow(e); err != nil {
		t.Fatalf("repeat timeout: %v", err)
	}
	got = drainOutputs(out)
	if countOutputs(got, OutputBroadcast, MsgTimeout) != 1 || findVote(got) != nil {
		t.Fatalf("repeat timeout: want the Timeout and no vote re-send, got %+v", got)
	}

	// Leader side.
	lv := ViewNumber(2)
	leader := int(LeaderForView(lv, setup.vs))
	lout := make(chan EngineOutput, 256)
	le := NewConsensusEngine(ValidatorIndex(leader), setup.keys[leader], setup.vs, 1000, 10000, lout)
	e7aAdvance(t, le, lv)
	lb := types.Hash{0xB2}
	le.rememberImported(lb, types.Hash{})
	if err := le.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: lb}); err != nil {
		t.Fatalf("propose: %v", err)
	}
	if countOutputs(drainOutputs(lout), OutputBroadcast, MsgProposal) != 1 {
		t.Fatal("leader did not propose")
	}
	e7aSendTimeout(t, le, lout, lv)
	for i := 0; i < int(setup.vs.Len()); i++ {
		if i == leader {
			continue
		}
		vote := &Vote{View: lv, BlockHash: lb, Voter: ValidatorIndex(i),
			Signature: setup.keys[i].Sign(SigningMessage(lv, lb)).Marshal()}
		_ = le.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgVote, Payload: vote}})
	}
	if n := countOutputs(drainOutputs(lout), OutputBroadcast, MsgPrepareQC); n != 0 {
		t.Fatal("timed-out leader broadcast a PrepareQC with its self CommitVote")
	}
	if le.roundState.HasCommitVotedInView(lv) {
		t.Fatal("timed-out leader recorded a commit vote")
	}
}

// (c) A deferred vote pending when the Timeout fires is dropped: the Round-1
// vote waiting for the check / parent import, and a held CommitVote.
func TestE7aPendingVotesDroppedOnTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)

	// Round 1 pending on the deferred check.
	e, out, _ := e7aEngine(t, setup, v)
	block := types.Hash{0xC1}
	e7aPropose(t, e, setup, v, block, false)
	if findVote(drainOutputs(out)) != nil {
		t.Fatal("voted before the block was checked")
	}
	e7aSendTimeout(t, e, out, v)
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: block}); err != nil {
		t.Fatalf("checked: %v", err)
	}
	if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: block}); err != nil {
		t.Fatalf("imported: %v", err)
	}
	if vote := findVote(drainOutputs(out)); vote != nil {
		t.Fatal("pending deferred Round-1 vote cast after the timeout")
	}

	// Round 2 held on the two-phase import gate.
	e2, out2, _ := e7aEngine(t, setup, v)
	e2.SetTwoPhaseVote(true)
	block2 := types.Hash{0xC2}
	e7aPropose(t, e2, setup, v, block2, false)
	if err := e2.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: block2}); err != nil {
		t.Fatalf("checked: %v", err)
	}
	if findVote(drainOutputs(out2)) == nil {
		t.Fatal("two-phase follower did not cast its Round-1 vote")
	}
	e7aPrepareQC(t, e2, setup, v, block2)
	if e2.pendingCommitQC == nil {
		t.Fatal("CommitVote was not held on the import gate")
	}
	e7aSendTimeout(t, e2, out2, v)
	if e2.pendingCommitQC != nil {
		t.Fatal("held CommitVote not dropped by the timeout")
	}
	if err := e2.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: block2}); err != nil {
		t.Fatalf("imported: %v", err)
	}
	if n := countOutputs(drainOutputs(out2), OutputSendToValidator, MsgCommitVote); n != 0 {
		t.Fatal("held CommitVote cast after the timeout")
	}
}

// e7aService is validator 0 behind a Service over db, journalling through it.
func e7aService(t *testing.T, setup *testSetup, db *Service) (*Service, *ConsensusEngine, chan EngineOutput) {
	t.Helper()
	h := New(nil, nil)
	h.Authorize(setup.validators[0].Address, setup.keys[0])
	if err := h.InitEngine(setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &Service{engine: h, db: db.db, ctx: ctx}
	e := h.Engine()
	out := make(chan EngineOutput, 256)
	e.mu.Lock()
	e.outputCh = out
	e.mu.Unlock()
	e.SetVoteJournal(s)
	return s, e, out
}

// (d) Restart after Timeout(v): the journal reopens with the timeout, so no
// Round-1 vote and no CommitVote in v; a vote in v+1 is allowed.
func TestE7aRestartKeepsTimedOutView(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	base, _ := newTestServiceWithDB(t, setup)

	_, pre, preOut := e7aService(t, setup, base)
	e7aAdvance(t, pre, v)
	drainOutputs(preOut)
	e7aSendTimeout(t, pre, preOut, v)
	// Crash: nothing else runs.

	post, e, out := e7aService(t, setup, base)
	if err := post.recoverState(); err != nil {
		t.Fatalf("recoverState: %v", err)
	}
	if e.CurrentView() != v {
		t.Fatalf("recovered view %d, want %d", e.CurrentView(), v)
	}
	e.mu.Lock()
	htv := e.roundState.HighestTimeoutView()
	e.mu.Unlock()
	if htv != v {
		t.Fatalf("highest timeout view after restart = %d, want %d", htv, v)
	}
	block := types.Hash{0xD1}
	e7aPropose(t, e, setup, v, block, true)
	e7aPrepareQC(t, e, setup, v, block)
	got := drainOutputs(out)
	if findVote(got) != nil || countOutputs(got, OutputSendToValidator, MsgCommitVote) != 0 {
		t.Fatalf("restarted node voted in timed-out view %d: %+v", v, got)
	}

	// The refused PrepareQC still raised the lock (AM38 item 1, v1.3.1
	// G2(a)); the view v+1 proposal justifies with it.
	if lock := e.LockedQC(); lock.View != v || lock.BlockHash != block {
		t.Fatalf("lock after the refused PrepareQC: view %d, want %d", lock.View, v)
	}
	e7aAdvance(t, e, v+1)
	drainOutputs(out)
	next := types.Hash{0xD2}
	e7aProposeJustified(t, e, setup, v+1, next, true, buildPaperTestQC(t, setup, v, block).Clone())
	if vote := findVote(drainOutputs(out)); vote == nil || vote.View != v+1 {
		t.Fatalf("no Round-1 vote in view %d after the restart", v+1)
	}
	e7aPrepareQC(t, e, setup, v+1, next)
	if countOutputs(drainOutputs(out), OutputSendToValidator, MsgCommitVote) != 1 {
		t.Fatalf("no CommitVote in view %d after the restart", v+1)
	}
}

// (e) The normal path is unaffected: both votes in v without a timeout, then a
// timeout in a later view refuses only that view.
func TestE7aNormalPathUnaffected(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, j := e7aEngine(t, setup, v)
	block := types.Hash{0xE1}

	e7aPropose(t, e, setup, v, block, true)
	if findVote(drainOutputs(out)) == nil {
		t.Fatal("no Round-1 vote without a timeout")
	}
	e7aPrepareQC(t, e, setup, v, block)
	if countOutputs(drainOutputs(out), OutputSendToValidator, MsgCommitVote) != 1 {
		t.Fatal("no CommitVote without a timeout")
	}
	if st := j.load(t); st.HighestTimeoutView != 0 {
		t.Fatalf("timeout view journalled without a timeout: %d", st.HighestTimeoutView)
	}

	e7aAdvance(t, e, v+1)
	drainOutputs(out)
	e7aSendTimeout(t, e, out, v+1)
	if st := j.load(t); st.HighestTimeoutView != v+1 || st.LastVotedView != v || st.LastCommitVotedView != v {
		t.Fatalf("journal after the later timeout: %+v", st)
	}
	e7aProposeJustified(t, e, setup, v+1, types.Hash{0xE2}, true, buildPaperTestQC(t, setup, v, block).Clone())
	if findVote(drainOutputs(out)) != nil {
		t.Fatalf("voted in view %d after Timeout(%d)", v+1, v+1)
	}
}

// The record carries the timeout view, merges it monotonically, and reads a
// record written before the field existed as zero.
func TestE7aTimeoutViewPersistence(t *testing.T) {
	db := memdb.NewTestDB(t)
	j := &dbVoteJournal{db: db}
	st := &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), HighestTimeoutView: 9}
	if err := j.JournalVote(st); err != nil {
		t.Fatal(err)
	}
	lower := &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), HighestTimeoutView: 3}
	if err := j.JournalVote(lower); err != nil {
		t.Fatal(err)
	}
	if got := j.load(t); got.HighestTimeoutView != 9 {
		t.Fatalf("timeout view regressed to %d", got.HighestTimeoutView)
	}

	full := encodeStateForTest(t, st)
	old, err := decodeConsensusStateV2(full[:len(full)-17])
	if err != nil || old.HighestTimeoutView != 0 || old.View != 9 {
		t.Fatalf("pre-E7a record: %+v, %v", old, err)
	}
	if _, err := decodeConsensusStateV2(full[:len(full)-3]); err == nil {
		t.Fatal("a truncated timeout view must be reported")
	}
}

func encodeStateForTest(t *testing.T, st *ConsensusState) []byte {
	t.Helper()
	db := memdb.NewTestDB(t)
	var out []byte
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := SaveConsensusState(tx, st); err != nil {
			return err
		}
		v, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey)
		out = append([]byte(nil), v...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
