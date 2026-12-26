// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	logv3 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The range of the tests: the head is block 7 of view 10, the floor 20.
const vL, vF = ViewNumber(10), ViewNumber(20)

// The views at the borders and whether they are void.
var voidBorders = map[ViewNumber]bool{vL - 1: false, vL: false, vL + 1: true, vF: true, vF + 1: false}

func testVoid(head types.Hash) VoidViews { return VoidViews{Number: 7, Hash: head, Low: vL, High: vF} }

func TestParseVoidViews(t *testing.T) {
	h := "0x" + strings.Repeat("ab", 32)
	good := "7:" + h + ":10:20"
	v, err := ParseVoidViews(good)
	if err != nil || v.Number != 7 || v.Low != 10 || v.High != 20 || v.Hash[0] != 0xab || v.String() != good {
		t.Fatalf("%v %v", v, err)
	}
	for _, s := range []string{"", "7", "7:" + h + ":10", good + ":1", "7:" + h[2:] + ":10:20", "7:0xab:10:20", "7:" + h + "00:10:20",
		"0:" + h + ":10:20", "7:" + h + ":0:20", "7:" + h + ":10:10", "7:" + h + ":10:9", "+7:" + h + ":10:20", "07:" + h + ":10:20", "7:" + h + ": 10:20",
		"7:" + h + ":10:18446744073709551615", "7:0x" + strings.Repeat("0", 64) + ":10:20"} {
		if _, err := ParseVoidViews(s); !errors.Is(err, ErrVoidViews) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

// Every kind of message, by its own view and by each certificate in it.
func TestVoidMessages(t *testing.T) {
	g := &voidGuard{VoidViews: testVoid(types.Hash{7})}
	q := func(v ViewNumber) QuorumCertificate { return QuorumCertificate{View: v, BlockHash: types.Hash{1}} }
	tc := func(v ViewNumber) *TimeoutCertificate { return &TimeoutCertificate{View: vL + 3, HighQC: q(v)} }
	ptr := func(c QuorumCertificate) *QuorumCertificate { return &c }
	above := vF + 5
	roads := map[string]func(ViewNumber) any{
		"proposal":         func(v ViewNumber) any { return &Proposal{View: v, JustifyQC: q(vL)} },
		"proposal justify": func(v ViewNumber) any { return &Proposal{View: above, JustifyQC: q(v)} },
		"proposal prepare": func(v ViewNumber) any { return &Proposal{View: above, JustifyQC: q(vL), PrepareQC: ptr(q(v))} },
		"vote":             func(v ViewNumber) any { return &Vote{View: v} },
		"vote TC":          func(v ViewNumber) any { return &Vote{View: above, HighTC: tc(v)} },
		"commit vote":      func(v ViewNumber) any { return &CommitVote{View: v} },
		"commit vote TC":   func(v ViewNumber) any { return &CommitVote{View: above, HighTC: tc(v)} },
		"PrepareQC":        func(v ViewNumber) any { return &PrepareQCMsg{View: v, QC: q(v)} },
		"Decide":           func(v ViewNumber) any { return &Decide{View: v, CommitQC: q(v)} },
		"Timeout high QC":  func(v ViewNumber) any { return &TimeoutMessage{View: vL + 3, HighQC: q(v)} },
		"Timeout TC":       func(v ViewNumber) any { return &TimeoutMessage{View: above, HighQC: q(vL), HighTC: tc(v)} },
		"NewView":          func(v ViewNumber) any { return &NewViewMsg{View: vL + 4, TimeoutCert: *tc(v)} },
	}
	for name, msg := range roads {
		for view, void := range voidBorders {
			m := &ConsensusMsg{Payload: msg(view)}
			if err := g.message(m); errors.Is(err, ErrVoidView) != void {
				t.Errorf("%s of view %d: %v", name, view, err)
			}
			if err := (*voidGuard)(nil).message(m); err != nil {
				t.Errorf("%s without the setting: %v", name, err)
			}
		}
	}
	// The walk: Timeouts, TCs and NewViews of void views with a high QC at or below L.
	for v := vL + 1; v <= vF; v++ {
		for _, p := range []any{
			&TimeoutMessage{View: v, HighQC: q(vL)},
			&TimeoutMessage{View: v, HighQC: q(vL), HighTC: &TimeoutCertificate{View: v - 1, HighQC: q(vL)}},
			&NewViewMsg{View: v, TimeoutCert: TimeoutCertificate{View: v - 1, HighQC: q(vL)}},
		} {
			if err := g.message(&ConsensusMsg{Payload: p}); err != nil {
				t.Errorf("%T of view %d: %v", p, v, err)
			}
		}
	}
}

// Valid certificates: the engine's checks take them at the borders outside and refuse
// them inside, and nothing is adopted.
func TestVoidCertificatesInEngine(t *testing.T) {
	setup := newTestSetup(t, 4)
	for view, void := range voidBorders {
		h := types.Hash{byte(view)}
		vote, commit := p1VoteQC(t, setup, p1TestIdentity, view, h), p1CommitQC(t, setup, p1TestIdentity, view, h)
		for _, set := range []bool{true, false} {
			e, _ := newP1Engine(t, setup, 0)
			signedUpTo(e, vF+10)
			if set {
				e.voids.Store(&voidGuard{VoidViews: testVoid(types.Hash{7})})
			}
			want := set && void
			for name, err := range map[string]error{
				"QC":        e.verifyQCWithSet(&vote, setup.vs),
				"CommitQC":  e.verifyCommitQCWithSet(&commit, setup.vs),
				"any (1)":   e.verifyQCAnyDomainWithSet(&vote, setup.vs),
				"any (2)":   e.verifyQCAnyDomainWithSet(&commit, setup.vs),
				"take":      e.TakeCommitQC(&commit, "test"),
				"by Decide": p1Deliver(e, MsgDecide, &Decide{View: view, BlockHash: h, CommitQC: commit}),
			} {
				if errors.Is(err, ErrVoidView) != want || err != nil && !want {
					t.Errorf("view %d, set %v, %s: %v", view, set, name, err)
				}
			}
			if _, err := e.adoptQC(&commit, adoptSrc{name: "test"}); errors.Is(err, ErrVoidView) != want {
				t.Errorf("view %d, set %v, adoptQC: %v", view, set, err)
			}
			if lock := e.LockedQC().View; want && lock != 0 {
				t.Errorf("view %d: lock %d", view, lock)
			}
		}
	}
}

// The answers to view_cert and view_report: refused inside the range, and never a strike.
func TestVoidAnswers(t *testing.T) {
	setup := newTestSetup(t, 4)
	for view, void := range voidBorders {
		h := types.Hash{byte(view)}
		vote, commit := p1VoteQC(t, setup, p1TestIdentity, view, h), p1CommitQC(t, setup, p1TestIdentity, view, h)
		tc := TimeoutCertificate{View: vF + 2, HighQC: vote, AggregateSignature: make([]byte, 96), Signers: []bool{true, true, true, false}}
		for name, body := range map[string][]byte{
			"vote": vcQCBody(t, ViewReportKindQCVote, vote), "commit": vcQCBody(t, ViewReportKindQCCommit, commit), "TC": vcTCBody(t, tc),
		} {
			e, _ := newP1Engine(t, setup, 0)
			signedUpTo(e, vF+10)
			e.voids.Store(&voidGuard{VoidViews: testVoid(types.Hash{7})})
			_, err := e.AcceptViewCert(body, 1)
			if errors.Is(err, ErrVoidView) != void || void && ViewCertPenalizes(err) {
				t.Errorf("%s of view %d: %v", name, view, err)
			}
		}
		g := &voidGuard{VoidViews: testVoid(types.Hash{7})}
		for _, rep := range []*VerifiedViewReport{{QC: &vote}, {TC: &tc}} {
			if err := g.report(rep); errors.Is(err, ErrVoidView) != void || ViewReportPenalizes(err) {
				t.Errorf("report of view %d: %v", view, err)
			}
		}
	}
}

func voidHeader(t *testing.T, number uint64, view ViewNumber, qc *QuorumCertificate) *block.Header {
	t.Helper()
	extra, err := buildHeaderExtra(view, qc)
	if err != nil {
		t.Fatal(err)
	}
	return &block.Header{Number: uint256.NewInt(number), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0), Extra: extra}
}

func voidQC(view ViewNumber, h types.Hash) *QuorumCertificate {
	return &QuorumCertificate{View: view, BlockHash: h, Signers: []bool{true, true, true, false}, AggregateSignature: make([]byte, 96)}
}

func TestVoidHeaders(t *testing.T) {
	head := voidHeader(t, 7, vL, voidQC(vL-1, types.Hash{6}))
	g := &voidGuard{VoidViews: testVoid(head.Hash())}
	for view, void := range voidBorders {
		if err := g.header(voidHeader(t, 9, view, voidQC(vL, types.Hash{8}))); view > vL && errors.Is(err, ErrVoidView) != void {
			t.Errorf("header of view %d: %v", view, err)
		}
		if err := g.header(voidHeader(t, 9, vF+5, voidQC(view, types.Hash{8}))); errors.Is(err, ErrVoidView) != void {
			t.Errorf("header with a certificate of view %d: %v", view, err)
		}
	}
	if err := g.header(head); err != nil {
		t.Error(err)
	}
	if err := g.header(voidHeader(t, 7, vL, voidQC(vL-2, types.Hash{6}))); !errors.Is(err, ErrVoidView) {
		t.Errorf("another block at the head's height: %v", err)
	}
	child := voidHeader(t, 8, vF+1, nil)
	child.ParentHash = types.Hash{7}
	if err := g.header(child); !errors.Is(err, ErrVoidView) {
		t.Errorf("child of another head: %v", err)
	}
	child.ParentHash = head.Hash()
	if err := g.header(child); err != nil {
		t.Errorf("child of the configured head: %v", err)
	}
	if err := (*voidGuard)(nil).header(voidHeader(t, 9, vL+1, nil)); err != nil {
		t.Error(err)
	}
	if !consensus.IsInternalError(voidErr("block", 11)) {
		t.Error("a refused block would be marked bad")
	}
	// Sync: no anchor and no fault of the peer.
	r := g.anchor(syncanchor.Result{Verdict: syncanchor.Unverified}, voidQC(vL+1, types.Hash{1}))
	if r.Verdict != syncanchor.NoQC {
		t.Error(r.Verdict)
	}
}

// A node that ended below the head meets the head's CommitQC in the header of the next
// block: a wrong Low stops it there, whichever way it is wrong.
func TestVoidHeadInSyncedHeader(t *testing.T) {
	const headView, childView = 5, 30
	f := newP1Fixture(t)
	head := f.seal(f.child(f.chainOf(4)[4], headView, nil))
	f.chain.headers[5] = head
	good := f.commitQC(headView, head.Hash(), []int{0, 1, 2}, true)
	voteDomain := f.commitQC(headView, head.Hash(), []int{0, 1, 2}, false)
	for name, c := range map[string]struct {
		low      ViewNumber
		qc       *QuorumCertificate
		headSeen bool
		stop, ok bool
	}{
		"right":                          {headView, good, false, false, true},
		"too high":                       {headView + 3, good, false, true, true},
		"too low":                        {headView - 2, good, false, true, false},
		"too low, not a commit":          {headView - 2, voteDomain, false, false, false},
		"too high, not a commit":         {headView + 3, voteDomain, false, false, false},
		"another view once Low is known": {headView - 2, good, true, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			stopped := make(chan error, 1)
			hs := New(f.cfg.HotStuff, f.cfg)
			hs.SetVoidViews(VoidViews{Number: 5, Hash: head.Hash(), Low: c.low, High: 20}, c.headSeen, func(err error) { stopped <- err })
			child := f.seal(f.child(head, childView, c.qc))
			// The gate before the import, then the import's own check.
			if err := hs.RefusesHeader(head); err != nil {
				t.Fatalf("the head itself: %v", err)
			}
			if err := hs.RefusesHeader(child); (err != nil) != c.headSeen {
				t.Fatalf("the gate: %v", err)
			}
			r := hs.voids.Load().anchor(syncanchor.Result{Verdict: syncanchor.Unverified}, c.qc)
			if (r.Verdict == syncanchor.NoQC) != c.headSeen {
				t.Fatalf("the anchor: %v", r.Verdict)
			}
			err := hs.VerifyHeader(f.chain, child, true)
			if (err == nil) != c.ok {
				t.Fatalf("the header: %v", err)
			}
			if !c.stop {
				if hs.voids.Load().wrong.Load() != nil {
					t.Fatal("stopped")
				}
				return
			}
			select {
			case err := <-stopped:
				if !errors.Is(err, ErrVoidViews) {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("a wrong Low did not stop the node")
			}
		})
	}
}

// A Low that is far too low lies below blocks before the head. They are not refused by
// their views, or the node would never come to the head: a CommitQC on one of them stops it.
func TestVoidLowBelowEarlierBlocks(t *testing.T) {
	f := newP1Fixture(t)
	chain := p1PrewarmChain(f, 5) // block N is of view N and has the CommitQC of N-1
	head := chain[5]
	stopped := make(chan error, 1)
	hs := New(f.cfg.HotStuff, f.cfg)
	hs.SetVoidViews(VoidViews{Number: 5, Hash: head.Hash(), Low: 2, High: 20}, false, func(err error) { stopped <- err })
	for _, h := range chain[1:] {
		if err := hs.RefusesHeader(h); err != nil {
			t.Fatalf("the gate, block %d: %v", h.Number.Uint64(), err)
		}
	}
	// A CommitQC of a void view on a block that isn't here stays refused and shows nothing,
	// and neither does one that isn't signed.
	old, bad := f.commitQC(3, types.Hash{9}, []int{0, 1, 2}, true), f.commitQC(3, chain[3].Hash(), []int{0, 1, 2}, false)
	for _, qc := range []*QuorumCertificate{old, bad} {
		if err := hs.VerifyHeader(f.chain, f.seal(f.child(chain[3], 4, qc)), true); !errors.Is(err, ErrVoidView) {
			t.Fatal(err)
		}
	}
	for _, h := range chain[1:4] {
		if err := hs.VerifyHeader(f.chain, h, true); err != nil {
			t.Fatalf("block %d: %v", h.Number.Uint64(), err)
		}
	}
	if hs.voids.Load().wrong.Load() != nil {
		t.Fatal("stopped too early")
	}
	if err := hs.VerifyHeader(f.chain, chain[4], true); !errors.Is(err, ErrVoidView) {
		t.Fatal(err)
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, ErrVoidViews) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a wrong Low did not stop the node")
	}
}

