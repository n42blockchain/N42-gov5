// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// End-to-end restart recovery (AM48 1.5b / AM50 / review F3, R3): four
// member engines on a native chain with epochs of 10 views run real
// proposal, Round-1 vote, PrepareQC, CommitVote and Decide messages
// between them. Every member has its own Service over its own store, wired
// as the engine's vote journal and fed the engine's non-message outputs
// (view change, commit, epoch records) through Service.handleOutput, so
// every record on disk is one the production write paths wrote. A member
// is then stopped and restarted from its store through Service.recoverState
// and must come back with the lock, committed QC and vote commitments the
// messages produced, and keep consensus going with the others.
//
// The restore tests elsewhere (am50_*_test.go, restart_restore_test.go)
// hand-write the record with saveState. Where a state cannot be produced
// by the message flow at all (a lock or committed QC above the persisted
// view, the precondition of every AM48 1.5b check), the test below starts
// from the real record and applies the one edit that state needs, named
// at the edit; TestRestartE2ERecordInvariant pins that the message flow
// itself never writes it.

package hotstuff

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

const rsEpochLength = 10

// rsNode is one member: its store survives a restart, its engine and
// service do not.
type rsNode struct {
	idx    int
	db     kv.RwDB
	s      *Service
	e      *ConsensusEngine
	out    chan EngineOutput
	cancel context.CancelFunc
	alive  bool
	// signed holds the votes and commit votes this incarnation released,
	// as (kind, view, hash).
	signed []rsSigned
}

type rsSigned struct {
	kind ConsensusMsgType
	view ViewNumber
	hash types.Hash
}

type rsCommit struct {
	node int
	view ViewNumber
	hash types.Hash
}

// rsNet routes the engines' outputs to each other and to their services.
type rsNet struct {
	t       *testing.T
	setup   *testSetup
	nodes   []*rsNode
	commits []rsCommit
	// onRecord, when set, is called with every consensus record a node's
	// store holds after each routed output (the crash points).
	onRecord func(node int, st *ConsensusState)
	// deliverErrs counts ProcessEvent errors per message type (stale and
	// duplicate deliveries are expected; the tests assert progress).
	deliverErrs map[ConsensusMsgType]int
	// drop, when set, withholds a message from node to (a lost packet).
	drop func(from, to int, msg *ConsensusMsg) bool
	// sent keeps every broadcast message by type and view, for replays.
	sent map[rsMsgKey]ConsensusMsg
}

type rsMsgKey struct {
	typ  ConsensusMsgType
	view ViewNumber
}

func newRSNet(t *testing.T, n int) *rsNet {
	t.Helper()
	net := &rsNet{t: t, setup: newTestSetup(t, n), deliverErrs: map[ConsensusMsgType]int{}, sent: map[rsMsgKey]ConsensusMsg{}}
	for i := 0; i < n; i++ {
		node := &rsNode{idx: i, db: memdb.NewTestDB(t)}
		net.nodes = append(net.nodes, node)
		// A genesis fleet starts with --consensus.vote-floor 0 (AM43 rule
		// 7: the key never signed); without it a journal-less start abstains.
		if err := net.startWithFloor(i, new(uint64)); err != nil {
			t.Fatalf("node %d first start: %v", i, err)
		}
	}
	return net
}

// start builds a fresh engine and service for node i over its store and
// recovers through Service.recoverState, exactly as a process start does
// (am50Start, for every member).
func (n *rsNet) start(i int) error { return n.startWithFloor(i, nil) }

// startWithFloor is start with the operator vote floor knob set (nil: unset).
func (n *rsNet) startWithFloor(i int, floor *uint64) error {
	n.t.Helper()
	node := n.nodes[i]
	em := NewEpochManagerWithLength(n.setup.vs, rsEpochLength)
	out := make(chan EngineOutput, 4096)
	e := NewConsensusEngineWithEpochManager(ValidatorIndex(i), n.setup.keys[i], em, 1000, 10000, out)
	e.SetSelfAddress(n.setup.validators[i].Address)
	ctx, cancel := context.WithCancel(context.Background())
	n.t.Cleanup(cancel)
	s := &Service{engine: &HotStuff{engine: e, dataDir: n.t.TempDir()}, db: node.db, ctx: ctx, cancel: cancel}
	e.SetRestoreFailureSink(s.restoreFailureSink)
	if floor != nil {
		if err := s.SetOperatorVoteFloor(*floor); err != nil {
			return err
		}
	}
	err := s.recoverState()
	e.SetVoteJournal(s)
	node.s, node.e, node.out, node.cancel, node.signed = s, e, out, cancel, nil
	node.alive = err == nil
	return err
}

// stop models SIGKILL: the in-memory engine is dropped, nothing else is
// written; the store keeps what the journal and the service wrote.
func (n *rsNet) stop(i int) {
	node := n.nodes[i]
	node.alive = false
	node.cancel()
	drainOutputs(node.out)
}

