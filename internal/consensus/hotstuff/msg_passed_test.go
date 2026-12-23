package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

func passedName(typ ConsensusMsgType, view ViewNumber, hash byte, own, tc ViewNumber) messageName {
	return messageName{passedKey: passedKey{typ: typ, view: view}, sender: 1, hash: types.Hash{hash}, own: own, tc: tc}
}

func TestPassedMessages(t *testing.T) {
	p := newPassedMessages()
	now := time.Unix(1_700_000_000, 0)
	note := func(what string, n messageName, gossip, engine, forward bool) {
		t.Helper()
		if r := p.note(n, 0, gossip, now); r != (passedResult{engine: engine, forward: forward}) {
			t.Errorf("%s: %+v, want engine %v, forward %v, no repeat", what, r, engine, forward)
		}
	}
	vote := passedName(MsgVote, 9, 1, 0, 5)
	if p.known(vote, 0, now) {
		t.Fatal("nothing was noted yet")
	}
	note("a direct stream brings it", vote, false, true, false)
	if p.known(vote, 0, now) {
		t.Fatal("the gossip copy must still be looked at: nobody was given it")
	}
	note("its gossip copy", vote, true, false, true)
	if !p.known(vote, 0, now) {
		t.Fatal("passed on: another copy needs no check")
	}
	higher := passedName(MsgVote, 9, 1, 0, 6)
	if p.known(higher, 0, now) {
		t.Fatal("a higher TC is worth a check")
	}
	note("a higher TC reaches the engine, not the peers", higher, true, true, false)

	// The same message much later reaches the engine again, not the peers.
	now = now.Add(passedAgain)
	if p.known(higher, 0, now) {
		t.Fatal("a repeated message after the time is worth a check")
	}
	note("repeated later", higher, true, true, false)

	// Two block hashes are evidence, a third is not looked at.
	note("second hash", passedName(MsgVote, 9, 2, 0, 0), true, true, true)
	third := passedName(MsgVote, 9, 3, 0, 9)
	if !p.known(third, 0, now) {
		t.Error("a third hash is not worth a check")
	}
	note("third hash", third, true, false, false)

	// Each copy on a higher certificate goes to the engine and to the peers,
	// three in all; a lower one, or one below the lock, is known.
	for _, typ := range []ConsensusMsgType{MsgNewView, MsgTimeout} {
		for i, first := range []bool{true, true, true, false} {
			n := passedName(typ, 9, 0, ViewNumber(3+i), 0)
			if p.known(n, 0, now) == first {
				t.Errorf("%v: copy %d known %v", typ, i, !first)
			}
			note("rising copy", n, true, first, first)
		}
		if !p.known(passedName(typ, 9, 0, 3, 0), 0, now) {
			t.Errorf("%v: a lower certificate is nothing new", typ)
		}
		note("on an old certificate", passedName(typ, 8, 0, 3, 0), true, true, true)
		if below := passedName(typ, 8, 0, 4, 0); !p.known(below, 5, now) || p.known(below, 4, now) {
			t.Errorf("%v: higher but below the lock is known, at the lock it is not", typ)
		}
	}

	// A Proposal goes out with each justify, in whatever order, four in all; the
	// same one, or one below the lock, is known.
	for i, own := range []ViewNumber{5, 7, 3, 6, 4} {
		n, fresh := passedName(MsgProposal, 9, 1, own, 0), i < passedJustifies
		if p.known(n, 0, now) == fresh {
			t.Errorf("proposal: justify %d known %v", own, !fresh)
		}
		note("another justify", n, true, fresh, fresh)
		if !p.known(n, 0, now) {
			t.Errorf("proposal: the same justify %d again is not known", own)
		}
	}
	// After the four, a higher justify still reaches the engine and is not
	// passed on, a lower one is known.
	fifth := passedName(MsgProposal, 9, 1, 9, 0)
	if p.known(fifth, 0, now) {
		t.Error("proposal: a fifth, higher justify is known")
	}
	note("fifth, higher justify", fifth, true, true, false)
	if !p.known(fifth, 0, now) || !p.known(passedName(MsgProposal, 9, 1, 4, 0), 0, now) {
		t.Error("proposal: the same or a lower justify after the four is not known")
	}
	note("proposal below the lock", passedName(MsgProposal, 8, 1, 3, 0), true, true, true)
	if n := passedName(MsgProposal, 8, 1, 4, 0); !p.known(n, 5, now) || p.known(n, 4, now) {
		t.Error("proposal: below the lock is known, at the lock it is not")
	}
	sameView := passedName(MsgProposal, 8, 1, 3, 0)
	if sameView.ownHash = (types.Hash{9}); p.known(sameView, 3, now) {
		t.Error("proposal: a justify for another block of the same view is another one")
	}

	// Unchanged, it is passed on by request every passedAgain, beside the
	// three and never by gossip, whatever road the copy came by.
	last := passedName(MsgTimeout, 9, 0, 6, 0)
	if !p.known(last, 0, now) {
		t.Error("an unchanged Timeout right after the last one needs no check")
	}
	for _, gossip := range []bool{true, false, true} {
		now = now.Add(passedAgain)
		if p.known(last, 0, now) {
			t.Error("an unchanged Timeout after the time is worth a check")
		}
		if r := p.note(last, 0, gossip, now); r != (passedResult{engine: true, repeat: true}) {
			t.Errorf("unchanged after the time, gossip %v: %+v, want engine and repeat", gossip, r)
		}
		note("and at once again", last, gossip, false, false)
	}
	// One that only ever came by request: gossip still has its turn, and the
	// repeat starts passedAgain after the first copy.
	direct := passedName(MsgTimeout, 10, 0, 6, 0)
	note("first by request", direct, false, true, false)
	now = now.Add(passedAgain - time.Second)
	note("again within the time", direct, false, false, false)
	now = now.Add(time.Second)
	if r := p.note(direct, 0, false, now); !r.repeat || r.forward {
		t.Errorf("by request after the time: %+v, want repeat", r)
	}
	note("its first gossip copy", direct, true, false, true)
	vote9 := passedName(MsgVote, 9, 1, 0, 6)
	note("a Vote is never passed on twice", vote9, true, true, false)

	// A member that signs without end pushes out its own record only.
	other := vote
	other.sender = 2
	note("another member", other, true, true, true)
	for v := ViewNumber(1000); v < 1000+passedPerSender; v++ {
		p.note(passedName(MsgVote, v, 1, 0, 0), 0, true, now)
	}
	if p.known(vote, 0, now) || !p.known(other, 0, now) {
		t.Errorf("flooding member still held %v, other member held %v", p.known(vote, 0, now), p.known(other, 0, now))
	}
	if s := p.senders[1]; len(s.have) != passedPerSender || len(s.order) != passedPerSender {
		t.Errorf("%d and %d places, want %d", len(s.have), len(s.order), passedPerSender)
	}
}
