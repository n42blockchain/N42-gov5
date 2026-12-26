// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
)

var ownKinds = []ConsensusMsgType{MsgVote, MsgCommitVote, MsgProposal, MsgTimeout, MsgNewView}

// ownMessage is a message in the name of member 1, signed by signer.
func (n *opNode) ownMessage(typ ConsensusMsgType, view ViewNumber, block types.Hash, signer int) *ConsensusMsg {
	n.t.Helper()
	key := n.setup.keys[signer]
	m := &ConsensusMsg{Type: typ}
	switch typ {
	case MsgVote:
		m.Payload = &Vote{View: view, BlockHash: block, Voter: 1, Signature: key.Sign(n.e.voteSigningMessage(view, block)).Marshal()}
	case MsgCommitVote:
		m.Payload = &CommitVote{View: view, BlockHash: block, Voter: 1, Signature: key.Sign(n.e.commitSigningMessage(view, block)).Marshal()}
	case MsgProposal:
		p := p1Proposal(n.setup, p1TestIdentity, view, block, GenesisQC(), signer)
		p.Proposer = 1
		m.Payload = p
	case MsgTimeout:
		m.Payload = signedTimeout(n.e, n.setup, view, 1, signer)
	case MsgNewView:
		m.Payload = &NewViewMsg{View: view, TimeoutCert: p1TC(n.t, n.setup, view-1, GenesisQC()), Leader: 1,
			Signature: key.Sign(n.e.newViewSigningMessage(view)).Marshal()}
	default:
		n.t.Fatalf("type %v", typ)
	}
	return m
}

// takes gives the engine a message. What the engine makes of it otherwise is not asked.
func (n *opNode) takes(m *ConsensusMsg) {
	_ = n.e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: *m})
}

func (n *opNode) hears(typ ConsensusMsgType, view ViewNumber, block types.Hash) {
	n.t.Helper()
	n.takes(n.ownMessage(typ, view, block, 1))
}

// note is the note in chaindata.
func (n *opNode) note() (o *ownHeard) {
	n.t.Helper()
	if err := n.db.View(context.Background(), func(tx kv.Tx) (err error) {
		o, err = loadOwnHeard(tx)
		return err
	}); err != nil {
		n.t.Fatal(err)
	}
	return o
}

func (n *opNode) mustSign(what string) {
	n.t.Helper()
	if _, pending := n.e.VoteFloor(); pending || !n.signs() {
		n.t.Fatalf("%s: pending %v, or it signs nothing", what, pending)
	}
}

// mustBeHalted checks the halt over a restart, and that a commit does not end it.
func (n *opNode) mustBeHalted(above ViewNumber) {
	n.t.Helper()
	for _, what := range []string{"at once", "after a restart"} {
		if _, err := os.Stat(SafetyHaltFilePath(n.dir)); err != nil || !n.s.SafetyHalted() {
			n.t.Fatalf("%s: halted %v, file %v", what, n.s.SafetyHalted(), err)
		}
		n.commit(above + 1)
		n.mustAbstain(what)
		n.mustStart(nil)
	}
}

// haltFileSays returns the halt file, which must have text. Outside the encoded note it
// does not speak of moving the file.
func (n *opNode) haltFileSays(text string) string {
	n.t.Helper()
	body, err := os.ReadFile(SafetyHaltFilePath(n.dir))
	words := regexp.MustCompile("(?m)^"+ownNotePrefix+".*$").ReplaceAllString(string(body), "")
	if err != nil || !strings.Contains(string(body), text) || strings.Contains(strings.ToLower(words), "mov") {
		n.t.Fatalf("halt file %q, %v; want %q", body, err, text)
	}
	return string(body)
}

// withoutHaltFile starts the member after its halt file is gone.
func (n *opNode) withoutHaltFile() {
	n.t.Helper()
	n.stop()
	if err := os.Rename(SafetyHaltFilePath(n.dir), SafetyHaltFilePath(n.dir)+".moved"); err != nil {
		n.t.Fatal(err)
	}
	n.mustStart(nil)
}

// ownRecord is the record of a member in view 49 that signed with every kind.
var ownVoted, ownCommitted = types.Hash{0x49}, types.Hash{0x48}

