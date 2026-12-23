// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// AM48 5a / 5a': an honest node casts its votes, both phases together, in
// increasing view order across restarts, and its vote watermarks never
// decrease. The sign and merge rows come from the shared draft table
// testdata/am48_vote_order_draft.json (pinned by sha256, decoded strictly);
// each sign row runs through the real engine and Service journal: a record
// with the row's persisted view and watermarks is written to the stores
// (chaindata only, or chaindata plus the separate vote store), a fresh node
// restarts from them, and the row's incoming message is delivered. The
// restart rows assert the 5b start view, which is AM48 work and held.

package hotstuff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

const (
	am48VectorFile   = "testdata/am48_vote_order_draft.json"
	am48VectorSHA256 = "a1138061a7e40e8f180648d56ee699747af4dfce9c5448aaaad4bf243b7f761b"
	am48HeldReason   = "5b, AM48 held"
)

// --- table schema (strict: unknown keys fail the decode) ---

type am48Watermarks struct {
	LastVotedView       *uint64 `json:"last_voted_view"`
	LastCommitVotedView *uint64 `json:"last_commit_voted_view"`
	TimeoutView         *uint64 `json:"timeout_view"`
}

type am48SignRow struct {
	Name       string         `json:"name"`
	Watermarks am48Watermarks `json:"watermarks"`
	NodeView   *uint64        `json:"node_view"`
	Incoming   struct {
		Kind string  `json:"kind"`
		View *uint64 `json:"view"`
	} `json:"incoming"`
	Signs *bool  `json:"signs"`
	Note  string `json:"note"`
}

type am48RestartRow struct {
	Name              string          `json:"name"`
	PersistedView     *uint64         `json:"persisted_view"`
	LockView          *uint64         `json:"lock_view"`
	CommittedView     *uint64         `json:"committed_view"`
	EntryView         *uint64         `json:"entry_view"`
	Watermarks        am48Watermarks  `json:"watermarks"`
	LockVerifies      *bool           `json:"lock_verifies"`
	CommittedVerifies *bool           `json:"committed_verifies"`
	RestartView       json.RawMessage `json:"restart_view"`
	Note              string          `json:"note"`
}

type am48MergeSide struct {
	LastVotedView       *uint64 `json:"last_voted_view"`
	LastCommitVotedView *uint64 `json:"last_commit_voted_view"`
	TimeoutView         *uint64 `json:"timeout_view"`
	PersistedView       *uint64 `json:"persisted_view"`
	EntryView           *uint64 `json:"entry_view"`
}

type am48MergeRow struct {
	Name   string        `json:"name"`
	A      am48MergeSide `json:"a"`
	B      am48MergeSide `json:"b"`
	Result am48MergeSide `json:"result"`
	Note   string        `json:"note"`
}

type am48Table struct {
	Amendment   string           `json:"amendment"`
	Status      string           `json:"status"`
	Abstract    string           `json:"abstract"`
	SignRows    []am48SignRow    `json:"sign_rows"`
	RestartRows []am48RestartRow `json:"restart_rows"`
	MergeRows   []am48MergeRow   `json:"merge_rows"`
	Readme      []string         `json:"readme"`
}

