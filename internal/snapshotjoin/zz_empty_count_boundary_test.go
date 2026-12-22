package snapshotjoin

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// Boundary cases the branch's fixture leaves out: an account with nonce 0 and
// zero balance but with code is NOT empty (its leaf is not {0}); a nonce-only
// and a balance-only account are not empty either. Also checks the identity
// live == accounts + slots + retained and that a limited export leaves
// Retained at zero.
func TestExportCountsEmptyBoundary(t *testing.T) {
	code := []byte{0x60, 0x00, 0x60, 0x00, 0xf3}
	codeHash := crypto.Keccak256Hash(code)
	codeOnly, nonceOnly, balOnly := types.HexToAddress("0xc0"), types.HexToAddress("0xc1"), types.HexToAddress("0xc2")
	empty, retainedAddr := types.HexToAddress("0xe2"), types.HexToAddress("0xe3")
	mk := func(nonce uint64, bal uint64, ch types.Hash) *account.StateAccount {
		a := account.NewAccount()
		a.Initialised = true
		a.Nonce = nonce
		a.Balance = *uint256.NewInt(bal)
		if ch != (types.Hash{}) {
			a.CodeHash = ch
		}
		return &a
	}
	plain := map[types.Address]*account.StateAccount{
		codeOnly:  mk(0, 0, codeHash),
		nonceOnly: mk(1, 0, types.Hash{}),
		balOnly:   mk(0, 1, types.Hash{}),
		empty:     mk(0, 0, types.Hash{}),
	}
	storage := map[types.Address]map[types.Hash]*uint256.Int{
		codeOnly: {types.HexToHash("0x01"): uint256.NewInt(7)},
	}
	tree := map[types.Address]*account.StateAccount{retainedAddr: mk(0, 0, types.Hash{})}
	for a, v := range plain {
		tree[a] = v
	}

	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })

	for _, limit := range []uint64{0, 100} {
		db := memdb.NewTestDB(t)
		var counts EmptyCounts
		var out bytes.Buffer
		var accounts, slots uint64
		var live uint64
		require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
			if err := tx.Put(modules.Code, codeHash[:], code); err != nil {
				return err
			}
			for addr, a := range plain {
				enc := make([]byte, a.EncodingLengthForStorage())
				a.EncodeForStorage(enc)
				if err := tx.Put(modules.Account, addr[:], enc); err != nil {
					return err
				}
			}
			for addr, s := range storage {
				for slot, v := range s {
					if err := tx.Put(modules.Storage, modules.PlainGenerateCompositeStorageKey(addr[:], slot[:]), v.Bytes()); err != nil {
						return err
					}
				}
			}
			rc := commitment.NewQMDBRootComputer()
			if _, err := rc.ComputeRoot(tree, storage); err != nil {
				return err
			}
			if _, err := rc.FlushTo(tx); err != nil {
				return err
			}
			live = uint64(rc.Tree().LiveCount())
			var err error
			accounts, slots, err = ExportAccountsCounted(tx, rc.Tree(), json.NewEncoder(&out), limit, log.New(), time.Now(), &counts)
			return err
		}))
		require.Equal(t, uint64(4), accounts, "limit %d", limit)
		require.Equal(t, uint64(1), slots, "limit %d", limit)
		require.Equal(t, uint64(1), counts.Accounts, "only 0xe2 is empty (limit %d)", limit)
		require.Equal(t, uint64(0), counts.AccountsWithStorage, "limit %d", limit)
		require.Equal(t, limit == 0, counts.Complete, "only a full export is complete (limit %d)", limit)
		if limit == 0 {
			require.Equal(t, uint64(1), counts.Retained)
			require.Equal(t, live, accounts+slots+counts.Retained)
		} else {
			require.Equal(t, uint64(0), counts.Retained, "coverage (and Retained) only runs with limit 0")
		}
	}
}
