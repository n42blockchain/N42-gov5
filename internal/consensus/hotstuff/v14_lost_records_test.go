// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 with S = max(vote record, vote floor): a member answers no view
// request while its key may have signed in a view its certificates do not
// cover. testdata/v14_lost_records_5.json is the cross-client vector file
// "n42-v14-lost-records-5" (sha256: lostRecordsSHA256).

package hotstuff

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

const (
	lostRecordsSHA256      = "595a260742cc88e5f8779da53333d128dc026bd6cc3798b84c68d23996622bc2"
	lostRecordsView1SHA256 = "35f969e00258f7e2fd55c8c816b8ead4bbdbd6c8832369d4ad6684393e5666c1"
)

type lostAnswer struct {
	VM    uint64     `json:"v_m"`
	Cert  string     `json:"cert"`
	View  ViewNumber `json:"view"`
	Enter ViewNumber `json:"enter"`
}

func (a *lostAnswer) String() string {
	if a == nil {
		return "silence"
	}
	return fmt.Sprintf("%s view %d enter %d v_m %d", a.Cert, a.View, a.Enter, a.VM)
}

type lostStep struct {
	Member        *int       `json:"member"`
	Receives      string     `json:"receives"`
	Signs         *string    `json:"signs"` // null: nothing
	View          ViewNumber `json:"view"`
	HighQCView    ViewNumber `json:"high_qc_view"`
	Enters        ViewNumber `json:"enters"`
	Offered       string     `json:"offered"`
	Votes         bool       `json:"votes"`
	LosesRecord   bool       `json:"loses_record"`
	OperatorFloor ViewNumber `json:"operator_floor"`
	// Ruling 52 (h).
	CollectedFloor ViewNumber `json:"collected_floor"`
	HasBlock       string     `json:"has_block"`
	Block          string     `json:"block"`
	Restarts       bool       `json:"restarts"`
	Abstains       *bool      `json:"abstains"`
	LockAtLeast    ViewNumber `json:"lock_at_least"`
	FloorAtLeast   ViewNumber `json:"floor_at_least"`
	RestartsWith   *struct {
		View  ViewNumber `json:"view"`
		Voted ViewNumber `json:"voted"`
		Lock  ViewNumber `json:"lock"`
	} `json:"restarts_with"`
	// The vote record alone is lost; a trace of DiskShows is left on the disk.
	LosesVoteRecord bool       `json:"loses_vote_record"`
	DiskShows       ViewNumber `json:"disk_shows_view"`
	Starts          []struct {
		Floor    uint64 `json:"floor"`
		Accepted bool   `json:"accepted"`
	} `json:"starts"`
	IsAsked bool        `json:"is_asked"`
	Answer  *lostAnswer `json:"answer"`

	Asks           *int                   `json:"asks"`
	Answers        map[string]*lostAnswer `json:"answers"`
	Counted        int                    `json:"counted"`
	Floor          *ViewNumber            `json:"floor"`
	WithoutTheRule *struct {
		AnswerOf0 *lostAnswer `json:"answer_of_0"`
		Counted   int         `json:"counted"`
		Floor     ViewNumber  `json:"floor"`
		Then      string      `json:"then"`
	} `json:"without_the_rule"`
}

type lostNet struct {
	t       *testing.T
	setup   *testSetup
	engines []*ConsensusEngine
	outs    []chan EngineOutput
	qc8     QuorumCertificate
	blocks  map[string]types.Hash
	dbs     []kv.RwDB          // the vote record of each member
	waiting [4]map[string]bool // blocks here whose parent is missing
}

// lostParents are the parents of the blocks that members get by "has_block".
var lostParents = map[string]string{"P": "", "C": "P", "D": "C", "E": "D"}

func newLostNet(t *testing.T) *lostNet {
	n := &lostNet{t: t, setup: newTestSetup(t, 4), engines: make([]*ConsensusEngine, 4), outs: make([]chan EngineOutput, 4), dbs: make([]kv.RwDB, 4),
		blocks: map[string]types.Hash{"P": {0x50, 8}, "A": {0x41, 16}, "B": {0x42, 16}, "C": {0x43, 32}, "D": {0x44, 33}, "E": {0x45, 41}}}
	n.qc8 = p1VoteQC(t, n.setup, p1TestIdentity, 8, n.blocks["P"])
	for i := range n.engines {
		n.fresh(i)
	}
	return n
}