func (n *rsNet) record(i int) *ConsensusState {
	n.t.Helper()
	return loadState(n.t, n.nodes[i].db)
}

// importBlock reports hash imported on every live member, built on the
// highest lock in the cluster (chaosHarness.markBlockImported).
func (n *rsNet) importBlock(hash types.Hash) {
	n.t.Helper()
	var parent QuorumCertificate
	for _, node := range n.nodes {
		if !node.alive {
			continue
		}
		if lq := node.e.LockedQC(); lq.View >= parent.View {
			parent = lq
		}
	}
	for _, node := range n.nodes {
		if !node.alive {
			continue
		}
		if err := node.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: hash, ParentHash: parent.BlockHash}); err != nil {
			n.t.Fatalf("node %d import %x: %v", node.idx, hash[:4], err)
		}
	}
}

// deliver hands one message to node j.
func (n *rsNet) deliver(j int, msg ConsensusMsg) {
	if err := n.nodes[j].e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg}); err != nil {
		n.deliverErrs[msg.Type]++
	}
}

// route sends a message output to its peers and every other output to the
// node's own service, then reports the records (crash points).
func (n *rsNet) route(i int, o EngineOutput) {
	node := n.nodes[i]
	if o.Message != nil && (o.Type == OutputBroadcast || o.Type == OutputSendToValidator) {
		n.noteSigned(node, o.Message)
	}
	switch o.Type {
	case OutputBroadcast:
		if v, ok := rsMsgView(o.Message); ok {
			n.sent[rsMsgKey{o.Message.Type, v}] = *o.Message
		}
		for j, peer := range n.nodes {
			if j != i && peer.alive && (n.drop == nil || !n.drop(i, j, o.Message)) {
				n.deliver(j, *o.Message)
			}
		}
	case OutputSendToValidator:
		j := int(o.Target)
		if j < len(n.nodes) && n.nodes[j].alive && (j == i || n.drop == nil || !n.drop(i, j, o.Message)) {
			n.deliver(j, *o.Message)
		}
	case OutputBlockCommitted:
		n.commits = append(n.commits, rsCommit{node: i, view: o.View, hash: o.Hash})
		node.s.handleOutput(o, time.Now())
	case OutputViewChanged, OutputEpochTransition, OutputEpochStaged:
		node.s.handleOutput(o, time.Now())
	}
	if n.onRecord != nil {
		for k, other := range n.nodes {
			if st := loadState(n.t, other.db); st != nil {
				n.onRecord(k, st)
			}
		}
	}
}

// rsMsgView is the view a broadcast message is for.
func rsMsgView(msg *ConsensusMsg) (ViewNumber, bool) {
	switch p := msg.Payload.(type) {
	case *Proposal:
		return p.View, true
	case *PrepareQCMsg:
		return p.View, true
	case *Decide:
		return p.View, true
	}
	return 0, false
}

func (n *rsNet) noteSigned(node *rsNode, msg *ConsensusMsg) {
	switch p := msg.Payload.(type) {
	case *Vote:
		if p.Voter == ValidatorIndex(node.idx) {
			node.signed = append(node.signed, rsSigned{kind: msg.Type, view: p.View, hash: p.BlockHash})
		}
	case *CommitVote:
		if p.Voter == ValidatorIndex(node.idx) {
			node.signed = append(node.signed, rsSigned{kind: msg.Type, view: p.View, hash: p.BlockHash})
		}
	}
}

// pump routes every output until all channels are empty.
func (n *rsNet) pump() {
	for progress := true; progress; {
		progress = false
		for i, node := range n.nodes {
			if !node.alive {
				drainOutputs(node.out)
				continue
			}
			for _, o := range drainOutputs(node.out) {
				progress = true
				n.route(i, o)
			}
		}
	}
}

// round runs view's leader through a block: import, propose, then routes
// messages until quiet. The leader must be alive.
func (n *rsNet) round(view ViewNumber) types.Hash {
	n.t.Helper()
	hash := blockHashForView(view)
	leader := int(LeaderForView(view, n.setup.vs))
	if !n.nodes[leader].alive {
		n.t.Fatalf("view %d: leader %d is down", view, leader)
	}
	if got := n.nodes[leader].e.CurrentView(); got != view {
		n.t.Fatalf("view %d: leader %d is at view %d;%s commits=%v errs=%v", view, leader, got, n.views(), n.commits, n.deliverErrs)
	}
	n.importBlock(hash)
	if err := n.nodes[leader].e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: hash}); err != nil {
		n.t.Fatalf("view %d: leader %d block ready: %v", view, leader, err)
	}
	n.pump()
	return hash
}