func am48LoadTable(t *testing.T) *am48Table {
	t.Helper()
	raw, err := os.ReadFile(am48VectorFile)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != am48VectorSHA256 {
		t.Fatalf("%s sha256 = %x, pinned %s", am48VectorFile, sum, am48VectorSHA256)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var tab am48Table
	if err := dec.Decode(&tab); err != nil {
		t.Fatalf("strict decode: %v", err)
	}
	if dec.More() {
		t.Fatal("trailing data after the table")
	}
	if len(tab.SignRows) != 16 || len(tab.RestartRows) != 10 || len(tab.MergeRows) != 3 || len(tab.Readme) == 0 {
		t.Fatalf("row counts sign=%d restart=%d merge=%d readme=%d, pinned 16/10/3/>0",
			len(tab.SignRows), len(tab.RestartRows), len(tab.MergeRows), len(tab.Readme))
	}
	for _, r := range tab.SignRows {
		w := r.Watermarks
		if r.Name == "" || r.NodeView == nil || r.Incoming.View == nil || r.Signs == nil ||
			w.LastVotedView == nil || w.LastCommitVotedView == nil || w.TimeoutView == nil ||
			(r.Incoming.Kind != "round1" && r.Incoming.Kind != "commit") {
			t.Fatalf("sign row %q incomplete", r.Name)
		}
	}
	for _, r := range tab.RestartRows {
		w := r.Watermarks
		if r.Name == "" || r.PersistedView == nil || r.LockView == nil || r.CommittedView == nil ||
			r.EntryView == nil || w.LastVotedView == nil || w.LastCommitVotedView == nil ||
			w.TimeoutView == nil || len(r.RestartView) == 0 {
			t.Fatalf("restart row %q incomplete", r.Name)
		}
	}
	return &tab
}

// --- node harness (real engine + Service journal, crash and restart) ---

var (
	am48Genesis = p1TestIdentity.GenesisHash
	am48Q       = types.Hash{0xA4, 0x01} // block of view v-1, QC(v-1)
	am48B       = types.Hash{0xA4, 0x0B} // incoming proposal in v
	am48C       = types.Hash{0xA4, 0x0C} // next view's proposal, child of B
	am48XVote   = types.Hash{0xA4, 0xE1} // recorded Round-1 commitment (not B)
	am48XCommit = types.Hash{0xA4, 0xE2} // recorded CommitVote commitment (not B)
)

var (
	am48Modes  = []string{"legacy", "legacy2p", "p1"}
	am48Stores = []string{"main", "separate"}
)

// am48NoLockGuard turns the restart lock guard off for the shared vector
// rows: they journal watermarks without the lock an honest commit vote
// writes (the table abstracts the lock away), so the guard would refuse
// them before the 5a/5b rules under test run. The guard has its own tests
// (restart_lock_lowered_test.go).
var am48NoLockGuard bool

// am48VectorRowLock sets am48NoLockGuard for the rest of the (sub)test
// when the row's record breaks the guard's invariant (its commit-vote
// watermark is not covered by its lock), and logs that it did.
func am48VectorRowLock(t *testing.T, lock QuorumCertificate, lcvv ViewNumber) {
	t.Helper()
	st := &ConsensusState{LockedQC: lock, LastCommitVotedView: lcvv}
	if lcvv > 0 {
		st.LastCommitVotedHash = am48XCommit
	}
	if checkRestoredLockCoversCommitVote(st) == nil {
		return
	}
	t.Logf("AM48 vector row needs the lock-guard switch: lock view %d, commit-vote watermark %d", lock.View, lcvv)
	am48NoLockGuard = true
	t.Cleanup(func() { am48NoLockGuard = false })
}

type am48Node struct {
	s  *Service
	e  *ConsensusEngine
	ch chan EngineOutput
}

func am48Start(t *testing.T, setup *testSetup, mode string, db kv.RwDB, path string) *am48Node {
	t.Helper()
	var e *ConsensusEngine
	var ch chan EngineOutput
	if mode == "p1" {
		e, ch = newP1Engine(t, setup, 0)
	} else {
		e, ch = newTestEngine(t, setup, 0)
		if mode == "legacy2p" {
			e.SetTwoPhaseVote(true)
		}
	}
	e.SetSelfAddress(setup.validators[0].Address)
	s := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
	if path != "" {
		if err := s.ConfigureVoteStore(path, types.Hash{42}, true); err != nil {
			t.Fatal(err)
		}
	}
	s.restartLockGuardOff = am48NoLockGuard
	if err := s.SetOperatorVoteFloor(0); err != nil {
		t.Fatal(err)
	}
	if err := s.openVoteStore(); err != nil {
		t.Fatalf("openVoteStore: %v", err)
	}
	if err := s.recoverState(); err != nil {
		t.Fatalf("recoverState: %v", err)
	}
	if err := s.seedVoteStore(); err != nil {
		t.Fatalf("seedVoteStore: %v", err)
	}
	e.SetVoteJournal(s)
	t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
	return &am48Node{s: s, e: e, ch: ch}
}

func (n *am48Node) crash() {
	n.s.cancel()
	n.s.closeVoteStore()
}

// am48Base picks v with v-1, v, v+1 not led by validator 0, so node 0 is a
// follower in every view a row uses.
func am48Base(t *testing.T, setup *testSetup) ViewNumber {
	t.Helper()
	e, _ := newTestEngine(t, setup, 0)
	for v := ViewNumber(15); v < 200; v++ {
		if e.LeaderForView(v-1, setup.vs) != 0 && e.LeaderForView(v, setup.vs) != 0 && e.LeaderForView(v+1, setup.vs) != 0 {
			return v
		}
	}
	t.Fatal("no follower views")
	return 0
}

// am48Map maps the table's abstract view x (15 = the incoming view of the
// sign rows) to the engine view; 0 stays 0 (no watermark).
func am48Map(x uint64, v ViewNumber) ViewNumber {
	if x == 0 {
		return 0
	}
	return x - 15 + v
}

func am48VoteMsg(mode string, view ViewNumber, h types.Hash) []byte {
	if mode == "p1" {
		return H2V4VoteSigningMessage(p1TestIdentity, view, h)
	}
	return SigningMessage(view, h)
}

func am48PropMsg(mode string, view ViewNumber, h types.Hash) []byte {
	if mode == "p1" {
		return H2V4ProposalSigningMessage(p1TestIdentity, view, h, types.Hash{})
	}
	return SigningMessage(view, h)
}

func am48QC(t *testing.T, setup *testSetup, mode string, view ViewNumber, h types.Hash) QuorumCertificate {
	return p1QC(t, setup.keys, setup.vs, view, h, am48VoteMsg(mode, view, h), 1, 2, 3)
}

func am48Proposal(setup *testSetup, e *ConsensusEngine, mode string, view ViewNumber, h types.Hash, justify QuorumCertificate) *Proposal {
	leader := e.LeaderForView(view, setup.vs)
	return &Proposal{View: view, BlockHash: h, JustifyQC: justify, Proposer: leader,
		Signature: setup.keys[leader].Sign(am48PropMsg(mode, view, h)).Marshal()}
}

// am48Imported marks h (child of parent) known, checked, executed, durable.
func am48Imported(e *ConsensusEngine, mode string, view ViewNumber, h, parent types.Hash) {
	if mode == "p1" {
		if view > 0 {
			e.noteProfile1HeaderView(h, view)
		}
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockHeaderKnown, Hash: h, ParentHash: parent})
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: h, ParentHash: parent})
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent, PrePersist: true, Executed: true})
		p1NoteHonestHeaderView(e, h)
		_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent})
		return
	}
	_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockHeaderKnown, Hash: h, ParentHash: parent})
	_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: h, ParentHash: parent})
	_ = e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent})
}