// fresh gives member i a new engine on an empty journal.
func (n *lostNet) fresh(i int) *ConsensusEngine {
	n.t.Helper()
	n.dbs[i], n.waiting[i] = memdb.NewTestDB(n.t), map[string]bool{}
	em := NewEpochManagerWithLength(n.setup.vs, 200)
	em.SetFixedSet()
	ch := make(chan EngineOutput, 256)
	e := NewConsensusEngineWithEpochManager(ValidatorIndex(i), n.setup.keys[i], em, 60000, 120000, ch)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(n.setup.vs)
	e.mu.Lock()
	e.leaderTenure = 8
	e.mu.Unlock()
	e.SetRotateOnTimeout(true, 0)
	e.SetVoteJournal(&dbVoteJournal{db: n.dbs[i]})
	n.engines[i], n.outs[i] = e, ch
	return e
}

// restart starts member i again on its own record; floor is that of the
// operator, nil for none.
func (n *lostNet) restart(i int, floor *uint64) {
	n.t.Helper()
	db := n.dbs[i]
	if err := n.start(i, db, floor); err != nil {
		n.t.Fatal(err)
	}
	n.dbs[i] = db
}

// hasBlock gives member i the block name. As in the node, a block is imported
// only on top of its imported parent and waits for it otherwise.
func (n *lostNet) hasBlock(i int, name string) {
	n.t.Helper()
	e := n.engines[i]
	n.waiting[i][name] = true
	for again := true; again; {
		again = false
		for b := range n.waiting[i] {
			parent := lostParents[b]
			e.mu.Lock()
			ready := parent == "" || e.importedBlocks[n.blocks[parent]]
			e.mu.Unlock()
			if ready {
				delete(n.waiting[i], b)
				p1Executed(n.t, e, n.blocks[b], n.blocks[parent])
				again = true
			}
		}
	}
}

// checkEnd compares what the step says of the abstention of member i.
func (n *lostNet) checkEnd(k, i int, s lostStep) {
	n.t.Helper()
	e := n.engines[i]
	floor, abstains := e.VoteFloor()
	if s.Abstains != nil && abstains != *s.Abstains {
		n.t.Fatalf("step %d: abstains %v, want %v", k, abstains, *s.Abstains)
	}
	if lock := e.LockedQC().View; lock < s.LockAtLeast || floor < s.FloorAtLeast {
		n.t.Fatalf("step %d: lock %d, floor %d, want at least %d and %d", k, lock, floor, s.LockAtLeast, s.FloorAtLeast)
	}
	if s.Abstains != nil && !*s.Abstains { // the end is durable
		st := (&dbVoteJournal{db: n.dbs[i]}).load(n.t)
		if st.VoteFloorPending || st.VoteFloor < s.FloorAtLeast || st.LockedQC.View < s.LockAtLeast {
			n.t.Fatalf("step %d: the record has pending %v, floor %d, lock %d", k, st.VoteFloorPending, st.VoteFloor, st.LockedQC.View)
		}
	}
}

func (n *lostNet) receive(i int, kind string, view ViewNumber) {
	n.t.Helper()
	rep := &VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: 8, QC: &n.qc8}
	if name, ok := strings.CutPrefix(kind, "CommitQC "); ok {
		qc := p1CommitQC(n.t, n.setup, p1TestIdentity, view, n.blocks[name])
		if err := p1Deliver(n.engines[i], MsgDecide, &Decide{View: view, BlockHash: qc.BlockHash, CommitQC: qc}); err != nil {
			n.t.Fatal(err)
		}
		return
	}
	if kind == "TC" {
		tc := p1TC(n.t, n.setup, view, n.qc8)
		rep = &VerifiedViewReport{Kind: ViewReportKindTC, CertView: view, TC: &tc}
	}
	if err := n.engines[i].AdoptViewReport(rep); err != nil {
		n.t.Fatal(err)
	}
}

// offer brings member i to view 16 (the liar passes TC(9) on), gives it the
// block name of view 16 on P and reports whether it sends a Round-1 vote.
func (n *lostNet) offer(i int, name string) bool {
	n.t.Helper()
	e, ch, h := n.engines[i], n.outs[i], n.blocks[name]
	if e.CurrentView() < 16 {
		n.receive(i, "TC", 9)
	}
	drainOutputs(ch)
	_ = p1Deliver(e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, 16, h, n.qc8, 2)) // refused above view 16
	e.noteProfile1HeaderView(h, 16)
	p1Event(n.t, e, EventBlockImported, n.blocks["P"], types.Hash{})
	p1Executed(n.t, e, h, n.blocks["P"])
	p1Event(n.t, e, EventBlockChecked, h, n.blocks["P"])
	return p1Votes(ch, MsgVote) == 1
}

