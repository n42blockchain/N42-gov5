// Committed-head vote rule on whole fleets (rsNet, restart_e2e_test.go):
// a member lagging beyond the parent window waits and the others commit
// every view; a mixed fleet behaves exactly as one without the rule; a
// leader whose committed head conflicts with its block does not propose;
// and the C+E follow-up sibling vote (a lock below a committed QC whose
// validator set is not known exactly) is refused.
package hotstuff

import (
	"reflect"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// chFleet is an rsNet whose members (those with a chain) run the rule over
// a fake chain database: the header of every block a member imports is
// stored, and its marker follows its own commits.
type chFleet struct {
	*rsNet
	chains []*fakeCommittedChain // nil: rule off for that member
	// noImport(node, view): the member gets no import notice (and stores no
	// header) for view's block.
	noImport func(node int, view ViewNumber) bool
	// frozen(node): the member's marker no longer follows its commits.
	frozen  func(node int) bool
	applied []int // commits of n.commits already applied per member
}

func newCHFleet(t *testing.T, n int, ruleOn func(i int) bool) *chFleet {
	t.Helper()
	prev := chRetryInterval
	chRetryInterval = time.Hour // the timer never fires: event-driven, deterministic
	t.Cleanup(func() { chRetryInterval = prev })
	f := &chFleet{rsNet: newRSNet(t, n), chains: make([]*fakeCommittedChain, n), applied: make([]int, n)}
	for i := 0; i < n; i++ {
		if ruleOn(i) {
			f.chains[i] = newFakeCommittedChain(types.Hash{})
			f.nodes[i].e.SetCommittedChain(f.chains[i])
		}
	}
	return f
}

// round is rsNet.round with the import notices and headers filtered.
func (f *chFleet) round(view ViewNumber) {
	f.t.Helper()
	hash := blockHashForView(view)
	leader := int(LeaderForView(view, f.setup.vs))
	if got := f.nodes[leader].e.CurrentView(); got != view {
		f.t.Fatalf("view %d: leader %d is at view %d;%s", view, leader, got, f.views())
	}
	var parent QuorumCertificate
	for _, node := range f.nodes {
		if lq := node.e.LockedQC(); node.alive && lq.View >= parent.View {
			parent = lq
		}
	}
	for i, node := range f.nodes {
		if !node.alive || (f.noImport != nil && f.noImport(i, view)) {
			continue
		}
		if c := f.chains[i]; c != nil {
			c.add(hash, parent.BlockHash)
		}
		if err := node.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: hash, ParentHash: parent.BlockHash}); err != nil {
			f.t.Fatalf("node %d import: %v", i, err)
		}
	}
	if err := f.nodes[leader].e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: hash}); err != nil {
		f.t.Fatalf("view %d: leader %d block ready: %v", view, leader, err)
	}
	f.pump()
	f.applyCommits()
}

// applyCommits moves each member's marker to its newest commit.
func (f *chFleet) applyCommits() {
	for i, c := range f.chains {
		if c == nil || (f.frozen != nil && f.frozen(i)) {
			continue
		}
		for _, cm := range f.commits {
			if cm.node == i {
				c.commit(cm.hash)
			}
		}
		if f.nodes[i].alive {
			f.nodes[i].e.RecheckCommittedHeadWaits()
		}
	}
}

func (f *chFleet) signedAbove(node int, view ViewNumber) []rsSigned {
	var out []rsSigned
	for _, s := range f.nodes[node].signed {
		if s.view > view {
			out = append(out, s)
		}
	}
	return out
}

// A member that missed the import notices of views 5..8 (behind by more
// than its parent links reach) imports again from view 9 on, but cannot
// link those blocks to its committed head (block 4): every vote waits. The
// six others commit every view this member does not lead; its own views
// time out (its proposal waits too).
func TestCommittedHeadFleetLaggingMemberWaits(t *testing.T) {
	const n, lagger = 7, 3
	run := func(laggerRule bool) (*chFleet, uint64, uint64) {
		f := newCHFleet(t, n, func(i int) bool { return i != lagger || laggerRule })
		f.noImport = func(node int, view ViewNumber) bool { return node == lagger && view >= 5 && view <= 8 }
		f.frozen = func(node int) bool {
			return node == lagger && f.chains[lagger] != nil && f.chains[lagger].present && f.chains[lagger].head == blockHashForView(4)
		}
		wait, refused := metricCommittedHeadWait.Get(), metricCommittedHeadRefused.Get()
		for v := ViewNumber(1); v <= 30; v++ {
			if int(LeaderForView(v, f.setup.vs)) == lagger && v > 4 {
				f.timeoutRound() // its views time out (with the rule its proposal waits)
				continue
			}
			f.round(v)
		}
		return f, metricCommittedHeadWait.Get() - wait, metricCommittedHeadRefused.Get() - refused
	}
	// Fixture: without the rule the member votes again from view 9 on.
	if f, _, _ := run(false); len(f.signedAbove(lagger, 8)) == 0 {
		t.Fatal("fixture: without the rule the lagging member signed nothing above view 8")
	}
	f, waits, refusals := run(true)
	for v := ViewNumber(1); v <= 30; v++ {
		if int(LeaderForView(v, f.setup.vs)) == lagger && v > 4 {
			continue
		}
		var want types.Hash
		for i := 0; i < n; i++ {
			if i == lagger {
				continue
			}
			h, ok := f.committedBy(i, v)
			if !ok {
				t.Fatalf("view %d: member %d did not commit;%s", v, i, f.views())
			}
			if want == (types.Hash{}) {
				want = h
			} else if h != want {
				t.Fatalf("view %d: member %d committed %x, others %x", v, i, h[:4], want[:4])
			}
		}
	}
	if s := f.signedAbove(lagger, 4); len(s) != 0 {
		t.Fatalf("the lagging member signed %d votes above view 4: %+v", len(s), s)
	}
	if waits == 0 {
		t.Fatal("the lagging member's waits were not counted")
	}
	if refusals != 0 {
		t.Fatalf("refusals counted in an honest fleet: %d", refusals)
	}
}

