// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 on the engine: refusals per check, the responder's choice of
// certificate, rounds that never combine, the floor journalled before the
// abstention ends, and the AM38 item-1 jump on a reported QC above the view.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// ---------------------------------------------------------------------------
// In-process network
// ---------------------------------------------------------------------------

type v14Peer struct {
	id    peer.ID
	serve func(types.Hash, peer.ID) ([]byte, bool)
}

// v14Net is an in-process ViewReportNetwork: a request reaches every peer
// synchronously; tamper (when set) rewrites or drops (false) a reply of a
// round (numbered from 1).
type v14Net struct {
	mu        sync.Mutex
	self      peer.ID
	peers     []v14Peer
	rounds    int
	penalized map[peer.ID]int
	tamper    func(round int, from peer.ID, body []byte) ([]byte, bool)
}

func newV14Net(self string) *v14Net {
	return &v14Net{self: peer.ID(self), penalized: map[peer.ID]int{}}
}

func (n *v14Net) addEngine(name string, e *ConsensusEngine) {
	n.peers = append(n.peers, v14Peer{id: peer.ID(name), serve: NewViewReportServer(e, time.Nanosecond, nil).Serve})
}

func (n *v14Net) ServeViewReports(func(types.Hash, peer.ID) ([]byte, bool)) {}

func (n *v14Net) RequestViewReports(_ context.Context, nonce types.Hash, _ time.Duration) <-chan ViewReportReply {
	n.mu.Lock()
	n.rounds++
	round, peers, tamper := n.rounds, append([]v14Peer(nil), n.peers...), n.tamper
	n.mu.Unlock()
	ch := make(chan ViewReportReply, len(peers)+4)
	for _, p := range peers {
		body, ok := p.serve(nonce, n.self)
		if !ok {
			continue
		}
		if tamper != nil {
			if body, ok = tamper(round, p.id, body); !ok {
				continue
			}
		}
		ch <- ViewReportReply{From: p.id, Body: body}
	}
	close(ch)
	return ch
}

func (n *v14Net) PenalizeViewReportPeer(pid peer.ID, _ error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.penalized[pid]++
}

func (n *v14Net) penalties(pid string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.penalized[peer.ID(pid)]
}

func v14Cfg() ViewReportConfig {
	return ViewReportConfig{RoundInterval: 2 * time.Millisecond, ReplyTimeout: time.Second}
}

// v14Requester is an abstaining (journal-less) profile-1 validator idx with
// a kv journal.
func v14Requester(t *testing.T, setup *testSetup, idx int) (*ConsensusEngine, chan EngineOutput, *dbVoteJournal) {
	t.Helper()
	e, ch := newP1Engine(t, setup, idx)
	j := &dbVoteJournal{db: memdb.NewTestDB(t)}
	e.SetVoteJournal(j)
	e.StartNoJournalAbstain()
	return e, ch, j
}

// v14Responder is profile-1 validator idx in view, locked on lock.
func v14Responder(t *testing.T, setup *testSetup, idx int, view ViewNumber, lock QuorumCertificate) *ConsensusEngine {
	t.Helper()
	e, _ := newP1Engine(t, setup, idx)
	setup.engines = setup.engines[:len(setup.engines)-1] // it answers only
	if view > 0 {
		e.RestoreState(view, lock, GenesisQC(), 0)
	}
	signedUpTo(e, lock.View)
	return e
}

