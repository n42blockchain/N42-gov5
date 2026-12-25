// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Messages are lost unchecked, or have to give way, while a member abstains.

package hotstuff

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
)

// newGivenRig is an arrivedRig whose floor is from the operator.
func newGivenRig(t *testing.T, members ...peer.ID) *arrivedRig {
	t.Helper()
	r := newArrivedRig(t)
	if len(members) > 0 {
		r.configure(members...)
	}
	r.e.mu.Lock()
	r.e.collectedFloor, r.e.roundBegun = 0, false
	r.e.mu.Unlock()
	r.e.SetOperatorVoteFloor(r.floor)
	return r
}

// falseVote is a CommitVote that names voter, with a signature that is none.
func (r *arrivedRig) falseVote(voter uint32, i int) []byte {
	h := types.Hash{0xfa}
	binary.BigEndian.PutUint32(h[1:], uint32(i))
	return vtfGossip(r.t, &ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: repeatView + 40, BlockHash: h, Voter: voter,
		Signature: r.setup.keys[1].Sign(h[:]).Marshal()}})
}

// owes puts from in debt, as deep as it goes.
func (r *arrivedRig) owes(from peer.ID) { r.n.s.checkCost.failed(from, time.Hour, time.Now()) }

// flood lets from, which owes time, bring n false votes that name voter.
func (r *arrivedRig) flood(from peer.ID, voter uint32, first, n int) {
	for i := range n {
		r.owes(from)
		if !r.n.s.takeConsensusMessage(from, r.falseVote(voter, first+i)) {
			r.t.Fatal("the router gets the message of a peer in debt")
		}
	}
}

func (r *arrivedRig) waitsAbove(view ViewNumber) {
	r.t.Helper()
	r.commit(r.floor + 1)
	heard := func() bool {
		r.e.mu.Lock()
		defer r.e.mu.Unlock()
		return r.e.shownFloor >= view
	}
	for end := time.Now().Add(20 * time.Second); !heard() && time.Now().Before(end); time.Sleep(time.Millisecond) {
		if _, pending := r.e.VoteFloor(); !pending {
			r.t.Fatal("the abstention ended, the own message was not looked at")
		}
	}
	r.staysSilent("a commit below the own message")
	// A mark that is still under way may hear the message again after the first of these.
	for i := ViewNumber(1); i <= 100; i++ {
		r.commit(view + i)
		time.Sleep(50 * time.Millisecond)
		if _, pending := r.e.VoteFloor(); !pending {
			break
		}
	}
	r.ends()
}

const ownAbove = repeatView + 60

// What others signed says nothing against a floor from the operator, lost or not.
func TestGivenFloorAndLostMessagesOfOthers(t *testing.T) {
	r := newGivenRig(t, "p")
	r.flood("p", 1, 0, 1000)
	alarms := testlog.Lines(t, "ALARM hotstuff: a consensus message was dropped", func() {
		for range lossRounds + 1 {
			r.losesOne("p")
		}
	})
	if len(alarms) != 0 {
		t.Errorf("alarms: %q", alarms)
	}
	r.commit(r.floor + 1)
	r.ends()
}

// A round of view reports that is under way beside it begins anew.
func TestGivenFloorAndALossInARound(t *testing.T) {
	r := newGivenRig(t)
	from, needed := r.e.beginReportRound()
	if !needed {
		t.Fatal("no round")
	}
	r.losesOne("b")
	if _, set, err := r.e.setRoundFloor(from, r.floor+50, 0, nil); set || err != nil {
		t.Fatalf("a round from before the loss: set %v err %v", set, err)
	}
	r.commit(r.floor + 1)
	r.ends()
}

// Neither do false messages in the name of the own key, however many, and the peer that
// brings them is named.
func TestGivenFloorAndFalseOwnMessages(t *testing.T) {
	r := newGivenRig(t, "p")
	lines := testlog.Lines(t, "were dropped unchecked", func() { r.flood("p", arrivedSelf, 0, 1000) })
	if len(lines) != 1 || !strings.Contains(lines[0], peer.ID("p").String()) {
		t.Fatalf("lines: %q", lines)
	}
	r.commit(r.floor + 1)
	r.ends()
}

// A true one among them counts though the line has no room for it.
func TestGivenFloorAndATrueOwnMessageAmongFalseOnes(t *testing.T) {
	r := newGivenRig(t, "p")
	r.flood("p", arrivedSelf, 0, 100)
	r.n.s.takeConsensusMessage("p", vtfGossip(t, r.ownVote(MsgCommitVote, ownAbove)))
	r.flood("p", arrivedSelf, 100, 200)
	r.waitsAbove(ownAbove)
}

// A collected floor is lost with any message, as before.
func TestCollectedFloorAndLostMessages(t *testing.T) {
	for _, own := range []bool{false, true} {
		r := newArrivedRig(t)
		r.n.s.lostUnchecked(r.e, "b", own)
		r.commit(r.floor + 1)
		r.staysSilent(fmt.Sprintf("own %v: the floor from before the loss", own))
		if !r.collects(r.floor) {
			t.Fatal("no new round")
		}
		r.commit(r.floor + 40)
		r.ends()
	}
}