// timeoutRound fires every live member's timer in its current view and
// routes the Timeouts and the NewView (chaosHarness.runTimeoutViewChange).
func (n *rsNet) timeoutRound() {
	n.t.Helper()
	for _, node := range n.nodes {
		if node.alive {
			if err := timeoutNow(node.e); err != nil {
				n.t.Fatalf("node %d timeout: %v", node.idx, err)
			}
		}
	}
	n.pump()
}

func (n *rsNet) committedBy(node int, view ViewNumber) (types.Hash, bool) {
	for _, c := range n.commits {
		if c.node == node && c.view == view {
			return c.hash, true
		}
	}
	return types.Hash{}, false
}

// leaderOf returns the first view >= from led by idx.
func (n *rsNet) leaderOf(idx int, from ViewNumber) ViewNumber {
	for v := from; ; v++ {
		if int(LeaderForView(v, n.setup.vs)) == idx {
			return v
		}
	}
}

func (n *rsNet) views() string {
	s := ""
	for _, node := range n.nodes {
		s += fmt.Sprintf(" n%d=%d(alive=%v)", node.idx, node.e.CurrentView(), node.alive)
	}
	return s
}

// rsVoteState is the in-memory vote commitments and timeout watermark.
type rsVoteState struct {
	voted, commitVoted, timeout ViewNumber
	votedHash, commitHash       types.Hash
}

func rsVotes(e *ConsensusEngine) rsVoteState {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, vh, cv, ch := e.roundState.VoteCommitments()
	return rsVoteState{voted: v, votedHash: vh, commitVoted: cv, commitHash: ch, timeout: e.roundState.HighestTimeoutView()}
}

// ---------------------------------------------------------------------------
// Invariant: what the message flow writes
// ---------------------------------------------------------------------------

// TestRestartE2ERecordInvariant runs rounds, a timeout, an epoch boundary
// and a restart, and checks every record any member's store holds after
// every routed output (every crash point): the lock is never above the
// persisted view, the committed QC is below it, and no AM50 or failed
// mark is written. Every AM48 1.5b check in planRestartLocked is gated on
// L.view > V or C.view > V (or on a mark), so a node whose records all come
// from this binary's message flow never reaches them; the restore tests
// that exercise them start from hand-written records.
func TestRestartE2ERecordInvariant(t *testing.T) {
	net := newRSNet(t, 4)
	crashPoints := 0
	var maxTimeout ViewNumber
	net.onRecord = func(node int, st *ConsensusState) {
		crashPoints++
		maxTimeout = max(maxTimeout, st.HighestTimeoutView)
		if st.LockedQC.View > st.View {
			t.Fatalf("node %d record: lock view %d above persisted view %d", node, st.LockedQC.View, st.View)
		}
		if st.LastCommittedQC.View != 0 && st.LastCommittedQC.View >= st.View {
			t.Fatalf("node %d record: committed QC view %d not below persisted view %d", node, st.LastCommittedQC.View, st.View)
		}
		if st.UnverifiedLockView != 0 || st.UnverifiedCommitView != 0 || st.FailedCommitView != 0 {
			t.Fatalf("node %d record carries a restore mark: %+v", node, st)
		}
	}
	for v := ViewNumber(1); v <= 8; v++ {
		net.round(v)
	}
	net.timeoutRound() // view 9 without a block
	for v := ViewNumber(10); v <= 14; v++ {
		net.round(v) // crosses the epoch boundary at view 11
	}
	victim := int(LeaderForView(15, net.setup.vs)+1) % 4
	net.stop(victim)
	if err := net.start(victim); err != nil {
		t.Fatalf("restart: %v", err)
	}
	for v := ViewNumber(15); v <= 23; v++ {
		net.round(v)
	}
	if crashPoints == 0 {
		t.Fatal("no record observed")
	}
	if maxTimeout < 9 {
		t.Fatalf("no record holds the view-9 Timeout (highest %d)", maxTimeout)
	}
	if _, ok := net.committedBy(0, 9); ok {
		t.Fatal("view 9 committed: the timeout round did not run")
	}
	for v := ViewNumber(15); v <= 23; v++ {
		if _, ok := net.committedBy(victim, v); !ok {
			t.Fatalf("restarted node %d did not commit view %d", victim, v)
		}
	}
	net.sameCommits(victim)
	t.Logf("checked %d records (crash points) across 4 stores;%s", crashPoints, net.views())
}

// ---------------------------------------------------------------------------
// Helpers for the restart scenarios
// ---------------------------------------------------------------------------

// rsVictim is the member the scenarios crash: a follower in view 6 that
// leads view 9 (LeaderForView is view mod 4).
const rsVictim = 1

func (n *rsNet) prepareQC(view ViewNumber) QuorumCertificate {
	n.t.Helper()
	m, ok := n.sent[rsMsgKey{MsgPrepareQC, view}]
	if !ok {
		n.t.Fatalf("no PrepareQC broadcast for view %d", view)
	}
	return m.Payload.(*PrepareQCMsg).QC
}

