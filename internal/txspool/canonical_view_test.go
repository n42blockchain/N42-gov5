package txspool

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// p1Chain is a minimal Profile 1 database: canonical blocks 0..head, a QMDB
// applied marker, the latest Account table and per-block account changesets.
type p1Chain struct {
	t  *testing.T
	db kv.RwDB
}

func newP1Chain(t *testing.T) *p1Chain {
	return &p1Chain{t: t, db: memdb.NewTestDB(t)}
}

func (c *p1Chain) update(fn func(tx kv.RwTx)) {
	c.t.Helper()
	if err := c.db.Update(context.Background(), func(tx kv.RwTx) error { fn(tx); return nil }); err != nil {
		c.t.Fatal(err)
	}
}

// header stores a header with the given parent and number; extra keeps
// siblings at one height distinct.
func (c *p1Chain) header(parent types.Hash, n uint64, extra byte) types.Hash {
	h := &block.Header{ParentHash: parent, Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), Extra: []byte{extra}}
	c.update(func(tx kv.RwTx) { rawdb.WriteHeader(tx, h) })
	return h.Hash()
}

func (c *p1Chain) canonical(hash types.Hash, n uint64, head bool) {
	c.update(func(tx kv.RwTx) {
		if err := rawdb.WriteCanonicalHash(tx, hash, n); err != nil {
			c.t.Fatal(err)
		}
		if head {
			rawdb.WriteHeadBlockHash(tx, hash)
		}
	})
}

func (c *p1Chain) applied(hash types.Hash, n uint64) {
	c.update(func(tx kv.RwTx) {
		if err := rawdb.WriteQMDBApplied(tx, n, hash); err != nil {
			c.t.Fatal(err)
		}
	})
}

func encAccount(nonce uint64, balance uint64) []byte {
	a := account.NewAccount()
	a.Nonce = nonce
	a.Balance = *uint256.NewInt(balance)
	return a.MarshalV2()
}

// latest writes the latest (applied) account row.
func (c *p1Chain) latest(addr types.Address, nonce, balance uint64) {
	c.update(func(tx kv.RwTx) {
		if err := tx.Put(modules.Account, addr[:], encAccount(nonce, balance)); err != nil {
			c.t.Fatal(err)
		}
	})
}

// change records addr's pre-block value for block n; pre == nil means the
// account was created in block n.
func (c *p1Chain) change(n uint64, addr types.Address, pre []byte) {
	c.update(func(tx kv.RwTx) {
		v := append(append([]byte{}, addr[:]...), pre...)
		if err := tx.Put(modules.AccountChangeSet, modules.EncodeBlockNumber(n), v); err != nil {
			c.t.Fatal(err)
		}
	})
}

// gasstallS1 builds the S1 shape: canonical head 1, a refused sibling 2
// applied on top of it that bumped the sender's nonce 0 -> 1 and created a
// new account.
func gasstallS1(t *testing.T) (c *p1Chain, sender, created, untouched types.Address) {
	c = newP1Chain(t)
	sender, created, untouched = types.Address{0x51}, types.Address{0xc4}, types.Address{0x77}
	g := c.header(types.Hash{}, 0, 0)
	c.canonical(g, 0, false)
	h1 := c.header(g, 1, 0)
	c.canonical(h1, 1, true)
	s2 := c.header(h1, 2, 0xaa)
	c.applied(s2, 2)

	c.latest(sender, 1, 900)
	c.latest(created, 0, 5)
	c.latest(untouched, 7, 70)
	c.change(2, sender, encAccount(0, 1000))
	c.change(2, created, nil)
	return
}

func TestCanonicalStateClient_PeelsRefusedAppliedSibling(t *testing.T) {
	c, sender, created, untouched := gasstallS1(t)
	st := CanonicalStateClient(context.Background(), c.db)

	if got := st.GetNonce(sender); got != 0 {
		t.Errorf("sender nonce = %d, want the canonical 0", got)
	}
	if got := st.GetBalance(sender); got.Uint64() != 1000 {
		t.Errorf("sender balance = %s, want the canonical 1000", got)
	}
	if got := st.GetNonce(untouched); got != 7 {
		t.Errorf("untouched nonce = %d, want 7", got)
	}
	info := st.GetAccountsInfo([]types.Address{sender, created, untouched})
	if info[sender].Nonce != 0 || info[sender].Balance.Uint64() != 1000 {
		t.Errorf("batch sender = %d/%s, want 0/1000", info[sender].Nonce, info[sender].Balance)
	}
	if info[created].Nonce != 0 || !info[created].Balance.IsZero() {
		t.Errorf("batch created-in-sibling = %d/%s, want nonexistent 0/0", info[created].Nonce, info[created].Balance)
	}
	if info[untouched].Nonce != 7 {
		t.Errorf("batch untouched nonce = %d, want 7", info[untouched].Nonce)
	}

	// The plain client keeps reading the applied head (behaviour off P1).
	if got := StateClient(context.Background(), c.db).GetNonce(sender); got != 1 {
		t.Errorf("plain client nonce = %d, want the applied 1", got)
	}
}

