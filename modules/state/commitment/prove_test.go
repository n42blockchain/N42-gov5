package commitment_test

import (
	"context"
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/mptproof"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// The proof of an account and its slots, at the head and at a block below it,
// checks out against that block's state root by a verifier of its own.
func TestProveMPT(t *testing.T) {
	db := memdb.NewTestDB(t)
	tx, err := db.BeginRw(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	const accounts, slots = 300, 40
	address := func(i int) types.Address { return types.BytesToAddress([]byte{0xA0, byte(i >> 8), byte(i)}) }
	acc := func(nonce uint64) *account.StateAccount {
		a := &account.StateAccount{Initialised: true, Nonce: nonce, CodeHash: crypto.Keccak256Hash(nil)}
		a.Balance.SetUint64(1000 + nonce)
		return a
	}
	trc := commitment.NewTrieRootComputer()
	trc.SetRwTx(tx)
	trc.SetIncremental(true)

	// Block 1: every account but the last, with slots of the first one.
	accs := map[types.Address]*account.StateAccount{}
	values := map[types.Hash]*uint256.Int{}
	for i := 0; i < accounts-1; i++ {
		accs[address(i)] = acc(1)
	}
	for i := 1; i <= slots; i++ {
		values[types.Hash{31: byte(i)}] = uint256.NewInt(uint64(i))
	}
	root1, err := trc.ComputeRoot(accs, map[types.Address]map[types.Hash]*uint256.Int{address(0): values})
	if err != nil {
		t.Fatal(err)
	}
	// Block 2: the first account changes, loses slot 1 and gets a new one; the
	// last account is new.
	gone, fresh := types.Hash{31: 1}, types.Hash{31: 200}
	w := state.NewPlainStateWriter(tx, tx, 2)
	for _, err := range []error{
		w.UpdateAccountData(address(0), acc(1), acc(2)),
		w.UpdateAccountData(address(accounts-1), &account.StateAccount{}, acc(1)),
		w.WriteAccountStorage(address(0), gone, *uint256.NewInt(1), *uint256.NewInt(0)),
		w.WriteAccountStorage(address(0), fresh, *uint256.NewInt(0), *uint256.NewInt(7)),
		w.WriteChangeSets(),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	root2, err := trc.ComputeRoot(
		map[types.Address]*account.StateAccount{address(0): acc(2), address(accounts - 1): acc(1)},
		map[types.Address]map[types.Hash]*uint256.Int{address(0): {gone: new(uint256.Int), fresh: uint256.NewInt(7)}})
	if err != nil {
		t.Fatal(err)
	}

	check := func(root types.Hash, key, proofKey []byte, proof [][]byte, want bool) {
		t.Helper()
		_, found, err := mptproof.VerifyStandardProof(proof, root, proofKey)
		if err != nil || found != want {
			t.Fatalf("%x: found %v (%v), want %v", key, found, err, want)
		}
	}
	for _, c := range []struct {
		n     uint64
		root  types.Hash
		nonce uint64
		has   map[types.Hash]string
		last  bool
	}{
		{1, root1, 1, map[types.Hash]string{gone: "1", fresh: "0", {31: 9}: "9"}, false},
		{2, root2, 2, map[types.Hash]string{gone: "0", fresh: "7", {31: 9}: "9"}, true},
	} {
		keys := []types.Hash{gone, fresh, {31: 9}}
		p, err := commitment.ProveMPT(context.Background(), tx, c.n, 2, c.root, address(0), keys)
		if err != nil {
			t.Fatalf("block %d: %v", c.n, err)
		}
		if p.Nonce != c.nonce {
			t.Fatalf("block %d: nonce %d, want %d", c.n, p.Nonce, c.nonce)
		}
		a := address(0)
		check(c.root, a[:], crypto.Keccak256(a[:]), p.AccountProof, true)
		for i, key := range keys {
			if got := p.StorageProof[i].Value; got != c.has[key] {
				t.Fatalf("block %d slot %x: %s, want %s", c.n, key, got, c.has[key])
			}
			check(p.StorageHash, key[:], crypto.Keccak256(key[:]), p.StorageProof[i].Proof, c.has[key] != "0")
		}
		last := address(accounts - 1)
		if p, err = commitment.ProveMPT(context.Background(), tx, c.n, 2, c.root, last, nil); err != nil {
			t.Fatal(err)
		}
		check(c.root, last[:], crypto.Keccak256(last[:]), p.AccountProof, c.last)
	}
	// A state that is not the block's gives no proof.
	if _, err := commitment.ProveMPT(context.Background(), tx, 2, 2, root1, address(0), nil); !errors.Is(err, commitment.ErrProofRoot) {
		t.Fatalf("wrong root: %v", err)
	}

	// The changes of block 2 made to the state after block 1 give its root, and
	// a wiped account keeps only the slots it is given.
	first, last := address(0), address(accounts-1)
	got, err := commitment.RootMPT(context.Background(), tx, 1, 2, commitment.StateChanges{
		Accounts: map[types.Address]*account.StateAccount{first: acc(2), last: acc(1)},
		Storage:  map[types.Address]map[types.Hash]*uint256.Int{first: {gone: new(uint256.Int), fresh: uint256.NewInt(7)}},
	})
	if err != nil || got != root2 {
		t.Fatalf("root of the changes %x (%v), want %x", got, err, root2)
	}
	kept := types.Hash{31: 201}
	got, err = commitment.RootMPT(context.Background(), tx, 2, 2, commitment.StateChanges{
		Accounts: map[types.Address]*account.StateAccount{last: nil},
		Storage:  map[types.Address]map[types.Hash]*uint256.Int{first: {kept: uint256.NewInt(3)}},
		Wiped:    map[types.Address]struct{}{first: {}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for slot := range values {
		values[slot] = new(uint256.Int)
	}
	values[fresh], values[kept] = new(uint256.Int), uint256.NewInt(3)
	want, err := trc.ComputeRoot(map[types.Address]*account.StateAccount{first: acc(2), last: nil},
		map[types.Address]map[types.Hash]*uint256.Int{first: values})
	if err != nil || got != want {
		t.Fatalf("root of the wiped account %x, want %x (%v)", got, want, err)
	}
}
