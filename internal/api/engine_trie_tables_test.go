// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"fmt"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

const trieTestSalts = 4

// trieChain makes random blocks. nonces are per block hash; repairs is how
// often wrong trie tables are expected to have been met.
type trieChain struct {
	*contractChain
	nonces  map[types.Hash][]uint64
	repairs int64
	keep    bool // no contract is destroyed
}

func newTrieChain(t *testing.T, seed int64) *trieChain {
	t.Helper()
	c := &trieChain{contractChain: newContractChain(t, seed)}
	c.nonces = map[types.Hash][]uint64{c.genesis: make([]uint64, len(c.keys))}
	return c
}

// block builds a random block on head and has it validated.
func (c *trieChain) block(t *testing.T, head types.Hash) *ExecutionPayloadV1 {
	t.Helper()
	nonces := append([]uint64(nil), c.nonces[head]...)
	pending := map[types.Address][]*transaction.Transaction{}
	count := c.rnd.Intn(12)
	for i := 0; i < count; i++ {
		k := c.rnd.Intn(len(c.keys))
		from := crypto.PubkeyToAddress(c.keys[k].PublicKey)
		to, value, data := types.Address{}, uint256.NewInt(0), []byte(nil)
		salt := byte(c.rnd.Intn(trieTestSalts))
		kind := c.rnd.Intn(8)
		if c.keep && kind == 3 {
			kind = 4
		}
		switch kind {
		case 0: // a new or old account
			to, value = types.BytesToAddress(crypto.Keccak256([]byte{byte(c.rnd.Intn(400)), byte(c.rnd.Intn(2))})[12:]), uint256.NewInt(5)
		case 1, 2:
			to, data = c.factory, types.BytesToHash([]byte{salt}).Bytes()
		case 3: // SELFDESTRUCT, or nothing if the contract isn't there
			to = c.contract(salt)
		default:
			var word [64]byte
			word[31] = byte(c.rnd.Intn(40))
			if c.rnd.Intn(3) > 0 {
				word[63] = byte(1 + c.rnd.Intn(200))
			}
			to, data = c.contract(salt), word[:]
		}
		tx, err := transaction.SignTx(transaction.NewTransaction(nonces[k], from, &to, value, 300_000, uint256.NewInt(2_000_000_000), data),
			transaction.NewLondonSigner(c.cfg.ChainID), c.keys[k])
		require.NoError(t, err)
		nonces[k]++
		pending[from] = append(pending[from], tx)
	}
	c.pool.pending = pending
	c.time += 12
	payload := c.fetch(t, c.start(t, head, c.time, byte(c.rnd.Intn(256))))
	c.validate(t, payload)
	require.Len(t, payload.Transactions, count)
	c.nonces[payload.BlockHash] = nonces
	return payload
}

func (c *trieChain) validate(t *testing.T, payload *ExecutionPayloadV1) {
	t.Helper()
	status, err := c.engine.NewPayloadV1(context.Background(), payload)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, status.Status, statusString(status))
	require.Equal(t, c.repairs, c.adapter.trieRepairs.Load(), "an incremental root was wrong")
}

func (c *trieChain) adopt(t *testing.T, head types.Hash) {
	t.Helper()
	resp, err := c.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: head}, nil)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
	require.Equal(t, head, c.adapter.CurrentHeadHash())
	require.Equal(t, c.repairs, c.adapter.trieRepairs.Load(), "an incremental root was wrong")
}

func trieRows(t *testing.T, tx kv.Tx) []string {
	t.Helper()
	var rows []string
	for _, table := range []string{kv.HashedAccounts, kv.HashedStorage, kv.TrieOfAccounts, kv.TrieOfStorage} {
		require.NoError(t, tx.ForEach(table, nil, func(k, v []byte) error {
			rows = append(rows, fmt.Sprintf("%s %x %x", table, k, v))
			return nil
		}))
	}
	return rows
}

// check compares the root and the tables with a whole rebuild and reports
// whether the tables are known to be complete at the head.
func (c *trieChain) check(t *testing.T) (complete bool, diff string) {
	t.Helper()
	tx, err := c.api.db.BeginRw(context.Background())
	require.NoError(t, err)
	defer tx.Rollback()
	root := c.adapter.HeaderByHash(c.adapter.CurrentHeadHash()).Root
	complete, err = ethel.TrieTablesAt(tx, root)
	require.NoError(t, err)
	kept := trieRows(t, tx)
	rebuilt, err := ethel.RebuildTrieTables(tx)
	require.NoError(t, err)
	require.Equal(t, root, rebuilt)
	plain, err := ethel.VerifyStateRoot(tx)
	require.NoError(t, err)
	require.Equal(t, root, plain)
	if want := trieRows(t, tx); complete && fmt.Sprint(kept) != fmt.Sprint(want) {
		in := map[string]bool{}
		for _, r := range want {
			in[r] = true
		}
		for _, r := range kept {
			if !in[r] {
				diff += "\nextra   " + r
			}
			delete(in, r)
		}
		for r := range in {
			diff += "\nmissing " + r
		}
	}
	return complete, diff
}

