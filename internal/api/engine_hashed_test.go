package api

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/ethdb/bitmapdb"
)

// newHashedChain is newTrieChain with the state in the hashed tables only.
func newHashedChain(t *testing.T, seed int64) *trieChain {
	t.Helper()
	c := newTrieChain(t, seed)
	require.NoError(t, ethel.CheckStateTables(c.api.db, true))
	c.adapter.WithHashedCanonical(true).allowPreCancun = true // these chains are older
	return c
}

func (c *trieChain) rows(t *testing.T, tables ...string) (rows []string) {
	t.Helper()
	require.NoError(t, c.api.db.View(context.Background(), func(tx kv.Tx) error {
		for _, table := range tables {
			if err := tx.ForEach(table, nil, func(k, v []byte) error {
				if table == modules.AccountsHistory || table == modules.StorageHistory { // one set has several encodings
					m, err := bitmapdb.Get64(tx, table, k[:len(k)-8], 0, math.MaxUint64)
					if err != nil {
						return err
					}
					v = []byte(m.String())
				}
				rows = append(rows, fmt.Sprintf("%s %x %x", table, k, v))
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	}))
	return rows
}

// A node on hashed state alone and one on plain state build blocks in turn and
// judge and adopt each other's, over siblings, staged parents and reorgs, and hold the same
// state, changes and history index after each.
func TestEngineOnHashedStateEqualsPlain(t *testing.T) {
	for seed := int64(1); seed <= 4; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			plain, hashed := newTrieChain(t, seed), newHashedChain(t, seed)
			plain.keep, hashed.keep = true, true
			hashed.nonces = plain.nonces
			turn := 0
			block := func(head types.Hash) types.Hash { // one builds, the other judges
				maker, other := plain, hashed
				if turn++; turn%2 == 0 {
					maker, other = hashed, plain
				}
				maker.time = max(plain.time, hashed.time)
				payload := maker.block(t, head)
				other.time = maker.time
				other.validate(t, payload)
				return payload.BlockHash
			}
			adopt := func(head types.Hash) {
				plain.adopt(t, head)
				hashed.adopt(t, head)
				for _, table := range []string{kv.HashedAccounts, kv.HashedStorage, modules.AccountChangeSet, modules.StorageChangeSet, modules.AccountsHistory, modules.StorageHistory} {
					require.Equal(t, plain.rows(t, table), hashed.rows(t, table), table)
				}
				require.Empty(t, hashed.rows(t, modules.Account, modules.Storage))
			}
			head, reorgs, choose := plain.genesis, 0, rand.New(rand.NewSource(seed))
			for i := 0; i < 50; i++ {
				next, other := block(head), types.Hash{}
				if choose.Intn(4) == 0 {
					other = block(head)
					for n := choose.Intn(3); n > 0; n-- {
						other = block(other) // its parent is staged
					}
				}
				adopt(next)
				head = next
				if other != (types.Hash{}) {
					adopt(other)
					head = other
					reorgs++
				}
			}
			require.Greater(t, reorgs, 5)
		})
	}
}

// Before Cancun a block may destroy a contract with old storage, which its
// recorded changes don't hold in hashed mode. Going back over it is refused and
// leaves the state as it was; the block itself and those on it are fine.
func TestHashedStateRefusesToUnwindDestroyedStorage(t *testing.T) {
	plain, hashed := newTrieChain(t, 1), newHashedChain(t, 1)
	for _, c := range []*trieChain{plain, hashed} {
		require.Empty(t, c.run(t, "cs d s", true))
	}
	head := hashed.adapter.CurrentHeadHash() // the block that destroys
	require.Equal(t, plain.adapter.CurrentHeadHash(), head)
	parent := hashed.adapter.HeaderByHash(head).ParentHash
	plain.pool.pending = nil
	sibling := plain.fetch(t, plain.start(t, parent, plain.time, 2))
	plain.validate(t, sibling)

	tables := []string{kv.HashedAccounts, kv.HashedStorage, kv.TrieOfAccounts, kv.TrieOfStorage, modules.StorageChangeSet, modules.StorageHistory}
	before := hashed.rows(t, tables...)
	_, err := hashed.engine.NewPayloadV1(context.Background(), sibling)
	require.ErrorContains(t, err, "can't go back from block 2")
	require.ErrorContains(t, hashed.adapter.reorgCanonicalTo(parent), "can't go back from block 2")
	require.Equal(t, before, hashed.rows(t, tables...))
	require.Equal(t, head, hashed.adapter.CurrentHeadHash())
}

