// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// serialProofChecker holds this run's executed results by block number and
// compares them with what the source chain carries. Under deferred execution
// depth k a header at height n carries the executed result of block
// t(n) = n - k(n), with k(n) resolved per height (the DEPTH_FROM / PREV
// boundary rule of common/block/deferred_lag.go), never through one fixed
// offset. depthAt is that per-height function.
type serialProofChecker struct {
	depthAt func(n uint64) int
	mine    map[uint64]rawdb.ExecutedResult
}

func newSerialProofChecker(depthAt func(uint64) int) *serialProofChecker {
	return &serialProofChecker{depthAt: depthAt, mine: map[uint64]rawdb.ExecutedResult{}}
}

// target is t(n): the block whose result header n carries; ok is false when
// that is genesis (or below), whose result is seeded, not executed.
func (c *serialProofChecker) target(n uint64) (uint64, bool) {
	k := uint64(c.depthAt(n))
	if k == 0 {
		k = 1
	}
	if n <= k {
		return 0, false
	}
	return n - k, true
}

// record stores this run's result of block n.
func (c *serialProofChecker) record(n uint64, r rawdb.ExecutedResult) { c.mine[n] = r }

// trim drops results no later header can still name (heights below n - 16).
func (c *serialProofChecker) trim(n uint64) {
	if n < 32 {
		return
	}
	for t := range c.mine {
		if t < n-16 {
			delete(c.mine, t)
		}
	}
}

// checkHeader compares header n's carried result (hdr) with this run's
// result of t(n). It returns the target and a description of the first
// difference ("" when equal).
func (c *serialProofChecker) checkHeader(n uint64, hdr rawdb.ExecutedResult) (uint64, string) {
	t, ok := c.target(n)
	if !ok {
		return 0, ""
	}
	want, have := c.mine[t]
	if !have {
		return t, fmt.Sprintf("header %d names block %d but this run has no result for it", n, t)
	}
	return t, diffExecuted(fmt.Sprintf("header %d vs serial result of block %d", n, t), hdr, want)
}

// diffExecuted names the first field that differs, "" when equal.
func diffExecuted(what string, theirs, mine rawdb.ExecutedResult) string {
	switch {
	case theirs.Root != mine.Root:
		return fmt.Sprintf("%s: state root %x != serial %x", what, theirs.Root, mine.Root)
	case theirs.ReceiptHash != mine.ReceiptHash:
		return fmt.Sprintf("%s: receipts root %x != serial %x", what, theirs.ReceiptHash, mine.ReceiptHash)
	case theirs.GasUsed != mine.GasUsed:
		return fmt.Sprintf("%s: gas used %d != serial %d", what, theirs.GasUsed, mine.GasUsed)
	case theirs.Bloom != mine.Bloom:
		return fmt.Sprintf("%s: bloom differs", what)
	}
	return ""
}

// diffRows compares two row sets ("key=value" strings) of one table and
// block; it returns "" when equal, else the first differing row.
func diffRows(what string, theirs, mine []string) string {
	a := append([]string(nil), theirs...)
	b := append([]string(nil), mine...)
	sort.Strings(a)
	sort.Strings(b)
	if len(a) != len(b) {
		return fmt.Sprintf("%s: %d rows vs serial %d rows", what, len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			return fmt.Sprintf("%s: row %.80s != serial %.80s", what, a[i], b[i])
		}
	}
	return ""
}

// serialProofInject names a fault the comparison must catch (the negative
// control): kind is root, receipts, gas, bloom (tamper the expected header
// result at block n), srcexec (tamper the source's stored result of n) or
// row (drop one expected changeset row of n).
type serialProofInject struct {
	kind string
	n    uint64
}

func parseSerialProofInject(s string) (serialProofInject, error) {
	if s == "" {
		return serialProofInject{}, nil
	}
	var n uint64
	idx := bytes.IndexByte([]byte(s), ':')
	if idx < 0 {
		return serialProofInject{}, fmt.Errorf("inject %q: want kind:block", s)
	}
	kind := s[:idx]
	if _, err := fmt.Sscanf(s[idx+1:], "%d", &n); err != nil {
		return serialProofInject{}, fmt.Errorf("inject %q: %w", s, err)
	}
	switch kind {
	case "root", "receipts", "gas", "bloom", "srcexec", "row", "page":
	default:
		return serialProofInject{}, fmt.Errorf("inject kind %q unknown", kind)
	}
	return serialProofInject{kind: kind, n: n}, nil
}

// covered refuses a control that no comparison of the run would see.
func (j serialProofInject) covered(from, to uint64, rowsOn bool) error {
	switch {
	case j.kind == "":
		return nil
	case j.n < from || j.n > to:
		return fmt.Errorf("inject %s:%d is outside the range %d..%d", j.kind, j.n, from, to)
	case !rowsOn && (j.kind == "row" || j.kind == "page"):
		return fmt.Errorf("inject %s needs --proof.rows", j.kind)
	}
	return nil
}

