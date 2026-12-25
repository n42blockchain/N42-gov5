// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Certificates with this member's key among the signers (own_cert.go).

package hotstuff

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
)

var ownCertRounds = map[string]string{"prepare": ownVoteInCertKind, "commit": ownCommitVoteInCertKind, "timeout": ownTimeoutInCertKind}

// takesCert gives the member a certificate of view, for its block 0x33.. of commit.
func (n *opNode) takesCert(kind string, view ViewNumber, own, verifies bool) {
	n.t.Helper()
	signers := []int{0, 2, 3}
	if own {
		signers = []int{0, 1, 2}
	}
	signed := view
	if !verifies {
		signed++
	}
	block := types.Hash{0x33, byte(view)}
	switch kind {
	case ownVoteInCertKind:
		// A Timeout of another member brings it as its high QC.
		qc := p1QC(n.t, n.setup.keys, n.setup.vs, view, block, H2V4VoteSigningMessage(p1TestIdentity, signed, block), signers...)
		tm := signedTimeout(n.e, n.setup, max(view+1, n.e.CurrentView()), 3, 3)
		tm.HighQC = qc
		n.takes(&ConsensusMsg{Type: MsgTimeout, Payload: tm})
	case ownCommitVoteInCertKind:
		qc := p1QC(n.t, n.setup.keys, n.setup.vs, view, block, H2V4CommitSigningMessage(p1TestIdentity, signed, block, types.Hash{}), signers...)
		p1Event(n.t, n.e, EventBlockImported, types.Hash{0x32}, types.Hash{})
		p1Executed(n.t, n.e, block, types.Hash{0x32})
		n.takes(&ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: view, BlockHash: block, CommitQC: qc}})
		n.answer()
	case ownTimeoutInCertKind:
		qc := p1QC(n.t, n.setup.keys, n.setup.vs, view, types.Hash{}, H2V4TimeoutSigningMessage(p1TestIdentity, signed), signers...)
		tc := TimeoutCertificate{View: view, AggregateSignature: qc.AggregateSignature, Signers: qc.Signers, HighQC: GenesisQC()}
		tm := signedTimeout(n.e, n.setup, max(view+1, n.e.CurrentView()), 3, 3)
		tm.HighTC = &tc
		n.takes(&ConsensusMsg{Type: MsgTimeout, Payload: tm})
	default:
		n.t.Fatalf("kind %q", kind)
	}
	n.takes(&ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 1}}) // any event
}

// A certificate with the own key above everything in the record counts like the message.
func TestOwnKeyInACertificate(t *testing.T) {
	const V = 90
	members := map[string]func(*testing.T, bool) *opNode{
		"given floor": func(t *testing.T, separate bool) *opNode {
			n := newOpNode(t, separate)
			n.mustStart(opFloor(20))
			return n
		},
	}
	for name, member := range signingMembers {
		members[name] = member
	}
	for name, member := range members {
		for _, separate := range []bool{false, true} {
			for _, kind := range ownCertRounds {
				t.Run(fmt.Sprintf("%s/separate=%v/%s", name, separate, kind), func(t *testing.T) {
					n := member(t, separate)
					defer n.stop()
					lines := testlog.Lines(t, signedElsewhere, func() {
						for range 2 {
							n.takesCert(kind, V, true, true)
						}
					})
					if len(lines) != 1 || !strings.Contains(lines[0], fmt.Sprintf("view=%d", V)) {
						t.Errorf("lines %q, want one that names the view", lines)
					}
					n.mustAbstain("at once")
					if o := n.note(); o == nil || o.Kind != kind || o.View != V || !o.Counts || o.Halt != ownHaltNone || len(o.Message) == 0 {
						t.Fatalf("note %+v", o)
					}
					// A signing member also waits for one above the view that it is in.
					above := n.note().Above
					if above < V || name == "given floor" && above != V {
						t.Fatalf("waits for a commit above %d", above)
					}
					n.mustStart(nil)
					n.mustAbstain("after a restart")
					n.comesBack(above)
				})
			}
		}
	}
}

// The views that count are those signed, not those entered: a certificate with the own key
// above what the record shows as signed counts also at or below the view that this member
// has entered since. Its own NewView into such a view shows nothing.
func TestOwnKeyBetweenTheSignedAndTheEnteredView(t *testing.T) {
	const entered, V = 70, 60
	for _, kind := range ownCertRounds {
		t.Run(kind, func(t *testing.T) {
			n := newOpNode(t, false)
			defer n.stop()
			n.setRecord(&ConsensusState{View: entered, LockedQC: p1VoteQC(t, n.setup, p1TestIdentity, 48, ownCommitted), LastCommittedQC: GenesisQC(),
				LastVotedView: 49, LastVotedHash: ownVoted, LastCommitVotedView: 48, LastCommitVotedHash: ownCommitted,
				HighestTimeoutView: 49, VoteFloorZero: true})
			n.mustStart(nil)
			if v := n.e.CurrentView(); v != entered {
				t.Fatalf("view %d, want %d", v, entered)
			}
			n.hears(MsgNewView, V, types.Hash{})
			n.hears(MsgNewView, entered, types.Hash{})
			if o := n.note(); o != nil {
				t.Fatalf("the own NewView counts: %+v", o)
			}
			// Before it signs in the view entered: its own Timeout there would be above V.
			n.takesCert(kind, V, true, true)
			n.mustAbstain("after the certificate")
			if o := n.note(); o == nil || o.Kind != kind || o.View != V {
				t.Fatalf("note %+v", o)
			}
			n.mustStart(nil)
			n.mustAbstain("after a restart")
		})
	}
}