// After every block the root and both trie tables equal a whole rebuild, over
// random blocks with siblings and reorgs, slots set and emptied, contracts
// destroyed and created again.
func TestIncrementalTrieTablesEqualRebuild(t *testing.T) {
	for seed := int64(1); seed <= 6; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			c := newTrieChain(t, seed)
			head, complete, reorgs := c.adapter.CurrentHeadHash(), 0, 0
			for i := 0; i < 60; i++ {
				next := c.block(t, head).BlockHash
				other := types.Hash{}
				if c.rnd.Intn(4) == 0 {
					other = c.block(t, head).BlockHash
					if c.rnd.Intn(2) == 0 {
						other = c.block(t, other).BlockHash // its parent is staged
					}
				}
				c.adopt(t, next)
				head = next
				ok, diff := c.check(t)
				require.Empty(t, diff, "block %d", i)
				if ok {
					complete++
				}
				if other != (types.Hash{}) {
					c.adopt(t, other)
					head = other
					reorgs++
					_, diff = c.check(t)
					require.Empty(t, diff, "block %d after a reorg", i)
				}
			}
			t.Logf("tables complete after %d of 60 blocks, %d reorgs", complete, reorgs)
			require.Greater(t, complete, 40)
			require.Greater(t, reorgs, 5)
		})
	}
}

// spoil changes one hash in a row of the account trie.
func (c *trieChain) spoil(t *testing.T) {
	t.Helper()
	require.NoError(t, c.api.db.Update(context.Background(), func(tx kv.RwTx) error {
		key, row := []byte(nil), []byte(nil)
		if err := tx.ForEach(kv.TrieOfAccounts, nil, func(k, v []byte) error {
			if key == nil && len(k) == 1 {
				key, row = append([]byte(nil), k...), append([]byte(nil), v...)
			}
			return nil
		}); err != nil {
			return err
		}
		require.NotEmpty(t, row)
		row[len(row)-1] ^= 1
		return tx.Put(kv.TrieOfAccounts, key, row)
	}))
}

// A wrong row in the trie tables is found by the comparison with a rebuild. A
// valid block that meets it is still accepted, and the tables are written anew.
func TestWrongTrieRowDoesNotRejectAValidBlock(t *testing.T) {
	good, bad := newTrieChain(t, 7), newTrieChain(t, 7)
	head := good.genesis
	require.Equal(t, head, bad.genesis)
	for i := 0; i < 12; i++ {
		payload := good.block(t, head)
		if i == 4 {
			bad.spoil(t)
			_, diff := bad.check(t)
			require.NotEmpty(t, diff, "the comparison doesn't see a wrong row")
			bad.repairs = 1 // by the check, which is rolled back
		}
		bad.validate(t, payload)
		head = payload.BlockHash
		good.adopt(t, head)
		if i == 4 {
			bad.repairs++ // by the import, for good
		}
		bad.adopt(t, head)
	}
	complete, diff := bad.check(t)
	require.True(t, complete)
	require.Empty(t, diff)
}

// Tables that are not known to be complete for the parent are not built upon.
func TestUnknownTrieTablesAreRebuilt(t *testing.T) {
	factory := types.Address{0xfa}
	forget := func(tx kv.RwTx) error { return ethel.MarkTrieTables(tx, types.Hash{}) }
	for name, change := range map[string]func(tx kv.RwTx) error{
		"an older data directory": forget,
		"another state's tables":  func(tx kv.RwTx) error { return ethel.MarkTrieTables(tx, types.Hash{1}) },
		"another writer went to another state and back": func(tx kv.RwTx) error {
			row, err := tx.GetOne(modules.Account, factory[:])
			if err != nil {
				return err
			}
			row = append([]byte(nil), row...)
			if err := tx.Delete(modules.Account, factory[:]); err != nil {
				return err
			}
			if _, err := ethel.RebuildTrieTables(tx); err != nil {
				return err
			}
			if err := tx.Put(modules.Account, factory[:], row); err != nil {
				return err
			}
			return ethel.RebuildHashedState(tx)
		},
		"cleared tables": func(tx kv.RwTx) error {
			if err := tx.ClearBucket(kv.TrieOfAccounts); err != nil {
				return err
			}
			return tx.ClearBucket(kv.TrieOfStorage)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTrieChain(t, 3)
			head := c.genesis
			for i := 0; i < 10; i++ {
				if i == 5 {
					require.NoError(t, c.api.db.Update(context.Background(), change))
					if name != "cleared tables" {
						c.spoil(t) // must not be read
						complete, err := false, error(nil)
						require.NoError(t, c.api.db.View(context.Background(), func(tx kv.Tx) error {
							complete, err = ethel.TrieTablesAt(tx, c.adapter.HeaderByHash(head).Root)
							return err
						}))
						require.False(t, complete)
					}
				}
				head = c.block(t, head).BlockHash
				c.adopt(t, head)
			}
			complete, diff := c.check(t)
			require.True(t, complete)
			require.Empty(t, diff)
		})
	}
}

// A block imported with the hashed state as the only state leaves the plain
// tables behind, so nothing may be known about the trie tables afterwards.
func TestHashedImportForgetsTrieTables(t *testing.T) {
	c := newTrieChain(t, 5)
	head := c.block(t, c.genesis).BlockHash
	c.adopt(t, head)
	blk, err := executionPayloadV1ToBlock(c.block(t, head))
	require.NoError(t, err)
	known := func() (known bool) {
		require.NoError(t, c.api.db.View(context.Background(), func(tx kv.Tx) (err error) {
			known, err = ethel.TrieTablesAt(tx, c.adapter.HeaderByHash(head).Root)
			return err
		}))
		return known
	}
	require.True(t, known())
	hashed := NewEngineStateAdapter(c.api.db, nil, c.cfg, &apiTestEngine{}).WithHashedCanonical(true)
	valid, _, err := hashed.ExecutePayload(blk.(*block.Block))
	require.NoError(t, err)
	require.True(t, valid)
	require.False(t, known())
	require.NoError(t, c.api.db.View(context.Background(), func(tx kv.Tx) error {
		v, err := tx.GetOne(kv.DatabaseInfo, []byte("ethel-trie-tables-root"))
		require.Empty(t, v)
		return err
	}))
}