type am48Count struct{ vote, commit int }

func am48Outs(ch chan EngineOutput, view ViewNumber) am48Count {
	var c am48Count
	for _, o := range drainOutputs(ch) {
		if o.Message == nil {
			continue
		}
		switch p := o.Message.Payload.(type) {
		case *Vote:
			if p.View == view {
				c.vote++
			}
		case *CommitVote:
			if p.View == view {
				c.commit++
			}
		}
	}
	return c
}

func am48LoadRecord(t *testing.T, db kv.RoDB) *ConsensusState {
	t.Helper()
	var st *ConsensusState
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		var err error
		st, err = LoadConsensusState(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

// am48Write replaces the record in db (delete, then save: no merge with
// what was there) with base carrying view and the watermarks.
func am48Write(t *testing.T, db kv.RwDB, base ConsensusState, view, lvv, lcvv, tv ViewNumber) {
	t.Helper()
	st := base
	st.View = view
	st.LastVotedView, st.LastVotedHash = lvv, types.Hash{}
	if lvv > 0 {
		st.LastVotedHash = am48XVote
	}
	st.LastCommitVotedView, st.LastCommitVotedHash = lcvv, types.Hash{}
	if lcvv > 0 {
		st.LastCommitVotedHash = am48XCommit
	}
	st.HighestTimeoutView = tv
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := tx.Delete(modules.HotStuffState, hotstuffStateKey); err != nil {
			return err
		}
		return SaveConsensusState(tx, &st)
	}); err != nil {
		t.Fatal(err)
	}
}

// am48RestartFrom starts a node once (so the stores exist), crashes it,
// writes the record (view, lvv, lcvv, tv) into every store and restarts a
// fresh node from them. It fails unless the node restarts in the 5b
// restart view, max(view, lvv, lcvv, tv), with exactly those watermarks
// (5a': restore keeps them).
func am48RestartFrom(t *testing.T, setup *testSetup, mode, store string, view, lvv, lcvv, tv ViewNumber) *am48Node {
	t.Helper()
	db := memdb.NewTestDB(t)
	path := ""
	if store == "separate" {
		path = filepath.Join(t.TempDir(), "votes")
	}
	pre := am48Start(t, setup, mode, db, path)
	pre.s.persistState()
	pre.crash()
	base := am48LoadRecord(t, db)
	if base == nil {
		t.Fatal("no chaindata record after the first start")
	}
	am48Write(t, db, *base, view, lvv, lcvv, tv)
	if path != "" {
		vdb := openCrashMain(t, path)
		am48Write(t, vdb, *base, view, lvv, lcvv, tv)
		vdb.Close()
	}
	n := am48Start(t, setup, mode, db, path)
	drainOutputs(n.ch)
	n.e.mu.Lock()
	gotView := n.e.roundState.CurrentView()
	gLvv, _, gLcvv, _ := n.e.roundState.VoteCommitments()
	gTv := n.e.roundState.HighestTimeoutView()
	n.e.mu.Unlock()
	// AM48 5b: the restart view is the max of the persisted (= entry) view
	// and the watermarks.
	if want := max(view, lvv, lcvv, tv); gotView != want || gLvv != lvv || gLcvv != lcvv || gTv != tv {
		t.Fatalf("precondition: restarted at view %d lvv %d lcvv %d tv %d, want %d/%d/%d/%d",
			gotView, gLvv, gLcvv, gTv, want, lvv, lcvv, tv)
	}
	return n
}

// am48Deliver hands the restarted node the view-vIn material: block Q of
// vIn-1, proposal B(vIn) with justify QC(vIn-1), B imported and, for a
// commit row, PrepareQC(vIn). It returns the Round-1 votes and CommitVotes
// the node emitted for vIn.
func am48Deliver(t *testing.T, setup *testSetup, n *am48Node, mode, kind string, vIn ViewNumber) am48Count {
	t.Helper()
	e := n.e
	am48Imported(e, mode, vIn-1, am48Q, am48Genesis)
	qcQ := am48QC(t, setup, mode, vIn-1, am48Q)
	if err := p1Deliver(e, MsgProposal, am48Proposal(setup, e, mode, vIn, am48B, qcQ)); err != nil {
		t.Logf("proposal(%d): %v", vIn, err)
	}
	am48Imported(e, mode, vIn, am48B, am48Q)
	if kind == "commit" {
		pqc := &PrepareQCMsg{View: vIn, BlockHash: am48B, QC: am48QC(t, setup, mode, vIn, am48B)}
		if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
			t.Logf("prepareqc(%d): %v", vIn, err)
		}
	}
	return am48Outs(n.ch, vIn)
}

