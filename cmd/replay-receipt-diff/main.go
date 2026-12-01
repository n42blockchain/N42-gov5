// Command replay-receipt-diff compares, per transaction, the receipts of a
// replay-v2 profile-1 source chain with the replayed target chain. It is
// read-only (both databases are opened Readonly+Accede).
//
// Compared (fields the profile-1 rules should not change):
//   - status (a pre-Byzantium post-state receipt counts as success)
//   - number of logs, and each log's address, topics and data, after
//     removing EIP-7708 transfer logs emitted by the 0xff..fe system address
//
// Reported separately, expected to differ: gasUsed / cumulativeGasUsed and
// the number of EIP-7708 system logs.
//
// Where the source has no stored receipts (observed from about block 11-12M),
// only a block-level check is possible: the target receipts, with system logs
// removed, are hashed in the native encoding and compared to the source
// header ReceiptHash.
//
// Block mapping: the replay applies every source transaction in order, so
// source transaction ordinal k is target transaction ordinal k+P, where P is
// the number of prelude transactions. P is found from the first source
// transaction hash. Block tx counts are read from block-body metadata only.
//
// Usage:
//
//	replay-receipt-diff -src <srcchaindata> -dst <dstchaindata> [-from N] [-to N] [-workers 14]
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules/rawdb"
)

var sysAddr = types.HexToAddress("0xfffffffffffffffffffffffffffffffffffffffe")

func open(p string) kv.RwDB {
	db, err := mdbx.NewMDBX(log.New()).Path(p).Readonly().Accede().Open(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "open", p, err)
		os.Exit(1)
	}
	return db
}

type flip struct {
	Src, Dst uint64
	Idx      int
	Tx       types.Hash
}

type stats struct {
	mu                            sync.Mutex
	blocks, noSrcRcpt             int64
	txs, sysLogTxs                int64
	okToFail, failToOk            []flip
	nOkToFail, nFailToOk          int64
	logDiff                       []flip
	nLogDiff                      int64
	gasDiff                       int64
	firstOkToFail, firstFail      uint64
	firstLogDiff, firstGas        uint64
	hashOnlyBlocks, hashOnlyMatch int64
	hashOnlyMismatch              []uint64
	firstHashOnlyMismatch         uint64
}

func minNZ(a *uint64, v uint64) {
	if *a == 0 || v < *a {
		*a = v
	}
}

func strip(ls []*block.Log) []*block.Log {
	var o []*block.Log
	for _, l := range ls {
		if l.Address != sysAddr {
			o = append(o, l)
		}
	}
	return o
}

func logsEq(a, b []*block.Log) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Address != b[i].Address || !bytes.Equal(a[i].Data, b[i].Data) || len(a[i].Topics) != len(b[i].Topics) {
			return false
		}
		for j := range a[i].Topics {
			if a[i].Topics[j] != b[i].Topics[j] {
				return false
			}
		}
	}
	return true
}

func counts(db kv.RwDB, from, to uint64, workers int) []uint32 {
	out := make([]uint32, to-from+1)
	var wg sync.WaitGroup
	chunk := (to - from + 1 + uint64(workers) - 1) / uint64(workers)
	for w := 0; w < workers; w++ {
		lo := from + uint64(w)*chunk
		hi := lo + chunk - 1
		if hi > to {
			hi = to
		}
		if lo > hi {
			break
		}
		wg.Add(1)
		go func(lo, hi uint64) {
			defer wg.Done()
			tx, err := db.BeginRo(context.Background())
			if err != nil {
				panic(err)
			}
			defer tx.Rollback()
			for n := lo; n <= hi; n++ {
				_, _, amt, err := rawdb.ReadBodyByNumber(tx, n)
				if err == nil {
					out[n-from] = amt
				}
			}
		}(lo, hi)
	}
	wg.Wait()
	return out
}

func prefix(c []uint32) []uint64 {
	p := make([]uint64, len(c)+1)
	for i, v := range c {
		p[i+1] = p[i] + uint64(v)
	}
	return p // p[n] = txs in blocks [0, n)
}