// answer is member i's verified report to asker, nil for silence.
func (n *lostNet) answer(i, asker int, serve func(types.Hash) ([]byte, error)) *lostAnswer {
	n.t.Helper()
	nonce := types.Hash{0x77}
	body, err := serve(nonce)
	if err != nil {
		if !errors.Is(err, ErrViewReportWithheld) {
			n.t.Fatalf("member %d: %v", i, err)
		}
		return nil
	}
	rep, err := VerifyViewReport(body, nonce, ValidatorIndex(asker), p1TestIdentity, n.setup.vs, n.engines[asker].EnterRule())
	if err != nil {
		n.t.Fatalf("report of member %d: %v", i, err)
	}
	a := &lostAnswer{VM: rep.VM, Cert: "TC", View: rep.CertView, Enter: rep.Enter}
	switch {
	case rep.CertView == 0:
		a.Cert = "genesis QC"
	case rep.Kind == ViewReportKindQCVote:
		a.Cert = "PrepareQC"
	}
	return a
}

// ask returns the verified answer of every other member and the floor member
// asker gets from complete rounds (nil: none completes).
func (n *lostNet) ask(asker int, forged map[int][]byte) (map[string]*lostAnswer, *ViewNumber) {
	n.t.Helper()
	got, net := map[string]*lostAnswer{}, newV14Net(fmt.Sprintf("p%d", asker))
	for i, e := range n.engines {
		if i == asker {
			continue
		}
		serve := e.BuildViewReport
		if _, ok := forged[i]; ok {
			serve = func(x types.Hash) ([]byte, error) { return n.genesisReport(i, x), nil }
		}
		net.addServer(fmt.Sprintf("p%d", i), serve)
		got[fmt.Sprint(i)] = n.answer(i, asker, serve)
	}
	v14Collect(n.t, n.engines[asker], net, v14Cfg(), 300*time.Millisecond)
	if floor, pending := n.engines[asker].VoteFloor(); !pending {
		return got, &floor
	}
	return got, nil
}

// genesisReport is what a member without a certificate reported before the
// rule: the genesis QC, v_m 1, signed with its own key.
func (n *lostNet) genesisReport(i int, nonce types.Hash) []byte {
	n.t.Helper()
	em := NewEpochManagerWithLength(n.setup.vs, 200)
	em.SetFixedSet()
	e := NewConsensusEngineWithEpochManager(ValidatorIndex(i), n.setup.keys[i], em, 60000, 120000, make(chan EngineOutput, 8))
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(n.setup.vs)
	body, err := e.BuildViewReport(nonce)
	if err != nil {
		n.t.Fatal(err)
	}
	return body
}

func (n *v14Net) addServer(name string, build func(types.Hash) ([]byte, error)) {
	n.peers = append(n.peers, v14Peer{id: peer.ID(name), serve: func(nonce types.Hash, _ peer.ID) ([]byte, bool) {
		body, err := build(nonce)
		return body, err == nil
	}})
}

// startOver starts a member without a vote record over a database that shows
// view, with the operator floor. The trace is the header of a block that was
// received and never committed: in gov5 the certificates are part of the vote
// record and are lost with it (TestVoteStoreLostAloneNeverAllowsASecondVote).
func (n *lostNet) startOver(view ViewNumber, floor uint64) error {
	n.t.Helper()
	base, _ := newTestServiceWithDB(n.t, n.setup)
	storeHeader(n.t, base, 0, 0, 0)
	storeHeader(n.t, base, 1, view, 1)
	_, err := floorStartErr(n.t, n.setup, base, floor)
	if err != nil && !strings.Contains(err.Error(), fmt.Sprintf("blocks up to view %d", view)) {
		n.t.Fatalf("floor %d refused for another reason: %v", floor, err)
	}
	return err
}

