package main

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// questionChain writes 40 blocks in which account a changes in every (a+1)-th
// block; chain goes into its results. indexed false leaves the index out, marker is what it claims.
func questionChain(t *testing.T, chain byte, indexed bool, marker uint64, spoil func(n uint64, acct byte, v []byte) []byte) kv.RwDB {
	t.Helper()
	db := memdb.NewTestDB(t)
	agg := state.NewHistoryAggregator()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		for n := uint64(1); n <= 40; n++ {
			if err := rawdb.WriteCanonicalHash(tx, types.Hash{1, byte(n)}, n); err != nil {
				return err
			}
			if err := rawdb.WriteExecutedResult(tx, types.Hash{1, byte(n)}, rawdb.ExecutedResult{Root: types.Hash{chain, byte(n)}}); err != nil {
				return err
			}
			for a := byte(0); a < 7; a++ {
				if n%uint64(a+1) != 0 {
					continue
				}
				addr := make([]byte, 20)
				addr[0], addr[19] = a, 9
				v := binary.BigEndian.AppendUint64([]byte{a}, n)
				if spoil != nil {
					v = spoil(n, a, v)
				}
				if err := tx.Put(modules.AccountChangeSet, modules.EncodeBlockNumber(n), append(append([]byte{}, addr...), v...)); err != nil {
					return err
				}
				agg.AddKey(modules.AccountsHistory, addr, n)
			}
		}
		if indexed {
			if err := agg.Flush(tx); err != nil {
				return err
			}
		}
		return rawdb.WriteHistoryIndexedThrough(tx, marker)
	}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestAskHistory(t *testing.T) {
	good := questionChain(t, 1, true, 40, nil)
	for _, c := range []struct {
		name     string
		src, rep kv.RwDB
		control  string
		want     string
	}{
		{"right", good, questionChain(t, 1, false, 0, nil), "", ""},
		{"one answer changed", good, good, "answer", "1 of 300 answers"},
		{"asked a block later", good, good, "shift", "answers are wrong"},
		{"index missing", questionChain(t, 1, false, 40, nil), good, "", "300 of 300 answers"},
		{"index behind", questionChain(t, 1, true, 39, nil), good, "", "the last loaded block is 40"},
		{"other value in the replay", good, questionChain(t, 1, false, 0, func(n uint64, a byte, v []byte) []byte {
			if a == 0 {
				v[0]++
			}
			return v
		}), "", "answers are wrong"},
		{"another chain", good, questionChain(t, 2, true, 40, nil), "", "in the replay true, equal false"},
		{"unknown control", good, good, "x", "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := askHistory(context.Background(), c.src, c.rep, 1, 40, 300, 7, c.control)
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}
