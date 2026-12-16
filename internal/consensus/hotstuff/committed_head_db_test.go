// Committed-head port review (5): DBCommittedChain against a real database.
package hotstuff

import (
	"context"
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func chDBBlock(number uint64, parent types.Hash, tag byte) *block.Block {
	return block.NewBlock(&block.Header{
		Number:     uint256.NewInt(number),
		ParentHash: parent,
		Difficulty: uint256.NewInt(1),
		Root:       types.Hash{tag},
	}, nil).(*block.Block)
}

func TestDBCommittedChainOnRealDB(t *testing.T) {
	ctx := context.Background()
	db := memdb.NewTestDB(t)
	r := NewDBCommittedChain(ctx, db)
	update := func(f func(tx kv.RwTx) error) {
		t.Helper()
		if err := db.Update(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	atGenesis := func(want bool) {
		t.Helper()
		got, err := r.AtGenesis()
		if err != nil || got != want {
			t.Fatalf("AtGenesis %v (err %v), want %v", got, err, want)
		}
	}

	// An empty database: no marker, at genesis.
	if _, _, present, err := r.CommittedHead(); present || err != nil {
		t.Fatalf("empty db: marker present %v, err %v", present, err)
	}
	atGenesis(true)

	g := chDBBlock(0, types.Hash{}, 0x00)
	b1 := chDBBlock(1, g.Hash(), 0x01)
	b2 := chDBBlock(2, b1.Hash(), 0x02)
	update(func(tx kv.RwTx) error {
		for _, b := range []*block.Block{g, b1, b2} {
			if err := rawdb.WriteBlock(tx, b); err != nil {
				return err
			}
		}
		if err := rawdb.WriteCanonicalHash(tx, g.Hash(), 0); err != nil {
			return err
		}
		rawdb.WriteHeadBlockHash(tx, g.Hash())
		return nil
	})
	// Blocks stored but not committed keep a chain at genesis.
	atGenesis(true)
	if n, p, ok := r.HeaderInfo(b2.Hash()); !ok || n != 2 || p != b1.Hash() {
		t.Fatalf("HeaderInfo(b2) = %d/%x/%v", n, p, ok)
	}
	if _, _, ok := r.HeaderInfo(types.Hash{0xEE}); ok {
		t.Fatal("HeaderInfo of an unknown block reported ok")
	}
	if _, ok := r.CanonicalHash(1); ok {
		t.Fatal("canonical row 1 reported before any commit")
	}

	// A commit of b1: canonical row, head and marker.
	update(func(tx kv.RwTx) error {
		if err := rawdb.WriteCanonicalHash(tx, b1.Hash(), 1); err != nil {
			return err
		}
		rawdb.WriteHeadBlockHash(tx, b1.Hash())
		return rawdb.WriteHotStuffCommittedHead(tx, b1.Hash())
	})
	atGenesis(false)
	if n, h, present, err := r.CommittedHead(); err != nil || !present || n != 1 || h != b1.Hash() {
		t.Fatalf("CommittedHead = %d/%x/%v/%v, want 1/%x", n, h, present, err, b1.Hash())
	}
	if h, ok := r.CanonicalHash(1); !ok || h != b1.Hash() {
		t.Fatalf("CanonicalHash(1) = %x/%v", h, ok)
	}

	// A canonical row alone (no marker) is a chain with blocks: not genesis.
	db2 := memdb.NewTestDB(t)
	if err := db2.Update(ctx, func(tx kv.RwTx) error {
		if err := rawdb.WriteBlock(tx, b1); err != nil {
			return err
		}
		return rawdb.WriteCanonicalHash(tx, b1.Hash(), 1)
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := NewDBCommittedChain(ctx, db2).AtGenesis(); err != nil || got {
		t.Fatalf("canonical row 1 without marker: AtGenesis %v (err %v), want false", got, err)
	}

	// A marker naming a block whose header is not stored is an error.
	update(func(tx kv.RwTx) error { return rawdb.WriteHotStuffCommittedHead(tx, types.Hash{0xEE}) })
	if _, _, present, err := r.CommittedHead(); !present || !errors.Is(err, errCommittedHeadHeaderMissing) {
		t.Fatalf("dangling marker: present %v, err %v", present, err)
	}

	// The engine reads the same database through the rule.
	update(func(tx kv.RwTx) error { return rawdb.WriteHotStuffCommittedHead(tx, b1.Hash()) })
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetCommittedChain(r)
	b1x := chDBBlock(1, g.Hash(), 0x11)
	update(func(tx kv.RwTx) error { return rawdb.WriteBlock(tx, b1x) })
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range []struct {
		name string
		h    types.Hash
		want headVerdict
	}{
		{"child of C", b2.Hash(), headAllow},
		{"C", b1.Hash(), headAllow},
		{"sibling of C", b1x.Hash(), headRefuse},
		{"unknown", types.Hash{0xEF}, headWait},
	} {
		if got, _, _ := e.checkCommittedHead(c.h); got != c.want {
			t.Fatalf("%s: verdict %v, want %v", c.name, got, c.want)
		}
	}
}