// TestLostRecordOfViewOneVectors: the same loss with the lowest view a member
// can sign in. A trace of view 1 refuses the floors 0 and 1. Above them the
// member starts and does not vote in view 1. The control shows the second
// vote that floor 0 would allow.
func TestLostRecordOfViewOneVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/v14_lost_records_view1.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != lostRecordsView1SHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, lostRecordsView1SHA256)
	}
	var file struct {
		Schema  string `json:"schema"`
		Vectors []struct {
			Name  string     `json:"name"`
			Steps []lostStep `json:"steps"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-v14-lost-records-view-1" || len(file.Vectors) != 2 {
		t.Fatalf("schema %q, %d vectors", file.Schema, len(file.Vectors))
	}
	// votes offers block name of view 1 on genesis to member i.
	votes := func(n *lostNet, i int, name string) bool {
		e, ch, h := n.engines[i], n.outs[i], types.Hash{name[0], 1}
		drainOutputs(ch)
		_ = p1Deliver(e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, 1, h, GenesisQC(), 0)) // may be refused
		e.noteProfile1HeaderView(h, 1)
		p1Executed(t, e, h, p1TestIdentity.GenesisHash)
		p1Event(t, e, EventBlockChecked, h, p1TestIdentity.GenesisHash)
		return p1Votes(ch, MsgVote) == 1
	}
	for _, v := range file.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			n := newLostNet(t)
			sign, loss := v.Steps[0], v.Steps[1]
			i := *sign.Member
			if sign.Offered != "" {
				if got := votes(n, i, sign.Offered); got != sign.Votes {
					t.Fatalf("voted %v, want %v", got, sign.Votes)
				}
			} else if err := timeoutNow(n.engines[i]); err != nil || n.engines[i].roundState.HighestTimeoutView() != sign.View {
				t.Fatalf("Timeout(%d): %v", sign.View, err)
			}
			if len(loss.Starts) != 4 || loss.WithoutTheRule == nil {
				t.Fatalf("%d starts, control %v", len(loss.Starts), loss.WithoutTheRule)
			}
			for _, st := range loss.Starts {
				if err := n.startOver(loss.DiskShows, st.Floor); (err == nil) != st.Accepted {
					t.Errorf("floor %d: %v, want accepted %v", st.Floor, err, st.Accepted)
				}
				if !st.Accepted {
					continue
				}
				n.fresh(i).SetOperatorVoteFloor(ViewNumber(st.Floor))
				if votes(n, i, "B") {
					t.Errorf("floor %d: votes in view 1", st.Floor)
				}
				if err := timeoutNow(n.engines[i]); err != nil || n.engines[i].roundState.HighestTimeoutView() != 1 {
					t.Errorf("floor %d: no Timeout in view 1: %v", st.Floor, err)
				}
			}
			n.fresh(i).SetOperatorVoteFloor(loss.WithoutTheRule.Floor)
			if !votes(n, i, "B") {
				t.Fatalf("control without the rule: no vote (%s)", loss.WithoutTheRule.Then)
			}
		})
	}
}

// TestV14LostRecordVectors replays the cases on real engines. It does not
// stop at a wrong answer, so a run against code without the rule shows what
// follows from it: the floor 8 and the second Round-1 vote in view 16.
func TestV14LostRecordVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/v14_lost_records_5.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != lostRecordsSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, lostRecordsSHA256)
	}
	var file struct {
		Schema  string `json:"schema"`
		Vectors []struct {
			Name  string     `json:"name"`
			Steps []lostStep `json:"steps"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-v14-lost-records-5" || len(file.Vectors) != 10 {
		t.Fatalf("schema %q, %d vectors", file.Schema, len(file.Vectors))
	}
	for _, withRule := range []bool{true, false} {
		for _, v := range file.Vectors {
			control := slices.ContainsFunc(v.Steps, func(s lostStep) bool { return s.WithoutTheRule != nil })
			if !withRule && !control {
				continue
			}
			t.Run(fmt.Sprintf("%s/rule=%v", v.Name, withRule), func(t *testing.T) {
				n, controls := newLostNet(t), 0
				for k, s := range v.Steps {
					if s.Asks != nil {
						want, counted, floor, forged := s.Answers, s.Counted, s.Floor, map[int][]byte(nil)
						if w := s.WithoutTheRule; !withRule && w != nil {
							want = map[string]*lostAnswer{"0": w.AnswerOf0, "2": s.Answers["2"], "3": s.Answers["3"]}
							counted, floor, forged = w.Counted, &w.Floor, map[int][]byte{0: nil}
						}
						got, gotFloor := n.ask(*s.Asks, forged)
						for id, a := range want {
							if got[id].String() != a.String() {
								t.Errorf("step %d: member %s answers %v, want %v", k, id, got[id], a)
							}
						}
						answered := 0
						for _, a := range got {
							if a != nil {
								answered++
							}
						}
						if answered != counted {
							t.Errorf("step %d: %d reports, want %d", k, answered, counted)
						}
						if (gotFloor == nil) != (floor == nil) || (floor != nil && *gotFloor != *floor) {
							t.Errorf("step %d: floor %v, want %v", k, lostFloor(gotFloor), lostFloor(floor))
						}
						if forged != nil {
							// "member 1 votes B in view 16, its second Round-1 vote there"
							if !n.offer(*s.Asks, "B") {
								t.Fatalf("step %d: without the rule: no second vote (%s)", k, s.WithoutTheRule.Then)
							}
							controls++
							break
						}
						continue
					}
					i := *s.Member
					signs := s.Signs != nil
					if s.LosesVoteRecord {
						if len(s.Starts) == 0 {
							t.Fatalf("step %d: no starts", k)
						}
						for _, st := range s.Starts {
							if err := n.startOver(s.DiskShows, st.Floor); (err == nil) != st.Accepted {
								t.Errorf("step %d: floor %d: %v, want accepted %v", k, st.Floor, err, st.Accepted)
							}
						}
						n.fresh(i)
						if w := s.WithoutTheRule; !withRule && w != nil {
							// "member 1 votes B in view 16, its second Round-1 vote there"
							n.engines[i].SetOperatorVoteFloor(w.Floor)
							if !n.offer(i, "B") {
								t.Fatalf("step %d: without the rule: no second vote (%s)", k, w.Then)
							}
							controls++
							break
						}
						continue
					}
					switch {
					case s.RestartsWith != nil:
						if s.RestartsWith.Lock != 8 {
							t.Fatalf("step %d: lock %d, only QC(8) is known", k, s.RestartsWith.Lock)
						}
						e := n.fresh(i)
						e.RestoreState(s.RestartsWith.View, n.qc8, GenesisQC(), 0)
						e.RestoreVoteCommitments(s.RestartsWith.Voted, n.blocks["P"], 0, types.Hash{})
					case s.IsAsked:
						if got := n.answer(i, (i+1)%4, n.engines[i].BuildViewReport); got.String() != s.Answer.String() {
							t.Errorf("step %d: member %d answers %v, want %v", k, i, got, s.Answer)
						}
					case s.LosesRecord:
						n.fresh(i).StartNoJournalAbstain()
					case s.OperatorFloor > 0:
						floor := uint64(s.OperatorFloor)
						n.restart(i, &floor)
					case s.Receives != "":
						n.receive(i, strings.TrimSpace(s.Receives+" "+s.Block), s.View)
						if got := n.engines[i].CurrentView(); got != s.Enters {
							t.Fatalf("step %d: member %d enters %d, want %d", k, i, got, s.Enters)
						}
					case s.CollectedFloor > 0:
						if floor, set, err := n.engines[i].SetViewReportFloor(0, s.CollectedFloor); err != nil || !set || floor != s.CollectedFloor {
							t.Fatalf("step %d: floor %d set %v err %v, want %d", k, floor, set, err, s.CollectedFloor)
						}
					case s.HasBlock != "":
						n.hasBlock(i, s.HasBlock)
					case s.Restarts:
						n.restart(i, nil)
					case !signs && s.Offered == "" && s.View > 0:
						// "signs": null. Nothing leaves the member, whatever makes it act.
						drainOutputs(n.outs[i])
						if err := timeoutNow(n.engines[i]); err != nil {
							t.Fatal(err)
						}
						for _, o := range drainOutputs(n.outs[i]) {
							if o.Message != nil {
								t.Fatalf("step %d: member %d sent a message of type %v", k, i, o.Message.Type)
							}
						}
						if got := n.engines[i].roundState.HighestTimeoutView(); got != 0 {
							t.Fatalf("step %d: member %d recorded Timeout(%d)", k, i, got)
						}
						if _, err := n.engines[i].signLockedForTest(); !errors.Is(err, errAbstaining) {
							t.Fatalf("step %d: member %d can sign: %v", k, i, err)
						}
					case signs:
						if *s.Signs != "Timeout" {
							t.Fatalf("step %d: signs %q", k, *s.Signs)
						}
						drainOutputs(n.outs[i])
						if err := timeoutNow(n.engines[i]); err != nil {
							t.Fatal(err)
						}
						for _, o := range drainOutputs(n.outs[i]) {
							if o.Message == nil {
								continue
							}
							if tm, ok := o.Message.Payload.(*TimeoutMessage); ok && s.HighQCView > 0 && tm.HighQC.View != s.HighQCView {
								t.Fatalf("step %d: high QC of view %d, want %d", k, tm.HighQC.View, s.HighQCView)
							}
						}
						if got := n.engines[i].roundState.HighestTimeoutView(); got != s.View {
							t.Fatalf("step %d: Timeout(%d), want %d", k, got, s.View)
						}
					case s.Offered != "":
						if got := n.offer(i, s.Offered); got != s.Votes {
							t.Errorf("step %d: member %d offered %s in view %d: voted %v, want %v", k, i, s.Offered, s.View, got, s.Votes)
						}
					default:
						t.Fatalf("step %d: unknown step %+v", k, s)
					}
					n.checkEnd(k, i, s)
				}
				if !withRule && controls != 1 {
					t.Fatalf("%d control rounds, want 1", controls)
				}
			})
		}
	}
}