func (n *rsNet) decide(view ViewNumber) *Decide {
	n.t.Helper()
	m, ok := n.sent[rsMsgKey{MsgDecide, view}]
	if !ok {
		n.t.Fatalf("no Decide broadcast for view %d", view)
	}
	return m.Payload.(*Decide)
}

// signedAtOrBelow returns the first vote or commit vote node released at or
// below view since its last start.
func (n *rsNet) signedAtOrBelow(node int, view ViewNumber) (rsSigned, bool) {
	for _, s := range n.nodes[node].signed {
		if s.view <= view {
			return s, true
		}
	}
	return rsSigned{}, false
}

// catchUp runs the cluster's next views until node has committed a block
// above view, at most limit rounds (a round whose leader is down times
// out). It returns the view node committed.
func (n *rsNet) catchUp(node int, above ViewNumber, limit int) ViewNumber {
	n.t.Helper()
	for i := 0; i < limit; i++ {
		v := ViewNumber(0)
		for _, m := range n.nodes {
			if m.alive && m.e.CurrentView() > v {
				v = m.e.CurrentView()
			}
		}
		if leader := int(LeaderForView(v, n.setup.vs)); n.nodes[leader].alive && n.nodes[leader].e.CurrentView() == v {
			n.round(v)
		} else {
			n.timeoutRound()
		}
		for _, c := range n.commits {
			if c.node == node && c.view > above {
				return c.view
			}
		}
	}
	n.t.Fatalf("node %d committed nothing above view %d in %d rounds;%s", node, above, limit, n.views())
	return 0
}

// sameCommits fails unless node committed every view it committed with the
// hash the other members committed.
func (n *rsNet) sameCommits(node int) {
	n.t.Helper()
	for _, c := range n.commits {
		if c.node != node {
			continue
		}
		for _, o := range n.commits {
			if o.node != node && o.view == c.view && o.hash != c.hash {
				n.t.Fatalf("view %d: node %d committed %x, node %d %x", c.view, node, c.hash[:4], o.node, o.hash[:4])
			}
		}
	}
}

func rsSameQC(a, b QuorumCertificate) bool { return sameQC(&a, &b) }

// rsWriteRecord replaces the record in db as is: no monotonic merge (the
// reset tools' path, used here only for the edits that the message flow
// cannot produce).
func rsWriteRecord(t *testing.T, db kv.RwDB, st *ConsensusState) {
	t.Helper()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error { return writeConsensusState(tx, st) }); err != nil {
		t.Fatal(err)
	}
}

// rsDamage returns qc with its aggregate signature damaged on disk.
func rsDamage(qc QuorumCertificate) QuorumCertificate {
	c := qc.Clone()
	c.AggregateSignature[len(c.AggregateSignature)-1] ^= 0x01
	return c
}

func rsInstalled(e *ConsensusEngine) (lock, committed QuorumCertificate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.roundState.LockedQC().Clone(), e.roundState.LastCommittedQC().Clone()
}

// ---------------------------------------------------------------------------
// 1. Normal recovery
// ---------------------------------------------------------------------------