func TestCanonicalStateClient_FollowsCommit(t *testing.T) {
	c, sender, _, _ := gasstallS1(t)
	st := CanonicalStateClient(context.Background(), c.db)
	if got := st.GetNonce(sender); got != 0 {
		t.Fatalf("before commit nonce = %d, want 0", got)
	}
	// Commit the applied block: head moves onto it, the cached span must not
	// survive.
	var s2 types.Hash
	c.update(func(tx kv.RwTx) {
		_, h, _, _ := rawdb.ReadQMDBApplied(tx)
		s2 = h
	})
	c.canonical(s2, 2, true)
	if got := st.GetNonce(sender); got != 1 {
		t.Errorf("after commit nonce = %d, want 1", got)
	}
}

func TestCanonicalStateClient_SiblingAtHeadHeight(t *testing.T) {
	// Canonical head 2 (h2) was committed while QMDB still sits on the losing
	// sibling s2 at the same height: the best available state is the fork
	// point's (block 1), not the sibling's.
	c := newP1Chain(t)
	sender := types.Address{0x51}
	g := c.header(types.Hash{}, 0, 0)
	c.canonical(g, 0, false)
	h1 := c.header(g, 1, 0)
	c.canonical(h1, 1, false)
	h2 := c.header(h1, 2, 0x01)
	c.canonical(h2, 2, true)
	s2 := c.header(h1, 2, 0x02)
	c.applied(s2, 2)
	c.latest(sender, 3, 10)
	c.change(2, sender, encAccount(2, 20))

	if got := CanonicalStateClient(context.Background(), c.db).GetNonce(sender); got != 2 {
		t.Errorf("nonce = %d, want the fork point's 2", got)
	}
}

func TestCanonicalStateClient_DeepAppliedBranchUsesLowestChange(t *testing.T) {
	// Applied 2 and 3 above canonical head 1: the pre-value of the LOWEST
	// applied block that touched the account is the head's value.
	c := newP1Chain(t)
	a, b := types.Address{0x0a}, types.Address{0x0b}
	g := c.header(types.Hash{}, 0, 0)
	c.canonical(g, 0, false)
	h1 := c.header(g, 1, 0)
	c.canonical(h1, 1, true)
	a2 := c.header(h1, 2, 0)
	a3 := c.header(a2, 3, 0)
	c.applied(a3, 3)
	c.latest(a, 2, 0)
	c.latest(b, 9, 0)
	c.change(2, a, encAccount(0, 0))
	c.change(3, a, encAccount(1, 0))
	c.change(3, b, encAccount(8, 0))

	st := CanonicalStateClient(context.Background(), c.db)
	if got := st.GetNonce(a); got != 0 {
		t.Errorf("a nonce = %d, want 0", got)
	}
	if got := st.GetNonce(b); got != 8 {
		t.Errorf("b nonce = %d, want 8", got)
	}
}

func TestCanonicalStateClient_AppliedEqualsHeadOrNoMarker(t *testing.T) {
	c := newP1Chain(t)
	sender := types.Address{0x51}
	g := c.header(types.Hash{}, 0, 0)
	c.canonical(g, 0, false)
	h1 := c.header(g, 1, 0)
	c.canonical(h1, 1, true)
	c.latest(sender, 4, 0)
	// A stale changeset row must not be consulted when nothing is ahead.
	c.change(1, sender, encAccount(3, 0))

	st := CanonicalStateClient(context.Background(), c.db)
	if got := st.GetNonce(sender); got != 4 {
		t.Errorf("no marker: nonce = %d, want 4", got)
	}
	c.applied(h1, 1)
	if got := st.GetNonce(sender); got != 4 {
		t.Errorf("applied == head: nonce = %d, want 4", got)
	}
}