func ownRecordNode(t *testing.T, separate bool) *opNode {
	t.Helper()
	n := newOpNode(t, separate)
	n.setRecord(&ConsensusState{View: 49, LockedQC: p1VoteQC(t, n.setup, p1TestIdentity, 48, ownCommitted), LastCommittedQC: GenesisQC(),
		LastVotedView: 49, LastVotedHash: ownVoted, LastCommitVotedView: 48, LastCommitVotedHash: ownCommitted,
		HighestTimeoutView: 49, SealReservedView: 49, SealReservedHash: ownVoted, VoteFloorZero: true})
	n.mustStart(nil)
	n.mustSign("the record")
	return n
}

// signingMembers are the ways to be a member that signs.
var signingMembers = map[string]func(*testing.T, bool) *opNode{
	"intact record": ownRecordNode,
	"floor on an intact record": func(t *testing.T, separate bool) *opNode {
		n := ownRecordNode(t, separate)
		n.mustStart(opFloor(55))
		n.mustSign("with a floor")
		return n
	},
	"ended abstention": func(t *testing.T, separate bool) *opNode {
		n := newOpNode(t, separate)
		n.mustStart(opFloor(20))
		n.commit(21)
		n.mustSign("after the end")
		return n
	},
}

// An own message above everything in the record of a signing member: it waits for a
// commit above that view, over a restart too.
func TestOwnMessageAboveTheRecord(t *testing.T) {
	const V = 90
	for name, member := range signingMembers {
		for _, separate := range []bool{false, true} {
			for _, typ := range ownKinds {
				t.Run(fmt.Sprintf("%s/separate=%v/%v", name, separate, typ), func(t *testing.T) {
					n := member(t, separate)
					defer n.stop()
					lines := testlog.Lines(t, signedElsewhere, func() {
						for range 3 {
							n.hears(typ, V, types.Hash{0x90})
						}
					})
					if len(lines) != 1 || !strings.Contains(lines[0], fmt.Sprintf("view=%d", V)) {
						t.Errorf("lines %q, want one that names the view", lines)
					}
					n.mustAbstain("at once")
					if o := n.note(); o == nil || o.View != V || o.Above != V || !o.Counts || o.Halt != ownHaltNone || len(o.Message) == 0 {
						t.Fatalf("note %+v", o)
					}
					n.mustStart(nil)
					n.mustAbstain("after a restart")
					n.comesBack(V)
				})
			}
		}
	}
}

// The same above a floor that the operator gave: the view takes its place.
func TestOwnMessageAboveAGivenFloor(t *testing.T) {
	const F, V = 20, 26
	for _, separate := range []bool{false, true} {
		for _, typ := range ownKinds {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("separate=%v/%v/restart=%v", separate, typ, restart), func(t *testing.T) {
					n := newOpNode(t, separate)
					defer n.stop()
					n.mustStart(opFloor(F))
					from, needed := n.e.beginReportRound()
					if !needed {
						t.Fatal("no round of view reports for a given floor")
					}
					n.hears(typ, V, types.Hash{0x26})
					n.mustBeBarred(V)
					if _, set, err := n.e.setRoundFloor(from, 60, 60, nil); set || err != nil {
						t.Fatalf("a floor from the round before: set %v, %v", set, err)
					}
					if restart {
						if err := n.start(opFloor(F)); err == nil || !strings.Contains(err.Error(), "an own message of view 26") {
							t.Fatalf("the floor from before: %v, want refused", err)
						}
						n.mustStart(nil)
					}
					if _, needed := n.e.beginReportRound(); needed {
						t.Fatal("a round of view reports for a member that waits above its own message")
					}
					n.commit(F + 1)
					n.mustAbstain("a commit above the given floor only")
					n.comesBack(V)
				})
			}
		}
	}
}