func TestVoidFollower(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	chain := &followerChain{missing: map[types.Hash]bool{}}
	hs := newFollowerTestEngine(t, setup)
	f, err := NewDecideFollower(hs, chain, noopFollowerP2P{}, id)
	if err != nil {
		t.Fatal(err)
	}
	var stopped error
	done := make(chan struct{})
	hs.SetVoidViews(testVoid(types.Hash{7}), false, func(err error) { stopped = err; close(done) })
	n := 0
	for view, void := range voidBorders {
		err := f.HandleMessage(followerDecideGossip(t, setup, id, view, types.Hash{byte(view)}, []int{0, 1, 2}))
		if errors.Is(err, ErrVoidView) != void || err != nil && !void {
			t.Errorf("Decide of view %d: %v", view, err)
		}
		qc := p1CommitQC(t, setup, id, view, types.Hash{byte(view)})
		if err := f.verifyTipQC(&qc); errors.Is(err, ErrVoidView) != void {
			t.Errorf("tip of view %d: %v", view, err)
		}
		if !void {
			n++
		}
	}
	if len(chain.committed) != n {
		t.Errorf("committed %d, want %d", len(chain.committed), n)
	}
	// The head comes later than the setting: a verified certificate on it in another view
	// stops the node, a false one does not.
	bad := p1CommitQC(t, newTestSetup(t, 4), id, vL+2, types.Hash{7})
	_ = f.verifyTipQC(&bad)
	if hs.voids.Load().headSeen.Load() {
		t.Fatal("a false certificate counted")
	}
	qc := p1CommitQC(t, setup, id, vL+2, types.Hash{7})
	_ = f.verifyTipQC(&qc)
	<-done
	if !errors.Is(stopped, ErrVoidViews) {
		t.Fatal(stopped)
	}
}