// TestRestartE2ENormalRecovery: the victim casts its Round-1 vote and its
// CommitVote in view 6 and is killed before the Decide reaches it. It
// restarts from its own store with the PrepareQC(6) lock, CommitQC(5) and
// both view-6 vote commitments the messages produced; a replay of the
// view-6 proposal and PrepareQC gets no second signature from it (the
// floor); the late Decide commits view 6; it catches up with the cluster,
// leads a view, and a second kill right after a commit restores that
// commit.
func TestRestartE2ENormalRecovery(t *testing.T) {
	net := newRSNet(t, 4)
	for v := ViewNumber(1); v <= 5; v++ {
		net.round(v)
	}
	net.drop = func(_, to int, msg *ConsensusMsg) bool { return to == rsVictim && msg.Type == MsgDecide }
	h6 := net.round(6)
	net.drop = nil

	e := net.nodes[rsVictim].e
	pqc6 := net.prepareQC(6)
	lock, committed, votes := e.LockedQC(), e.LastCommittedQC(), rsVotes(e)
	if e.CurrentView() != 6 || !rsSameQC(lock, pqc6) || committed.View != 5 ||
		votes.voted != 6 || votes.votedHash != h6 || votes.commitVoted != 6 || votes.commitHash != h6 {
		t.Fatalf("crash point not reached: view %d lock %d committed %d votes %+v", e.CurrentView(), lock.View, committed.View, votes)
	}
	if _, ok := net.committedBy(rsVictim, 5); !ok {
		t.Fatal("victim did not commit view 5")
	}
	rec := net.record(rsVictim)
	if rec.View != 6 || !rsSameQC(rec.LockedQC, pqc6) || !rsSameQC(rec.LastCommittedQC, committed) ||
		rec.LastVotedView != 6 || rec.LastVotedHash != h6 || rec.LastCommitVotedView != 6 || rec.LastCommitVotedHash != h6 {
		t.Fatalf("journal at the crash point: V %d L %d C %d lvv %d lcvv %d", rec.View, rec.LockedQC.View,
			rec.LastCommittedQC.View, rec.LastVotedView, rec.LastCommitVotedView)
	}

	net.stop(rsVictim)
	net.round(7) // three members are a quorum
	repaired, fallback := metricAM48Repaired.Get(), metricAM48CommitFallback.Get()
	if err := net.start(rsVictim); err != nil {
		t.Fatalf("restart refused: %v", err)
	}
	e = net.nodes[rsVictim].e
	restartAssert(t, e, 6, pqc6, committed, 0)
	if l, c := e.RestoreMarks(); l || c {
		t.Fatalf("restore marks after a clean restart: lock %v committed %v", l, c)
	}
	if got := rsVotes(e); got != votes {
		t.Fatalf("vote commitments %+v, want %+v", got, votes)
	}
	if floor, pending := e.VoteFloor(); floor != 0 || pending {
		t.Fatalf("vote floor %d pending %v, want the journalled 0", floor, pending)
	}
	if r := e.RestoreProductionRefused(); r != "" {
		t.Fatalf("production refused after a clean restart: %s", r)
	}
	if metricAM48Repaired.Get() != repaired || metricAM48CommitFallback.Get() != fallback {
		t.Fatal("a clean restart took the AM48 1.5b repair path")
	}
	if got := net.record(rsVictim); got.View != 6 || got.UnverifiedLockView != 0 || got.FailedCommitView != 0 {
		t.Fatalf("restart rewrote the record: %+v", got)
	}

	// The floor: the view-6 proposal and PrepareQC, replayed, get nothing
	// signed again.
	net.deliver(rsVictim, net.sent[rsMsgKey{MsgProposal, 6}])
	net.deliver(rsVictim, net.sent[rsMsgKey{MsgPrepareQC, 6}])
	net.pump()
	if s, ok := net.signedAtOrBelow(rsVictim, 6); ok {
		t.Fatalf("restarted victim signed %v again at view %d", s.kind, s.view)
	}

	// The late Decide(6) commits the block the others committed.
	net.deliver(rsVictim, net.sent[rsMsgKey{MsgDecide, 6}])
	net.pump()
	if h, ok := net.committedBy(rsVictim, 6); !ok || h != h6 {
		t.Fatalf("late Decide(6) not committed: %v %x", ok, h[:4])
	}

	// Rejoin: the victim follows the cluster and leads a view.
	led := net.leaderOf(rsVictim, 8)
	for net.nodes[rsVictim].e.CurrentView() < led || net.nodes[0].e.CurrentView() < led {
		net.catchUp(rsVictim, net.nodes[0].e.CurrentView()-1, 8)
	}
	if got := net.nodes[rsVictim].e.CurrentView(); got != led {
		t.Fatalf("victim at view %d, cluster at %d;%s", got, led, net.views())
	}
	hl := net.round(led) // the restarted node proposes
	if h, ok := net.committedBy(0, led); !ok || h != hl {
		t.Fatalf("the victim's own view %d was not committed by the cluster", led)
	}
	if s, ok := net.signedAtOrBelow(rsVictim, 6); ok {
		t.Fatalf("restarted victim signed %v at view %d, at or below its pre-crash votes", s.kind, s.view)
	}
	net.round(led + 1) // and votes as a follower again
	net.sameCommits(rsVictim)
	if _, ok := net.committedBy(rsVictim, led+1); !ok {
		t.Fatalf("victim did not commit view %d", led+1)
	}
	if len(net.nodes[rsVictim].signed) == 0 {
		t.Fatal("restarted victim signed nothing while rejoining")
	}
	t.Logf("victim rejoined and led view %d; signed %d votes since the restart;%s", led, len(net.nodes[rsVictim].signed), net.views())

	// Second kill right after a commit.
	led++
	cqc := net.decide(led).CommitQC
	lock2, _ := rsInstalled(net.nodes[rsVictim].e)
	votes2 := rsVotes(net.nodes[rsVictim].e)
	net.stop(rsVictim)
	if err := net.start(rsVictim); err != nil {
		t.Fatalf("second restart refused: %v", err)
	}
	restartAssert(t, net.nodes[rsVictim].e, led+1, lock2, cqc, 0)
	if got := rsVotes(net.nodes[rsVictim].e); got != votes2 {
		t.Fatalf("vote commitments after the second restart %+v, want %+v", got, votes2)
	}
	net.catchUp(rsVictim, led, 8)
	net.sameCommits(rsVictim)
}