// Above a floor from view reports an own message can be from before the loss: during the
// wait it raises the view only, however many come. After the return the first one sends the
// member back to wait, and the next one halts it.
func TestOwnMessageAboveACollectedFloor(t *testing.T) {
	const V, W, X = 90, 200, 300
	for _, separate := range []bool{false, true} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("separate=%v/restart=%v", separate, restart), func(t *testing.T) {
				n := newOpNode(t, separate)
				defer n.stop()
				n.mustStart(nil)
				collect := func() {
					t.Helper()
					if _, set, err := n.e.SetViewReportFloor(20, 0); err != nil || !set {
						t.Fatalf("set %v err %v", set, err)
					}
				}
				collect()
				lines := testlog.Lines(t, "own message above", func() {
					for i := range ViewNumber(4) {
						n.hears(MsgVote, V+i, types.Hash{0x90, byte(i)})
					}
				})
				if len(lines) != 2 {
					t.Errorf("lines %q, want one for the first and one for the others", lines)
				}
				if o := n.note(); o == nil || o.First || o.Above != V+3 || n.s.SafetyHalted() {
					t.Fatalf("note %+v, halted %v", o, n.s.SafetyHalted())
				}
				if restart {
					n.mustStart(nil)
					n.commit(V + 4)
					n.mustAbstain("no floor collected since the restart")
					collect()
					n.commit(n.e.collected() + 1)
				} else {
					n.commit(V + 3)
					n.mustAbstain("a commit at the highest view")
					n.commit(V + 4)
				}
				n.mustSign("came back")
				if restart {
					n.mustStart(nil)
				}
				n.hears(MsgVote, V, types.Hash{0x90}) // from before
				n.mustSign("an old message")
				n.hears(MsgTimeout, W, types.Hash{})
				if o := n.note(); !o.First || o.View != W || o.Earlier != nil || n.s.SafetyHalted() {
					t.Fatalf("note %+v, halted %v", o, n.s.SafetyHalted())
				}
				n.mustAbstain("the first one after the return")
				if restart {
					n.mustStart(nil)
				}
				n.commit(W + 1)
				n.mustSign("came back again")
				n.hears(MsgTimeout, X, types.Hash{})
				if o := n.note(); o.Halt != ownHaltFiled || o.View != X || o.Earlier == nil || o.Earlier.View != W {
					t.Fatalf("note %+v", o)
				}
				n.mustBeHalted(X)
			})
		}
	}
}

// What is in the record is no evidence, nor is a Timeout sent again with a higher
// certificate, nor a NewView of a view that the member entered.
func TestOwnMessageInTheRecord(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	timeout := n.ownMessage(MsgTimeout, 49, types.Hash{}, 1)
	timeout.Payload.(*TimeoutMessage).HighQC = p1VoteQC(t, n.setup, p1TestIdentity, 48, ownCommitted)
	lines := testlog.Lines(t, "an own message", func() {
		n.hears(MsgVote, 49, ownVoted)
		n.hears(MsgCommitVote, 48, ownCommitted)
		n.hears(MsgProposal, 49, ownVoted)
		n.hears(MsgTimeout, 49, types.Hash{})
		n.takes(timeout)
		n.hears(MsgTimeout, 30, types.Hash{})
		n.hears(MsgNewView, 49, types.Hash{})
	})
	if len(lines) != 0 || n.note() != nil || n.s.SafetyHalted() {
		t.Fatalf("lines %q, note %v, halted %v", lines, n.note(), n.s.SafetyHalted())
	}
	n.mustSign("after its own messages")
}

// The member hears again what it signs in this run.
func TestOwnEchoOfThisRun(t *testing.T) {
	n := newOpNode(t, false)
	defer n.stop()
	n.mustStart(opFloor(0))
	for range 3 {
		drainOutputs(n.out)
		if err := timeoutNow(n.e); err != nil {
			t.Fatal(err)
		}
		heard := 0
		for _, o := range drainOutputs(n.out) {
			if o.Message != nil {
				n.takes(o.Message)
				heard++
			}
		}
		if heard == 0 {
			t.Fatal("it signed nothing")
		}
		n.follow(n.e.CurrentView())
	}
	if n.note() != nil {
		t.Fatalf("note %+v", n.note())
	}
	n.mustSign("after its echoes")
}

// Where the record no longer reaches back an own message is a line in the log, at a
// bounded rate: at a member with a record, and one with a new directory and a floor.
func TestOldOwnMessage(t *testing.T) {
	const text = "the record does not reach back"
	n := ownRecordNode(t, false)
	lines := testlog.Lines(t, text, func() {
		n.hears(MsgVote, 40, types.Hash{1})
		n.hears(MsgCommitVote, 49, types.Hash{2})
		n.hears(MsgProposal, 45, types.Hash{3})
	})
	if len(lines) != 1 || n.note() != nil {
		t.Fatalf("lines %q, note %v", lines, n.note())
	}
	n.mustSign("after old messages")
	n.stop()

	n = newOpNode(t, false)
	defer n.stop()
	n.mustStart(opFloor(100))
	lines = testlog.Lines(t, text, func() {
		for _, typ := range ownKinds {
			n.hears(typ, 60, types.Hash{4})
		}
	})
	if len(lines) != 1 || n.note() != nil {
		t.Fatalf("new directory: lines %q, note %v", lines, n.note())
	}
	if st := loadState(t, n.db); !st.VoteFloorGiven || st.LeastVoteFloor != 100 {
		t.Fatalf("new directory: given %v least %d", st.VoteFloorGiven, st.LeastVoteFloor)
	}
	n.comesBack(100)
}