// The Engine API on hashed state gives no verdict on a block before Cancun, and
// builds none.
func TestHashedStateServesNoPayloadBeforeCancun(t *testing.T) {
	plain, c := newTrieChain(t, 2), newHashedChain(t, 2)
	payload := plain.block(t, plain.genesis)
	c.adapter.allowPreCancun = false
	_, err := c.engine.NewPayloadV1(context.Background(), payload)
	require.ErrorContains(t, err, "from Cancun on only")
	require.False(t, c.api.engineOverlay.blockValidated(payload.BlockHash))
	resp, err := c.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: c.genesis}, &PayloadAttributesV1{Timestamp: 9999})
	require.NoError(t, err)
	require.Nil(t, resp.PayloadID)

	cfg := *c.cfg
	cfg.ShanghaiTime, cfg.CancunTime = new(big.Int), new(big.Int)
	require.NoError(t, c.adapter.refusePreCancun(&block.Header{Number: uint256.NewInt(1), Time: 12}, &cfg))
	c.adapter.allowPreCancun = true
	c.validate(t, payload) // nothing was noted against it
}

// However long nothing is finalized, a branch is followed, and the state goes
// back no further than to where it parts. Only below the finalized block is
// there a limit.
func TestHashedStateRewindLimit(t *testing.T) {
	maker, c := newTrieChain(t, 3), newHashedChain(t, 3) // building on a block makes it the head
	maker.keep = true
	next := func(parent types.Hash) *ExecutionPayloadV1 {
		payload := maker.block(t, parent)
		c.validate(t, payload)
		return payload
	}
	head, deep := c.genesis, next(c.genesis)
	hashes := []types.Hash{head}
	for i := 0; i <= maxHashedRewind; i++ {
		head = next(head).BlockHash
		c.adopt(t, head)
		hashes = append(hashes, head)
	}
	fork := len(hashes) - 3
	branch := next(next(hashes[fork]).BlockHash).BlockHash // its parent is staged
	view, err := c.engine.parentStateOverlay(branch)
	require.NoError(t, err)
	require.EqualValues(t, fork, view.baseBlockNumber)

	c.adopt(t, next(deep.BlockHash).BlockHash) // all blocks but the genesis undone
	c.adopt(t, head)

	_, err = c.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: head, FinalizedBlockHash: hashes[1]}, nil)
	require.NoError(t, err)
	deep.PrevRandao[0]++
	blk, err := executionPayloadV1ToBlock(deep)
	require.NoError(t, err)
	deep.BlockHash = ethCompatibleBlockHash(blk.(*block.Block), c.cfg)
	status, err := c.engine.NewPayloadV1(context.Background(), deep)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusSyncing, status.Status)
}

// A wrong row in the trie tables doesn't make a good block bad: the whole state
// is asked, and the tables are written anew. Blocks that are bad have it asked
// once an hour.
func TestWrongTrieRowOnHashedState(t *testing.T) {
	good, bad := newTrieChain(t, 7), newHashedChain(t, 7)
	good.keep = true
	head := good.genesis
	for i := 0; i < 8; i++ {
		payload := good.block(t, head)
		if i == 4 {
			bad.spoil(t)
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
	require.Zero(t, bad.adapter.wholeStateAgreed.Load())
	payload := good.block(t, head)
	for _, root := range []types.Hash{{1}, {2}} {
		wrong := *payload
		wrong.StateRoot = root
		blk, err := executionPayloadV1ToBlock(&wrong)
		require.NoError(t, err)
		wrong.BlockHash = ethCompatibleBlockHash(blk.(*block.Block), bad.cfg)
		status, err := bad.engine.NewPayloadV1(context.Background(), &wrong)
		require.NoError(t, err)
		require.Equal(t, PayloadStatusInvalid, status.Status)
		require.NotZero(t, bad.adapter.wholeStateAgreed.Load())
		require.False(t, bad.adapter.mayAskWholeState(0))
	}
	bad.validate(t, payload)
}

// A genesis is moved to the hashed tables; a chain on plain state is left alone.
func TestCheckStateTablesMovesGenesisOnly(t *testing.T) {
	c := newTrieChain(t, 1)
	head := c.block(t, c.genesis).BlockHash
	c.adopt(t, head)
	before := c.rows(t, modules.Account, modules.Storage, kv.HashedAccounts)
	require.ErrorContains(t, ethel.CheckStateTables(c.api.db, true), "needs a new directory")
	require.Equal(t, before, c.rows(t, modules.Account, modules.Storage, kv.HashedAccounts))

	h := newHashedChain(t, 1)
	require.NoError(t, ethel.CheckStateTables(h.api.db, true)) // the next start
	require.ErrorIs(t, ethel.CheckStateTables(h.api.db, false), ethel.ErrHashedOnlyState)
}