// ---------------------------------------------------------------------------
// 2. A committed QC that fails its check at restart (review F3)
// ---------------------------------------------------------------------------

// rsFailedSetup runs views 1..5 and a view-6 round in which the victim
// misses the PrepareQC but gets the Decide, so it commits CommitQC(6)
// without commit-voting (its lock is raised to that same QC). It is killed
// right after. The record the flow wrote (V = 7, L = C = CommitQC(6)) is
// then edited the one way the message flow never produces (see
// TestRestartE2ERecordInvariant): V is set below C, the order a pin binary
// writes (AM48 1.5b), and C's aggregate signature is damaged on disk. The
// victim restarts from it while the cluster has moved to view 8.
func rsFailedSetup(t *testing.T, rounds ViewNumber) (net *rsNet, real *ConsensusState, cview ViewNumber) {
	t.Helper()
	net = newRSNet(t, 4)
	for v := ViewNumber(1); v < rounds; v++ {
		net.round(v)
	}
	cview = rounds
	net.drop = func(_, to int, msg *ConsensusMsg) bool { return to == rsVictim && msg.Type == MsgPrepareQC }
	net.round(cview)
	net.drop = nil
	net.stop(rsVictim)

	real = net.record(rsVictim)
	c := net.decide(cview).CommitQC
	if real.View != cview+1 || !rsSameQC(real.LastCommittedQC, c) || !rsSameQC(real.LockedQC, c) ||
		real.LastVotedView != cview || real.LastCommitVotedView != cview-1 {
		t.Fatalf("crash point not reached: V %d L %d C %d lvv %d lcvv %d", real.View, real.LockedQC.View,
			real.LastCommittedQC.View, real.LastVotedView, real.LastCommitVotedView)
	}
	edited := *real
	edited.View = cview - 1
	edited.LastCommittedQC = rsDamage(real.LastCommittedQC)
	rsWriteRecord(t, net.nodes[rsVictim].db, &edited)

	net.round(cview + 1) // the cluster goes on without the victim
	return net, real, cview
}

// TestRestartE2EFailedCommittedQC: the damaged C above V fails its check
// against the exact (genesis-epoch) set. The start goes on (no C refusal in
// gov5), the verified lock sets the view to L.view + 1, C is not installed
// (genesis instead) and the kind-3 mark is journalled with it. The real
// Decide for C's view, delivered late, is stale and changes nothing. The
// victim rejoins on the cluster's messages; the first real Decide it
// commits installs a valid C at a higher view, the record merge drops the
// damaged C and its mark, and a second restart is clean.
func TestRestartE2EFailedCommittedQC(t *testing.T) {
	fallback, repaired := metricAM48CommitFallback.Get(), metricAM48Repaired.Get()
	net, real, cview := rsFailedSetup(t, 6)
	if err := net.start(rsVictim); err != nil {
		t.Fatalf("start refused by a failed C (gov5 has no C refusal): %v", err)
	}
	e := net.nodes[rsVictim].e
	restartAssert(t, e, cview+1, real.LockedQC, GenesisQC(), 0)
	if metricAM48CommitFallback.Get() != fallback+1 || metricAM48Repaired.Get() != repaired+1 {
		t.Fatal("fallback / repair counters not raised")
	}
	if l, c := e.RestoreMarks(); l || c {
		t.Fatalf("AM50 marks set for a checked lock and a failed C: lock %v committed %v", l, c)
	}
	rec := net.record(rsVictim)
	if rec.View != cview+1 || rec.FailedCommitView != cview || rec.FailedCommitHash != real.LastCommittedQC.BlockHash ||
		rsSameQC(rec.LastCommittedQC, real.LastCommittedQC) || rec.ConsecutiveTimeouts != 0 {
		t.Fatalf("restart entry and failed mark not journalled with the damaged C: V %d failed %d", rec.View, rec.FailedCommitView)
	}
	if !rec.CommittedQCMarked() {
		t.Fatal("record's C not reported marked (commit_qc/1 would serve it)")
	}
	// A failed C does not refuse production (only AM50 marks and the latch do).
	if r := e.RestoreProductionRefused(); r != "" {
		t.Fatalf("production refused: %s", r)
	}

	// The real Decide(cview), arriving late, is stale: nothing is
	// installed and the mark stays. No message path installs a commit QC
	// for a view this node has left (Commit runs only for the current view).
	net.deliver(rsVictim, net.sent[rsMsgKey{MsgDecide, cview}])
	net.pump()
	if _, c := rsInstalled(e); c.View != 0 {
		t.Fatalf("late Decide(%d) installed a committed QC at view %d", cview, c.View)
	}
	if got := net.record(rsVictim); got.FailedCommitView != cview {
		t.Fatal("failed mark dropped by a stale Decide")
	}

	// Rejoin: a real commit at a higher view replaces the failed C.
	w := net.catchUp(rsVictim, cview, 8)
	_, c := rsInstalled(e)
	if c.View != w || !rsSameQC(c, net.decide(w).CommitQC) {
		t.Fatalf("installed C view %d, want the real CommitQC(%d)", c.View, w)
	}
	rec = net.record(rsVictim)
	if rec.LastCommittedQC.View != w || rec.FailedCommitView != 0 || rec.CommittedQCMarked() {
		t.Fatalf("record after the commit: C %d failed mark %d", rec.LastCommittedQC.View, rec.FailedCommitView)
	}
	net.sameCommits(rsVictim)

	net.stop(rsVictim)
	if err := net.start(rsVictim); err != nil {
		t.Fatalf("second restart refused: %v", err)
	}
	if _, c := rsInstalled(net.nodes[rsVictim].e); c.View != w {
		t.Fatalf("second restart installed C at view %d, want %d", c.View, w)
	}
	if l, c := net.nodes[rsVictim].e.RestoreMarks(); l || c {
		t.Fatal("marks after the second restart")
	}
	net.catchUp(rsVictim, w, 8)
	net.sameCommits(rsVictim)
}