// Only the own key shows anything.
func TestFalseOwnMessageAtASigningMember(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	for _, typ := range ownKinds {
		n.takes(n.ownMessage(typ, 90, types.Hash{0x90}, 2))
		n.takes(n.ownMessage(typ, 49, types.Hash{0x90}, 2))
	}
	if n.note() != nil || n.s.SafetyHalted() {
		t.Fatalf("note %+v, halted %v", n.note(), n.s.SafetyHalted())
	}
	n.mustSign("after false messages")
}

// While the note cannot be written the member signs nothing; the timer writes it.
func TestOwnMessageIsWrittenLater(t *testing.T) {
	const V = 90
	for _, c := range []struct {
		separate bool
		writes   int
	}{{false, 0}, {true, 0}, {true, 1}} {
		n := ownRecordNode(t, c.separate)
		n.left = c.writes
		n.hears(MsgVote, V, types.Hash{0x90})
		n.left = 0
		if n.signs() {
			t.Fatalf("%+v: signed", c)
		}
		if st := storedState(t, n.db); st.VoteFloorPending != (c.writes > 0) || (n.note() != nil) != st.VoteFloorPending {
			t.Fatalf("%+v: chaindata pending %v, note %v", c, st.VoteFloorPending, n.note())
		}
		n.left = -1
		n.mustAbstain("the timer writes it")
		n.mustStart(nil)
		n.mustAbstain("after a restart")
		n.comesBack(V)
	}
}

// The write to chaindata fails, and another record of the waiting member takes the note to
// the separate vote store alone. The next start finds it there.
func TestOwnNoteInTheVoteStoreOnly(t *testing.T) {
	const V = 90
	for _, double := range []bool{false, true} {
		n := ownRecordNode(t, true)
		none, main := 0, n.s.db
		n.s.db = stoppingDB{main, &none}
		if double {
			n.hears(MsgVote, 49, types.Hash{0xee})
			if err := os.Remove(SafetyHaltFilePath(n.dir)); err != nil {
				t.Fatal(err)
			}
		} else {
			n.hears(MsgVote, V, types.Hash{0x90})
		}
		if err := n.s.JournalVote(n.e.SnapshotState()); err != nil {
			t.Fatal(err)
		}
		n.s.db = main
		if n.note() != nil {
			t.Fatal("the note is in chaindata")
		}
		n.mustStart(nil)
		if o := n.note(); o == nil || o.double() != double || !o.Counts {
			t.Fatalf("note %+v", o)
		}
		if double {
			n.mustBeHalted(49)
			n.stop()
			continue
		}
		n.mustAbstain("after a restart")
		n.comesBack(V)
	}
}

// The second time the member halts. Without the file it waits for a new commit above every
// view heard. What it got while it was halted does not count, nor does the view of a header.
func TestOwnMessageAgain(t *testing.T) {
	const V, W = 90, 200
	for _, separate := range []bool{false, true} {
		for _, c := range [][2]bool{{false, false}, {false, true}, {true, false}, {true, true}} {
			restart, later := c[0], c[1]
			t.Run(fmt.Sprintf("separate=%v/restart=%v/later=%v", separate, restart, later), func(t *testing.T) {
				n := ownRecordNode(t, separate)
				defer n.stop()
				n.hears(MsgVote, V, types.Hash{0x90})
				n.hears(MsgVote, V+2, types.Hash{0x92}) // the same time still
				if n.s.SafetyHalted() || n.note().Above != V+2 {
					t.Fatalf("halted %v, note %+v", n.s.SafetyHalted(), n.note())
				}
				n.commit(V + 3)
				n.mustSign("came back")
				if restart {
					n.mustStart(nil)
				}
				n.hears(MsgCommitVote, W, types.Hash{0x20})
				if o := n.note(); o.Halt != ownHaltFiled || o.View != W || o.Earlier == nil || o.Earlier.View != V {
					t.Fatalf("note %+v", o)
				}
				n.haltFileSays("SECOND SIGNER")
				n.mustBeHalted(W)
				last := ViewNumber(W)
				if later { // heard while it is halted, above the commit that it has got
					last = W + 60
					n.hears(MsgVote, last, types.Hash{0x21})
					if o := n.note(); o.View != W || o.Above != last {
						t.Fatalf("note %+v", o)
					}
				}
				storeHeader(t, n.s, 1, 1<<40, 1)
				n.withoutHaltFile()
				for _, what := range []string{"the file is gone", "one more restart"} {
					if held := n.e.LastCommittedQC().View; held != W+1 || n.s.SafetyHalted() {
						t.Fatalf("%s: holds the commit of %d, halted %v", what, held, n.s.SafetyHalted())
					}
					if above := n.note().Above; above != last {
						t.Fatalf("%s: waits for a commit above %d, heard %d", what, above, last)
					}
					n.mustAbstain(what)
					n.mustStart(nil)
				}
				n.comesBack(max(last, W+1))
				n.mustStart(nil)
				n.hears(MsgVote, W+100, types.Hash{0x22})
				if !n.s.SafetyHalted() {
					t.Fatal("a further case does not halt")
				}
			})
		}
	}
}