// The S1 symptom at the pool: an operator's same-nonce replacement of a tx
// that only a refused, still-applied sibling included must be admitted.
func TestValidateTx_Profile1ReplacementAfterRefusedSibling(t *testing.T) {
	key, from := generateTestKey()
	c, _, _, _ := gasstallS1(t)
	c.latest(from, 1, 1_000_000_000)
	c.change(2, from, encAccount(0, 1_000_000_000))

	pool := g49NewValidationPool()
	tx := newSignedTestTx(key, 0, 1000)
	tx.SetFrom(from)

	pool.currentState = StateClient(context.Background(), c.db)
	if err := pool.validateTx(tx, true, nil); err != ErrNonceTooLow {
		t.Fatalf("applied-head reader: got %v, want ErrNonceTooLow (the S1 bug shape)", err)
	}
	pool.currentState = CanonicalStateClient(context.Background(), c.db)
	if err := pool.validateTx(tx, true, nil); err != nil {
		t.Errorf("canonical reader: replacement refused: %v", err)
	}
	if err := pool.validateTx(tx, true, pool.accountsFor([]*transaction.Transaction{tx})); err != nil {
		t.Errorf("canonical reader, batch snapshot: replacement refused: %v", err)
	}
}

type p1ChainStub struct {
	g49ConstructableChainStub
	cfg *params.ChainConfig
}

func (c *p1ChainStub) Config() *params.ChainConfig { return c.cfg }

// NewTxsPoolWithConfig picks the reader from the chain profile.
func TestNewTxsPool_ProfileSelectsStateReader(t *testing.T) {
	p1 := *params.TestChainConfig
	p1.N42Profile = params.N42Profile1
	for _, tc := range []struct {
		name      string
		cfg       *params.ChainConfig
		canonical bool
	}{
		{"default", params.TestChainConfig, false},
		{"profile1", &p1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := &txpoolBlockStub{
				header:   &txpoolHeaderStub{number: uint256.NewInt(1), hash: types.HexToHash("0x1")},
				body:     &txpoolBodyStub{},
				gasLimit: 30_000_000,
			}
			stub := &p1ChainStub{
				g49ConstructableChainStub: g49ConstructableChainStub{
					txpoolChainStub: txpoolChainStub{current: current, blocks: map[types.Hash]block.IBlock{}},
					db:              memdb.NewTestPoolDB(t),
				},
				cfg: tc.cfg,
			}
			cfg := DefaultTxPoolConfig
			cfg.DynamicSizing = false
			cfg.NoLocals = true
			ipool, err := NewTxsPoolWithConfig(context.Background(), stub, nil, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer ipool.Stop()
			cli, ok := ipool.(*TxsPool).currentState.(*StateCli)
			if !ok {
				t.Fatalf("currentState is %T", ipool.(*TxsPool).currentState)
			}
			if got := cli.canonical != nil; got != tc.canonical {
				t.Errorf("canonical reader = %v, want %v", got, tc.canonical)
			}
		})
	}
}

// BenchmarkGetAccountsInfo compares the batch admission read of the plain
// client with the canonical client, at applied == head and with one refused
// sibling applied.
func BenchmarkGetAccountsInfo(b *testing.B) {
	for _, tc := range []struct {
		name      string
		canonical bool
		ahead     bool
	}{
		{"plain", false, false},
		{"canonical/applied=head", true, false},
		{"canonical/sibling-ahead", true, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			c := &p1Chain{db: memdb.NewTestDB(b)}
			c.t = &testing.T{}
			g := c.header(types.Hash{}, 0, 0)
			c.canonical(g, 0, false)
			h1 := c.header(g, 1, 0)
			c.canonical(h1, 1, true)
			c.applied(h1, 1)
			addrs := make([]types.Address, 256)
			for i := range addrs {
				addrs[i] = types.Address{byte(i), 0x01}
				c.latest(addrs[i], 1, 1000)
			}
			if tc.ahead {
				s2 := c.header(h1, 2, 0xaa)
				c.applied(s2, 2)
				for i := 0; i < len(addrs); i += 2 {
					c.change(2, addrs[i], encAccount(0, 1000))
				}
			}
			st := StateClient(context.Background(), c.db)
			if tc.canonical {
				st = CanonicalStateClient(context.Background(), c.db)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = st.GetAccountsInfo(addrs)
			}
		})
	}
}