// Two peers that are not configured share a line. What one of them floods takes no
// place from the other.
func TestOwnMessagePlacesArePerPeer(t *testing.T) {
	r := newGivenRig(t)
	r.flood("x", arrivedSelf, 0, 1000)
	r.n.s.takeConsensusMessage("y", vtfGossip(t, r.ownVote(MsgCommitVote, ownAbove)))
	r.flood("x", arrivedSelf, 1000, 1000)
	r.waitsAbove(ownAbove)
}

// A false one gives its place back when it was checked.
func TestFalseOwnMessageGivesItsPlaceBack(t *testing.T) {
	r := newGivenRig(t, "p")
	a := r.n.s.arrived
	r.flood("p", arrivedSelf, 0, 1000)
	places := func() int {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.own["p"] == nil {
			return 0
		}
		return a.own["p"].list.Len()
	}
	if n := places(); n != ownListed {
		t.Fatalf("%d places taken, want %d", n, ownListed)
	}
	if _, ok := r.n.s.takeInArrived(context.Background(), r.e, r.n.s.arrivedByNow()); !ok {
		t.Fatal("not all checked")
	}
	if n := places(); n != 0 {
		t.Fatalf("%d places still taken", n)
	}
}

// The router may refuse further copies of a message that it had. If such a one names the
// own key and has no room here either, the floor does not count any more; one of others
// costs nothing.
func TestOwnMessageLostAfterTheRouterHadIt(t *testing.T) {
	for _, voter := range []uint32{1, arrivedSelf} {
		r := newGivenRig(t, "p")
		for i := range arrivedListed + ownListed + 1 {
			r.owes("p") // its place is not served
			r.n.s.arrived.add(arrival{from: "p", data: r.falseVote(voter, i), held: true, noted: true})
		}
		r.commit(r.floor + 1)
		if voter != arrivedSelf {
			r.ends()
			continue
		}
		r.staysSilent("an own message was lost")
		if st := r.j.load(t); !st.VoteFloorBarred || st.VoteFloorGiven {
			t.Fatalf("record: barred %v given %v", st.VoteFloorBarred, st.VoteFloorGiven)
		}
	}
}

// routedFlood is more than the lines, the list and the own place of a peer hold.
const routedFlood = routedWindows*waitConfigured + arrivedListed + ownListed + 40

// afterRoutedFlood checks that the floor from the operator still counts.
func (r *arrivedRig) afterRoutedFlood() {
	r.t.Helper()
	time.Sleep(200 * time.Millisecond)
	r.e.mu.Lock()
	given, barred := r.e.floorGiven, r.e.floorBarred
	r.e.mu.Unlock()
	if st := r.j.load(r.t); !given || barred || st.VoteFloorBarred {
		r.t.Fatalf("given %v barred %v, on disk barred %v", given, barred, st.VoteFloorBarred)
	}
	r.commit(r.floor + 1)
	r.ends()
}

// A peer that owes nothing brings many false messages, which the router drops before the
// topic validator. No message in the name of the own key gets to the router unchecked.
func TestGivenFloorAndAFloodThatTheRouterDrops(t *testing.T) {
	for _, voter := range []uint32{1, arrivedSelf} {
		r := newGivenRig(t, "p")
		for i := range routedFlood {
			if i%120 == 0 {
				time.Sleep(passWindow + 2*time.Millisecond)
			}
			if held := r.n.s.takeConsensusMessage("p", r.falseVote(voter, i)); !held && voter == arrivedSelf {
				t.Fatal("the router gets it")
			}
		}
		r.afterRoutedFlood()
	}
}

// Messages in the own place are checked without a commit that asks for it.
func TestOwnPlaceIsCheckedAtOnce(t *testing.T) {
	r := newGivenRig(t, "p")
	a := r.n.s.arrived
	for i := range waitConfigured + 20 {
		r.n.s.takeConsensusMessage("p", r.falseVote(arrivedSelf, i))
	}
	left := -1
	for end := time.Now().Add(20 * time.Second); left != 0 && time.Now().Before(end); time.Sleep(time.Millisecond) {
		a.mu.Lock()
		if left = 0; a.own["p"] != nil {
			left = a.own["p"].list.Len()
		}
		a.mu.Unlock()
	}
	b := r.n.s.checkCost
	b.mu.Lock()
	charged := b.charged["p"].count
	b.mu.Unlock()
	if left != 0 || charged != 20 {
		t.Fatalf("%d places still taken, %d checks charged", left, charged)
	}
}

// A message too long for the router's loop to look into waits until it was checked.
func TestLongMessageIsHeldWhileTheMemberWaits(t *testing.T) {
	r := newGivenRig(t, "p")
	for n, held := range map[int]bool{ownPeek: false, ownPeek + 1: true} {
		if got := r.n.s.takeConsensusMessage("p", snappy.Encode(nil, make([]byte, n))); got != held {
			t.Errorf("%d bytes: held %v, want %v", n, got, held)
		}
	}
	r.commit(r.floor + 1)
	r.ends()
	r.listStops()
	if r.n.s.takeConsensusMessage("p", snappy.Encode(nil, make([]byte, ownPeek+1))) {
		t.Error("held after the wait")
	}
}