// ---------------------------------------------------------------------------
// 3. A valid certificate replaces the failed one at the same view
// ---------------------------------------------------------------------------

// TestRestartE2EFailedCommitReplacedSameView: after the failed-C restart of
// rsFailedSetup the victim holds the kind-3 mark on the damaged CommitQC(6)
// at view 7. At runtime no valid CommitQC(6) can reach the round state any
// more (the test above: the late Decide is stale). The same-view
// replacement therefore happens only in the record merge: here the
// victim's own pre-edit record, journalled by the message flow and holding
// the valid CommitQC(6) (the copy an independent vote store keeps when
// only chaindata's copy is damaged), is merged over the marked record,
// as openVoteStore does at start. The valid C wins, the mark is retired,
// the R3-2 counter counts it, and the next start installs CommitQC(6) and
// rejoins.
func TestRestartE2EFailedCommitReplacedSameView(t *testing.T) {
	net, real, cview := rsFailedSetup(t, 6)
	if err := net.start(rsVictim); err != nil {
		t.Fatal(err)
	}
	marked := net.record(rsVictim)
	if marked.FailedCommitView != cview {
		t.Fatalf("no failed mark to replace: %+v", marked)
	}
	net.stop(rsVictim)

	before := metricFailedCommitReplaced.Get()
	saveState(t, net.nodes[rsVictim].db, real)
	rec := net.record(rsVictim)
	if !rsSameQC(rec.LastCommittedQC, net.decide(cview).CommitQC) || rec.FailedCommitView != 0 || rec.CommittedQCMarked() {
		t.Fatalf("valid same-view C did not replace the failed one: C %d failed %d", rec.LastCommittedQC.View, rec.FailedCommitView)
	}
	if got := metricFailedCommitReplaced.Get(); got != before+1 {
		t.Fatalf("same-view replacement counter %d, want %d", got, before+1)
	}
	if rec.View != cview+1 || !rsSameQC(rec.LockedQC, real.LockedQC) {
		t.Fatalf("merge lowered the record: V %d L %d", rec.View, rec.LockedQC.View)
	}

	if err := net.start(rsVictim); err != nil {
		t.Fatalf("restart after the replacement refused: %v", err)
	}
	e := net.nodes[rsVictim].e
	restartAssert(t, e, cview+1, real.LockedQC, net.decide(cview).CommitQC, 0)
	if l, c := e.RestoreMarks(); l || c {
		t.Fatal("marks after the replacement")
	}
	w := net.catchUp(rsVictim, cview, 8)
	if _, c := rsInstalled(e); c.View != w {
		t.Fatalf("victim's C at view %d after committing %d", c.View, w)
	}
	net.sameCommits(rsVictim)
}

// ---------------------------------------------------------------------------
// 4. Findings pinned as current behaviour
// ---------------------------------------------------------------------------