// Two blocks for one view and kind: the member halts, and both are kept.
func TestOwnDoubleSignature(t *testing.T) {
	other := types.Hash{0xee}
	for typ, view := range map[ConsensusMsgType]ViewNumber{MsgVote: 49, MsgProposal: 49, MsgCommitVote: 48} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/separate=%v", typ, separate), func(t *testing.T) {
				n := ownRecordNode(t, separate)
				defer n.stop()
				n.hears(typ, view, other)
				recorded := ownVoted
				if typ == MsgCommitVote {
					recorded = ownCommitted
				}
				o := n.note()
				if o == nil || o.Block != other || o.Recorded == nil || *o.Recorded != recorded || len(o.Message) == 0 {
					t.Fatalf("note %+v", o)
				}
				body, err := os.ReadFile(SafetyHaltFilePath(n.dir))
				if err != nil || !strings.Contains(string(body), other.Hex()) || !strings.Contains(string(body), recorded.Hex()) {
					t.Fatalf("file %q, %v", body, err)
				}
				n.mustBeHalted(49)
				for range 2 { // the next start halts again and writes the file anew
					n.withoutHaltFile()
					n.haltFileSays("OWN DOUBLE SIGNATURE")
					if again := n.haltFileSays(other.Hex()); !strings.Contains(again, recorded.Hex()) {
						t.Fatalf("file %q", again)
					}
					n.mustBeHalted(51)
				}
			})
		}
	}
}

// A vote and a commit vote for other blocks come in turn. The first one is kept, and
// nothing more is written.
func TestOwnDoubleSignaturesInTurn(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	n.hears(MsgVote, 90, types.Hash{0x90}) // the member waits
	n.hears(MsgVote, 49, types.Hash{0xee})
	first := n.note()
	if first.View != 49 || first.Recorded == nil || first.Earlier == nil || first.Earlier.View != 90 || first.Above != 90 {
		t.Fatalf("note %+v", first)
	}
	for i := range 20 {
		n.hears(MsgCommitVote, 48, types.Hash{0xef, byte(i)})
		n.hears(MsgVote, 49, types.Hash{0xee, byte(i)})
	}
	if again := n.note(); !reflect.DeepEqual(again, first) {
		t.Fatalf("note %+v, before %+v", again, first)
	}
	n.hears(MsgVote, 95, types.Hash{0x95})
	want := *first
	want.Seq, want.Above = first.Seq+1, 95
	if last := n.note(); !reflect.DeepEqual(last, &want) {
		t.Fatalf("note %+v, want %+v", last, want)
	}
	n.mustBeHalted(95)
}

// The process stops before the halt file is written: the next start writes it.
func TestOwnHaltFileIsWrittenByTheNextStart(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	dir := n.dir
	n.dir = filepath.Join(dir, "missing")
	n.mustStart(nil)
	n.hears(MsgVote, 49, types.Hash{0xee})
	if o := n.note(); o.Halt != ownHaltOrdered || !n.s.SafetyHalted() {
		t.Fatalf("note %+v, halted %v", o, n.s.SafetyHalted())
	}
	n.dir = dir
	n.mustStart(nil)
	if o := n.note(); o.Halt != ownHaltFiled {
		t.Fatalf("note %+v", o)
	}
	if _, err := os.Stat(SafetyHaltFilePath(dir)); err != nil || !n.s.SafetyHalted() {
		t.Fatalf("halted %v, file %v", n.s.SafetyHalted(), err)
	}
}

