package sync

import (
	"testing"

	"github.com/n42blockchain/N42/internal/syncanchor"
)

// A range answer may hold one block. The first range of a round starts at the
// own head, so that block is the one the node has, and the round must go on
// above it.
func TestCatchUpWithOneBlockAnswers(t *testing.T) {
	for _, lag := range []int{0, 2} {
		all := anchorChain(140, allVerified)
		net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
		net.chain.canonLag = lag
		p := net.addPeer(136, harnessHonest, all[:137]...)
		p.maxServe = 1
		net.svc.CatchUp()
		if got := net.chain.appliedNumber(); got != 134 {
			t.Fatalf("lag %d: applied %d after one round, want 134", lag, got)
		}
		if n := p.askedCount(); n > 45 {
			t.Fatalf("lag %d: %d requests for 34 blocks", lag, n)
		}
		if net.badResponses(p) != 0 {
			t.Fatalf("lag %d: a short answer was scored", lag)
		}
	}
}

// The peer that sends one block does not keep the round from the others, even
// when their last known heights are not above the own head.
func TestCatchUpOneBlockAnswerAsksTheNextPeer(t *testing.T) {
	all := anchorChain(140, allVerified)
	net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
	net.svc.NoteCommitAnchor(all[100].Hash(), 100)         // the own head is authenticated
	short := net.addPeer(136, harnessHonest, all[:101]...) // claims 136, has 100
	full := net.addPeer(99, harnessHonest, all[:137]...)   // last heard of at 99
	net.svc.enqueueCatchUp(136)
	if got := net.chain.appliedNumber(); got != 134 {
		t.Fatalf("applied %d, want 134", got)
	}
	if short.askedCount() == 0 || full.askedCount() == 0 {
		t.Fatalf("asked short %d, full %d: the test exercises nothing", short.askedCount(), full.askedCount())
	}
}

// Nothing is served above the own head: the round asks once more and ends, it
// does not halve the range down to one block.
func TestCatchUpOwnHeadAloneEndsTheRound(t *testing.T) {
	all := anchorChain(101, allVerified)
	net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
	p := net.addPeer(236, harnessHonest, all[:101]...)
	net.svc.CatchUp()
	if n := p.askedCount(); n != 2 {
		t.Fatalf("%d requests, want 2", n)
	}
	if got := net.chain.appliedNumber(); got != 100 {
		t.Fatalf("applied %d, want 100", got)
	}
}