func lostFloor(f *ViewNumber) string {
	if f == nil {
		return "none"
	}
	return fmt.Sprint(*f)
}

// TestV14FloorFromReportsWithholds: a floor set while the engine runs counts
// at once. The member stays silent until a certificate enters its floor.
func TestV14FloorFromReportsWithholds(t *testing.T) {
	n := newLostNet(t)
	e := n.fresh(1)
	e.StartNoJournalAbstain()
	if floor, set, err := e.SetViewReportFloor(24, 0); err != nil || !set || floor != 32 {
		t.Fatalf("floor %d set %v err %v, want 32", floor, set, err)
	}
	endWithoutCommit(t, e)
	for _, c := range []struct {
		tc     ViewNumber
		silent bool
	}{{0, true}, {16, true}, {24, false}} { // enters 1, 24 and 32
		if c.tc > 0 {
			n.receive(1, "TC", c.tc)
		}
		_, err := e.BuildViewReport(types.Hash{0x01})
		if silent := errors.Is(err, ErrViewReportWithheld); silent != c.silent || (err != nil && !silent) || e.ViewReportsWithheld() != c.silent {
			t.Fatalf("after TC(%d): err %v, want silent %v", c.tc, err, c.silent)
		}
	}
}

// TestV14FloorInRecordWithholdsAfterRestart: the floor on disk counts as a
// signed view after a restart, also when the vote record itself is covered.
func TestV14FloorInRecordWithholdsAfterRestart(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	b9 := types.Hash{0x09}
	qc9 := p1VoteQC(t, setup, p1TestIdentity, 9, b9)
	restartSaveJournal(t, base, &ConsensusState{View: 10, LockedQC: qc9, LastCommittedQC: GenesisQC(),
		LastVotedView: 9, LastVotedHash: b9, VoteFloor: 11})
	e := lostStart(t, setup, base, -1)
	if _, err := e.BuildViewReport(types.Hash{0x02}); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("QC(9) enters 10, floor 11: answered (%v)", err)
	}
	tc := p1TC(t, setup, 10, qc9)
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, CertView: 10, TC: &tc}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.BuildViewReport(types.Hash{0x03}); err != nil {
		t.Fatalf("TC(10) enters the floor 11: %v", err)
	}
}