func v14Collect(t *testing.T, e *ConsensusEngine, net ViewReportNetwork, cfg ViewReportConfig, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		RunViewReportCollection(ctx, e, net, cfg)
	}()
	for {
		select {
		case <-done:
			return
		case <-time.After(time.Millisecond):
			if e.collected() > 0 {
				endWithoutCommit(t, e)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Checks 1-5, one refusal each, and their peer-score class
// ---------------------------------------------------------------------------

func TestViewReportRefusalPerCheck(t *testing.T) {
	setup := newTestSetup(t, 4)
	id, vs := p1TestIdentity, setup.vs
	nonce := types.Hash{0x11}
	block := types.Hash{0x40}
	qc40, err := EncodeQC(ptrQC(p1VoteQC(t, setup, id, 40, block)))
	if err != nil {
		t.Fatal(err)
	}
	sign := func(signer int, member uint32, vm uint64, kind byte, changes types.Hash, cert []byte, n types.Hash) []byte {
		return (&ViewReport{Version: 1, Member: member, VM: vm, Kind: kind, Changes: changes, Cert: cert,
			Sig: setup.keys[signer].Sign(ViewReportPreimage(id, n, vm, kind, changes, cert)).Marshal()}).Encode()
	}
	good := sign(2, 2, 41, ViewReportKindQCVote, types.Hash{}, qc40, nonce)
	if rep, err := VerifyViewReport(good, nonce, 3, id, vs, EnterRule{}); err != nil || rep.CertView != 40 || rep.QC == nil {
		t.Fatalf("good reply refused: %v", err)
	}
	forged := p1VoteQC(t, setup, id, 40, block)
	forged.BlockHash = types.Hash{0x41} // signatures over another block
	forgedBytes, _ := EncodeQC(&forged)

	cases := []struct {
		name     string
		body     []byte
		self     ValidatorIndex
		want     error
		penalize bool
	}{
		{"1 version", append([]byte{2}, good[1:]...), 3, ErrViewReportDecode, true},
		{"1 truncated", good[:len(good)-1], 3, ErrViewReportDecode, true},
		{"1 trailing", append(append([]byte(nil), good...), 0), 3, ErrViewReportDecode, true},
		{"1 over cap", make([]byte, ViewReportBodyCap+1), 3, ErrViewReportDecode, true},
		{"2 own reply", good, 2, ErrViewReportMember, false},
		{"2 not a member", sign(2, 9, 41, ViewReportKindQCVote, types.Hash{}, qc40, nonce), 3, ErrViewReportMember, false},
		{"3 wrong nonce", sign(2, 2, 41, ViewReportKindQCVote, types.Hash{}, qc40, types.Hash{0x12}), 3, ErrViewReportSig, true},
		{"3 other key", sign(1, 2, 41, ViewReportKindQCVote, types.Hash{}, qc40, nonce), 3, ErrViewReportSig, true},
		{"4 forged QC", sign(2, 2, 41, ViewReportKindQCVote, types.Hash{}, forgedBytes, nonce), 3, ErrViewReportCert, true},
		{"4 unknown kind", sign(2, 2, 41, 4, types.Hash{}, qc40, nonce), 3, ErrViewReportCert, true},
		{"4 commit domain wrong changes", sign(2, 2, 41, ViewReportKindQCCommit, types.Hash{1}, qc40, nonce), 3, ErrViewReportCert, true},
		{"5 bound", sign(2, 2, 42, ViewReportKindQCVote, types.Hash{}, qc40, nonce), 3, ErrViewReportBound, false},
	}
	for _, c := range cases {
		_, err := VerifyViewReport(c.body, nonce, c.self, id, vs, EnterRule{})
		if !errors.Is(err, c.want) {
			t.Errorf("%s: expected %v, got %v", c.name, c.want, err)
			continue
		}
		if ViewReportPenalizes(err) != c.penalize {
			t.Errorf("%s: penalize = %v, want %v", c.name, ViewReportPenalizes(err), c.penalize)
		}
	}
}

func ptrQC(q QuorumCertificate) *QuorumCertificate { return &q }

// ---------------------------------------------------------------------------
// Responder
// ---------------------------------------------------------------------------

func TestViewReportResponderCertificate(t *testing.T) {
	setup := newTestSetup(t, 4)
	id, vs := p1TestIdentity, setup.vs
	nonce := types.Hash{0x21}
	check := func(name string, e *ConsensusEngine, kind byte, view ViewNumber, vm uint64) {
		t.Helper()
		body, err := e.BuildViewReport(nonce)
		if err != nil {
			t.Fatalf("%s: build: %v", name, err)
		}
		rep, err := VerifyViewReport(body, nonce, 3, id, vs, EnterRule{})
		if err != nil {
			t.Fatalf("%s: own report refused: %v", name, err)
		}
		if rep.Kind != kind || rep.CertView != view || rep.VM != vm {
			t.Fatalf("%s: kind %d view %d v_m %d, want kind %d view %d v_m %d", name, rep.Kind, rep.CertView, rep.VM, kind, view, vm)
		}
	}
	// A fresh node holds only the genesis QC: kind 1, v_m = min(1, 0+1).
	check("genesis", v14Responder(t, setup, 0, 0, GenesisQC()), ViewReportKindQCVote, 0, 1)
	// Vote-domain lock; v_m = cert.view + 1 when the node is further on.
	check("vote QC", v14Responder(t, setup, 0, 30, p1VoteQC(t, setup, id, 20, types.Hash{0x20})), ViewReportKindQCVote, 20, 21)
	// Commit-domain lock: kind 2, zero changes_hash (profile 1).
	check("commit QC", v14Responder(t, setup, 0, 21, p1CommitQC(t, setup, id, 20, types.Hash{0x20})), ViewReportKindQCCommit, 20, 21)
	// v_m = current view when that is lower than cert.view + 1 (a late QC
	// adopted above the view).
	low := v14Responder(t, setup, 0, 0, GenesisQC())
	low.mu.Lock()
	low.roundState.UpdateLockedQC(ptrQC(p1VoteQC(t, setup, id, 20, types.Hash{0x20})))
	low.mu.Unlock()
	check("late QC", low, ViewReportKindQCVote, 20, 1)

	// A higher TC wins; a TC at the QC's view loses the tie.
	tcEngine := v14Responder(t, setup, 0, 26, p1VoteQC(t, setup, id, 20, types.Hash{0x20}))
	tc25 := p1TC(t, setup, 25, p1VoteQC(t, setup, id, 20, types.Hash{0x20}))
	tcEngine.mu.Lock()
	tcEngine.roundState.UpdateHighestTC(&tc25)
	tcEngine.mu.Unlock()
	check("higher TC", tcEngine, ViewReportKindTC, 25, 26)
	tie := v14Responder(t, setup, 0, 26, p1VoteQC(t, setup, id, 25, types.Hash{0x25}))
	tie.mu.Lock()
	tie.roundState.UpdateHighestTC(&tc25)
	tie.mu.Unlock()
	check("tie", tie, ViewReportKindQCVote, 25, 26)

	// A lock this node cannot verify is not reported (falls back to genesis).
	bad := p1VoteQC(t, setup, id, 20, types.Hash{0x20})
	bad.BlockHash = types.Hash{0x99}
	unverifiable := v14Responder(t, setup, 0, 0, GenesisQC())
	unverifiable.RestoreState(21, bad, GenesisQC(), 0)
	check("unverifiable lock", unverifiable, ViewReportKindQCVote, 0, 1)

	// Not profile 1: no reports.
	legacy, _ := newTestEngine(t, setup, 0)
	if _, err := legacy.BuildViewReport(nonce); !errors.Is(err, ErrViewReportUnavailable) {
		t.Fatalf("legacy engine served a report: %v", err)
	}
}

// p1TC is a TC of validators 1, 2, 3 for view with highQC.
func p1TC(t *testing.T, setup *testSetup, view ViewNumber, high QuorumCertificate) TimeoutCertificate {
	t.Helper()
	msg := H2V4TimeoutSigningMessage(p1TestIdentity, view)
	q := p1QC(t, setup.keys, setup.vs, view, types.Hash{}, msg, p1Quorum(setup)...)
	return TimeoutCertificate{View: view, AggregateSignature: q.AggregateSignature, Signers: q.Signers, HighQC: high}
}

func TestViewReportServerRateLimit(t *testing.T) {
	setup := newTestSetup(t, 4)
	s := NewViewReportServer(v14Responder(t, setup, 0, 0, GenesisQC()), time.Second, nil)
	now := time.Unix(1000, 0)
	s.limiter.now = func() time.Time { return now }
	if _, ok := s.Serve(types.Hash{1}, "a"); !ok {
		t.Fatal("first request not answered")
	}
	if _, ok := s.Serve(types.Hash{2}, "a"); ok {
		t.Fatal("second request within a second answered")
	}
	if _, ok := s.Serve(types.Hash{3}, "b"); !ok {
		t.Fatal("another peer not answered")
	}
	now = now.Add(time.Second)
	if _, ok := s.Serve(types.Hash{4}, "a"); !ok {
		t.Fatal("request after a second not answered")
	}
}

// ---------------------------------------------------------------------------
// Rounds
// ---------------------------------------------------------------------------

// A completed round: W0 is the highest reported view, the floor W0 + 2 is
// journalled, and the abstention ends.
func TestViewReportCollectionSetsFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := p1TestIdentity
	e, _, j := v14Requester(t, setup, 3)
	net := newV14Net("me")
	net.addEngine("p0", v14Responder(t, setup, 0, 31, p1VoteQC(t, setup, id, 30, types.Hash{0x30})))
	net.addEngine("p1", v14Responder(t, setup, 1, 30, p1VoteQC(t, setup, id, 29, types.Hash{0x29})))
	net.addEngine("p2", v14Responder(t, setup, 2, 0, GenesisQC()))
	v14Collect(t, e, net, v14Cfg(), 5*time.Second)
	floor, pending := e.VoteFloor()
	if pending || floor != 32 {
		t.Fatalf("floor %d pending %v, want 32 (W0 30 + 2)", floor, pending)
	}
	if st := j.load(t); st.VoteFloor != 32 || st.VoteFloorPending {
		t.Fatalf("journal: floor %d pending %v", st.VoteFloor, st.VoteFloorPending)
	}
	if lock := e.LockedQC(); lock.View != 30 {
		t.Fatalf("lock %d, want the reported QC 30", lock.View)
	}
}

// Replies never combine across rounds: each round has one fresh reply from a
// different member, so no round reaches 2f+1 = 3.
func TestViewReportRoundsNeverCombine(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, _ := v14Requester(t, setup, 3)
	net := newV14Net("me")
	for i := 0; i < 3; i++ {
		net.addEngine(fmt.Sprintf("p%d", i), v14Responder(t, setup, i, 0, GenesisQC()))
	}
	net.tamper = func(round int, from peer.ID, body []byte) ([]byte, bool) {
		return body, round <= 3 && from == peer.ID(fmt.Sprintf("p%d", round-1))
	}
	v14Collect(t, e, net, v14Cfg(), 300*time.Millisecond)
	if floor, pending := e.VoteFloor(); !pending {
		t.Fatalf("a floor (%d) from replies of three different rounds", floor)
	}
}

// A reply signed over an earlier round's nonce is refused (check 3) and
// penalised: replaying round 1's replies in round 2 completes nothing.
func TestViewReportStaleNonceRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, _ := v14Requester(t, setup, 3)
	net := newV14Net("me")
	for i := 0; i < 3; i++ {
		net.addEngine(fmt.Sprintf("p%d", i), v14Responder(t, setup, i, 0, GenesisQC()))
	}
	var mu sync.Mutex
	stash := map[peer.ID][]byte{}
	net.tamper = func(round int, from peer.ID, body []byte) ([]byte, bool) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case round == 1: // only p0 answers in time; p1 and p2 answer late
			if from != "p0" {
				stash[from] = body
				return nil, false
			}
			return body, true
		case round == 2: // p0 fresh, p1 and p2 replay their round-1 replies
			if from == "p0" {
				return body, true
			}
			return stash[from], true
		}
		return nil, false
	}
	v14Collect(t, e, net, v14Cfg(), 300*time.Millisecond)
	if floor, pending := e.VoteFloor(); !pending {
		t.Fatalf("a floor (%d) from replies signed over another round's nonce", floor)
	}
	if net.penalties("p1") == 0 || net.penalties("p2") == 0 || net.penalties("p0") != 0 {
		t.Fatalf("penalties p0 %d p1 %d p2 %d", net.penalties("p0"), net.penalties("p1"), net.penalties("p2"))
	}
}