// One without the own key, one that does not verify, and one at or below the record show
// nothing.
func TestCertificateThatShowsNothing(t *testing.T) {
	for _, kind := range ownCertRounds {
		for name, c := range map[string]struct {
			view          ViewNumber
			own, verifies bool
		}{
			"without the own key": {90, false, true},
			"does not verify":     {90, true, false},
			"at the record":       {49, true, true},
			"below the record":    {30, true, true},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				n := ownRecordNode(t, false)
				defer n.stop()
				n.takesCert(kind, c.view, c.own, c.verifies)
				if o := n.note(); o != nil {
					t.Fatalf("note %+v", o)
				}
				n.mustSign("after the certificate")
			})
		}
	}
}

// The own key is looked up in the set that the certificate was verified against, not at
// the member's place in another set.
func TestOwnKeyIsLookedUpInTheSetOfTheCertificate(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	validators, keys := slices.Clone(n.setup.validators), slices.Clone(n.setup.keys)
	slices.Reverse(validators) // the member is 1 in its set and 2 here
	slices.Reverse(keys)
	vs := NewValidatorSet(validators, n.setup.f)
	block := types.Hash{0x90}
	for _, signers := range [][]int{{0, 1, 3}, {0, 2, 3}} {
		qc := p1QC(t, keys, vs, 90, block, H2V4VoteSigningMessage(p1TestIdentity, 90, block), signers...)
		if err := n.e.verifyQCWithSet(&qc, vs); err != nil {
			t.Fatal(err)
		}
		if own, top := signers[1] == 2, n.e.ownCerts.top; (top != nil && top.view == 90) != own {
			t.Fatalf("signers %v: taken for an own one: %v", signers, !own)
		}
	}
}

// The output of a replay has a commit that this member may have signed. A plain start by
// mistake leaves it as it is, and the start with the flags still works
// (TestReplayStartStoppedBetweenWrites). A floor below that commit is refused.
func TestOwnKeyInTheCommitOfTheRecord(t *testing.T) {
	n := newOpNode(t, false)
	defer n.stop()
	rsOutput(t, n.setup, n.db)
	n.mustStart(nil)
	n.takes(&ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 1}}) // any event
	n.mustAbstain("without a floor")
	if o := n.note(); o != nil {
		t.Fatalf("note %+v", o)
	}
	if err := n.start(opFloor(rsHead - 2)); err == nil {
		t.Fatal("a floor below the commit is taken")
	}
	n.mustStart(opFloor(24))
	n.comesBack(24)
}

// Before a signature: the certificate was verified outside an event.
func TestOwnCertificateBeforeASignature(t *testing.T) {
	n := ownRecordNode(t, false)
	defer n.stop()
	block := types.Hash{0x90}
	qc := p1QC(t, n.setup.keys, n.setup.vs, 90, block, H2V4VoteSigningMessage(p1TestIdentity, 90, block), 0, 1, 2)
	if err := n.e.verifyQCWithSet(&qc, n.e.p1Set); err != nil {
		t.Fatal(err)
	}
	if _, err := n.e.signLockedForTest(); err == nil {
		t.Fatal("it signs")
	}
	n.mustAbstain("after the refused signature")
}

// The second one halts, and its note is read back from the halt file.
func TestOwnCertificateNoteFromTheHaltFile(t *testing.T) {
	for _, kind := range ownCertRounds {
		t.Run(kind, func(t *testing.T) {
			n := signingMembers["ended abstention"](t, false)
			defer n.stop()
			n.takesCert(kind, 60, true, true)
			n.mustAbstain("the first")
			n.commit(n.note().Above + 1)
			n.mustSign("after the first wait")
			n.left = 0
			n.takesCert(kind, 90, true, true)
			n.haltFileSays(kind)
			n.mustStart(nil)
			if o := n.note(); o == nil || o.View != 90 || o.Kind != kind || o.Halt == ownHaltNone {
				t.Fatalf("note %+v", o)
			}
			n.withoutHaltFile()
			n.mustAbstain("without the file")
			n.comesBack(90)
		})
	}
}

// A member without a record and without a floor: no commit ends the wait, also none above
// an own message that it heard, with or without a restart between them.
func TestNoFloorNoEndAfterAnOwnMessage(t *testing.T) {
	const V = 26
	for _, separate := range []bool{false, true} {
		for _, typ := range ownKinds {
			for _, restart := range []bool{false, true} {
				t.Run(fmt.Sprintf("separate=%v/%v/restart=%v", separate, typ, restart), func(t *testing.T) {
					n := newOpNode(t, separate)
					defer n.stop()
					n.mustStart(nil)
					n.hears(typ, V, types.Hash{0x90})
					if o := n.note(); o == nil || o.Above != V || o.Counts {
						t.Fatalf("note %+v", o)
					}
					if restart {
						n.mustStart(nil)
					}
					for _, view := range []ViewNumber{V + 1, V + 20} {
						n.commit(view)
						n.mustAbstain(fmt.Sprintf("after the commit of view %d", view))
					}
					n.mustStart(nil)
					n.mustAbstain("after a restart")
					if err := n.start(opFloor(V - 1)); err == nil {
						n.mustAbstain("with a floor below the message")
					}
					n.mustStart(opFloor(V + 30))
					n.comesBack(V + 30)
				})
			}
		}
	}
}