// lostStart recovers profile-1 validator 0 over base, with the operator
// floor when it is not negative.
func lostStart(t *testing.T, setup *testSetup, base *Service, floor int64) *ConsensusEngine {
	t.Helper()
	s, e, _ := e7aService(t, setup, base)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	if floor >= 0 {
		if err := s.SetOperatorVoteFloor(uint64(floor)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	return e
}

// TestV14NewChainNeedsAStatement: members of a brand-new chain do not answer
// each other while they abstain, so none of them gets a floor. With the
// operators' statement (--consensus.vote-floor 0) a member answers at once.
func TestV14NewChainNeedsAStatement(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	if e := lostStart(t, setup, base, -1); !e.ViewReportsWithheld() {
		t.Fatal("a member without record and floor answers view requests")
	}
	n := newLostNet(t)
	for i := range n.engines {
		n.engines[i].StartNoJournalAbstain()
	}
	if got, floor := n.ask(0, nil); floor != nil || got["1"] != nil || got["2"] != nil || got["3"] != nil {
		t.Fatalf("a new chain started without a statement: floor %v", *floor)
	}
	other, _ := newTestServiceWithDB(t, setup)
	e := lostStart(t, setup, other, 0)
	if _, err := e.BuildViewReport(types.Hash{0x04}); err != nil {
		t.Fatalf("floor 0 on a new chain: %v", err)
	}
}

// TestV14FloorZeroLeftInTheCommandLine: a member that restarts with
// --consensus.vote-floor 0 keeps its record byte for byte and answers by it.
func TestV14FloorZeroLeftInTheCommandLine(t *testing.T) {
	b9 := types.Hash{0x09}
	for _, c := range []struct {
		name          string
		timeout       ViewNumber
		floor, want   ViewNumber
		answerRefused bool
	}{
		{"record covered", 10, 0, 0, false},
		{"record not covered", 12, 0, 0, true},
		{"floor on disk not covered", 10, 20, 20, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			base, _ := newTestServiceWithDB(t, setup)
			qc9 := p1VoteQC(t, setup, p1TestIdentity, 9, b9)
			restartSaveJournal(t, base, &ConsensusState{View: 10, LockedQC: qc9, LastCommittedQC: GenesisQC(),
				LastVotedView: 9, LastVotedHash: b9, HighestTimeoutView: c.timeout, VoteFloor: c.floor})
			// The first start may complete the record (entry certificate).
			lostStart(t, setup, base, -1)
			before := floorRaw(t, base.db)
			e := lostStart(t, setup, base, 0)
			if !bytes.Equal(floorRaw(t, base.db), before) {
				t.Fatal("floor 0 changed the record on disk")
			}
			if floor, pending := e.VoteFloor(); floor != c.want || pending {
				t.Fatalf("floor %d pending %v, want %d", floor, pending, c.want)
			}
			if v, h, _, _ := e.roundState.VoteCommitments(); v != 9 || h != b9 {
				t.Fatalf("vote record %d %x, want view 9", v, h[:2])
			}
			if got := e.roundState.HighestTimeoutView(); got != c.timeout {
				t.Fatalf("highest Timeout %d, want %d", got, c.timeout)
			}
			_, err := e.BuildViewReport(types.Hash{0x05})
			if refused := errors.Is(err, ErrViewReportWithheld); refused != c.answerRefused || (err != nil && !refused) {
				t.Fatalf("answer: err %v, want refused %v", err, c.answerRefused)
			}
		})
	}
}

// TestV14FloorZeroRefusedOnASnapshotStart: zero is below the CP1 minimum on a
// datadir from a snapshot bundle, at the first start and at a later one, and
// a refused start changes nothing on disk.
func TestV14FloorZeroRefusedOnASnapshotStart(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	cp1WriteQ(t, base, 100)
	refused := func(when string) {
		t.Helper()
		s, _, _ := e7aService(t, setup, base)
		if err := s.SetOperatorVoteFloor(0); err != nil {
			t.Fatal(err)
		}
		if err := s.recoverState(); err == nil || !strings.Contains(err.Error(), "below VAT(q + 1)") {
			t.Fatalf("%s: floor 0 not refused (%v)", when, err)
		}
	}
	refused("first start")
	if st := am43Load(t, base); st != nil {
		t.Fatalf("a refused start wrote a record: %+v", st)
	}
	am43Start(t, setup, base, 150)
	before := floorRaw(t, base.db)
	refused("restart with floor 150 on disk")
	if !bytes.Equal(floorRaw(t, base.db), before) {
		t.Fatal("a refused start changed the record")
	}
}

// TestV14ReportCoversWhatIsSignedWhileRunning: the restored view 20 lies above
// every certificate held (a v1.3 record: entered by a TC, entry not recorded).
// The start is consistent, since nothing was signed there yet. After its
// Timeout(20) the member must not report the enter 10 of QC(9).
func TestV14ReportCoversWhatIsSignedWhileRunning(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	b9 := types.Hash{0x09}
	qc9 := p1VoteQC(t, setup, p1TestIdentity, 9, b9)
	restartSaveJournal(t, base, &ConsensusState{View: 20, LockedQC: qc9, LastCommittedQC: GenesisQC(), LastVotedView: 9, LastVotedHash: b9})
	e := lostStart(t, setup, base, -1)
	if _, err := e.BuildViewReport(types.Hash{0x06}); err != nil {
		t.Fatalf("nothing signed above QC(9): %v", err)
	}
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	if got := e.roundState.HighestTimeoutView(); got != 20 {
		t.Fatalf("Timeout(%d), want 20", got)
	}
	if _, err := e.BuildViewReport(types.Hash{0x07}); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("Timeout(20) signed, best certificate enters 10: answered (%v)", err)
	}
	tc := p1TC(t, setup, 20, qc9)
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, CertView: 20, TC: &tc}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.BuildViewReport(types.Hash{0x08}); err != nil {
		t.Fatalf("TC(20) covers Timeout(20): %v", err)
	}
}

