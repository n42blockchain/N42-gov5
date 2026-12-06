// n42-corpus-select picks the fixed differential corpus: 64 real blocks of the
// replay source chain, chosen by a single streaming pass over a read-only
// source MDBX. The rules are documented in docs/DIFFERENTIAL_CORPUS.md.
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const schema = "n42-differential-corpus-1"

// topCap bounds every ranked heap: a category can lose at most the sum of all
// earlier picks to de-duplication, which is below the corpus size.
const topCap = 64

// syscallForks are the config keys of forks that add block-start system calls
// (EIP-4788 beacon roots, EIP-2935 block hashes).
var syscallForks = map[string]bool{
	"cancunBlock": true, "cancunTime": true, "shardingForkTime": true,
	"pragueTime": true, "pectraTime": true,
}

type fork struct {
	Name       string `json:"name"`
	Key        string `json:"config_key"`
	Activation uint64 `json:"activation_block"`
	Syscall    bool   `json:"adds_system_calls"`
}

type stats struct {
	BlocksScanned    uint64 `json:"blocks_scanned"`
	MissingCanonical uint64 `json:"missing_canonical_hash"`
	MissingHeader    uint64 `json:"missing_header"`
	MissingBody      uint64 `json:"missing_body"`
	BodyTooShort     uint64 `json:"body_without_system_txs"`
	TxDecodeErrors   uint64 `json:"tx_decode_errors"`
	StorageCSRows    uint64 `json:"storage_changeset_rows"`
	StorageCSBlocks  uint64 `json:"storage_changeset_blocks"`
}

type head struct {
	Number uint64 `json:"number"`
	Hash   string `json:"hash"`
}

type corpus struct {
	Schema       string   `json:"schema"`
	Source       string   `json:"source"`
	SourceHead   head     `json:"source_canonical_head"`
	RequestedTo  uint64   `json:"requested_to"`
	EffectiveTo  head     `json:"effective_to"`
	ChainID      uint64   `json:"chain_id"`
	GenesisHash  string   `json:"genesis_hash"`
	Forks        []fork   `json:"forks_after_genesis"`
	GenesisForks []string `json:"forks_at_genesis"`
	Rules        []string `json:"selection_rules"`
	Stats        stats    `json:"stats"`
	Entries      []Entry  `json:"entries"`
}

var rules = []string{
	"scope: canonical blocks 1..min(-to, canonical head) of the source",
	"order and de-duplication: gas_used(16), storage_writes(12), contracts_touched(12), tx_count(8), empty(4), system_call_only(4), fork_boundary(8); a block taken by an earlier category is skipped by later ones",
	"gas_used: header.gasUsed descending, ties to the lowest block number",
	"storage_writes: distinct (addr, slot) rows retained in StorageChangeSet descending, then excess_gas (gasUsed - 21000*txs, floored at 0) descending, then lowest number; the changeset is pruned in this source (see docs), so the second key is the proxy that orders the rest",
	"contracts_touched: distinct non-nil tx.To plus contract-creation txs, descending, ties to the lowest number (proxy: no state or logs are read)",
	"tx_count: user transactions (body tx amount minus the 2 system txs) descending, ties to the lowest number",
	"empty: blocks with 0 user transactions, lowest block numbers first",
	"system_call_only: first empty block at or after each fork that adds block-start system calls; when fewer than 4 such forks exist the remainder is filled with the next empty blocks",
	"fork_boundary: for each fork activation A > 0 the window A, A-1, A+1, A-2, A+2, ... (interleaved across forks), skipping blocks already taken, until 8 are chosen",
}

func main() {
	datadir := flag.String("datadir", "", "source gov5 chaindata MDBX directory (opened read-only)")
	to := flag.Uint64("to", 14609763, "last block of the scan range (clamped to the canonical head)")
	out := flag.String("out", "", "output directory for corpus.json and corpus.tsv")
	flag.Parse()
	if *datadir == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: n42-corpus-select -datadir <chaindata> [-to 14609763] -out <dir>")
		os.Exit(2)
	}
	if err := run(*datadir, *to, *out); err != nil {
		fmt.Fprintln(os.Stderr, "n42-corpus-select:", err)
		os.Exit(1)
	}
}