// TestRestartE2EDamagedCommittedQCAtOrBelowViewFailsLikeAboveView: a C at
// or below the persisted view (every C the message flow writes) is checked
// at restart when its set is known exactly (review finding C). A damaged
// one takes the failed-C path of TestRestartE2EFailedCommittedQC: the start
// goes on at the persisted view, C is not installed (genesis instead), the
// fallback counter is raised, the kind-3 mark is journalled with the
// damaged C, the record reports it marked (commit_qc/1 does not serve it)
// and production is not refused. The cluster's next commit replaces it.
func TestRestartE2EDamagedCommittedQCAtOrBelowViewFailsLikeAboveView(t *testing.T) {
	net := newRSNet(t, 4)
	for v := ViewNumber(1); v <= 6; v++ {
		net.round(v)
	}
	net.stop(rsVictim)
	real := net.record(rsVictim)
	if real.LastCommittedQC.View != 6 || real.View != 7 {
		t.Fatalf("record V %d C %d", real.View, real.LastCommittedQC.View)
	}
	edited := *real
	edited.LastCommittedQC = rsDamage(real.LastCommittedQC)
	rsWriteRecord(t, net.nodes[rsVictim].db, &edited)

	fallback, repaired := metricAM48CommitFallback.Get(), metricAM48Repaired.Get()
	if err := net.start(rsVictim); err != nil {
		t.Fatalf("start refused by a failed C (gov5 has no C refusal): %v", err)
	}
	e := net.nodes[rsVictim].e
	restartAssert(t, e, real.View, real.LockedQC, GenesisQC(), 0)
	if metricAM48CommitFallback.Get() != fallback+1 {
		t.Fatal("fallback counter not raised")
	}
	if metricAM48Repaired.Get() != repaired {
		t.Fatal("repair counter raised: neither L nor C sets the view")
	}
	if l, m := e.RestoreMarks(); l || m {
		t.Fatalf("AM50 marks set: lock %v committed %v", l, m)
	}
	rec := net.record(rsVictim)
	if rec.View != real.View || rec.FailedCommitView != 6 || rec.FailedCommitHash != real.LastCommittedQC.BlockHash ||
		!rsSameQC(rec.LastCommittedQC, edited.LastCommittedQC) {
		t.Fatalf("failed mark not journalled with the damaged C: V %d failed %d", rec.View, rec.FailedCommitView)
	}
	if !rec.CommittedQCMarked() {
		t.Fatal("record's C not reported marked (commit_qc/1 would serve it)")
	}
	if r := e.RestoreProductionRefused(); r != "" {
		t.Fatalf("production refused: %s", r)
	}
	// The cluster's next commit replaces it and retires the mark.
	w := net.catchUp(rsVictim, 6, 8)
	if _, c := rsInstalled(e); c.View != w {
		t.Fatalf("C view %d after committing %d", c.View, w)
	}
	if rec := net.record(rsVictim); rec.FailedCommitView != 0 || rec.CommittedQCMarked() {
		t.Fatalf("failed mark kept after the commit: %d", rec.FailedCommitView)
	}
	net.sameCommits(rsVictim)
}

// TestRestartE2ELaterEpochMarksInsteadOfFailing: the same edit as
// rsFailedSetup in epoch 1 (views 11..20). With no reconfiguration the
// genesis set is carried into epoch 1 and is not exact there (AM50-1c (i)),
// so neither the lock nor the damaged C can be checked: both are kept and
// marked unverified (kind 1 and kind 2), never classified failed, and
// production is refused. Real messages from the cluster then supersede
// both marks with higher QCs and the victim produces again; the damaged C
// is never checked.
func TestRestartE2ELaterEpochMarksInsteadOfFailing(t *testing.T) {
	marked, failedBefore := metricAM50Marked.Get(), metricAM48CommitFallback.Get()
	net, real, cview := rsFailedSetup(t, 14)
	if err := net.start(rsVictim); err != nil {
		t.Fatalf("start refused: %v", err)
	}
	e := net.nodes[rsVictim].e
	lock, committed := rsInstalled(e)
	if e.CurrentView() != cview+1 || !rsSameQC(lock, real.LockedQC) || committed.View != cview {
		t.Fatalf("view %d lock %d C %d", e.CurrentView(), lock.View, committed.View)
	}
	l, c := e.RestoreMarks()
	if !l || !c {
		t.Fatalf("marks lock %v committed %v, want both (set not exact in epoch 1)", l, c)
	}
	if metricAM50Marked.Get() != marked+2 || metricAM48CommitFallback.Get() != failedBefore {
		t.Fatal("counters: want two AM50 marks and no failed C")
	}
	if r := e.RestoreProductionRefused(); r != "am50_unverified_lock" {
		t.Fatalf("production refusal %q", r)
	}
	rec := net.record(rsVictim)
	if rec.UnverifiedLockView != cview || rec.UnverifiedCommitView != cview || rec.FailedCommitView != 0 {
		t.Fatalf("marks not journalled: %+v", rec)
	}

	w := net.catchUp(rsVictim, cview, 8)
	if l, c := e.RestoreMarks(); l || c {
		t.Fatalf("marks not superseded after commit %d: lock %v committed %v", w, l, c)
	}
	if r := e.RestoreProductionRefused(); r != "" {
		t.Fatalf("production still refused: %s", r)
	}
	if rec := net.record(rsVictim); rec.UnverifiedLockView != 0 || rec.UnverifiedCommitView != 0 || rec.LastCommittedQC.View != w {
		t.Fatalf("record after supersession: %+v", rec)
	}
	net.sameCommits(rsVictim)
}
