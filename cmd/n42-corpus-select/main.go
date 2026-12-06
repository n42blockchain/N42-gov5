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

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const schema = "n42-differential-corpus-1"

// topCap bounds every ranked heap: a category can lose at most the sum of all
// earlier picks to de-duplication, which is below the corpus size.
const topCap = 64

type fork struct {
	Name       string `json:"name"`
	Key        string `json:"config_key"`
	Activation uint64 `json:"activation_block"`
}

type stats struct {
	BlocksScanned         uint64 `json:"blocks_scanned"`
	MissingCanonical      uint64 `json:"missing_canonical_hash"`
	MissingHeader         uint64 `json:"missing_header"`
	MissingBody           uint64 `json:"missing_body"`
	BodyTooShort          uint64 `json:"body_without_system_txs"`
	TxDecodeErrors        uint64 `json:"tx_decode_errors"`
	TxEncodeErrors        uint64 `json:"tx_encode_errors"`
	SenderMissing         uint64 `json:"txs_without_stored_sender"`
	HeaderEncodeErrors    uint64 `json:"header_encode_errors"`
	WithdrawalsRootBlocks uint64 `json:"blocks_with_withdrawals_root"`
	StorageCSRows         uint64 `json:"storage_changeset_rows"`
	StorageCSBlocks       uint64 `json:"storage_changeset_blocks"`
}

type head struct {
	Number uint64 `json:"number"`
	Hash   string `json:"hash"`
}

type corpus struct {
	Schema       string         `json:"schema"`
	Source       string         `json:"source"`
	SourceHead   head           `json:"source_canonical_head"`
	RequestedTo  uint64         `json:"requested_to"`
	EffectiveTo  head           `json:"effective_to"`
	ChainID      uint64         `json:"chain_id"`
	GenesisHash  string         `json:"genesis_hash"`
	Forks        []fork         `json:"forks_after_genesis"`
	GenesisForks []string       `json:"forks_at_genesis"`
	Rules        []string       `json:"selection_rules"`
	Categories   []categoryInfo `json:"categories"`
	Export       *exportInfo    `json:"export,omitempty"`
	Stats        stats          `json:"stats"`
	Entries      []Entry        `json:"entries"`
}

var rules = []string{
	"scope: canonical blocks 1..min(-to, canonical head) of the source",
	"de-duplication order: fork_boundary(2), empty(2), gas_used(12), tx_count(8), block_bytes(8), distinct_senders(8), storage_writes(12), contracts_touched(12); a block taken by an earlier category is skipped by later ones",
	"every ranking breaks ties toward the lowest block number",
	"fork_boundary: the first block of the first fork activated after genesis (Beijing, 770000) and its successor; chain 94 has no fork that adds block-start system calls, so there is no system_call_only category",
	"empty: blocks with 0 user transactions, lowest numbers first",
	"gas_used: header gasUsed descending",
	"tx_count: user transactions (stored tx amount minus the 2 system txs) descending",
	"block_bytes: length of the eth-form block RLP [header, [txs], uncles] (EIP-2718 txs; withdrawals element only if the header has a withdrawals root; N42 verifiers/rewards/zkproof excluded) descending",
	"distinct_senders: distinct senders of the user txs (sender stored with the decoded tx) descending",
	"storage_writes (proxy, v0): see category limitation",
	"contracts_touched (proxy, v0): see category limitation",
}

// categoryInfo is the per-category block of corpus.json.
type categoryInfo struct {
	Name       string `json:"name"`
	Quota      int    `json:"quota"`
	Exact      bool   `json:"exact"`
	Limitation string `json:"limitation,omitempty"`
}

func categoryInfos() []categoryInfo {
	byName := map[string]categoryInfo{CatFork: {Name: CatFork, Quota: ForkQuota, Exact: true}}
	for _, c := range RankedCategories() {
		byName[c.Name] = categoryInfo{c.Name, c.Quota, c.Exact, c.Limitation}
	}
	var out []categoryInfo
	for _, n := range SelectionOrder {
		out = append(out, byName[n])
	}
	return out
}