// TestAM48VoteOrderSignRows runs every sign row of the shared table in
// legacy, legacy two-phase and profile 1, with the chaindata journal only
// and with the separate vote store. "signs" is a NEW signature for the
// incoming view's block (the recorded commitments name other blocks).
// Mutation map: C1 removed -> commit_below_higher_round1 and
// commit_below_higher_commit_vote fail (all modes and stores); C2 removed ->
// round1_below_higher_vote and round1_below_higher_commit_vote fail.
func TestAM48VoteOrderSignRows(t *testing.T) {
	tab := am48LoadTable(t)
	run, passed := 0, 0
	for _, row := range tab.SignRows {
		for _, mode := range am48Modes {
			for _, store := range am48Stores {
				row, mode, store := row, mode, store
				run++
				ok := t.Run(fmt.Sprintf("%s/%s/%s", row.Name, mode, store), func(t *testing.T) {
					setup := newTestSetup(t, 4)
					v := am48Base(t, setup)
					w := row.Watermarks
					// The record keeps the fresh start's genesis lock.
					am48VectorRowLock(t, GenesisQC(), am48Map(*w.LastCommitVotedView, v))
					n := am48RestartFrom(t, setup, mode, store, am48Map(*row.NodeView, v),
						am48Map(*w.LastVotedView, v), am48Map(*w.LastCommitVotedView, v), am48Map(*w.TimeoutView, v))
					vIn := am48Map(*row.Incoming.View, v)
					c := am48Deliver(t, setup, n, mode, row.Incoming.Kind, vIn)
					got := c.vote > 0
					if row.Incoming.Kind == "commit" {
						got = c.commit > 0
					}
					if got != *row.Signs {
						t.Fatalf("%s (%s): signed %v, table says %v (votes %d, commits %d)",
							row.Name, row.Note, got, *row.Signs, c.vote, c.commit)
					}
				})
				if ok {
					passed++
				}
			}
		}
	}
	t.Logf("AM48 sign rows: run %d, passed %d, skipped 0", run, passed)
}

