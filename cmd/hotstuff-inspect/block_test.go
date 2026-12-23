package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// blockDir makes a stopped node's datadir, changed by each edit.
func blockDir(t *testing.T, edits ...func(kv.RwTx) error) string {
	t.Helper()
	dir := t.TempDir()
	db, err := mdbx.NewMDBX(log.New()).Path(filepath.Join(dir, "chaindata")).MapSize(64 * datasize.MB).GrowthStep(4 * datasize.MB).
		WithTableCfg(func(kv.TableCfg) kv.TableCfg { return modules.N42TableCfg }).Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, edit := range edits {
		if err := db.Update(context.Background(), edit); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func testBlock(number uint64, tag byte, txs int) *block.Block {
	to := types.Address{tag}
	list := make([]*transaction.Transaction, txs)
	for i := range list {
		list[i] = transaction.NewTx(&transaction.LegacyTx{Nonce: uint64(i), To: &to, Value: uint256.NewInt(1), Gas: 21000,
			GasPrice: uint256.NewInt(1), V: uint256.NewInt(27), R: uint256.NewInt(1), S: uint256.NewInt(1), From: &types.Address{1}})
	}
	h := &block.Header{Number: uint256.NewInt(number), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(1), TxHash: block.TxRoot(list), Extra: []byte{tag}}
	return block.NewBlock(h, list).(*block.Block)
}

func TestLookForBlock(t *testing.T) {
	modules.N42Init()
	a, b := testBlock(7, 0xa, 3), testBlock(7, 0xb, 0) // siblings
	write := func(tx kv.RwTx) error {
		if err := rawdb.WriteBlock(tx, a); err != nil {
			return err
		}
		if err := rawdb.WriteBlock(tx, b); err != nil {
			return err
		}
		return rawdb.WriteCanonicalHash(tx, b.Hash(), 7)
	}
	key := modules.HeaderKey(7, a.Hash())
	del := func(table string, k []byte) func(kv.RwTx) error {
		return func(tx kv.RwTx) error { return tx.Delete(table, k) }
	}
	txKey := func(tx kv.RwTx, i uint64) []byte { // slot 0 is the system's
		row, err := tx.GetOne(modules.BlockBody, key)
		if err != nil {
			t.Fatal(err)
		}
		return modules.EncodeBlockNumber(new(uint256.Int).SetBytes(row[:8]).Uint64() + i)
	}
	dropLastTx := func(tx kv.RwTx) error { return tx.Delete(modules.BlockTx, txKey(tx, 3)) }
	swapLastTx := func(tx kv.RwTx) error {
		first, err := tx.GetOne(modules.BlockTx, txKey(tx, 1))
		if err != nil {
			return err
		}
		return tx.Put(modules.BlockTx, txKey(tx, 3), bytes.Clone(first))
	}
	full, noIndex := a.Hash().Hex(), del(modules.HeaderNumber, a.Hash().Bytes())
	for _, c := range []struct {
		name, hash string
		edits      []func(kv.RwTx) error
		code       int
		want       string
	}{
		{"sibling", full, []func(kv.RwTx) error{write}, 0, "BLOCK FOUND number=7 txs=3 canonical=no"},
		{"canonical, no prefix", strings.TrimPrefix(b.Hash().Hex(), "0x"), []func(kv.RwTx) error{write}, 0, "BLOCK FOUND number=7 txs=0 canonical=yes"},
		{"not in the index", full, []func(kv.RwTx) error{write, noIndex}, 0, "BLOCK FOUND number=7 txs=3"},
		{"body only", full, []func(kv.RwTx) error{write, noIndex, del(modules.Headers, key)}, 3, "BLOCK INCOMPLETE number=7"},
		{"header only", full, []func(kv.RwTx) error{write, del(modules.BlockBody, key)}, 3, "BLOCK INCOMPLETE number=7"},
		{"never written", types.Hash{1}.Hex(), []func(kv.RwTx) error{write}, 3, "BLOCK NOT HERE: this datadir cannot give it back"},
		{"a transaction is missing", full, []func(kv.RwTx) error{write, dropLastTx}, 3, "BLOCK INCOMPLETE number=7"},
		{"another transaction", full, []func(kv.RwTx) error{write, swapLastTx}, 1, ""},
		{"header of another block", full, []func(kv.RwTx) error{write, func(tx kv.RwTx) error {
			other, err := tx.GetOne(modules.Headers, modules.HeaderKey(7, b.Hash()))
			if err != nil {
				return err
			}
			return tx.Put(modules.Headers, key, bytes.Clone(other))
		}}, 1, ""},
		{"short hash", full[:12], nil, 2, ""},
	} {
		var out, errOut bytes.Buffer
		code := lookForBlock(&out, &errOut, t.TempDir(), c.hash, []string{blockDir(t, c.edits...)})
		if code != c.code || !strings.Contains(out.String(), c.want) || (c.want == "") != (out.Len() == 0) {
			t.Errorf("%s: exit %d, %q, errors %q", c.name, code, out.String(), errOut.String())
		}
	}
}

// Every datadir that gave no answer makes the exit status say so, and nothing
// is written.
func TestLookForBlockRefusesALiveNode(t *testing.T) {
	modules.N42Init()
	a := testBlock(7, 0xa, 1)
	live := blockDir(t, func(tx kv.RwTx) error { return rawdb.WriteBlock(tx, a) })
	file := filepath.Join(live, "chaindata", "mdbx.dat")
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := lookForBlock(&out, &errOut, t.TempDir(), a.Hash().Hex(), []string{live}); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
		t.Fatal("the database file changed", err)
	}
	proc := t.TempDir()
	fakeProc(t, proc, "100", "n42\x00--data.dir\x00"+live+"\x00")
	out.Reset()
	if code := lookForBlock(&out, &errOut, proc, a.Hash().Hex(), []string{live, t.TempDir()}); code != 1 || out.Len() != 0 {
		t.Fatalf("exit %d, %q", code, out.String())
	}
	if !strings.Contains(errOut.String(), "process 100 is alive") || !strings.Contains(errOut.String(), "NOT READ") {
		t.Fatal(errOut.String())
	}
}