// A fleet where members 0-3 run the rule and 4-6 do not signs and commits
// exactly what a fleet without the rule does.
func TestCommittedHeadMixedFleetUnchanged(t *testing.T) {
	const n = 7
	run := func(ruleOn func(int) bool) *chFleet {
		f := newCHFleet(t, n, ruleOn)
		for v := ViewNumber(1); v <= 24; v++ {
			f.round(v)
		}
		return f
	}
	base := run(func(int) bool { return false })
	mixed := run(func(i int) bool { return i < 4 })
	for i := 0; i < n; i++ {
		if !reflect.DeepEqual(base.nodes[i].signed, mixed.nodes[i].signed) {
			t.Fatalf("member %d signed differently with the rule on members 0-3", i)
		}
		for v := ViewNumber(1); v <= 24; v++ {
			hb, okb := base.committedBy(i, v)
			hm, okm := mixed.committedBy(i, v)
			if !okb || !okm || hb != hm {
				t.Fatalf("member %d view %d: committed %v/%x without the rule, %v/%x mixed", i, v, okb, hb[:4], okm, hm[:4])
			}
		}
	}
}

// A leader whose committed head is a block its proposal does not extend
// drops the proposal (refused, counted); nothing is signed for the view.
func TestCommittedHeadLeaderDoesNotPropose(t *testing.T) {
	f := newCHFleet(t, 4, func(int) bool { return true })
	for v := ViewNumber(1); v <= 4; v++ {
		f.round(v)
	}
	leader := int(LeaderForView(5, f.setup.vs))
	z := chHash('z', 4) // a sibling of block 4, committed in this leader's chain
	f.chains[leader].add(z, blockHashForView(3))
	f.chains[leader].commit(z)
	f.frozen = func(node int) bool { return node == leader }
	refused := metricCommittedHeadRefused.Get()
	f.round(5)
	if _, ok := f.sent[rsMsgKey{MsgProposal, 5}]; ok {
		t.Fatal("the leader proposed a block that does not extend its committed head")
	}
	if metricCommittedHeadRefused.Get() == refused {
		t.Fatal("refusal not counted")
	}
}

// C+E follow-up (a): after a validator-set change (epoch >= 1 here) the
// restart cannot verify C, so a lock below C is not raised, and a sibling
// of the committed block justified by that lower lock passes the view-only
// vote rule: one sibling vote. The committed-head rule refuses it.
func TestCommittedHeadRuleRefusesUnexactCSiblingVote(t *testing.T) {
	for _, rule := range []bool{false, true} {
		name := "rule off"
		if rule {
			name = "rule on"
		}
		t.Run(name, func(t *testing.T) {
			f := newCHFleet(t, 4, func(i int) bool { return i != rsVictim || rule })
			for v := ViewNumber(1); v <= 14; v++ {
				f.round(v)
			}
			f.stop(rsVictim)
			rec := f.record(rsVictim)
			if rec.LastCommittedQC.View != 14 || rec.View != 15 {
				t.Fatalf("record V %d C %d", rec.View, rec.LastCommittedQC.View)
			}
			// The record's lock lowered to QC(12), with its own commit vote
			// at 12 (so the lock guard passes it), below the committed 14.
			qc12, b12 := f.prepareQC(12), blockHashForView(12)
			rec.LockedQC = qc12
			rec.LastVotedView, rec.LastVotedHash = 12, b12
			rec.LastCommitVotedView, rec.LastCommitVotedHash = 12, b12
			rsWriteRecord(t, f.nodes[rsVictim].db, rec)
			if err := f.start(rsVictim); err != nil {
				t.Fatalf("restart: %v", err)
			}
			e := f.nodes[rsVictim].e
			if lock, _ := rsInstalled(e); lock.View != 12 {
				t.Fatalf("lock view %d after restart, want 12 (unexact C raises nothing)", lock.View)
			}
			if rule {
				e.SetCommittedChain(f.chains[rsVictim])
			}
			// Leader(15) proposes B', a sibling of block 13, on block 12
			// justified by QC(12).
			const view = 15
			bx := chHash('x', 15)
			leader := LeaderForView(view, f.setup.vs)
			drainOutputs(f.nodes[rsVictim].out)
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: bx, ParentHash: b12}); err != nil {
				t.Fatal(err)
			}
			prop := &Proposal{View: view, BlockHash: bx, JustifyQC: qc12, Proposer: leader,
				Signature: f.setup.keys[leader].Sign(SigningMessage(view, bx)).Marshal()}
			if err := e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgProposal, Payload: prop}}); err != nil {
				t.Logf("proposal: %v", err)
			}
			votes := am48Outs(f.nodes[rsVictim].out, view).vote
			if !rule && votes != 1 {
				t.Fatalf("fixture: without the rule the sibling got %d votes, want 1", votes)
			}
			if rule && votes != 0 {
				t.Fatalf("rule on: %d votes for a sibling of the committed block", votes)
			}
		})
	}
}