// TestAM48VoteOrderRestartRows: every restart row through the real
// restore path (openVoteStore, recoverState), in legacy, legacy two-phase
// and profile 1, with the chaindata journal only and with the separate
// vote store: the 5b restart view (max of the persisted view, the
// watermarks, and L+1 / C+1 above the view after re-verification against
// the exact validator set), c reset only when L or C sets it, the
// watermarks restored unchanged (5a'), and the refusal of a lock that does
// not verify.
//
// gov5 maps persisted_view and entry_view to one field: the record that
// enters w is journalled with View = w (AM38 item 9), so a row's entry
// view is written as the record's view.
//
// For restart_committed_above_view_unverifiable two outcomes are allowed: to
// refuse the start, as the table says, or to start without the certificate, with
// the certificate marked as failed and all vote watermarks in force. gov5 does
// the second. The test then shows that the member signs no vote in a view at or
// below its watermarks.
func TestAM48VoteOrderRestartRows(t *testing.T) {
	tab := am48LoadTable(t)
	const c0 = 3 // c in the record: kept unless L or C sets the view
	for _, row := range tab.RestartRows {
		row := row
		for _, mode := range am48Modes {
			for _, store := range am48Stores {
				t.Run(row.Name+"/"+mode+"/"+store, func(t *testing.T) {
					setup := newTestSetup(t, 4)
					v := am48Base(t, setup)
					failedC := row.Name == "restart_committed_above_view_unverifiable"
					if failedC {
						v += 2 // validator 0 leads neither the watermark's view nor the ones beside it
					}
					m := func(x *uint64) ViewNumber { return am48Map(*x, v) }
					view := max(m(row.PersistedView), m(row.EntryView))
					// qcFor signs view x over h; a row whose QC does not
					// verify gets the signature moved onto forged.
					qcFor := func(x ViewNumber, h, forged types.Hash, verifies *bool) QuorumCertificate {
						q := am48QC(t, setup, mode, x, h)
						if verifies != nil && !*verifies {
							q.BlockHash = forged // signed over another block
						}
						return q
					}
					qc := func(x *uint64, tag byte, verifies *bool) QuorumCertificate {
						return qcFor(m(x), types.Hash{0xA4, 0x50, tag}, types.Hash{0xA4, 0x5F, tag}, verifies)
					}
					// The committed QC is a CommitQC: the restart verifies C
					// in the commit signing domain only.
					commitFor := func(x *uint64, tag byte, verifies *bool) QuorumCertificate {
						q := zzCommitQC(t, setup, mode, m(x), types.Hash{0xA4, 0x50, tag})
						if verifies != nil && !*verifies {
							q.BlockHash = types.Hash{0xA4, 0x5F, tag}
						}
						return q
					}
					lock, committed := qc(row.LockView, 1, row.LockVerifies), commitFor(row.CommittedView, 2, row.CommittedVerifies)
					w := row.Watermarks
					lvv, lcvv, tv := m(w.LastVotedView), m(w.LastCommitVotedView), m(w.TimeoutView)
					lockOnCommitVote := lcvv > 0 && lock.View == lcvv
					if lockOnCommitVote {
						// An honest record holds, at the commit vote's view,
						// the lock on the block it commit-voted (PrepareQC(v)
						// journalled with the vote): the table leaves the
						// block open, so it is the commit-vote block here.
						// The row's lock_verifies is kept (review C+E (3)):
						// a lock that must not verify is still forged.
						lock = qcFor(lock.View, am48XCommit, types.Hash{0xA4, 0x5F, 1}, row.LockVerifies)
					}

					db := memdb.NewTestDB(t)
					path := ""
					if store == "separate" {
						path = filepath.Join(t.TempDir(), "votes")
					}
					pre := am48Start(t, setup, mode, db, path)
					pre.s.persistState()
					pre.crash()
					base := am48LoadRecord(t, db)
					base.LockedQC, base.LastCommittedQC, base.ConsecutiveTimeouts = lock, committed, c0
					am48Write(t, db, *base, view, lvv, lcvv, tv)
					if path != "" {
						vdb := openCrashMain(t, path)
						am48Write(t, vdb, *base, view, lvv, lcvv, tv)
						vdb.Close()
					}

					var want *uint64
					if err := json.Unmarshal(row.RestartView, &want); err != nil {
						t.Fatal(err)
					}
					if failedC {
						// The allowed start in place of the refusal.
						x := uint64(*row.PersistedView)
						want = &x
					}
					am48VectorRowLock(t, lock, lcvv)
					n, err := am48TryStart(t, setup, mode, db, path)
					if want == nil {
						if err == nil || !errors.Is(err, ErrRestoreLockFailed) {
							t.Fatalf("start not refused: %v", err)
						}
						if got := am48LoadRecord(t, db); got.View != view {
							t.Fatalf("a refused start moved the record to view %d, want %d", got.View, view)
						}
						return
					}
					if err != nil {
						t.Fatalf("start refused: %v", err)
					}
					wantView := am48Map(*want, v)
					n.e.mu.Lock()
					gotView, gotC := n.e.roundState.CurrentView(), n.e.roundState.ConsecutiveTimeouts()
					gLvv, _, gLcvv, _ := n.e.roundState.VoteCommitments()
					gTv := n.e.roundState.HighestTimeoutView()
					n.e.mu.Unlock()
					if gotView != wantView {
						t.Fatalf("restart view %d, want %d (%s)", gotView, wantView, row.Note)
					}
					wantC := uint32(c0)
					if wantView > max(view, lvv, lcvv, tv) {
						wantC = 0 // L or C set the view (1.6)
					}
					if gotC != wantC {
						t.Fatalf("c = %d, want %d", gotC, wantC)
					}
					if gLvv != lvv || gLcvv != lcvv || gTv != tv {
						t.Fatalf("watermarks %d/%d/%d, want %d/%d/%d", gLvv, gLcvv, gTv, lvv, lcvv, tv)
					}
					// The restart entry is journalled before anything runs.
					if got := am48LoadRecord(t, db); got.View != wantView {
						t.Fatalf("journalled view %d, want %d", got.View, wantView)
					}
					if lockMarked, committedMarked := n.e.RestoreMarks(); lockMarked || committedMarked {
						t.Fatalf("restore marks lock %v committed %v", lockMarked, committedMarked)
					}
					if lockOnCommitVote {
						// The lag rows: the restored lock is the record's
						// commit-vote lock, and it verifies as the row says.
						n.e.mu.Lock()
						got := n.e.roundState.LockedQC().Clone()
						vs, exact := n.e.exactSetForViewLocked(got.View)
						verr := n.e.verifyRestoreQCLocked(&got, vs)
						n.e.mu.Unlock()
						if !rsSameQC(got, lock) {
							t.Fatalf("restored lock view %d block %x, want the record's lock", got.View, got.BlockHash)
						}
						wantVerifies := row.LockVerifies == nil || *row.LockVerifies
						if !exact || (verr == nil) != wantVerifies {
							t.Fatalf("restored lock verifies %v (exact %v, err %v), table says %v",
								verr == nil, exact, verr, wantVerifies)
						}
					}
					if failedC {
						// The forged C fails against its exact set.
						// It is not installed and the record names it failed
						// (review F3), so no later restart trusts it.
						n.e.mu.Lock()
						installed, failed := n.e.roundState.LastCommittedQC().View, n.e.failedCommit
						n.e.mu.Unlock()
						if installed != 0 || !failed.isSet() {
							t.Fatalf("failed C installed at view %d, failed mark %+v", installed, failed)
						}
						if got := am48LoadRecord(t, db); got.FailedCommitView != failed.view {
							t.Fatalf("failed mark not journalled: %d", got.FailedCommitView)
						}
						// Each view on a start of its own from this record. The view above the
						// watermarks shows that the material offered gets votes.
						if lvv != lcvv || lvv != view {
							t.Fatalf("vote watermarks %d/%d in view %d, want them equal", lvv, lcvv, view)
						}
						rec := am48LoadRecord(t, db)
						for _, at := range []ViewNumber{lvv - 1, lvv, lvv + 1} {
							n.crash()
							am48Write(t, db, *rec, view, lvv, lcvv, tv)
							if path != "" {
								vdb := openCrashMain(t, path)
								am48Write(t, vdb, *rec, view, lvv, lcvv, tv)
								vdb.Close()
							}
							n = am48Start(t, setup, mode, db, path)
							want := am48Count{}
							if at > lvv {
								want = am48Count{vote: 1, commit: 1}
								n.e.mu.Lock()
								err := n.e.advanceToView(at)
								n.e.mu.Unlock()
								if err != nil {
									t.Fatal(err)
								}
							}
							drainOutputs(n.ch)
							if got := am48Deliver(t, setup, n, mode, "commit", at); got != want {
								t.Fatalf("view %d, watermarks %d: votes %+v, want %+v", at, lvv, got, want)
							}
						}
					}
				})
			}
		}
	}
}

