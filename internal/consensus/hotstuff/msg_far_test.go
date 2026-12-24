// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func farTimeout(sender ValidatorIndex, view ViewNumber) *ConsensusMsg {
	return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: view, Sender: sender}}
}

func TestIsFar(t *testing.T) {
	for _, c := range []struct {
		view, current ViewNumber
		want          bool
	}{{1000, 0, false}, {10, 10, false}, {9, 10, false}, {10 + FutureViewWindow, 10, false}, {11 + FutureViewWindow, 10, true}} {
		if got := isFar(farTimeout(1, c.view), c.current); got != c.want {
			t.Errorf("view %d at %d: far %v", c.view, c.current, got)
		}
	}
}

// One check a second for each slot, and only the highest view waits.
func TestFarMessagesOneCheckASecond(t *testing.T) {
	const member, stranger, stranger2 = peer.ID("member"), peer.ID("stranger"), peer.ID("stranger2")
	f := newFarMessages([]peer.ID{member})
	now := time.Unix(1_700_000_000, 0)
	checked := 0
	take := func(sender ValidatorIndex, view ViewNumber, from peer.ID) bool {
		ok := f.take(farTimeout(sender, view), from, viaGossip, 7, now, now)
		if ok {
			checked++
		}
		return ok
	}
	for v := ViewNumber(1000); v < 11000; v++ { // within one second
		take(1, v, member)
	}
	if checked != 1 {
		t.Fatalf("%d of 10000 checked at once, want 1", checked)
	}
	take(1, 2000, member) // lower than the one that waits
	if !take(2, 5, member) || take(1, 99999, stranger) == false || take(1, 5, stranger2) {
		t.Error("each sender and deliverer has its own turn; strangers share theirs")
	}
	if !take(7, 99999, member) {
		t.Error("a sender outside the set must not wait: the check refuses it for nothing")
	}
	if len(f.due(now.Add(farEvery-1))) != 0 {
		t.Error("too early")
	}
	now = now.Add(farEvery)
	got := map[ViewNumber]peer.ID{}
	for _, g := range f.due(now) {
		got[messageView(*g.msg)] = g.from
	}
	if len(got) != 2 || got[10999] != member || got[5] != stranger2 {
		t.Errorf("due %v, want view 10999 of the member and 5 of the stranger", got)
	}
	if len(f.due(now)) != 0 || take(1, 20000, member) {
		t.Error("the turn is used")
	}
	if len(f.slots) != 3 {
		t.Errorf("%d slots, want 3", len(f.slots))
	}
}