// Bound and member refusals are dropped without a penalty.
func TestViewReportUnpenalisedRefusals(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, _ := v14Requester(t, setup, 3)
	net := newV14Net("me")
	net.addEngine("p0", v14Responder(t, setup, 0, 0, GenesisQC()))
	net.addEngine("self", v14Responder(t, setup, 3, 0, GenesisQC())) // this node's own key
	v14Collect(t, e, net, v14Cfg(), 100*time.Millisecond)
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("floor from one member plus this node's own report")
	}
	if net.penalties("self") != 0 {
		t.Fatal("own reply penalised")
	}
}

// The floor is journalled before the abstention ends: a failed journal
// write keeps the node abstaining with no floor.
func TestViewReportFloorJournalledFirst(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, j := v14Requester(t, setup, 3)
	j.fail = errors.New("disk full")
	if _, _, err := e.SetViewReportFloor(11, 0); err == nil {
		t.Fatal("floor set although the journal write failed")
	}
	if floor, pending := e.VoteFloor(); !pending || floor != 0 {
		t.Fatalf("after a failed journal: floor %d pending %v, want 0 abstaining", floor, pending)
	}
	if got := e.ProductionRefused(20); got != "no_journal_abstain" {
		t.Fatalf("production at view 20: %q", got)
	}
	j.fail = nil
	floor, set, err := e.SetViewReportFloor(11, 0)
	if err != nil || !set || floor != 12 {
		t.Fatalf("floor %d set %v err %v", floor, set, err)
	}
	if st := j.load(t); st.VoteFloor != 0 || !st.VoteFloorPending || st.LeastVoteFloor != 12 {
		t.Fatalf("journal floor %d pending %v least %d before a commit", st.VoteFloor, st.VoteFloorPending, st.LeastVoteFloor)
	}
	endWithoutCommit(t, e)
	if st := j.load(t); st.VoteFloor != 12 || st.VoteFloorPending {
		t.Fatalf("journal floor %d pending %v", st.VoteFloor, st.VoteFloorPending)
	}
	// Final once set: a later round neither raises nor lowers it.
	if floor, set, _ := e.SetViewReportFloor(50, 0); set || floor != 12 {
		t.Fatalf("floor moved to %d (set %v)", floor, set)
	}
	// minFloor (CP1 VAT(q + 1)) wins over a lower VAT(N0).
	e2, _, _ := v14Requester(t, setup, 3)
	if floor, _, _ := e2.SetViewReportFloor(0, 77); floor != 77 {
		t.Fatalf("floor %d, want the CP1 minimum 77", floor)
	}
}