// am48TryStart is am48Start returning the restore error instead of failing.
func am48TryStart(t *testing.T, setup *testSetup, mode string, db kv.RwDB, path string) (n *am48Node, err error) {
	t.Helper()
	var e *ConsensusEngine
	var ch chan EngineOutput
	if mode == "p1" {
		e, ch = newP1Engine(t, setup, 0)
	} else {
		e, ch = newTestEngine(t, setup, 0)
		if mode == "legacy2p" {
			e.SetTwoPhaseVote(true)
		}
	}
	e.SetSelfAddress(setup.validators[0].Address)
	s := NewService(&HotStuff{engine: e}, nil, db, "test", "test")
	t.Cleanup(func() { s.cancel(); s.closeVoteStore() })
	if path != "" {
		if err := s.ConfigureVoteStore(path, types.Hash{42}, true); err != nil {
			t.Fatal(err)
		}
	}
	s.restartLockGuardOff = am48NoLockGuard
	if err := s.SetOperatorVoteFloor(0); err != nil {
		t.Fatal(err)
	}
	if err := s.openVoteStore(); err != nil {
		return nil, err
	}
	if err := s.recoverState(); err != nil {
		return nil, err
	}
	e.SetVoteJournal(s)
	return &am48Node{s: s, e: e, ch: ch}, nil
}

func am48Side(t *testing.T, s am48MergeSide) ConsensusState {
	t.Helper()
	st := ConsensusState{LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}
	if s.PersistedView != nil || s.EntryView != nil {
		// gov5 journals the entered view as the record's View (AM38 item 9).
		if s.PersistedView == nil || s.EntryView == nil || *s.PersistedView != *s.EntryView {
			t.Fatalf("gov5 maps persisted_view and entry_view to one field; got %v / %v", s.PersistedView, s.EntryView)
		}
		st.View = *s.PersistedView
	}
	if s.LastVotedView != nil {
		st.LastVotedView = *s.LastVotedView
		st.LastVotedHash = types.Hash{0x51, byte(st.LastVotedView)}
	}
	if s.LastCommitVotedView != nil {
		st.LastCommitVotedView = *s.LastCommitVotedView
		st.LastCommitVotedHash = types.Hash{0x52, byte(st.LastCommitVotedView)}
	}
	if s.TimeoutView != nil {
		st.HighestTimeoutView = *s.TimeoutView
	}
	return st
}

func am48CheckSide(t *testing.T, how string, got *ConsensusState, want am48MergeSide) {
	t.Helper()
	chk := func(name string, w *uint64, g uint64) {
		if w != nil && *w != g {
			t.Errorf("%s: %s = %d, want %d", how, name, g, *w)
		}
	}
	chk("last_voted_view", want.LastVotedView, got.LastVotedView)
	chk("last_commit_voted_view", want.LastCommitVotedView, got.LastCommitVotedView)
	chk("timeout_view", want.TimeoutView, got.HighestTimeoutView)
	chk("persisted_view", want.PersistedView, got.View)
	chk("entry_view", want.EntryView, got.View)
}

// TestAM48VoteOrderMergeRows runs every merge row through the record merge
// (both argument orders), the on-disk monotonic save (both write orders)
// and, for watermark rows, the engine restore with a held in-memory state
// a and a stale record b. Mutation map: C3 removed -> both watermark rows
// fail in engine-restore.
func TestAM48VoteOrderMergeRows(t *testing.T) {
	tab := am48LoadTable(t)
	run := 0
	for _, row := range tab.MergeRows {
		row := row
		run++
		t.Run(row.Name, func(t *testing.T) {
			a, b := am48Side(t, row.A), am48Side(t, row.B)
			for _, order := range [][2]ConsensusState{{a, b}, {b, a}} {
				x, y := order[0], order[1]
				m, err := mergeConsensusStates(&x, &y)
				if err != nil {
					t.Fatal(err)
				}
				am48CheckSide(t, "merge", m, row.Result)

				db := memdb.NewTestDB(t)
				if err := db.Update(context.Background(), func(tx kv.RwTx) error {
					x2, y2 := x, y
					if err := SaveConsensusState(tx, &y2); err != nil {
						return err
					}
					return SaveConsensusState(tx, &x2)
				}); err != nil {
					t.Fatal(err)
				}
				am48CheckSide(t, "disk", am48LoadRecord(t, db), row.Result)
			}
			if row.A.LastVotedView == nil {
				return // not a watermark row
			}
			// Engine restore: a held in memory, b restored as by recoverState.
			setup := newTestSetup(t, 4)
			e, _ := newTestEngine(t, setup, 0)
			e.mu.Lock()
			e.roundState.RecordVote(a.LastVotedView, a.LastVotedHash)
			e.roundState.RecordCommitVoteHash(a.LastCommitVotedView, a.LastCommitVotedHash)
			e.roundState.RecordTimeoutView(a.HighestTimeoutView)
			e.mu.Unlock()
			e.RestoreState(1, GenesisQC(), GenesisQC(), 0)
			e.RestoreVoteCommitments(b.LastVotedView, b.LastVotedHash, b.LastCommitVotedView, b.LastCommitVotedHash)
			e.RestoreHighestTimeoutView(b.HighestTimeoutView)
			e.mu.Lock()
			st := e.snapshotState()
			e.mu.Unlock()
			am48CheckSide(t, "engine-restore", st, row.Result)
		})
	}
	t.Logf("AM48 merge rows: run %d", run)
}