// openSource opens a gov5 chaindata directory read-only.
func openSource(dbPath string, logger log.Logger) (kv.RwDB, error) {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	return mdbx.NewMDBX(logger).
		Path(dbPath).
		Label(kv.ChainDB).
		PageSize(4096).
		MapSize(4 * datasize.TB).
		Readonly().
		Accede().
		WithTableCfg(func(kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		Open(context.Background())
}

func run(datadir string, to uint64, outDir string) error {
	abs, err := filepath.Abs(datadir)
	if err != nil {
		return err
	}
	db, err := openSource(abs, log.New())
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer db.Close()
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Canonical head and the effective upper bound.
	cc, err := tx.Cursor(modules.HeaderCanonical)
	if err != nil {
		return err
	}
	k, v, err := cc.Last()
	if err != nil || k == nil {
		return fmt.Errorf("empty canonical table: %v", err)
	}
	headNum := binary.BigEndian.Uint64(k)
	headHash := types.BytesToHash(v)
	cc.Close()
	eff := to
	if headNum < eff {
		fmt.Fprintf(os.Stderr, "canonical head %d is below -to %d; clamping\n", headNum, to)
		eff = headNum
	}
	effHash, err := rawdb.ReadCanonicalHash(tx, eff)
	if err != nil {
		return err
	}
	genesis, err := rawdb.ReadCanonicalHash(tx, 0)
	if err != nil {
		return err
	}

	res := corpus{Schema: schema, Source: abs, RequestedTo: to, GenesisHash: genesis.String(),
		SourceHead:  head{headNum, headHash.String()},
		EffectiveTo: head{eff, effHash.String()}, Rules: rules}

	cfgRaw, err := tx.GetOne(modules.ChainConfig, modules.ConfigKey(genesis))
	if err != nil || len(cfgRaw) == 0 {
		return fmt.Errorf("chain config not found: %v", err)
	}
	forks, genesisForks, chainID, err := parseForks(cfgRaw, func(ts uint64) (uint64, bool) { return firstBlockAtTime(tx, ts, eff) })
	if err != nil {
		return err
	}
	res.Forks, res.GenesisForks, res.ChainID = forks, genesisForks, chainID
	for _, f := range forks {
		fmt.Fprintf(os.Stderr, "fork %s (%s) at block %d syscall=%v\n", f.Name, f.Key, f.Activation, f.Syscall)
	}

	// Blocks whose metrics the fork categories need, whatever their rank.
	wanted := map[uint64]bool{}
	for _, c := range forkCandidates(forks, eff) {
		wanted[c.num] = true
	}
	for _, f := range forks {
		if f.Syscall {
			for n := f.Activation; n < f.Activation+32 && n <= eff; n++ {
				wanted[n] = true
			}
		}
	}

	sto, err := scanStorageChangeSet(tx, &res.Stats)
	if err != nil {
		return err
	}

	cats := RankedCategories()
	heaps := map[string]*TopK{}
	for _, c := range cats {
		heaps[c.Name] = NewTopK(topCap, c.Better)
	}
	keep := map[uint64]Block{}

	start := time.Now()
	cur, err := tx.Cursor(modules.HeaderCanonical)
	if err != nil {
		return err
	}
	defer cur.Close()
	for k, v, err := cur.Seek(modules.EncodeBlockNumber(1)); k != nil; k, v, err = cur.Next() {
		if err != nil {
			return err
		}
		n := binary.BigEndian.Uint64(k)
		if n > eff {
			break
		}
		res.Stats.BlocksScanned++
		if n%500000 == 0 {
			fmt.Fprintf(os.Stderr, "scanned %d/%d blocks, %s\n", n, eff, time.Since(start).Round(time.Second))
		}
		b, ok := blockMetrics(tx, n, types.BytesToHash(v), sto[n], &res.Stats)
		if !ok {
			continue
		}
		for _, c := range cats {
			if c.Eligible(&b) {
				heaps[c.Name].Offer(b)
			}
		}
		if wanted[n] {
			keep[n] = b
		}
	}

	in := Inputs{Ranked: map[string][]Block{}}
	for name, h := range heaps {
		in.Ranked[name] = h.Sorted()
	}
	for _, c := range forkCandidates(forks, eff) {
		if b, ok := keep[c.num]; ok {
			in.Fork = append(in.Fork, ForkCand{Block: b, Note: c.note})
		}
	}
	for _, f := range forks {
		if !f.Syscall {
			continue
		}
		for n := f.Activation; n < f.Activation+32 && n <= eff; n++ {
			if b, ok := keep[n]; ok && b.Txs == 0 {
				in.SyscallBlocks = append(in.SyscallBlocks, b)
				break
			}
		}
	}
	res.Entries = Select(in)
	fmt.Fprintf(os.Stderr, "selected %d entries in %s\n", len(res.Entries), time.Since(start).Round(time.Second))
	return writeOutputs(outDir, &res)
}

// blockMetrics reads one canonical block's header and body.
func blockMetrics(tx kv.Tx, n uint64, hash types.Hash, stoSlots uint64, st *stats) (Block, bool) {
	if hash == (types.Hash{}) {
		st.MissingCanonical++
		return Block{}, false
	}
	h := rawdb.ReadHeader(tx, hash, n)
	if h == nil {
		st.MissingHeader++
		return Block{}, false
	}
	bs, err := rawdb.ReadStorageBody(tx, hash, n)
	if err != nil {
		st.MissingBody++
		return Block{}, false
	}
	b := Block{Number: n, Hash: hash.String(), Time: h.Time, GasUsed: h.GasUsed, StoSlots: stoSlots}
	if bs.TxAmount < 2 {
		st.BodyTooShort++
	} else {
		b.Txs = uint64(bs.TxAmount) - 2 // one system tx first, one last
	}
	if b.Txs > 0 {
		txs, err := rawdb.CanonicalTransactions(tx, bs.BaseTxId+1, uint32(b.Txs))
		if err != nil {
			st.TxDecodeErrors++
		}
		seen := make(map[types.Address]struct{}, len(txs))
		for _, t := range txs {
			if to := t.To(); to != nil {
				seen[*to] = struct{}{}
			} else {
				b.Targets++
			}
		}
		b.Targets += uint64(len(seen))
	}
	if intrinsic := 21000 * b.Txs; b.GasUsed > intrinsic {
		b.Excess = b.GasUsed - intrinsic
	}
	return b, true
}

// scanStorageChangeSet counts distinct (addr, slot) per block over the
// retained StorageChangeSet rows (key blockNum(8)+addr(20), value slot(32)+old).
func scanStorageChangeSet(tx kv.Tx, st *stats) (map[uint64]uint64, error) {
	out := map[uint64]uint64{}
	c, err := tx.Cursor(modules.StorageChangeSet)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	var curBlock uint64
	set := map[[52]byte]struct{}{}
	flush := func() {
		if len(set) > 0 {
			out[curBlock] = uint64(len(set))
			st.StorageCSBlocks++
		}
		set = map[[52]byte]struct{}{}
	}
	for k, v, err := c.First(); k != nil; k, v, err = c.Next() {
		if err != nil {
			return nil, err
		}
		if len(k) < 28 || len(v) < 32 {
			continue
		}
		st.StorageCSRows++
		if n := binary.BigEndian.Uint64(k); n != curBlock {
			flush()
			curBlock = n
		}
		var key [52]byte
		copy(key[:20], k[8:28])
		copy(key[20:], v[:32])
		set[key] = struct{}{}
	}
	flush()
	return out, nil
}

// firstBlockAtTime returns the first canonical block with header time >= ts,
// assuming non-decreasing timestamps; false when none is at or below hi.
func firstBlockAtTime(tx kv.Tx, ts, hi uint64) (uint64, bool) {
	timeOf := func(n uint64) uint64 {
		h, _ := rawdb.ReadCanonicalHash(tx, n)
		if hd := rawdb.ReadHeader(tx, h, n); hd != nil {
			return hd.Time
		}
		return 0
	}
	if timeOf(hi) < ts {
		return 0, false
	}
	lo, h := uint64(0), hi
	for lo < h {
		mid := lo + (h-lo)/2
		if timeOf(mid) >= ts {
			h = mid
		} else {
			lo = mid + 1
		}
	}
	return lo, true
}

// parseForks extracts the *Block and *Time activations of the stored chain
// config JSON. Activation 0 means "at genesis".
func parseForks(raw []byte, atTime func(uint64) (uint64, bool)) (forks []fork, genesis []string, chainID uint64, err error) {
	var m map[string]json.RawMessage
	if err = json.Unmarshal(raw, &m); err != nil {
		return
	}
	if v, ok := m["chainId"]; ok {
		_ = json.Unmarshal(v, &chainID)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		isTime := strings.HasSuffix(key, "Time")
		if !isTime && !strings.HasSuffix(key, "Block") {
			continue
		}
		var val *uint64
		if json.Unmarshal(m[key], &val) != nil || val == nil {
			continue
		}
		name := strings.TrimSuffix(strings.TrimSuffix(key, "Time"), "Block")
		act := *val
		if isTime && act > 0 {
			b, ok := atTime(act)
			if !ok {
				continue // not reached within the scanned range
			}
			act = b
		}
		if act == 0 {
			genesis = append(genesis, name)
			continue
		}
		forks = append(forks, fork{Name: name, Key: key, Activation: act, Syscall: syscallForks[key]})
	}
	sort.SliceStable(forks, func(i, j int) bool {
		if forks[i].Activation != forks[j].Activation {
			return forks[i].Activation < forks[j].Activation
		}
		return forks[i].Key < forks[j].Key
	})
	return
}

type forkWant struct {
	num  uint64
	note string
}

// forkCandidates lists the boundary window blocks, nearest first, interleaved
// across distinct activations: A, A-1, A+1, A-2, A+2, ... (within 1..hi).
func forkCandidates(forks []fork, hi uint64) []forkWant {
	var acts []uint64
	names := map[uint64][]string{}
	for _, f := range forks {
		if _, ok := names[f.Activation]; !ok {
			acts = append(acts, f.Activation)
		}
		names[f.Activation] = append(names[f.Activation], f.Name)
	}
	var out []forkWant
	for d := int64(0); d <= 32; d++ {
		for _, sign := range []int64{-1, 1} {
			if d == 0 && sign == 1 {
				continue
			}
			for _, a := range acts {
				n := int64(a) + sign*d
				if n < 1 || uint64(n) > hi {
					continue
				}
				note := fmt.Sprintf("%s activation %d, offset %+d", strings.Join(names[a], "+"), a, sign*d)
				out = append(out, forkWant{uint64(n), note})
			}
		}
	}
	return out
}

func writeOutputs(dir string, res *corpus) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	js, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "corpus.json"), append(js, '\n'), 0o644); err != nil {
		return err
	}
	var b bytes.Buffer
	b.WriteString("category\trank\tnumber\thash\ttimestamp\tgas_used\ttxs\ttargets\tsto_slots\texcess_gas\tnote\n")
	for _, e := range res.Entries {
		fmt.Fprintf(&b, "%s\t%d\t%d\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n", e.Category, e.Rank, e.Number, e.Hash, e.Time, e.GasUsed, e.Txs, e.Targets, e.StoSlots, e.Excess, e.Note)
	}
	return os.WriteFile(filepath.Join(dir, "corpus.tsv"), b.Bytes(), 0o644)
}
