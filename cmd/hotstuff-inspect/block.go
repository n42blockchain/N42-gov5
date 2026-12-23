package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// foundBlock says which parts of one block a datadir holds. The database is the
// only place a stopped node keeps blocks in: one that was only voted for and
// not yet written was in memory and is gone.
type foundBlock struct {
	number    uint64
	index     bool // hash -> number row
	header    bool // decodes and hashes to the block
	body      bool // body row, and every transaction it names
	txs       int  // without the two system slots
	canonical bool
}

func (f foundBlock) whole() bool   { return f.header && f.body }
func (f foundBlock) nothing() bool { return !f.index && !f.header && !f.body }

func parseBlockHash(s string) (types.Hash, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil || len(b) != types.HashLength {
		return types.Hash{}, fmt.Errorf("%q is not a full block hash (64 hex digits)", s)
	}
	return types.BytesToHash(b), nil
}

// findBlock looks for a block in the index, and, when the index does not name it,
// in the header and body keys themselves. It fails on every read error: "not
// there" must never stand for "could not read".
func findBlock(tx kv.Tx, want types.Hash) (foundBlock, error) {
	var f foundBlock
	row, err := tx.GetOne(modules.HeaderNumber, want[:])
	if err != nil {
		return f, err
	}
	switch len(row) {
	case 8:
		f.index, f.number = true, binary.BigEndian.Uint64(row)
	case 0:
		for _, table := range []string{modules.Headers, modules.BlockBody} {
			number, ok, err := scanForHash(tx, table, want)
			if err != nil {
				return f, err
			}
			if ok {
				f.number = number
				break
			}
		}
	default:
		return f, fmt.Errorf("%s row of %d bytes", modules.HeaderNumber, len(row))
	}

	raw, err := tx.GetOne(modules.Headers, modules.HeaderKey(f.number, want))
	if err != nil {
		return f, err
	}
	var h *block.Header
	if len(raw) > 0 {
		h = rawdb.ReadHeader(tx, want, f.number)
		if h == nil || h.Hash() != want {
			return f, errors.New("the stored header does not give the block's hash")
		}
		f.header = true
	}
	body, err := rawdb.ReadBodyForStorageByKey(tx, modules.BlockBodyKey(f.number, want))
	if err != nil {
		return f, err
	}
	if body != nil {
		if body.TxAmount < 2 {
			return f, fmt.Errorf("body row names %d transaction slots", body.TxAmount)
		}
		f.txs = int(body.TxAmount) - 2
		txs, err := rawdb.CanonicalTransactions(tx, body.BaseTxId+1, body.TxAmount-2)
		if err != nil {
			return f, err
		}
		f.body = len(txs) == f.txs
		if f.body && h != nil && !isTxRoot(txs, h.TxHash) {
			return f, errors.New("the stored transactions do not give the header's transaction root")
		}
	}
	if !f.nothing() {
		canonical, err := rawdb.ReadCanonicalHash(tx, f.number)
		if err != nil {
			return f, err
		}
		f.canonical = canonical == want
	}
	return f, nil
}

// isTxRoot tries every rule a chain can have for the transactions root (see
// block.TxRootAt); this tool does not know the chain's configuration.
func isTxRoot(txs []*transaction.Transaction, root types.Hash) bool {
	n42, eth := transaction.Transactions(txs), transaction.EthTransactions(txs)
	return root == hash.DeriveSha(n42) || root == hash.DeriveShaErigon(eth) ||
		root == hash.Blake3BinaryRoot(n42) || root == hash.Blake3BinaryRoot(eth)
}

// scanForHash walks the keys (number, hash) of a table.
func scanForHash(tx kv.Tx, table string, hash types.Hash) (uint64, bool, error) {
	c, err := tx.Cursor(table)
	if err != nil {
		return 0, false, err
	}
	defer c.Close()
	for k, _, err := c.First(); ; k, _, err = c.Next() {
		if err != nil {
			return 0, false, err
		}
		if k == nil {
			return 0, false, nil
		}
		if len(k) == 8+types.HashLength && types.BytesToHash(k[8:]) == hash {
			return binary.BigEndian.Uint64(k), true, nil
		}
	}
}

func (f foundBlock) String() string {
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	parts := fmt.Sprintf("%s: %s, %s: %s, %s with every transaction: %s",
		modules.HeaderNumber, yes(f.index), modules.Headers, yes(f.header), modules.BlockBody, yes(f.body))
	switch {
	case f.whole():
		return fmt.Sprintf("BLOCK FOUND number=%d txs=%d canonical=%s (%s)", f.number, f.txs, yes(f.canonical), parts)
	case f.nothing():
		return "BLOCK NOT HERE: this datadir cannot give it back. That says nothing about the other members. (" + parts + "; an archive outside chaindata was not read)"
	default:
		return fmt.Sprintf("BLOCK INCOMPLETE number=%d: only a part is here; report it (%s; an archive outside chaindata was not read)", f.number, parts)
	}
}

// lookForBlock prints one line per datadir. It returns 0 when one of them holds
// the whole block, 3 when all were read and none does, 1 when one could not be
// read or its node is alive, and 2 for a wrong hash.
func lookForBlock(out, errOut io.Writer, proc, arg string, dirs []string) int {
	hash, err := parseBlockHash(arg)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 2
	}
	found, failed := false, false
	for _, d := range dirs {
		if pid, alive := findLiveNode(proc, d); alive {
			fmt.Fprintf(errOut, "%s: node process %d is alive; stop it first\n", d, pid)
			failed = true
			continue
		}
		f, err := findBlockIn(d, hash)
		if err != nil {
			fmt.Fprintf(errOut, "%s: NOT READ, no answer: %v\n", d, err)
			failed = true
			continue
		}
		fmt.Fprintf(out, "%s: %s\n", d, f)
		found = found || f.whole()
	}
	switch {
	case failed:
		return 1
	case found:
		return 0
	default:
		return 3
	}
}

func findBlockIn(dir string, hash types.Hash) (f foundBlock, err error) {
	ctx := context.Background()
	db, err := mdbx.NewMDBX(log.New()).Path(resolveDB(dir)).Accede().Readonly().Open(ctx)
	if err != nil {
		return f, fmt.Errorf("open: %w", err)
	}
	defer db.Close()
	err = db.View(ctx, func(tx kv.Tx) (e error) { f, e = findBlock(tx, hash); return e })
	return f, err
}