// TestAM48LowerVoteDoesNotLowerWatermark: recording a vote of a lower view
// keeps the higher watermark (C3, in memory), and the journal helpers
// refuse such a vote without a write (C1/C2).
func TestAM48LowerVoteDoesNotLowerWatermark(t *testing.T) {
	rs := NewRoundState()
	rs.RecordVote(20, types.Hash{1})
	rs.RecordVote(10, types.Hash{2})
	rs.RecordCommitVoteHash(19, types.Hash{3})
	rs.RecordCommitVoteHash(9, types.Hash{4})
	lvv, lvh, lcvv, lcvh := rs.VoteCommitments()
	if lvv != 20 || lvh != (types.Hash{1}) || lcvv != 19 || lcvh != (types.Hash{3}) {
		t.Fatalf("watermarks lowered: lvv %d %x lcvv %d %x", lvv, lvh, lcvv, lcvh)
	}

	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	j := &am48Journal{}
	e.SetVoteJournal(j)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.journalPrepareVote(20, types.Hash{1}); err != nil {
		t.Fatal(err)
	}
	writes := len(j.recs)
	if err := e.journalPrepareVote(10, types.Hash{2}); !errors.Is(err, errVoteOrder) {
		t.Fatalf("lower Round-1 vote: err %v, want errVoteOrder", err)
	}
	if err := e.journalCommitVote(10, types.Hash{2}); !errors.Is(err, errVoteOrder) {
		t.Fatalf("CommitVote below the Round-1 watermark: err %v, want errVoteOrder", err)
	}
	if len(j.recs) != writes {
		t.Fatal("a refused vote was journalled")
	}
	if v, _, _, _ := e.roundState.VoteCommitments(); v != 20 {
		t.Fatalf("lvv = %d after a refused lower vote", v)
	}
}

type am48Journal struct{ recs []ConsensusState }

func (j *am48Journal) JournalVote(st *ConsensusState) error {
	j.recs = append(j.recs, *st)
	return nil
}

// TestAM48ResendOfJournalledVoteAllowed: after a restart restores the
// journalled commitments of view v, re-journalling the SAME commitment (the
// AM42 restarted leader re-emitting its proposal, a leader rebuilding its
// PrepareQC) is a re-send and passes; a different block in v is refused.
// Without the re-send exemption this test and the AM42 restart tests
// (TestRestartLeaderReproposesOwnProposal and others) fail.
func TestAM48ResendOfJournalledVoteAllowed(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	j := &am48Journal{}
	e.SetVoteJournal(j)
	const v = ViewNumber(7)
	h, other := types.Hash{0x77}, types.Hash{0x78}
	e.RestoreState(v, GenesisQC(), GenesisQC(), 0)
	e.RestoreVoteCommitments(v, h, v, h)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.journalPrepareVote(v, h); err != nil {
		t.Fatalf("re-send of the journalled Round-1 vote refused: %v", err)
	}
	if err := e.journalCommitVote(v, h); err != nil {
		t.Fatalf("re-send of the journalled CommitVote refused: %v", err)
	}
	if len(j.recs) != 2 {
		t.Fatalf("re-sends journalled %d records, want 2", len(j.recs))
	}
	if err := e.journalPrepareVote(v, other); !errors.Is(err, errVoteOrder) {
		t.Fatalf("new Round-1 vote in v: err %v, want errVoteOrder", err)
	}
	if err := e.journalCommitVote(v, other); !errors.Is(err, errVoteOrder) {
		t.Fatalf("new CommitVote in v: err %v, want errVoteOrder", err)
	}
	if len(j.recs) != 2 {
		t.Fatal("a refused vote was journalled")
	}
}