type voidStore struct {
	*testing.T
	db   kv.RwDB
	head *block.Header
	v    VoidViews
}

// newVoidStore is a store whose head is block 7 of view L, with its CommitQC.
func newVoidStore(t *testing.T) *voidStore {
	s := &voidStore{T: t, db: memdb.NewTestDB(t), head: voidHeader(t, 7, vL, voidQC(vL-1, types.Hash{6}))}
	s.v = testVoid(s.head.Hash())
	s.put(s.head)
	s.record(func(*ConsensusState) {})
	return s
}

func (s *voidStore) update(f func(kv.RwTx) error) {
	s.Helper()
	if err := s.db.Update(context.Background(), f); err != nil {
		s.Fatal(err)
	}
}

func (s *voidStore) put(h *block.Header) {
	s.update(func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, h)
		if err := rawdb.WriteHeadHeaderHash(tx, h.Hash()); err != nil {
			return err
		}
		return rawdb.WriteCanonicalHash(tx, h.Hash(), h.Number.Uint64())
	})
}

func (s *voidStore) record(change func(*ConsensusState)) {
	st := &ConsensusState{View: vL + 1, LockedQC: *voidQC(vL, s.v.Hash), LastCommittedQC: *voidQC(vL, s.v.Hash)}
	change(st)
	s.update(func(tx kv.RwTx) error { return SaveConsensusState(tx, st) })
}