// TestViewReportFloorCoversOwnView: a certificate brings an abstaining member
// to view 16, and only then a round of reports gives its floor. Whatever N0
// that round had, the member must not vote in view 16, where its key may have
// signed before the record was lost.
func TestViewReportFloorCoversOwnView(t *testing.T) {
	const own ViewNumber = 16
	for _, tc := range []struct{ n0, reported, want ViewNumber }{
		{0, 2, own}, {14, 15, own}, {15, 16, own}, {16, 17, 17},
	} {
		t.Run(fmt.Sprintf("reports=%d", tc.reported), func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, ch, j := v14Requester(t, setup, 3)
			if got := ViewReportFloor(tc.n0, 0, e.EnterRule()); got != tc.reported {
				t.Fatalf("N0 %d gives floor %d, the case expects %d", tc.n0, got, tc.reported)
			}
			e7aAdvance(t, e, own)
			floor, set, err := e.SetViewReportFloor(tc.n0, 0)
			if err != nil || !set || floor != tc.want {
				t.Fatalf("floor %d set %v err %v, want %d", floor, set, err, tc.want)
			}
			endWithoutCommit(t, e)
			if st := j.load(t); st.VoteFloor != tc.want || st.VoteFloorPending {
				t.Fatalf("journalled floor %d pending %v, want %d", st.VoteFloor, st.VoteFloorPending, tc.want)
			}
			for view := own; view <= tc.want+1; view++ {
				e7aAdvance(t, e, view)
				drainOutputs(ch)
				parent := types.Hash{0xB0, byte(view - 1)}
				qc := p1VoteQC(t, setup, p1TestIdentity, view-1, parent)
				want := 0
				if view > tc.want {
					want = 1
				}
				if n := v14ProposeAndCheck(t, e, ch, setup, view, types.Hash{0xB0, byte(view)}, parent, qc); n != want {
					t.Fatalf("%d votes in view %d under floor %d, want %d", n, view, tc.want, want)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// AM38 item 1: a reported QC above the view jumps and locks
// ---------------------------------------------------------------------------

// TestViewReportQCAboveViewJumpsAndLocks: the node at view v gets a report
// with a valid QC at v+10: it locks on it, requests sync, moves to v+11, and
// casts no vote until the floor is persisted. A forged QC is ignored.
func TestViewReportQCAboveViewJumpsAndLocks(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := p1TestIdentity
	const v ViewNumber = 5
	e, ch, j := v14Requester(t, setup, 3)
	e7aAdvance(t, e, v)
	drainOutputs(ch)

	hi := types.Hash{0xA0}
	high := v14Responder(t, setup, 0, v+11, p1VoteQC(t, setup, id, v+10, hi))
	net := newV14Net("me")
	net.addEngine("p0", high)
	// One reply only: the round cannot complete, the floor stays pending.
	v14Collect(t, e, net, v14Cfg(), 50*time.Millisecond)

	if lock := e.LockedQC(); lock.View != v+10 || lock.BlockHash != hi {
		t.Fatalf("lock view %d %x, want the reported QC %d", lock.View, lock.BlockHash[:2], v+10)
	}
	if got := e.CurrentView(); got != v+11 {
		t.Fatalf("view %d, want %d", got, v+11)
	}
	outs := drainOutputs(ch)
	sync := false
	for _, o := range outs {
		if o.Type == OutputSyncRequired && o.TargetView == v+11 {
			sync = true
		}
	}
	if !sync {
		t.Fatalf("no sync request for view %d: %+v", v+11, outs)
	}
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("floor set from one reply")
	}
	// No vote while abstaining, on a proposal justified by the adopted QC.
	if n := v14ProposeAndCheck(t, e, ch, setup, v+11, types.Hash{0xA1}, hi, p1VoteQC(t, setup, id, v+10, hi)); n != 0 {
		t.Fatalf("voted %d times in view %d before the floor was journalled", n, v+11)
	}
	if st := j.load(t); st.VoteFloor != 0 || !st.VoteFloorPending {
		t.Fatalf("journal floor %d pending %v before a round completed", st.VoteFloor, st.VoteFloorPending)
	}

	// A full round: W0 = v+10, floor v+12 persisted; views above it vote.
	net.addEngine("p1", v14Responder(t, setup, 1, 0, GenesisQC()))
	net.addEngine("p2", v14Responder(t, setup, 2, 0, GenesisQC()))
	v14Collect(t, e, net, v14Cfg(), 5*time.Second)
	if floor, pending := e.VoteFloor(); pending || floor != v+12 {
		t.Fatalf("floor %d pending %v, want %d", floor, pending, v+12)
	}
	if st := j.load(t); st.VoteFloor != v+12 {
		t.Fatalf("journalled floor %d", st.VoteFloor)
	}
	e7aAdvance(t, e, v+13)
	drainOutputs(ch)
	qc12 := p1VoteQC(t, setup, id, v+12, types.Hash{0xA2})
	if n := v14ProposeAndCheck(t, e, ch, setup, v+13, types.Hash{0xA3}, types.Hash{0xA2}, qc12); n != 1 {
		t.Fatalf("no vote in view %d above the floor (%d)", v+13, n)
	}
}

func TestViewReportForgedQCIgnored(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := p1TestIdentity
	const v ViewNumber = 5
	e, ch, _ := v14Requester(t, setup, 3)
	e7aAdvance(t, e, v)
	drainOutputs(ch)

	// p0 signs a fresh report, but its QC's aggregate is over another block.
	forged := p1VoteQC(t, setup, id, v+10, types.Hash{0xB0})
	forged.BlockHash = types.Hash{0xB1}
	cert, _ := EncodeQC(&forged)
	net := newV14Net("me")
	net.peers = append(net.peers, v14Peer{id: "p0", serve: func(nonce types.Hash, _ peer.ID) ([]byte, bool) {
		return (&ViewReport{Version: 1, Member: 0, VM: uint64(v + 11), Kind: ViewReportKindQCVote, Cert: cert,
			Sig: setup.keys[0].Sign(ViewReportPreimage(id, nonce, uint64(v+11), ViewReportKindQCVote, types.Hash{}, cert)).Marshal()}).Encode(), true
	}})
	v14Collect(t, e, net, v14Cfg(), 50*time.Millisecond)
	if lock := e.LockedQC(); lock.View != 0 {
		t.Fatalf("forged QC adopted: lock %d", lock.View)
	}
	if got := e.CurrentView(); got != v {
		t.Fatalf("forged QC moved the view to %d", got)
	}
	if net.penalties("p0") == 0 {
		t.Fatal("forged certificate not penalised")
	}
}

// v14ProposeAndCheck delivers the view leader's proposal of block (parent,
// justified by justify), imports and checks it, and returns the Round-1
// votes sent.
func v14ProposeAndCheck(t *testing.T, e *ConsensusEngine, ch chan EngineOutput, setup *testSetup, view ViewNumber, block, parent types.Hash, justify QuorumCertificate) int {
	t.Helper()
	leader := int(LeaderForViewWithTenure(view, setup.vs, e.leaderTenure))
	if err := p1Deliver(e, MsgProposal, p1Proposal(setup, p1TestIdentity, view, block, justify, leader)); err != nil {
		t.Fatal(err)
	}
	p1Event(t, e, EventBlockImported, parent, types.Hash{})
	// The P1 Round-1 gate also needs this node's own execution of block.
	p1Executed(t, e, block, parent)
	p1Event(t, e, EventBlockChecked, block, parent)
	return p1Votes(ch, MsgVote)
}

// ---------------------------------------------------------------------------
// Service wiring: recover abstaining, collect, journal; a restart keeps it
// ---------------------------------------------------------------------------

type v14ServiceNet struct {
	P2PPublisher
	*v14Net
}

func v14P1Service(t *testing.T, setup *testSetup, base *Service, net *v14Net) (*Service, *ConsensusEngine) {
	t.Helper()
	s, e, _ := e7aService(t, setup, base)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	s.p2p = v14ServiceNet{v14Net: net}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	t.Cleanup(s.cancel)
	return s, e
}

func TestViewReportServiceStartCollectsAndRestartKeepsFloor(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := p1TestIdentity
	base, _ := newTestServiceWithDB(t, setup)
	net := newV14Net("p0")
	net.addEngine("p1", v14Responder(t, setup, 1, 21, p1VoteQC(t, setup, id, 20, types.Hash{0x20})))
	net.addEngine("p2", v14Responder(t, setup, 2, 0, GenesisQC()))
	net.addEngine("p3", v14Responder(t, setup, 3, 0, GenesisQC()))

	s, e := v14P1Service(t, setup, base, net)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	if _, pending := e.VoteFloor(); !pending {
		t.Fatal("journal-less start does not abstain")
	}
	s.AllowFloorFromReports()
	s.startViewReports()
	wait := func(what string, ok func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal(what)
			}
		}
	}
	wait("no floor collected", func() bool { return e.collected() == 22 })
	if st := am43Load(t, base); st.VoteFloor != 0 || !st.VoteFloorPending {
		t.Fatalf("the reports alone ended the abstention: floor %d pending %v", st.VoteFloor, st.VoteFloorPending)
	}
	commitTo(t, setup, e, 23, types.Hash{0x23}, types.Hash{0x20})
	wait("the end is not in chaindata", func() bool { return !am43Load(t, base).VoteFloorPending })
	s.cancel()
	s.wg.Wait()
	// 24 is the view that the commit of 23 entered: no vote in it either.
	if floor, pending := e.VoteFloor(); pending || floor != 24 {
		t.Fatalf("floor %d pending %v, want 24", floor, pending)
	}
	if st := am43Load(t, base); st.VoteFloor != 24 || st.VoteFloorPending {
		t.Fatalf("journal floor %d pending %v", st.VoteFloor, st.VoteFloorPending)
	}

	// Restart: the journal holds the floor; no new rounds, no abstention,
	// and an operator floor below it does not lower it.
	net.mu.Lock()
	rounds := net.rounds
	net.mu.Unlock()
	s2, e2 := v14P1Service(t, setup, base, net)
	if err := s2.SetOperatorVoteFloor(5); err != nil {
		t.Fatal(err)
	}
	if err := s2.recoverState(); err != nil {
		t.Fatal(err)
	}
	s2.AllowFloorFromReports()
	s2.startViewReports()
	s2.cancel()
	s2.wg.Wait()
	if floor, pending := e2.VoteFloor(); pending || floor != 24 {
		t.Fatalf("after restart: floor %d pending %v, want 24", floor, pending)
	}
	net.mu.Lock()
	defer net.mu.Unlock()
	if net.rounds != rounds {
		t.Fatalf("restart with a journalled floor ran %d new rounds", net.rounds-rounds)
	}
}

// A completed round names the members it counted (the floor log line's
// reports=<k> senders=[...]): 2f+1 = 3 distinct others, ascending.
func TestViewReportRoundNamesItsSenders(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _, _ := v14Requester(t, setup, 3)
	net := newV14Net("me")
	for _, i := range []int{2, 0, 1} {
		net.addEngine(fmt.Sprintf("p%d", i), v14Responder(t, setup, i, 0, GenesisQC()))
	}
	var res viewReportRoundResult
	ok, cfg := false, ViewReportConfig{ReplyTimeout: time.Second}
	cfg.defaults()
	runViewReportRound(context.Background(), e, net, types.Hash{0x5e}, cfg, func(r viewReportRoundResult) { res, ok = r, true })
	if !ok || fmt.Sprint(res.senders) != "[0 1 2]" {
		t.Fatalf("round ok %v senders %v, want [0 1 2]", ok, res.senders)
	}
	floor, set, err := e.SetViewReportFloorFrom(res.n0, 0, res.senders)
	if err != nil || !set || floor == 0 {
		t.Fatalf("floor %d set %v err %v", floor, set, err)
	}
}