// applyResult tampers r when the injection is aimed at (field, n).
func (j serialProofInject) applyResult(field string, n uint64, r rawdb.ExecutedResult) rawdb.ExecutedResult {
	if j.kind == "" || j.n != n {
		return r
	}
	switch {
	case field == "header" && j.kind == "root":
		r.Root[31] ^= 1
	case field == "header" && j.kind == "receipts":
		r.ReceiptHash[31] ^= 1
	case field == "header" && j.kind == "gas":
		r.GasUsed++
	case field == "header" && j.kind == "bloom":
		r.Bloom[0] ^= 1
	case field == "srcexec" && j.kind == "srcexec":
		r.Root[0] ^= 1
	}
	return r
}

// throwawayMark is the file that lets page:N delete a row of the source.
const throwawayMark = "THROWAWAY-COPY"

// removeSourcePage is the control page:N: it really deletes the first page of
// packed account changes of block n from the source, which must be a copy
// that carries throwawayMark.
func removeSourcePage(ctx context.Context, srcDir string, n uint64) error {
	if _, err := os.Stat(filepath.Join(srcDir, throwawayMark)); err != nil {
		return fmt.Errorf("page:%d deletes a row of the source: create %s in %s if it is a throwaway copy", n, throwawayMark, srcDir)
	}
	// The mark speaks for srcDir only: chaindata must be its own, no link to
	// another store and no file shared with one.
	dir := filepath.Join(srcDir, "chaindata")
	if fi, err := os.Lstat(dir); err != nil {
		return err
	} else if !fi.IsDir() {
		return fmt.Errorf("page:%d: %s is no directory of its own", n, dir)
	}
	fi, err := os.Lstat(filepath.Join(dir, "mdbx.dat"))
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !fi.Mode().IsRegular() || !ok || st.Nlink != 1 {
		return fmt.Errorf("page:%d: %s/mdbx.dat is a link or has more than one name", n, dir)
	}
	db, err := mdbx.NewMDBX(log2.New()).Path(dir).Label(kv.ChainDB).
		PageSize(4096).MapSize(4 * datasize.TB).Accede().Open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	return db.Update(ctx, func(tx kv.RwTx) error { return deletePage(tx, n) })
}

func deletePage(tx kv.RwTx, n uint64) error {
	c, err := tx.RwCursor(modules.AccountChangePacks)
	if err != nil {
		return err
	}
	defer c.Close()
	bn := modules.EncodeBlockNumber(n)
	k, _, err := c.Seek(bn)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(k, bn) {
		return fmt.Errorf("the source has no page of account changes for block %d", n)
	}
	return c.DeleteCurrent()
}

// txRootKinds counts the replayed blocks with transactions by the kind of
// transactions root in their header, computed here from their bodies.
type txRootKinds struct{ frameTree, ethereum, native, blake3 uint64 }

func (k *txRootKinds) add(blk *block.Block) error {
	body, ok := blk.Body().(*block.Body)
	if !ok || len(body.Txs) == 0 {
		return nil
	}
	h, got := blk.Header().(*block.Header), blk.TxHash()
	if len(body.FrameHashes) > 0 && got == block.FrameTxRoot(body.FrameHashes) {
		k.frameTree++
		return nil
	}
	switch got {
	case hash.DeriveShaErigon(transaction.EthTransactions(body.Txs)):
		k.ethereum++
	case block.TxRoot(body.Txs):
		k.native++
	case block.TxRootAt(body.Txs, h.Time):
		k.blake3++
	default:
		return fmt.Errorf("the header's transactions root %x is no known kind of root of its body", got[:8])
	}
	return nil
}

func (k *txRootKinds) label() string {
	kind := "no block with transactions"
	for _, c := range []struct {
		n    uint64
		name string
	}{{k.frameTree, "frame tree"}, {k.ethereum, "Ethereum"}, {k.native, "native"}, {k.blake3, "BLAKE3"}} {
		switch {
		case c.n == 0:
		case c.n == k.frameTree+k.ethereum+k.native+k.blake3:
			kind = c.name
		default:
			kind = "MIXED"
		}
	}
	return fmt.Sprintf("TXROOT kind: %s (blocks with transactions: %d frame tree, %d Ethereum, %d native, %d BLAKE3)", kind, k.frameTree, k.ethereum, k.native, k.blake3)
}

// missingRows tells that the source holds fewer changes of a block than its
// execution makes: they are gone or were never recorded.
func missingRows(what string, n uint64, src, mine []string) error {
	if len(src) < len(mine) {
		return fmt.Errorf("INCOMPLETE: the source holds %d of the %d %s changes of block %d, the others are gone or were never recorded", len(src), len(mine), what, n)
	}
	return nil
}

// proofComplete reports a check that ran on fewer blocks than it announces.
// A check that finds nothing to compare must not look like one that passed.
func proofComplete(blocks, headerTargets, headers, results, rows uint64, rowsOn bool) error {
	switch {
	case blocks == 0:
		return fmt.Errorf("INCOMPLETE: no block was replayed")
	case headers != headerTargets:
		return fmt.Errorf("INCOMPLETE: %d of %d headers with an earlier block's result were checked", headers, headerTargets)
	case blocks > 64 && headers == 0:
		return fmt.Errorf("INCOMPLETE: no header of %d blocks names an earlier block's result", blocks)
	case results != blocks:
		return fmt.Errorf("INCOMPLETE: the source's stored result was checked for %d of %d blocks", results, blocks)
	case rowsOn && rows != blocks:
		return fmt.Errorf("INCOMPLETE: the state rows were checked for %d of %d blocks", rows, blocks)
	}
	return nil
}