// A second halt of another kind is added to the file, in both orders, and one of the same
// kind is not.
func TestHaltFileNamesEachKind(t *testing.T) {
	kinds := []string{"COMMITS ON TWO CHAINS", "OWN DOUBLE SIGNATURE"}
	for _, forkFirst := range []bool{false, true} {
		n := ownRecordNode(t, false)
		fork := func() { n.s.haltOnFoundFork(n.dir)("source: the fork") }
		if forkFirst {
			fork()
		}
		n.hears(MsgVote, 49, types.Hash{0xee})
		fork()
		fork()
		n.hears(MsgCommitVote, 48, types.Hash{0xef})
		// The halt for a found fork is written in the background.
		for end := time.Now().Add(20 * time.Second); n.s.haltUnwritten.Load() != nil; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the halt is not written")
			}
		}
		for _, what := range []string{"once written", "after a restart"} {
			for _, kind := range append(kinds, "source: the fork", types.Hash{0xee}.Hex()) {
				if body := n.haltFileSays(kind); strings.Count(body, "Kind of halt:") != 2 {
					t.Fatalf("fork first %v, %s: file %q", forkFirst, what, body)
				}
			}
			if o := n.note(); o.Halt != ownHaltFiled {
				t.Fatalf("fork first %v, %s: note %+v", forkFirst, what, o)
			}
			n.mustStart(nil)
		}
		n.stop()
	}
}

// The process stopped in the middle of the write of the file: the next start writes the
// whole of it. A file that is there but not whole does not count as written.
func TestHaltFileCutOff(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	n.hears(MsgVote, 49, types.Hash{0xee})
	whole := n.haltFileSays("OWN DOUBLE SIGNATURE")
	note := strings.Index(whole, ownNotePrefix) + len(ownNotePrefix)
	for _, end := range []int{0, 10, note + 20, len(whole) - 20} {
		if err := os.WriteFile(SafetyHaltFilePath(n.dir), []byte(whole[:end]), 0o600); err != nil {
			t.Fatal(err)
		}
		n.mustStart(nil)
		if body := n.haltFileSays(doubleSignatureMeaning); !n.s.SafetyHalted() || !strings.HasPrefix(body, whole[:end]) ||
			!strings.Contains(body[end:], ownNotePrefix) {
			t.Fatalf("cut at %d: halted %v, file %q", end, n.s.SafetyHalted(), body)
		}
	}
}

// Both halts cannot be written at first. The retries write both.
func TestHaltFilesOfTwoKindsAreRetried(t *testing.T) {
	defer func(d time.Duration) { haltFileRetry = d }(haltFileRetry)
	haltFileRetry = 5 * time.Millisecond
	n := ownRecordNode(t, false)
	defer n.stop()
	n.dir = filepath.Join(n.dir, "later")
	n.mustStart(nil)
	n.s.haltOnFoundFork(n.dir)("source: the fork")
	n.hears(MsgVote, 49, types.Hash{0xee})
	if err := os.Mkdir(n.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); !n.s.writeHaltAgain(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not written")
		}
	}
	n.haltFileSays("COMMITS ON TWO CHAINS")
	n.haltFileSays("OWN DOUBLE SIGNATURE")
}

// The note does not get into the database, but the halt file is written. The next start
// takes the note from there, so that the member halts without the file too.
func TestOwnNoteFromTheHaltFile(t *testing.T) {
	for _, separate := range []bool{false, true} {
		n := ownRecordNode(t, separate)
		n.left = 0
		n.hears(MsgVote, 49, types.Hash{0xee})
		n.haltFileSays("OWN DOUBLE SIGNATURE")
		if n.note() != nil {
			t.Fatal("the note is written")
		}
		n.mustStart(nil)
		if o := n.note(); o == nil || !o.double() {
			t.Fatalf("note %+v", o)
		}
		n.withoutHaltFile()
		n.mustBeHalted(49)
		n.stop()
	}
}