func main() {
	srcP := flag.String("src", "", "source chaindata dir")
	dstP := flag.String("dst", "", "target chaindata dir (a writable reflink copy if the original dir is read-only)")
	from := flag.Uint64("from", 1, "first source block")
	to := flag.Uint64("to", 0, "last source block (0 = source head)")
	workers := flag.Int("workers", 14, "parallel workers (keep <= 16)")
	flag.Parse()
	if *workers > 16 {
		*workers = 16
	}
	src, dst := open(*srcP), open(*dstP)
	stx, _ := src.BeginRo(context.Background())
	dtx, _ := dst.BeginRo(context.Background())
	if *to == 0 {
		if n := rawdb.ReadHeaderNumber(stx, rawdb.ReadHeadBlockHash(stx)); n != nil {
			*to = *n
		}
	}
	dHead := uint64(0)
	if n := rawdb.ReadHeaderNumber(dtx, rawdb.ReadHeadBlockHash(dtx)); n != nil {
		dHead = *n
	}
	fmt.Printf("source blocks %d..%d, target head %d\n", *from, *to, dHead)

	// Pass 1: per-block tx counts from body metadata, both chains.
	sc := counts(src, 0, *to, *workers)
	dc := counts(dst, 0, dHead, *workers)
	sp, dp := prefix(sc), prefix(dc)

	// P: prelude tx count, from the first source transaction hash.
	var s0 uint64
	for n := range sc {
		if sc[n] > 0 {
			s0 = uint64(n)
			break
		}
	}
	h, _ := rawdb.ReadCanonicalHash(stx, s0)
	sb := rawdb.ReadBlock(stx, h, s0)
	h0 := sb.Transactions()[0].Hash()
	var P uint64
	found := false
	for m := uint64(1); m <= dHead && !found; m++ {
		if dc[m] == 0 {
			continue
		}
		dh, _ := rawdb.ReadCanonicalHash(dtx, m)
		b := rawdb.ReadBlock(dtx, dh, m)
		for j, t := range b.Transactions() {
			if t.Hash() == h0 {
				P = dp[m] + uint64(j) - sp[s0]
				found = true
				break
			}
		}
	}
	if !found {
		fmt.Println("first source tx not found in target")
		os.Exit(2)
	}
	fmt.Printf("prelude tx offset P=%d (src block %d is the first with txs)\n", P, s0)
	stx.Rollback()
	dtx.Rollback()

	st := &stats{}
	var mapErr atomic.Int64
	var wg sync.WaitGroup
	chunk := (*to - *from + 1 + uint64(*workers) - 1) / uint64(*workers)
	for w := 0; w < *workers; w++ {
		lo := *from + uint64(w)*chunk
		hi := lo + chunk - 1
		if hi > *to {
			hi = *to
		}
		if lo > hi {
			break
		}
		wg.Add(1)
		go func(lo, hi uint64) {
			defer wg.Done()
			stx, _ := src.BeginRo(context.Background())
			dtx, _ := dst.BeginRo(context.Background())
			defer stx.Rollback()
			defer dtx.Rollback()
			for n := lo; n <= hi; n++ {
				if sc[n] == 0 {
					continue
				}
				o := sp[n] + P
				m := uint64(sort.Search(len(dp), func(i int) bool { return dp[i] > o })) - 1
				if dp[m] != o || dc[m] != sc[n] {
					mapErr.Add(1)
					continue
				}
				hdrBlock := func() *block.Header {
					hh, _ := rawdb.ReadCanonicalHash(stx, n)
					return rawdb.ReadHeader(stx, hh, n)
				}
				if n == lo || n%5000 == 0 { // spot-check the mapping by tx hash
					a := rawdb.ReadBlock(stx, rawdbHash(stx, n), n)
					b := rawdb.ReadBlock(dtx, rawdbHash(dtx, m), m)
					if a == nil || b == nil || a.Transactions()[0].Hash() != b.Transactions()[0].Hash() {
						mapErr.Add(1)
						continue
					}
				}
				srec := rawdb.ReadRawReceipts(stx, n)
				drec := rawdb.ReadRawReceipts(dtx, m)
				st.mu.Lock()
				st.blocks++
				st.mu.Unlock()
				if len(drec) != int(dc[m]) {
					mapErr.Add(1)
					continue
				}
				if len(srec) == 0 { // block-level check only
					hd := hdrBlock()
					cp := make(block.Receipts, len(drec))
					for i, r := range drec {
						c := *r
						c.Logs = strip(r.Logs)
						cp[i] = &c
					}
					ok := hd != nil && hash.DeriveSha(cp) == hd.ReceiptHash
					st.mu.Lock()
					st.noSrcRcpt++
					st.hashOnlyBlocks++
					if ok {
						st.hashOnlyMatch++
					} else {
						minNZ(&st.firstHashOnlyMismatch, n)
						if len(st.hashOnlyMismatch) < 20 {
							st.hashOnlyMismatch = append(st.hashOnlyMismatch, n)
						}
					}
					st.mu.Unlock()
					continue
				}
				if len(srec) != len(drec) {
					mapErr.Add(1)
					continue
				}
				var txh []types.Hash // loaded lazily, for reports
				txHash := func(i int) types.Hash {
					if txh == nil {
						if b := rawdb.ReadBlock(stx, rawdbHash(stx, n), n); b != nil {
							for _, t := range b.Transactions() {
								txh = append(txh, t.Hash())
							}
						}
					}
					if i < len(txh) {
						return txh[i]
					}
					return types.Hash{}
				}
				for i := range srec {
					s, d := srec[i], drec[i]
					srcOK := s.Status == block.ReceiptStatusSuccessful || len(s.PostState) > 0
					dstOK := d.Status == block.ReceiptStatusSuccessful
					st.mu.Lock()
					st.txs++
					if len(strip(d.Logs)) != len(d.Logs) {
						st.sysLogTxs++
					}
					if srcOK && !dstOK {
						st.nOkToFail++
						minNZ(&st.firstOkToFail, n)
						if len(st.okToFail) < 20 {
							st.okToFail = append(st.okToFail, flip{n, m, i, txHash(i)})
						}
					} else if !srcOK && dstOK {
						st.nFailToOk++
						minNZ(&st.firstFail, n)
						if len(st.failToOk) < 20 {
							st.failToOk = append(st.failToOk, flip{n, m, i, txHash(i)})
						}
					}
					if !logsEq(s.Logs, strip(d.Logs)) {
						st.nLogDiff++
						minNZ(&st.firstLogDiff, n)
						if len(st.logDiff) < 20 {
							st.logDiff = append(st.logDiff, flip{n, m, i, txHash(i)})
						}
					}
					if s.GasUsed != d.GasUsed || s.CumulativeGasUsed != d.CumulativeGasUsed {
						st.gasDiff++
						minNZ(&st.firstGas, n)
					}
					st.mu.Unlock()
				}
			}
		}(lo, hi)
	}
	wg.Wait()
	fmt.Printf("blocks with txs compared: %d (no source receipts, hash-only: %d, hash match after removing 7708 logs: %d, first hash mismatch: %d)\n",
		st.blocks, st.hashOnlyBlocks, st.hashOnlyMatch, st.firstHashOnlyMismatch)
	fmt.Printf("per-tx compared: %d; txs with 7708 system logs (expected): %d\n", st.txs, st.sysLogTxs)
	fmt.Printf("status ok->fail: %d (first src block %d)\nstatus fail->ok: %d (first src block %d)\n", st.nOkToFail, st.firstOkToFail, st.nFailToOk, st.firstFail)
	fmt.Printf("log differences after removing 7708 logs: %d (first src block %d)\n", st.nLogDiff, st.firstLogDiff)
	fmt.Printf("gas / cumulativeGas differences (expected): %d (first src block %d)\n", st.gasDiff, st.firstGas)
	fmt.Printf("mapping errors: %d\n", mapErr.Load())
	pr := func(name string, fl []flip) {
		sort.Slice(fl, func(i, j int) bool { return fl[i].Src < fl[j].Src })
		for _, f := range fl {
			fmt.Printf("%s src=%d dst=%d idx=%d tx=%x\n", name, f.Src, f.Dst, f.Idx, f.Tx)
		}
	}
	pr("OK->FAIL", st.okToFail)
	pr("FAIL->OK", st.failToOk)
	pr("LOGDIFF", st.logDiff)
	fmt.Println("hash-only mismatches (first 20):", st.hashOnlyMismatch)
}

func rawdbHash(tx kv.Getter, n uint64) types.Hash {
	h, _ := rawdb.ReadCanonicalHash(tx, n)
	return h
}
