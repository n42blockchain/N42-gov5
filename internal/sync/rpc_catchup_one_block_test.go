package sync

import (
	"testing"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/proto/sync_pb"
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

// refuseAbove makes p refuse requests of more than most blocks that start
// above height from.
func refuseAbove(net *harnessNet, p *harnessPeer, from, most uint64) {
	net.fp.sendFn = func(msg interface{}, pid peer.ID) (network.Stream, error) {
		if r, ok := msg.(*sync_pb.BodiesByRangeRequest); ok && pid == p.id {
			p.mode = harnessHonest
			if r.Count > most && utils.ConvertH256ToUint256Int(r.StartBlockNumber).Uint64() > from {
				p.mode = harnessRefuse
			}
		}
		return net.send(msg, pid)
	}
}

// A peer that has only the own head does not keep the round from halving a
// range that the other peer refuses. The peer order varies from try to try.
func TestCatchUpHalvesBesideAnOwnHeadAnswer(t *testing.T) {
	for name, from := range map[string]uint64{"every long range": 0, "long ranges above the head": 101} {
		for try := 0; try < 12; try++ {
			all := anchorChain(140, allVerified)
			net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
			net.svc.NoteCommitAnchor(all[100].Hash(), 100)
			net.addPeer(136, harnessHonest, all[:101]...)
			b := net.addPeer(136, harnessHonest, all[:137]...)
			b.maxServe = 8
			refuseAbove(net, b, from, 16)
			net.svc.enqueueCatchUp(136)
			if got := net.chain.appliedNumber(); got != 134 {
				t.Fatalf("%s: applied %d, want 134; asked %v", name, got, b.askedRanges())
			}
		}
	}
}

// Without a QC in the headers every stretch is anchored through commit_qc/1,
// again after each one that moved the head.
func TestCatchUpWithOneBlockAnswersAndNoHeaderQC(t *testing.T) {
	all := anchorChain(140, nil)
	net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
	p := net.addPeer(136, harnessHonest, all[:137]...)
	p.maxServe = 1
	net.svc.commitQCAnchorOverride = func(_ peer.ID, r syncwire.CommitQCRequest) ([]*block.Header, types.Hash, bool) {
		h := all[r.Number].Header().(*block.Header)
		return []*block.Header{h}, h.Hash(), true
	}
	net.svc.CatchUp()
	if got := net.chain.appliedNumber(); got != 136 {
		t.Fatalf("applied %d after one round, want 136; %d requests", got, p.askedCount())
	}
}

// A peer that sent the own head is not backed off for having nothing above it.
func TestCatchUpOwnHeadAnswerIsNoFailure(t *testing.T) {
	all := anchorChain(140, allVerified)
	net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
	net.svc.NoteCommitAnchor(all[100].Hash(), 100)
	p := net.addPeer(103, harnessHonest, all[:101]...)
	net.svc.CatchUpTo(103)
	if st := net.svc.catchUpBook.snapshot(p.id); p.askedCount() != 2 || st.failures != 0 || !st.until.IsZero() {
		t.Fatalf("%d requests, %d failures, back-off %v", p.askedCount(), st.failures, st.until)
	}
}

// The smaller ranges tried after a refusal are not booked as further failures,
// and a peer that shows it stands at our head causes no smaller ranges.
func TestCatchUpRefusedRoundIsOneFailure(t *testing.T) {
	all := anchorChain(140, allVerified)
	net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
	net.svc.NoteCommitAnchor(all[100].Hash(), 100)
	a := net.addPeer(136, harnessHonest, all[:101]...)
	b := net.addPeer(136, harnessRefuse, all[:137]...)
	net.svc.enqueueCatchUp(136)
	if st := net.svc.catchUpBook.snapshot(b.id); st.failures != 1 || b.askedCount() < 4 {
		t.Fatalf("%d failures after %d refused requests of one round", st.failures, b.askedCount())
	}

	net, _ = newAnchorNet(t, syncanchor.Enforce, all[:101])
	net.svc.NoteCommitAnchor(all[100].Hash(), 100)
	a = net.addPeer(136, harnessHonest, all[:101]...)
	refuseAbove(net, a, 100, 0)
	net.svc.enqueueCatchUp(136)
	if n := a.askedCount(); n != 2 {
		t.Fatalf("%d requests to a peer at our head, want 2", n)
	}
}

// A peer that stopped answering is not asked for every range of a long round.
func TestCatchUpLongRoundLeavesOutADeadPeer(t *testing.T) {
	for name, verified := range map[string]func(uint64) byte{"QC in the headers": allVerified, "no QC in the headers": nil} {
		all := anchorChain(140, verified)
		net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
		good := net.addPeer(136, harnessHonest, all[:137]...)
		good.maxServe = 1
		dead := net.addPeer(136, harnessRefuse, all[:137]...)
		net.svc.commitQCAnchorOverride = func(_ peer.ID, r syncwire.CommitQCRequest) ([]*block.Header, types.Hash, bool) {
			h := all[r.Number].Header().(*block.Header)
			return []*block.Header{h}, h.Hash(), true
		}
		net.svc.enqueueCatchUp(136)
		if got := net.chain.appliedNumber(); got < 134 {
			t.Fatalf("%s: applied %d", name, got)
		}
		if n := dead.askedCount(); n > 12 {
			t.Fatalf("%s: the dead peer was asked %d times, the good one %d", name, n, good.askedCount())
		}
	}
}

// With a tail held from before and nothing served above the own head, the
// round asks for the tail's certificate and does not halve the empty range.
func TestCatchUpHeldTailAndNothingAbove(t *testing.T) {
	all := anchorChain(140, allVerified)
	net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
	net.svc.NoteCommitAnchor(all[100].Hash(), 100)
	net.svc.anchorScreen("x", anchorExtend(all[:101], 105, 0x22, nil), syncanchor.Enforce)
	if net.svc.anchors.tailLen() == 0 {
		t.Fatal("no tail is held: the test exercises nothing")
	}
	p := net.addPeer(136, harnessHonest, all[:101]...)
	asked := 0
	net.svc.commitQCAnchorOverride = func(peer.ID, syncwire.CommitQCRequest) ([]*block.Header, types.Hash, bool) {
		asked++
		return nil, types.Hash{}, false
	}
	net.svc.enqueueCatchUp(136)
	if n := p.askedCount(); asked != 1 || n > 4 {
		t.Fatalf("%d range requests, %d certificate requests; want at most 4 and 1", n, asked)
	}
}

// The full peer refuses through one whole halving while another peer stands at
// our head: the round goes on with the full peer, and so it does when the full
// peer is in back-off as the round starts.
func TestCatchUpKeepsTheFullPeerBesideAnOwnHeadPeer(t *testing.T) {
	for name, verified := range map[string]func(uint64) byte{"QC in the headers": allVerified, "no QC in the headers": nil} {
		for try := 0; try < 6; try++ {
			all := anchorChain(140, verified)
			net, _ := newAnchorNet(t, syncanchor.Enforce, all[:101])
			net.svc.NoteCommitAnchor(all[100].Hash(), 100)
			net.addPeer(136, harnessHonest, all[:101]...)
			full := net.addPeer(136, harnessHonest, all[:137]...)
			full.maxServe = 4
			refusals := 0
			net.fp.sendFn = func(msg interface{}, pid peer.ID) (network.Stream, error) {
				if r, ok := msg.(*sync_pb.BodiesByRangeRequest); ok && pid == full.id {
					full.mode = harnessHonest
					if utils.ConvertH256ToUint256Int(r.StartBlockNumber).Uint64() > 108 && refusals < 7 {
						refusals++
						full.mode = harnessRefuse
					}
				}
				return net.send(msg, pid)
			}
			net.svc.commitQCAnchorOverride = func(_ peer.ID, r syncwire.CommitQCRequest) ([]*block.Header, types.Hash, bool) {
				h := all[r.Number].Header().(*block.Header)
				return []*block.Header{h}, h.Hash(), true
			}
			net.svc.enqueueCatchUp(136)
			if got := net.chain.appliedNumber(); got < 134 {
				t.Fatalf("%s: applied %d after %d refusals", name, got, refusals)
			}
			if st := net.svc.catchUpBook.snapshot(full.id); st.failures > 1 {
				t.Fatalf("%s: %d failures booked", name, st.failures)
			}
		}
	}
}