// TestV14StartRuleCountsHeldCertificatesOnly: a committed QC that fails its
// check at the start is not installed, so it is no part of E.
func TestV14StartRuleCountsHeldCertificatesOnly(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	bad := p1CommitQC(t, setup, p1TestIdentity, 9, types.Hash{0x09})
	bad.BlockHash = types.Hash{0x99} // the signatures are for another block
	restartSaveJournal(t, base, &ConsensusState{View: 10, LockedQC: GenesisQC(), LastCommittedQC: bad, HighestTimeoutView: 10})
	e := lostStart(t, setup, base, -1)
	if got := e.roundState.LastCommittedQC().View; got != 0 {
		t.Fatalf("the failed committed QC(%d) was installed", got)
	}
	if enter, signed := e.startRule(am43Load(t, base)); enter >= signed {
		t.Fatalf("E %d S %d: the failed QC counts as held", enter, signed)
	}
	if _, err := e.BuildViewReport(types.Hash{0x0b}); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("Timeout(10) signed, only genesis held: answered (%v)", err)
	}
}

// TestV14StalledMembersStillAnswer: a chain that stalls does not silence its
// members. Each entered the stalled view by a certificate, which covers the
// Timeouts it signs there, so a member wiped during the stall gets its floor.
func TestV14StalledMembersStillAnswer(t *testing.T) {
	n := newLostNet(t)
	for i := range n.engines {
		n.receive(i, "TC", 9) // view 16
		for k := 0; k < 3; k++ {
			if err := timeoutNow(n.engines[i]); err != nil {
				t.Fatal(err)
			}
		}
		if got := n.engines[i].roundState.HighestTimeoutView(); got != 16 {
			t.Fatalf("member %d: Timeout(%d), want 16", i, got)
		}
	}
	n.fresh(1).StartNoJournalAbstain()
	got, floor := n.ask(1, nil)
	for _, id := range []string{"0", "2", "3"} {
		if a := got[id]; a == nil || a.Enter != 16 {
			t.Fatalf("member %s in the stalled view 16 answers %v", id, a)
		}
	}
	if floor == nil || *floor != 24 {
		t.Fatalf("floor %s, want VAT(16) = 24", lostFloor(floor))
	}
}