func (s *voidStore) take(given *VoidViews, anchor *QuorumCertificate, headers ...*block.Header) (v *VoidViews, head VoidHead, err error) {
	err = s.db.Update(context.Background(), func(tx kv.RwTx) (err error) {
		v, head, err = TakeVoidViews(tx, given, anchor, headers)
		return err
	})
	return
}

func (s *voidStore) refused(why string, given *VoidViews, anchor *QuorumCertificate, headers ...*block.Header) {
	s.Helper()
	_, _, err := s.take(given, anchor, headers...)
	if !errors.Is(err, ErrVoidViews) || !strings.Contains(err.Error(), why) {
		s.Errorf("want a refusal with %q: %v", why, err)
	}
}

func TestTakeVoidViews(t *testing.T) {
	s := newVoidStore(t)
	if v, _, err := s.take(nil, nil); v != nil || err != nil {
		t.Fatal(v, err)
	}
	other := s.v
	other.Hash[0]++
	s.refused("the setting names", &other, nil)
	other = s.v
	other.Low--
	s.refused("certifies the head in view", &other, nil)
	if v, _, _ := s.take(nil, nil); v != nil {
		t.Fatal("a refused setting was written")
	}
	if v, head, err := s.take(&s.v, nil); err != nil || *v != s.v || head != VoidHeadChecked {
		t.Fatal(v, head, err)
	}
	// From now on without the setting, with the same one, and with no other.
	for _, given := range []*VoidViews{nil, &s.v} {
		if v, _, err := s.take(given, nil); err != nil || *v != s.v {
			t.Fatal(v, err)
		}
	}
	for _, change := range []func(*VoidViews){func(v *VoidViews) { v.High++ }, func(v *VoidViews) { v.High-- }, func(v *VoidViews) { v.Low++ }, func(v *VoidViews) { v.Number++ }} {
		other = s.v
		change(&other)
		s.refused("never changes", &other, nil)
	}
	// The chain goes on above F.
	child := voidHeader(t, 8, vF+1, voidQC(vL, s.v.Hash))
	child.ParentHash = s.v.Hash
	s.put(child)
	s.record(func(st *ConsensusState) { st.LockedQC = *voidQC(vF+1, types.Hash{8}); st.HighestTimeoutView = vL + 3 })
	if _, _, err := s.take(nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestVoidStoreThatHoldsOne(t *testing.T) {
	in := voidQC(vL+1, types.Hash{9})
	for name, change := range map[string]func(*ConsensusState){
		"the lock":                  func(st *ConsensusState) { st.LockedQC = *in },
		"the committed certificate": func(st *ConsensusState) { st.LastCommittedQC = *in },
		"entered view is":           func(st *ConsensusState) { st.EntryQC = in },
		"the undecided commit":      func(st *ConsensusState) { st.UndecidedCommit = in },
		"own vote":                  func(st *ConsensusState) { st.LastVotedView, st.LastVotedHash = vF, types.Hash{1} },
		"own commit vote":           func(st *ConsensusState) { st.LastCommitVotedView, st.LastCommitVotedHash = vF, types.Hash{1} },
	} {
		s := newVoidStore(t)
		s.record(change)
		s.refused(name, &s.v, nil)
	}
	s := newVoidStore(t)
	child := voidHeader(t, 8, vL+1, voidQC(vL, s.v.Hash))
	child.ParentHash = s.v.Hash
	s.put(child)
	s.update(func(tx kv.RwTx) error { return rawdb.WriteHeadHeaderHash(tx, s.v.Hash) })
	s.refused("the canonical block 8", &s.v, nil)

	s = newVoidStore(t)
	s.update(func(tx kv.RwTx) error { return SaveFollowerCommitQC(tx, in) })
	s.refused("the follower's certificate", &s.v, nil)

	s = newVoidStore(t)
	kept, err := encodeKeptCommits([]QuorumCertificate{*in})
	if err != nil {
		t.Fatal(err)
	}
	s.update(func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, keptCommitsKey, kept) })
	s.refused("a kept commit", &s.v, nil)

	s = newVoidStore(t)
	s.refused("the snapshot's anchor", &s.v, in)
	s.refused("the snapshot's header", &s.v, voidQC(vF+1, types.Hash{1}), voidHeader(t, 9, vL+2, nil))
}