func main() {
	datadir := flag.String("datadir", "", "source gov5 chaindata MDBX directory (opened read-only)")
	to := flag.Uint64("to", 14609763, "last block of the scan range (clamped to the canonical head)")
	out := flag.String("out", "", "output directory for corpus.json and corpus.tsv")
	export := flag.String("export", "", "optional: also write each selected block as eth-form RLP plus header(H+1) into this directory")
	flag.Parse()
	if *datadir == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: n42-corpus-select -datadir <chaindata> [-to 14609763] -out <dir>")
		os.Exit(2)
	}
	if err := run(*datadir, *to, *out, *export); err != nil {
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

func run(datadir string, to uint64, outDir, exportDir string) error {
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
		EffectiveTo: head{eff, effHash.String()}, Rules: rules, Categories: categoryInfos()}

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
		fmt.Fprintf(os.Stderr, "fork %s (%s) at block %d\n", f.Name, f.Key, f.Activation)
	}

	// Blocks whose metrics the fork categories need, whatever their rank.
	wanted := map[uint64]bool{}
	for _, c := range forkCandidates(forks, eff) {
		wanted[c.num] = true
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
	res.Entries = Select(in)
	if exportDir != "" {
		if res.Export, err = exportBlocks(tx, exportDir, res.Entries, eff); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "selected %d entries in %s\n", len(res.Entries), time.Since(start).Round(time.Second))
	return writeOutputs(outDir, &res)
}

// loadBlock reads one canonical block: header, stored body counters and the
// user transactions (the 2 system txs are dropped).
func loadBlock(tx kv.Tx, n uint64, hash types.Hash, st *stats) (*block.Header, []*transaction.Transaction, bool) {
	if hash == (types.Hash{}) {
		st.MissingCanonical++
		return nil, nil, false
	}
	h := rawdb.ReadHeader(tx, hash, n)
	if h == nil {
		st.MissingHeader++
		return nil, nil, false
	}
	bs, err := rawdb.ReadStorageBody(tx, hash, n)
	if err != nil {
		st.MissingBody++
		return nil, nil, false
	}
	if bs.TxAmount < 2 {
		st.BodyTooShort++
		return h, nil, true
	}
	user := uint32(bs.TxAmount) - 2 // one system tx first, one last
	if user == 0 {
		return h, nil, true
	}
	txs, err := rawdb.CanonicalTransactions(tx, bs.BaseTxId+1, user)
	if err != nil {
		st.TxDecodeErrors++
	}
	return h, txs, true
}

// blockMetrics computes the per-block metrics of one canonical block.
func blockMetrics(tx kv.Tx, n uint64, hash types.Hash, stoSlots uint64, st *stats) (Block, bool) {
	h, txs, ok := loadBlock(tx, n, hash, st)
	if !ok {
		return Block{}, false
	}
	b := Block{Number: n, Hash: hash.String(), Time: h.Time, GasUsed: h.GasUsed, StoSlots: stoSlots, Txs: uint64(len(txs))}
	seenTo := make(map[types.Address]struct{}, len(txs))
	seenFrom := make(map[types.Address]struct{}, len(txs))
	encs := make([][]byte, 0, len(txs))
	for _, t := range txs {
		if to := t.To(); to != nil {
			seenTo[*to] = struct{}{}
		} else {
			b.Targets++
		}
		if from := t.From(); from != nil {
			seenFrom[*from] = struct{}{}
		} else {
			st.SenderMissing++
		}
		enc, err := t.EthEncoded()
		if err != nil {
			st.TxEncodeErrors++
			continue
		}
		encs = append(encs, enc)
	}
	b.Targets += uint64(len(seenTo))
	b.Senders = uint64(len(seenFrom))
	hdr, err := rlp.EncodeToBytes(h)
	if err != nil {
		st.HeaderEncodeErrors++
	}
	b.Bytes = ethBlockSize(len(hdr), encs, h.WithdrawalsHash != nil)
	if h.WithdrawalsHash != nil {
		st.WithdrawalsRootBlocks++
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
		forks = append(forks, fork{Name: name, Key: key, Activation: act})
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

// forkCandidates lists the boundary blocks of each distinct activation A > 0:
// A (the first block of the fork) and A+1 (its successor), within 1..hi.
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
	for _, a := range acts {
		for d := uint64(0); d <= 1; d++ {
			if n := a + d; n >= 1 && n <= hi {
				out = append(out, forkWant{n, fmt.Sprintf("%s activation %d, offset +%d", strings.Join(names[a], "+"), a, d)})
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