// TestAM48HonestRestartVotesNextView: a node votes both phases in v, its
// record is written by the real journal, it crashes and restarts honestly.
// It casts nothing new in v and votes both phases normally in v+1.
func TestAM48HonestRestartVotesNextView(t *testing.T) {
	for _, mode := range am48Modes {
		for _, store := range am48Stores {
			mode, store := mode, store
			t.Run(mode+"/"+store, func(t *testing.T) {
				setup := newTestSetup(t, 4)
				v := am48Base(t, setup)
				db := memdb.NewTestDB(t)
				path := ""
				if store == "separate" {
					path = filepath.Join(t.TempDir(), "votes")
				}
				pre := am48Start(t, setup, mode, db, path)
				pre.e.mu.Lock()
				if err := pre.e.advanceToView(v); err != nil {
					pre.e.mu.Unlock()
					t.Fatal(err)
				}
				pre.e.mu.Unlock()
				drainOutputs(pre.ch)
				if c := am48Deliver(t, setup, pre, mode, "commit", v); c.vote != 1 || c.commit != 1 {
					t.Fatalf("precondition: view %d votes %+v, want one of each", v, c)
				}
				pre.s.persistState()
				pre.crash()

				n := am48Start(t, setup, mode, db, path)
				drainOutputs(n.ch)
				n.e.mu.Lock()
				lvv, _, lcvv, _ := n.e.roundState.VoteCommitments()
				n.e.mu.Unlock()
				if lvv != v || lcvv != v {
					t.Fatalf("restored lvv %d lcvv %d, want %d", lvv, lcvv, v)
				}
				if c := am48Deliver(t, setup, n, mode, "commit", v); c.vote != 0 || c.commit != 0 {
					t.Fatalf("new vote in view %d after restart: %+v", v, c)
				}
				n.e.mu.Lock()
				err := n.e.advanceToView(v + 1)
				n.e.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				drainOutputs(n.ch)
				e := n.e
				qcB := am48QC(t, setup, mode, v, am48B)
				if err := p1Deliver(e, MsgProposal, am48Proposal(setup, e, mode, v+1, am48C, qcB)); err != nil {
					t.Fatalf("proposal(v+1): %v", err)
				}
				am48Imported(e, mode, v+1, am48C, am48B)
				pqc := &PrepareQCMsg{View: v + 1, BlockHash: am48C, QC: am48QC(t, setup, mode, v+1, am48C)}
				if err := p1Deliver(e, MsgPrepareQC, pqc); err != nil {
					t.Fatalf("prepareqc(v+1): %v", err)
				}
				if c := am48Outs(n.ch, v+1); c.vote != 1 || c.commit != 1 {
					t.Fatalf("view %d after an honest restart: %+v, want one vote of each phase", v+1, c)
				}
			})
		}
	}
}

// TestAM48LeaderRefusedSelfCommitVoteStillBroadcastsPrepareQC: the leader of
// v proposed and then holds lcvv > v (a forged or merged record). A Round-1
// quorum for v still forms and broadcasts the PrepareQC (a certificate, not
// a vote of this node) and raises the lock; the leader's own CommitVote is
// neither signed nor journalled, and later votes do not rebuild the QC.
func TestAM48LeaderRefusedSelfCommitVoteStillBroadcastsPrepareQC(t *testing.T) {
	for _, twoPhase := range []bool{false, true} {
		twoPhase := twoPhase
		t.Run(fmt.Sprintf("twoPhase=%v", twoPhase), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			const view = ViewNumber(5)
			block := types.Hash{0xA4, 0x5A}
			leader := int(LeaderForView(view, setup.vs))
			e, out := newTestEngine(t, setup, leader)
			e.SetTwoPhaseVote(twoPhase)
			j := &recordingJournal{}
			e.SetVoteJournal(j)
			e.mu.Lock()
			if err := e.advanceToView(view); err != nil {
				e.mu.Unlock()
				t.Fatal(err)
			}
			e.mu.Unlock()
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: block}); err != nil {
				t.Fatal(err)
			}
			if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgProposal); n != 1 {
				t.Fatalf("proposals %d, want 1", n)
			}
			// Forged watermark: a CommitVote already cast in a higher view.
			e.RestoreVoteCommitments(view, block, view+1, types.Hash{0xA4, 0x5B})
			journalled := len(j.states)
			for i := 0; i < int(setup.vs.Len()); i++ {
				if i == leader {
					continue
				}
				v := &Vote{View: view, BlockHash: block, Voter: ValidatorIndex(i),
					Signature: setup.keys[i].Sign(e.voteSigningMessage(view, block)).Marshal()}
				if err := p1Deliver(e, MsgVote, v); err != nil {
					t.Fatalf("vote %d: %v", i, err)
				}
			}
			if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgPrepareQC); n != 1 {
				t.Fatalf("PrepareQC broadcasts %d, want exactly 1", n)
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			if e.prepareQC == nil {
				t.Fatal("PrepareQC latch released after the refused self CommitVote")
			}
			if lock := e.roundState.LockedQC().View; lock != view {
				t.Fatalf("lock view %d, want %d", lock, view)
			}
			if e.commitCollector != nil && e.commitCollector.VoteCount() != 0 {
				t.Fatalf("self CommitVote counted: %d", e.commitCollector.VoteCount())
			}
			if len(j.states) != journalled {
				t.Fatalf("%d journal writes for the refused self CommitVote", len(j.states)-journalled)
			}
			if _, _, lcvv, _ := e.roundState.VoteCommitments(); lcvv != view+1 {
				t.Fatalf("lcvv %d, want %d", lcvv, view+1)
			}
		})
	}
}
