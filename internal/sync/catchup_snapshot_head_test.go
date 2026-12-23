package sync

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// snapshotNet is a node whose snapshot was installed at block 100, with peers
// that started from the same snapshot and serve blocks from 101 on: asked for
// 100 they have nothing. The header-only peer is in the end-to-end test.
func snapshotNet(t *testing.T, applied ...block.IBlock) (*harnessNet, *harnessChain, []*harnessPeer, []block.IBlock) {
	t.Helper()
	all := harnessBase(160)
	db := memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteSnapshotPivot(tx, 100, all[101].Hash())
	}); err != nil {
		t.Fatal(err)
	}
	chain := newHarnessChain(append(append([]block.IBlock{}, all[:101]...), applied...)...)
	chain.canonLag = len(applied)
	chain.db = db
	net := newHarnessNet(t, chain)
	var peers []*harnessPeer
	for i := 0; i < 3; i++ {
		peers = append(peers, net.addPeer(160, harnessHonest, all[101:]...))
	}
	net.svc.claimQuorum.Store(3)
	return net, chain, peers, all
}

// The body of the snapshot's own block is held by few members or none; a node
// that asks for it first stands at its snapshot for as long as they are away.
func TestCatchUpFromSnapshotHeadAsksAboveIt(t *testing.T) {
	net, chain, peers, _ := snapshotNet(t)
	net.drain(5)
	if got := chain.headNumber(); got != 160 {
		t.Fatalf("head = %d, want 160", got)
	}
	for _, p := range peers {
		for _, r := range p.ranges {
			if r[0] <= 100 {
				t.Fatalf("asked for %d..%d, the snapshot's own block is served by nobody here", r[0], r[1])
			}
		}
	}
}

// A losing block applied on the snapshot is still left with authority.
func TestCatchUpFromSnapshotHeadLeavesALosingSibling(t *testing.T) {
	losing := harnessBlock(harnessBase(100)[100].Hash(), 101, 0xaa)
	net, chain, _, all := snapshotNet(t, losing)
	if chain.headNumber() != 100 || chain.appliedNumber() != 101 {
		t.Fatalf("setup: head %d, applied %d", chain.headNumber(), chain.appliedNumber())
	}
	net.drain(5)
	if chain.head.Hash() != all[160].Hash() || chain.switchCount() != 1 {
		t.Fatalf("applied head %d after %d switches, want the committed branch", chain.appliedNumber(), chain.switchCount())
	}
}