func TestVoidChildCannotExtendAnotherHead(t *testing.T) {
	s := newVoidStore(t)
	child := voidHeader(t, 8, vF+1, nil)
	child.ParentHash = types.Hash{7}
	s.refused("parent", &s.v, voidQC(vF+1, child.Hash()), child)
	s.put(child)
	s.refused("parent", &s.v, nil)
}

func TestVoidAnchorCannotReplaceCanonicalHead(t *testing.T) {
	s := &voidStore{T: t, db: memdb.NewTestDB(t)}
	s.put(voidHeader(t, 7, vL-1, nil))
	head := voidHeader(t, 7, vL, nil)
	v := testVoid(head.Hash())
	s.refused("canonical", &v, voidQC(vL, v.Hash), head)
}

// Stores that do not hold the head.
func TestVoidHeadElsewhere(t *testing.T) {
	head := voidHeader(t, 7, vL, voidQC(vL-1, types.Hash{6}))
	v := testVoid(head.Hash())
	empty := func() *voidStore { return &voidStore{T: t, db: memdb.NewTestDB(t), head: head, v: v} }

	s := empty()
	if _, at, err := s.take(&v, nil); err != nil || at != VoidHeadNotHere {
		t.Fatal(at, err)
	}
	// A restart between the head and its certificate must still check Low.
	s.put(head)
	if _, at, err := s.take(nil, nil); err != nil || at != VoidHeadNotHere {
		t.Fatal(at, err)
	}
	child := voidHeader(t, 8, vF+1, voidQC(vL, v.Hash))
	child.ParentHash = v.Hash
	s.put(child)
	if _, at, err := s.take(nil, nil); err != nil || at != VoidHeadChecked {
		t.Fatal(at, err)
	}
	// A bundle whose anchor is the head: it is no canonical block yet.
	if _, at, err := empty().take(&v, voidQC(vL, v.Hash), head, voidHeader(t, 6, vL-1, nil)); err != nil || at != VoidHeadChecked {
		t.Fatal(at, err)
	}
	wrong := v
	wrong.Low++
	empty().refused("certifies the head in view", &wrong, voidQC(vL, v.Hash), head)
	// One that begins above it.
	hi, lo := voidHeader(t, 12, vF+4, nil), voidHeader(t, 11, vF+3, nil)
	if _, at, err := empty().take(&v, voidQC(vF+4, hi.Hash()), hi, lo); err != nil || at != VoidHeadBelow {
		t.Fatal(at, err)
	}
	empty().refused("neither above nor below", &v, nil, hi, lo)
	empty().refused("neither above nor below", &v, voidQC(vL-1, types.Hash{1}), hi, lo)
}

func TestVoidFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, c := range []struct{ floor, want ViewNumber }{{0, vF}, {vF - 1, vF}, {vF + 7, vF + 7}} {
		e, _ := newP1Engine(t, setup, 0)
		e.voteFloor = c.floor
		e.raiseFloorOverVoid(vF)
		if got, pending := e.VoteFloor(); got != c.want || pending {
			t.Errorf("floor %d: %d %v", c.floor, got, pending)
		}
		if e.ProductionRefused(vF) == "" {
			t.Error("a block of view F could be made")
		}
	}
	e, _ := newP1Engine(t, setup, 0)
	e.StartNoJournalAbstain()
	e.raiseFloorOverVoid(vF)
	if _, pending := e.VoteFloor(); !pending || e.leastFloor != vF {
		t.Error("an abstention ended, or its least floor is", e.leastFloor)
	}
	low, head := ViewNumber(vF-1), &NamedHead{Number: 7, Hash: types.Hash{7}}
	h := p1StartHotStuff(t, setup, false)
	h.SetVoidViews(testVoid(types.Hash{7}), true, nil)
	s := &Service{engine: h, firstStartHead: head}
	if err := s.checkVoidStart(); err != nil {
		t.Error(err)
	}
	s.operatorVoteFloor = &low
	if err := s.checkVoidStart(); !errors.Is(err, ErrVoidViews) {
		t.Error(err)
	}
	s.operatorVoteFloor, head.Hash = nil, types.Hash{8}
	if err := s.checkVoidStart(); !errors.Is(err, ErrVoidViews) {
		t.Error(err)
	}
	if head.Number = 9; s.checkVoidStart() != nil {
		t.Error("a later head was refused")
	}
	if head.Number = 6; s.checkVoidStart() == nil {
		t.Error("an earlier head was taken")
	}
}