// A note in the halt file that does not show what it says halts by the file only. The same
// note unchanged is taken.
func TestFalseNoteInTheHaltFile(t *testing.T) {
	other := func(n *opNode, typ ConsensusMsgType, view ViewNumber, signer int, name ValidatorIndex) []byte {
		m := n.ownMessage(typ, view, types.Hash{0xee}, signer)
		if v, ok := m.Payload.(*Vote); ok {
			v.Voter = name
		}
		raw, err := EncodeConsensusMsg(m)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for name, change := range map[string]func(*opNode, *ownHeard){
		"unchanged":         func(*opNode, *ownHeard) {},
		"another member's":  func(n *opNode, o *ownHeard) { o.Message = other(n, MsgVote, 49, 2, 2) },
		"false signature":   func(n *opNode, o *ownHeard) { o.Message = other(n, MsgVote, 49, 2, 1) },
		"no message":        func(_ *opNode, o *ownHeard) { o.Message = nil },
		"another view":      func(_ *opNode, o *ownHeard) { o.View = 1 << 40 },
		"another block":     func(_ *opNode, o *ownHeard) { o.Block = types.Hash{0xed} },
		"another kind":      func(_ *opNode, o *ownHeard) { o.Kind = ownCommitVoteKind },
		"not in the record": func(_ *opNode, o *ownHeard) { o.Recorded = &types.Hash{0xec} },
		"false first one":   func(_ *opNode, o *ownHeard) { o.Earlier = &ownHeard{Kind: ownVoteKind, View: 40} },
		"damaged":           nil,
	} {
		t.Run(name, func(t *testing.T) {
			n := ownRecordNode(t, false)
			defer n.stop()
			n.left = 0
			n.hears(MsgVote, 49, types.Hash{0xee})
			body := n.haltFileSays("OWN DOUBLE SIGNATURE")
			o, err := ownHeardInHaltFile(n.dir)
			if err != nil || o == nil || n.note() != nil {
				t.Fatalf("note %+v, %v, in the database %+v", o, err, n.note())
			}
			was, err := ownNoteLine(o)
			if err != nil {
				t.Fatal(err)
			}
			now := strings.Replace(was, "49", "50", 1)
			if change != nil {
				change(n, o)
				if now, err = ownNoteLine(o); err != nil {
					t.Fatal(err)
				}
			}
			if !strings.Contains(body, was) || (now == was) != (name == "unchanged") {
				t.Fatalf("line %q, changed %q", was, now)
			}
			if err := os.WriteFile(SafetyHaltFilePath(n.dir), []byte(strings.Replace(body, was, now, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			lines := testlog.Lines(t, "in the halt file cannot be used", func() { n.mustStart(nil) })
			if !n.s.SafetyHalted() {
				t.Fatal("not halted")
			}
			if taken := name == "unchanged"; (n.note() != nil) != taken || (len(lines) == 0) != taken {
				t.Fatalf("note %+v, lines %q", n.note(), lines)
			}
		})
	}
}

// Nothing that was taken from the member before it heard the message ends the wait: no
// late snapshot, and no late floor of the end before.
func TestLateWritesAfterAnOwnMessage(t *testing.T) {
	n := signingMembers["ended abstention"](t, true)
	defer n.stop()
	before := n.e.SnapshotState()
	n.hears(MsgVote, 90, types.Hash{0x90})
	note := n.note()
	if err := n.db.Update(context.Background(), func(tx kv.RwTx) error {
		old := *note
		old.Seq, old.View = note.Seq-1, 1
		before.ownHeard = &old
		return SaveConsensusState(tx, before)
	}); err != nil {
		t.Fatal(err)
	}
	n.s.journalReportFloor(before.VoteFloor)
	if n.note().View != 90 {
		t.Fatalf("note %+v", n.note())
	}
	n.mustAbstain("after late writes")
	n.mustStart(nil)
	n.mustAbstain("after a restart")
}

// A note that cannot be read refuses the start.
func TestOwnNoteUnreadable(t *testing.T) {
	n := ownRecordNode(t, false)
	n.stop()
	rsUpdate(t, n.db, func(tx kv.RwTx) error { return tx.Put("HotStuffState", ownHeardKey, []byte("{")) })
	if err := n.start(nil); err == nil || !strings.Contains(err.Error(), "not readable") {
		t.Fatalf("%v, want refused", err)
	}
	n.stop()
}

// handBack gives the member body as the answer of a peer to a request with nonce.
func (n *opNode) handBack(nonce types.Hash, body []byte) {
	net := newV14Net("me")
	net.addServer("peer", func(types.Hash) ([]byte, error) { return body, nil })
	runViewReportRound(context.Background(), n.e, net, nonce, defaultReportConfig(), func(viewReportRoundResult) {})
}

// testdata/v14_own_messages_1.json. The member came back from an abstention and entered
// one more view, in which it has signed nothing yet.
func TestOwnMessageVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/v14_own_messages_1.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct {
			Name       string
			Message    string
			LiesIn     string `json:"lies_in"`
			Record     string
			HandedBack []string `json:"handed_back"`
			Follows    string
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil || len(file.Vectors) == 0 {
		t.Fatalf("%d vectors, %v", len(file.Vectors), err)
	}
	const far = 90
	for _, v := range file.Vectors {
		for _, when := range v.HandedBack {
			for _, separate := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/separate=%v", v.Name, when, separate), func(t *testing.T) {
					n := signingMembers["ended abstention"](t, separate)
					defer n.stop()
					floor, _ := n.e.VoteFloor()
					n.follow(max(floor, n.e.CurrentView()))
					var send func()
					switch v.Message {
					case "view_report":
						nonce := types.Hash{0x77}
						body, err := n.e.BuildViewReport(nonce)
						if err != nil {
							t.Fatal(err)
						}
						r, err := DecodeViewReport(body)
						if st := n.e.SnapshotState(); err != nil || r.VM <= max(st.HighestTimeoutView, st.VoteFloor, st.LastVotedView) {
							t.Fatalf("report %+v, %v, want one above all that is signed", r, err)
						}
						send = func() { n.handBack(nonce, body) }
					case "new_view":
						m := n.ownMessage(MsgNewView, n.e.CurrentView(), types.Hash{}, 1)
						send = func() { n.takes(m) }
					case "header":
						send = func() {
							storeHeader(t, n.s, 1, 1<<40, 1)
							n.mustStart(nil)
						}
					case "timeout":
						m := n.ownMessage(MsgTimeout, far, types.Hash{}, 1)
						send = func() { n.takes(m) }
					default:
						t.Fatalf("message %q", v.Message)
					}
					switch when {
					case "after_the_return":
					case "after_a_restart":
						n.mustStart(nil)
					case "during_the_wait":
						n.hears(MsgTimeout, far, types.Hash{})
						n.mustAbstain("before")
					default:
						t.Fatalf("handed back %q", when)
					}
					if v.Message == "header" && (v.LiesIn != "the block store, received or fetched" || v.Record != "complete") {
						t.Fatalf("lies in %q, record %q", v.LiesIn, v.Record)
					}
					_, pending := n.e.VoteFloor()
					if st := n.e.SnapshotState(); pending != (when == "during_the_wait") || !st.showsSignature() {
						t.Fatalf("the record is not complete: %+v", st)
					}
					before := n.note()
					for range 2 {
						send()
					}
					switch {
					case v.Follows == "waits":
						n.mustAbstain("after its message")
						if o := n.note(); o == nil || o.Above != far {
							t.Fatalf("note %+v", o)
						}
					case v.Follows != "nothing":
						t.Fatalf("follows %q", v.Follows)
					case !reflect.DeepEqual(n.note(), before) || n.s.SafetyHalted():
						t.Fatalf("note %+v, before %+v, halted %v", n.note(), before, n.s.SafetyHalted())
					case before != nil:
						n.mustAbstain("after its message")
						n.comesBack(far)
					default:
						n.mustSign("after its message")
					}
				})
			}
		}
	}
}

// The roads of the service look at an own message at a signing member as well, and the
// end of the wait asks again for what has arrived.
func TestOwnMessageOnTheRoadsOfASigningMember(t *testing.T) {
	for name, send := range map[string]func(*arrivedRig, *ConsensusMsg){
		"gossip": func(r *arrivedRig, m *ConsensusMsg) { r.validate(m, "b") },
		"direct stream": func(r *arrivedRig, m *ConsensusMsg) {
			r.n.s.directStreamMessage(r.e, vtfGossip(r.t, m), "b", time.Time{})
		},
	} {
		r := newArrivedRig(t)
		r.e.setOwnHalt(func(*ownHeard) bool { return true }, r.n.s.arrived.resume)
		r.commit(r.floor + 1)
		r.ends()
		r.listStops()
		const w = repeatView + 5003
		send(r, r.ownVote(MsgVote, w))
		if _, pending := r.e.VoteFloor(); !pending || !r.n.s.arrived.watching() {
			t.Fatalf("%s: pending %v, watching %v", name, pending, r.n.s.arrived.watching())
		}
		if st := r.j.load(t); !st.VoteFloorPending || st.LeastVoteFloor != w {
			t.Fatalf("%s: record pending %v least %d", name, st.VoteFloorPending, st.LeastVoteFloor)
		}
		r.commit(w)
		r.staysSilent(name)
		r.commit(w + 1)
		r.ends()
	}
}