// reportNet keeps the handler a service installs.
type reportNet struct {
	v14ServiceNet
	serve func(types.Hash, peer.ID) ([]byte, bool)
}

func (n *reportNet) ServeViewReports(h func(types.Hash, peer.ID) ([]byte, bool)) { n.serve = h }

// TestV14SafetyHaltSilencesViewReports: a member halted by a conflicting
// commit answers no view request, neither in that run nor after a restart
// with the halt file. Without the halt the same member answers.
func TestV14SafetyHaltSilencesViewReports(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	dir := t.TempDir()
	start := func() (*Service, *reportNet) {
		s, e := v14P1Service(t, setup, base, newV14Net("p0"))
		net := &reportNet{v14ServiceNet: v14ServiceNet{v14Net: newV14Net("p0")}}
		s.p2p = net
		s.engine.SetDataDir(dir)
		if err := s.SetOperatorVoteFloor(0); err != nil {
			t.Fatal(err)
		}
		s.restoreSafetyHalt(dir)
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		if e.ViewReportsWithheld() {
			t.Fatal("the member withholds for another reason")
		}
		s.startViewReports()
		return s, net
	}
	s, net := start()
	if _, ok := net.serve(types.Hash{1}, "a"); !ok {
		t.Fatal("no answer before the halt")
	}
	conflict := &consensus.ConflictingCommitError{Target: types.Hash{0xbb}, TargetNumber: 9, Height: 9,
		Committed: types.Hash{0xaa}, Incoming: types.Hash{0xbb}, CommittedHead: types.Hash{0xaa}, CommittedHeadNumber: 9}
	if !s.handleCommitConflict(conflict, 12, types.Hash{0xbb}, "test") {
		t.Fatal("no halt")
	}
	if _, ok := net.serve(types.Hash{2}, "b"); ok {
		t.Fatal("a halted member answered a view request")
	}
	s2, net2 := start()
	if !s2.SafetyHalted() {
		t.Fatal("not halted after the restart")
	}
	if _, ok := net2.serve(types.Hash{3}, "c"); ok {
		t.Fatal("a halted member answered a view request after a restart")
	}
	if err := os.Remove(SafetyHaltFilePath(dir)); err != nil {
		t.Fatal(err)
	}
	if _, net3 := start(); true {
		if _, ok := net3.serve(types.Hash{4}, "d"); !ok {
			t.Fatal("no answer after the operator ended the halt")
		}
	}
}
