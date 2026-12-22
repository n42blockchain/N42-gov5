package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// exportInfo summarises the optional block export. The match counters say how
// faithful the exported bytes are to the stored chain (see the doc).
type exportInfo struct {
	Blocks               int    `json:"blocks"`
	HeaderFiles          int    `json:"header_files"`
	TotalBytes           uint64 `json:"total_bytes"`
	HeaderHashMatches    int    `json:"header_rlp_hash_equals_pinned_hash"`
	EthTxRootMatches     int    `json:"eth_tx_root_equals_header_tx_hash"`
	BlocksWithWithdrawal int    `json:"blocks_with_withdrawals_root"`
}

// exportBlocks writes <n>.rlp (eth-form block) and <n+1>.header.rlp for every
// entry, then SHA256SUMS. Files are written once even if entries overlap.
func exportBlocks(tx kv.Tx, dir string, entries []Entry, hi uint64) (*exportInfo, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	info := &exportInfo{}
	sums := map[string][32]byte{}
	write := func(name string, data []byte) error {
		sums[name] = sha256.Sum256(data)
		info.TotalBytes += uint64(len(data))
		return os.WriteFile(filepath.Join(dir, name), data, 0o644)
	}
	done := map[uint64]bool{}
	hdone := map[uint64]bool{}
	var st stats
	for _, e := range entries {
		if done[e.Number] {
			continue
		}
		done[e.Number] = true
		if e.Number+1 > hi {
			return nil, fmt.Errorf("block %d has no successor header in range", e.Number)
		}
		hash0, err := rawdb.ReadCanonicalHash(tx, e.Number)
		if err != nil {
			return nil, err
		}
		h, txs, ok := loadBlock(tx, e.Number, hash0, &st)
		if !ok {
			return nil, fmt.Errorf("cannot load block %d", e.Number)
		}
		hdr, err := rlp.EncodeToBytes(h)
		if err != nil {
			return nil, err
		}
		encs := make([][]byte, len(txs))
		for i, t := range txs {
			if encs[i], err = t.EthEncoded(); err != nil {
				return nil, fmt.Errorf("block %d tx %d: %w", e.Number, i, err)
			}
		}
		if h.Hash() == hash0 {
			info.HeaderHashMatches++
		}
		if hash.DeriveShaErigon(transaction.EthTransactions(txs)) == h.TxHash {
			info.EthTxRootMatches++
		}
		if h.WithdrawalsHash != nil {
			info.BlocksWithWithdrawal++
		}
		if err := write(fmt.Sprintf("%d.rlp", e.Number), ethBlockEncode(hdr, encs, h.WithdrawalsHash != nil)); err != nil {
			return nil, err
		}
		info.Blocks++
		if hdone[e.Number+1] {
			continue
		}
		hdone[e.Number+1] = true
		nh, err := rawdb.ReadCanonicalHash(tx, e.Number+1)
		if err != nil {
			return nil, err
		}
		next := rawdb.ReadHeader(tx, nh, e.Number+1)
		if next == nil {
			return nil, fmt.Errorf("missing header %d", e.Number+1)
		}
		nb, err := rlp.EncodeToBytes(next)
		if err != nil {
			return nil, err
		}
		if err := write(fmt.Sprintf("%d.header.rlp", e.Number+1), nb); err != nil {
			return nil, err
		}
		info.HeaderFiles++
	}
	names := make([]string, 0, len(sums))
	for n := range sums {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []byte
	for _, n := range names {
		out = append(out, fmt.Sprintf("%x  %s\n", sums[n], n)...)
	}
	return info, os.WriteFile(filepath.Join(dir, "SHA256SUMS"), out, 0o644)
}