// Every function that checks the signature of a certificate, or adopts one, is known
// here with the place where the void views are applied. A new one has to be judged.
func TestEveryCertificateRoadIsJudged(t *testing.T) {
	checks := []string{"checkQCAggregate", "verifyAggregateSignature", "verifyTCAgainstMessage", "VerifyH2V4CommitQC",
		"VerifyH2V4CommitQCCarried", "VerifyH2V4Decide", "VerifyQC", "VerifyCommitQC", "VerifyQCAnyDomain", "VerifyTC", "verifyQCCached", "verifyTCCached"}
	judged := map[string]string{
		"verifyQCWithSet": "here", "verifyCommitQCWithSet": "here", "verifyTCWithSet": "here", "verifyDecide": "here", "verifyTipQC": "here",
		"checkQC": "in VerifyHeaderQC and verifyTipQC", "verifyRestoreQCLocked": "at the start (TakeVoidViews), and in applyVoidFloor",
		"verifyProfile1QCSig": "checkProfile1QC; PrewarmHeaders adopts nothing", "BuildTC": "not on profile 1; there by verifyQCAnyDomainWithSet", "verifyRestoreCommittedQCLocked": "at the start",
		"verifyViewReportQC": "voidGuard.report", "verifyViewReportTC": "voidGuard.report", "verifyViewReportEmbeddedQC": "voidGuard.report",
		"VerifyH2V4CommitQC": "by the caller", "VerifyH2V4CommitQCCarried": "by the caller", "VerifyH2V4Decide": "verifyDecide",
		"VerifyQC": "by the caller", "VerifyCommitQC": "by the caller", "VerifyQCAnyDomain": "by the caller", "VerifyTC": "by the caller",
		"verifyAggregateSignature": "by the caller", "verifyQCCached": "by the caller", "verifyTCCached": "by the caller",
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if name := entry.Name(); !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, entry.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var called string
				switch f := call.Fun.(type) {
				case *ast.Ident:
					called = f.Name
				case *ast.SelectorExpr:
					called = f.Sel.Name
				}
				if slices.Contains(checks, called) && judged[fn.Name.Name] == "" {
					t.Errorf("%s: %s checks a certificate by %s: say where the void views are applied", fset.Position(call.Pos()), fn.Name.Name, called)
				}
				return true
			})
		}
	}
}

// The value is on the disk when the start goes on: a process killed right after it
// has it at the next start, without the flag.
func TestVoidViewsSurviveKill(t *testing.T) {
	v := testVoid(types.Hash{7})
	take := func(dir string, given *VoidViews) (got *VoidViews) {
		db, err := mdbx.NewMDBX(logv3.New()).Path(dir).Open(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(context.Background(), func(tx kv.RwTx) (err error) {
			got, _, err = TakeVoidViews(tx, given, nil, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if given != nil {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
		db.Close()
		return got
	}
	if dir := os.Getenv("N42_TEST_VOID_DIR"); dir != "" {
		take(dir, &v)
	}
	dir := filepath.Join(t.TempDir(), "chaindata")
	cmd := exec.Command(os.Args[0], "-test.run=^TestVoidViewsSurviveKill$")
	cmd.Env = append(os.Environ(), "N42_TEST_VOID_DIR="+dir)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(err.Error(), "killed") {
		t.Fatalf("%v: %s", err, out)
	}
	if got := take(dir, nil); got == nil || *got != v {
		t.Fatalf("after the kill: %v", got)
	}
}
