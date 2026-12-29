// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Extension of a reserve-mode profile-1 target (owner-approved design,
// 2026-12-04). A reserve-mode genesis (replay-p1-genesis --funder-reserve)
// gives the prelude funder one fixed balance and keeps the source body
// rewards out of the alloc: the prelude pays the rewards of the first run's
// range, and the target records that range's last source block as its
// funded source head (replay_p1_funded_to).
//
// A run with --p1-extend on such a target, whose checkpoint is the funded
// head H, extending to source H', adds signed transfers from the funder
// that pay (i) the source body rewards of H+1..H' summed per address and
// (ii) the repair credits for H+1..H' (--p1-extend-credits, found by a probe
// run with --p1-repair-out on a copy of the target). The transfers go to the
// start of the replayed source blocks, each no later than the block that
// first needs it, in the room below the gas target (p1PlaceTransfers): an
// extra block would take a slot of its own and move the replayed head ahead
// of the clock. Only transfers that do not fit in time are packed, like the
// prelude, into extension blocks right after the replayed block of H. The
// source transactions of H+1..H' are replayed unchanged. Before anything is
// written the run checks the genesis, the funder's balance against every
// transfer plus the gas budget, and refuses on any shortfall.
//
// The extension is recorded in the target (replay_p1_ext_last, the funded
// head moves to H'), and a completed run writes its manifest next to the
// chain data (p1-extension-<H+1>-<H'>.json) and into the cumulative list
// p1-extensions.json, so the source-height to replay-height offset stays
// recoverable.

package replay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

var (
	// p1FundedToKey (QMDBMeta): the last source block whose body rewards
	// the target has paid in-chain (prelude, then extensions), 8 bytes.
	p1FundedToKey = []byte("replay_p1_funded_to")
	// p1ExtKey (QMDBMeta): the manifest JSON of the last extension.
	p1ExtKey = []byte("replay_p1_ext_last")
	// p1RulesKey (QMDBMeta): the P1Rules JSON a reserve-mode target is
	// built with (first run, or the first extension of an older target).
	p1RulesKey = []byte("replay_p1_rules")
	// p1ExtCheckKey (QMDBMeta): what the post-append probe of the last
	// extension counted so far (transactions a repair pass would credit),
	// 8 bytes, written with each batch of an append.
	p1ExtCheckKey = []byte("replay_p1_ext_check")
)

// Extension modes: a probe runs on a copy of the target with the repair
// pass on (--p1-repair-out) and writes a P1ProbeResult; an append runs on
// the target itself and must match a probe result.
const (
	P1ExtensionModeProbe  = "probe"
	P1ExtensionModeAppend = "append"
)

// P1ProbeResultVersion is the format version of the probe result file.
const P1ProbeResultVersion = 1

// P1ProbeResult is what an extension probe writes (--p1-probe-out) and an
// append takes (--p1-extend-probe). The append refuses another range,
// source, genesis, rules, head before, credit set or transfer set, and a
// probe that found new credits; its head after the range must be HeadHash.
type P1ProbeResult struct {
	Version        int        `json:"version"`
	From           uint64     `json:"from"`
	To             uint64     `json:"to"`
	SourceFromHash types.Hash `json:"sourceFromHash"`
	SourceHeadHash types.Hash `json:"sourceHeadHash"`
	GenesisHash    types.Hash `json:"genesisHash"`
	Rules          P1Rules    `json:"rules"`
	HeadHashBefore types.Hash `json:"headHashBefore"`
	// CreditsDigest is P1CreditsDigest of the --p1-extend-credits the
	// probe ran with; ExtensionDigest the digest of its extension
	// transfers (P1ExtensionDigest).
	CreditsDigest   types.Hash `json:"creditsDigest"`
	ExtensionDigest types.Hash `json:"extensionDigest"`
	// NewCreditAddresses and NewCreditWei are what the probe's repair
	// pass recorded (its --p1-repair-out file); an append needs 0.
	NewCreditAddresses int    `json:"newCreditAddresses"`
	NewCreditWei       string `json:"newCreditWei"`
	// HeadNumber, HeadHash and StateRoot are the probe's replay head after
	// source block To: the head an append with the same inputs reaches.
	HeadNumber  uint64     `json:"headNumber"`
	HeadHash    types.Hash `json:"headHash"`
	StateRoot   types.Hash `json:"stateRoot"`
	ToolVersion string     `json:"toolVersion"`
	ToolCommit  string     `json:"toolCommit"`
}

// ReadP1ProbeResult reads a probe result file.
func ReadP1ProbeResult(path string) (*P1ProbeResult, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r := new(P1ProbeResult)
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if r.Version != P1ProbeResultVersion {
		return nil, fmt.Errorf("%s: probe result format %d, want %d", path, r.Version, P1ProbeResultVersion)
	}
	return r, nil
}

// P1CreditsDigest binds a credit set: the deltas summed per address
// (precreate flags or-ed), sorted by address, each as address, 32-byte
// wei and a precreate byte.
func P1CreditsDigest(deltas ...*P1AllocDelta) types.Hash {
	sum := map[types.Address]*P1DeltaEntry{}
	for _, d := range deltas {
		for a, en := range d.Entries {
			c := sum[a]
			if c == nil {
				c = &P1DeltaEntry{Address: a}
				sum[a] = c
			}
			c.Wei.Add(&c.Wei, &en.Wei)
			c.Precreate = c.Precreate || en.Precreate
		}
	}
	addrs := make([]types.Address, 0, len(sum))
	for a, c := range sum {
		if !c.Wei.IsZero() || c.Precreate {
			addrs = append(addrs, a)
		}
	}
	sort.Slice(addrs, func(i, j int) bool { return strings.Compare(string(addrs[i][:]), string(addrs[j][:])) < 0 })
	buf := make([]byte, 0, len(addrs)*53)
	for _, a := range addrs {
		c := sum[a]
		w := c.Wei.Bytes32()
		buf = append(buf, a[:]...)
		buf = append(buf, w[:]...)
		if c.Precreate {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
	}
	return crypto.Keccak256Hash(buf)
}

// p1RunMode is the mode of this run's extension: a probe when the repair
// pass is on.
func (e *EngineV2) p1RunMode() string {
	if e.cfg.Profile1RepairOut != "" {
		return P1ExtensionModeProbe
	}
	return P1ExtensionModeAppend
}

// p1CheckProbe matches the append plan m against the probe result r.
func p1CheckProbe(r *P1ProbeResult, m *P1ExtensionManifest) error {
	what := fmt.Sprintf("--p1-extend-probe (%d..%d)", r.From+1, r.To)
	switch {
	case r.From != m.From || r.To != m.To:
		return fmt.Errorf("%s: this run extends %d..%d", what, m.From+1, m.To)
	case r.NewCreditAddresses != 0:
		return fmt.Errorf("%s: the probe found %d new credits (%s wei); add its --p1-repair-out file to --p1-extend-credits and probe again", what, r.NewCreditAddresses, r.NewCreditWei)
	case r.SourceFromHash != m.SourceFromHash || r.SourceHeadHash != m.SourceHeadHash:
		return fmt.Errorf("%s: the probe ran on another source chain", what)
	case r.GenesisHash != m.GenesisHash:
		return fmt.Errorf("%s: the probe ran on another genesis", what)
	case r.Rules != m.Rules:
		return fmt.Errorf("%s: the probe ran with other rules", what)
	case r.HeadHashBefore != m.HeadHashBefore:
		return fmt.Errorf("%s: the probe ran on a copy whose head %x is not this target's head %x", what, r.HeadHashBefore[:8], m.HeadHashBefore[:8])
	case r.CreditsDigest != m.CreditsDigest:
		return fmt.Errorf("%s: the probe ran with another credit set (pass the same --p1-extend-credits files)", what)
	case r.ExtensionDigest != m.Digest:
		return fmt.Errorf("%s: the probe's extension transfers differ from this run's (funder, nonce, fee cap, amounts or placement)", what)
	}
	return nil
}

// P1Rules are the run settings that decide the replayed blocks beyond the
// genesis: every run on a reserve-mode target must use the same ones.
type P1Rules struct {
	// SourceTxRules is --p1-source-tx-rules; SourceTxRulesDigest the
	// Keccak of the JSON of that source chain config (zero without it).
	SourceTxRules       bool       `json:"sourceTxRules"`
	SourceTxRulesDigest types.Hash `json:"sourceTxRulesDigest"`
	// ChainConfigDigest is the Keccak of the JSON of the target chain
	// config the run executes under.
	ChainConfigDigest types.Hash `json:"chainConfigDigest"`
	SourceRewards     bool       `json:"sourceRewards"`
	FillGaps          bool       `json:"fillGaps"`
	GapPeriod         uint64     `json:"gapPeriod"`
	GapTolerance      uint64     `json:"gapTolerance"`
	GapMaxBlocks      uint64     `json:"gapMaxBlocks"`
}

// p1ConfigDigest is the Keccak of the JSON of v.
func p1ConfigDigest(v any) (types.Hash, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return types.Hash{}, err
	}
	return crypto.Keccak256Hash(b), nil
}

// p1Rules returns this run's rules.
func (e *EngineV2) p1Rules() (P1Rules, error) {
	r := P1Rules{SourceTxRules: e.cfg.Profile1TxRules != nil, SourceRewards: e.cfg.Profile1SourceRewards,
		FillGaps: e.cfg.FillGaps, GapPeriod: e.cfg.GapPeriod, GapTolerance: e.cfg.GapTolerance, GapMaxBlocks: e.cfg.GapMaxBlocks}
	var err error
	if r.SourceTxRules {
		if r.SourceTxRulesDigest, err = p1ConfigDigest(e.cfg.Profile1TxRules); err != nil {
			return r, err
		}
	}
	r.ChainConfigDigest, err = p1ConfigDigest(e.cfg.ChainConfig)
	return r, err
}

// p1PutRules records this run's rules in the target.
func (e *EngineV2) p1PutRules(tx kv.RwTx) error {
	r, err := e.p1Rules()
	if err != nil {
		return err
	}
	enc, err := json.Marshal(&r)
	if err != nil {
		return err
	}
	if err := tx.Put(modules.QMDBMeta, p1RulesKey, enc); err != nil {
		return fmt.Errorf("write replay rules: %w", err)
	}
	return nil
}

// p1CheckRules compares this run's rules with want; a mismatch is refused.
func (e *EngineV2) p1CheckRules(want *P1Rules, what string) error {
	have, err := e.p1Rules()
	if err != nil {
		return err
	}
	if have != *want {
		hb, _ := json.Marshal(&have)
		wb, _ := json.Marshal(want)
		return fmt.Errorf("the run's rules differ from %s (same --p1-genesis, --p1-source-tx-rules, --chain, --p1-source-rewards and gap flags needed): run %s, recorded %s", what, hb, wb)
	}
	return nil
}

// p1CheckTargetRules checks the rules recorded in the target, if any.
func (e *EngineV2) p1CheckTargetRules(tx kv.Tx) error {
	v, _ := tx.GetOne(modules.QMDBMeta, p1RulesKey)
	if len(v) == 0 {
		return nil
	}
	var want P1Rules
	if err := json.Unmarshal(v, &want); err != nil {
		return fmt.Errorf("read replay rules: %w", err)
	}
	return e.p1CheckRules(&want, "the rules the target was built with")
}

// p1CheckGenesis checks that the target genesis is the --p1-genesis.
func (e *EngineV2) p1CheckGenesis(tx kv.Tx) (types.Hash, error) {
	want, _, err := (&internal.GenesisBlock{GenesisConfig: e.cfg.Profile1Genesis}).ToBlock()
	if err != nil {
		return types.Hash{}, fmt.Errorf("genesis: %w", err)
	}
	if have, _ := rawdb.ReadCanonicalHash(tx, 0); have != want.Hash() {
		return types.Hash{}, fmt.Errorf("the target genesis %x is not the --p1-genesis %x (other genesis or validator set)", have[:8], want.Hash().Bytes()[:8])
	}
	return want.Hash(), nil
}

// p1CheckRecord checks an extension record against this run and the
// source and target it runs on: rules, genesis, the source hashes of H
// and H', and the target hash of the head the extension followed; for a
// complete record also the target head after it, unless the target has
// moved on to a later extension (complete=false then).
func (e *EngineV2) p1CheckRecord(ctx context.Context, m *P1ExtensionManifest, checkAfter bool) error {
	what := fmt.Sprintf("extension %d..%d", m.From+1, m.To)
	if err := e.p1CheckRules(&m.Rules, "the "+what+" record"); err != nil {
		return err
	}
	if err := e.srcDB.View(ctx, func(srcTx kv.Tx) error {
		for _, c := range []struct {
			n    uint64
			want types.Hash
		}{{m.From, m.SourceFromHash}, {m.To, m.SourceHeadHash}} {
			have, err := rawdb.ReadCanonicalHash(srcTx, c.n)
			if err != nil {
				return err
			}
			if have != c.want {
				return fmt.Errorf("%s: the source hash of block %d is %x, the record has %x (another source chain)", what, c.n, have[:8], c.want[:8])
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return e.dstDB.View(ctx, func(tx kv.Tx) error {
		g, err := e.p1CheckGenesis(tx)
		if err != nil {
			return err
		}
		if g != m.GenesisHash {
			return fmt.Errorf("%s: recorded for genesis %x, the target genesis is %x", what, m.GenesisHash[:8], g[:8])
		}
		if h, _ := rawdb.ReadCanonicalHash(tx, m.ReplayHeadBefore); h != m.HeadHashBefore {
			return fmt.Errorf("%s: the target block %d is %x, the record has %x", what, m.ReplayHeadBefore, h[:8], m.HeadHashBefore[:8])
		}
		if checkAfter && m.Complete {
			n, h, _, err := p1TargetHead(tx)
			if err != nil {
				return err
			}
			if n != m.ReplayHeadAfter || h != m.HeadHashAfter {
				return fmt.Errorf("%s: the target head %d %x is not the recorded head after the extension %d %x",
					what, n, h[:8], m.ReplayHeadAfter, m.HeadHashAfter[:8])
			}
		}
		return nil
	})
}

// P1ExtensionManifestVersion is the format version of the manifest.
// Version 2 adds the tool version and commit and the head hashes and state
// roots before and after the extension. Version 3 pays transfers inside the
// replayed source blocks (inlineBlocks): a tool that doesn't know them must
// not resume such an extension, it would leave them unpaid.
const P1ExtensionManifestVersion = 3

// p1ExtensionManifestOldest is the oldest format this tool still reads: a
// version 2 record is an extension whose transfers are, unless it lists
// inlineBlocks, all in extension blocks.
const p1ExtensionManifestOldest = 2

// P1ExtensionsListFile is the cumulative manifest list in the target dir.
const P1ExtensionsListFile = "p1-extensions.json"

// P1ExtensionManifest describes one extension of a profile-1 target.
type P1ExtensionManifest struct {
	Version int `json:"version"`
	// From is H, the last source block replayed before the extension; To
	// is H', the last source block of the extension.
	From           uint64     `json:"from"`
	To             uint64     `json:"to"`
	SourceHeadHash types.Hash `json:"sourceHeadHash"`
	// ReplayHeadBefore is the replay height of source block H; the
	// extension blocks, if any, follow it.
	ReplayHeadBefore uint64   `json:"replayHeadBefore"`
	ExtensionBlocks  []uint64 `json:"extensionBlocks"`
	// InlineBlocks are the source blocks whose replayed block starts with
	// funder transfers. The transfers in nonce order fill the extension
	// blocks first, then these.
	InlineBlocks     []P1InlineBlock `json:"inlineBlocks,omitempty"`
	Transfers        int             `json:"transfers"`
	CreditAddresses  int             `json:"creditAddresses"`
	CreditPrecreates int             `json:"creditPrecreates"`
	CreditWei        string          `json:"creditWei"`
	RewardAddresses  int             `json:"rewardAddresses"`
	RewardWei        string          `json:"rewardWei"`
	Funder           types.Address   `json:"funder"`
	FunderNonce      uint64          `json:"funderNonceBefore"`
	FunderBefore     string          `json:"funderBalanceBefore"`
	// FunderAfter is set with the after fields.
	FunderAfter    string     `json:"funderBalanceAfter"`
	FunderRequired string     `json:"funderRequired"`
	MaxFee         string     `json:"maxFeePerGas"`
	Digest         types.Hash `json:"digest"`
	// ToolVersion and ToolCommit identify the binary that planned the
	// extension (params version, VCS revision).
	ToolVersion string `json:"toolVersion"`
	ToolCommit  string `json:"toolCommit"`
	// HeadHashBefore and StateRootBefore are the hash and executed state
	// root of replay block ReplayHeadBefore.
	HeadHashBefore  types.Hash `json:"headHashBefore"`
	StateRootBefore types.Hash `json:"stateRootBefore"`
	// ReplayHeadAfter is the replay height of source block H', set when
	// the run that replays H' completes, with its hash and executed state
	// root.
	ReplayHeadAfter uint64     `json:"replayHeadAfter,omitempty"`
	HeadHashAfter   types.Hash `json:"headHashAfter"`
	StateRootAfter  types.Hash `json:"stateRootAfter"`
	// GenesisHash, SourceFromHash (source hash of H) and Rules bind the
	// extension to its genesis, source chain and run settings.
	GenesisHash    types.Hash `json:"genesisHash"`
	SourceFromHash types.Hash `json:"sourceFromHash"`
	Rules          P1Rules    `json:"rules"`
	// Mode is P1ExtensionModeProbe or P1ExtensionModeAppend;
	// CreditsDigest is P1CreditsDigest of the run's credit set.
	Mode          string     `json:"mode"`
	CreditsDigest types.Hash `json:"creditsDigest"`
	// ExpectedHeadNumber and ExpectedHeadHash (append) are the probe's
	// head after the range; completion requires the append to reach it.
	ExpectedHeadNumber uint64     `json:"expectedHeadNumber,omitempty"`
	ExpectedHeadHash   types.Hash `json:"expectedHeadHash"`
	// PostAppendNewCredits (append) is what the post-append probe found:
	// the transactions of the range a repair pass would have credited,
	// counted while the append ran. Completion requires 0.
	PostAppendNewCredits uint64 `json:"postAppendNewCredits"`
	// Complete is set in the target's record, in the same transaction as
	// the after fields, once the range is replayed; the manifest files are
	// written from the complete record only.
	Complete bool `json:"complete"`
}

// p1ToolCommit is the VCS revision of this binary: params.GitCommit when
// the build sets it, else the Go build info (with "-dirty" for a modified
// tree), else "unknown".
func p1ToolCommit() string {
	if params.GitCommit != "" {
		return params.GitCommit
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		var rev, dirty string
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				if s.Value == "true" {
					dirty = "-dirty"
				}
			}
		}
		if rev != "" {
			return rev + dirty
		}
	}
	return "unknown"
}

// p1TargetHead reads the target's replay head: its number, block hash and
// executed state root.
func p1TargetHead(tx kv.Tx) (number uint64, hash, root types.Hash, err error) {
	v, _ := tx.GetOne(modules.QMDBMeta, []byte("replay_chain_head"))
	if len(v) < 8 {
		return 0, hash, root, errors.New("the target has no replay chain head")
	}
	number = binary.BigEndian.Uint64(v)
	if hash, err = rawdb.ReadCanonicalHash(tx, number); err != nil || hash == (types.Hash{}) {
		return number, hash, root, fmt.Errorf("the target head %d has no canonical hash: %v", number, err)
	}
	exec, ok, err := rawdb.ReadExecutedResult(tx, hash)
	if err != nil || !ok {
		return number, hash, root, fmt.Errorf("the target head %d has no executed result: %v", number, err)
	}
	return number, hash, exec.Root, nil
}

// p1ExtPlan is an extension to write: the extension blocks in the run's
// first batch, the inline transfers with their source blocks.
type p1ExtPlan struct {
	manifest *P1ExtensionManifest
	blocks   [][]*transaction.Transaction
	inline   map[uint64][]*transaction.Transaction
}

// P1InlineBlock is a source block whose replayed block starts with
// Transfers funder transfers.
type P1InlineBlock struct {
	Source    uint64 `json:"source"`
	Transfers int    `json:"transfers"`
}

// p1PlaceTransfers places transfers into source blocks from+1..to. due[i]
// is the source block that first needs transfer i, ascending; capacity(n)
// is how many transfers fit at the start of block n. Transfers go in order
// into the earliest room. The first lead transfers, as few as possible, do
// not fit by their due block and must be paid before from+1.
func p1PlaceTransfers(due []uint64, from, to uint64, capacity func(n uint64) (int, error)) (lead int, inline []P1InlineBlock, err error) {
	var room []P1InlineBlock
	for n, cum, d := from+1, 0, 0; n <= to && cum < len(due); n++ {
		c, err := capacity(n)
		if err != nil {
			return 0, nil, err
		}
		if c > 0 {
			room = append(room, P1InlineBlock{Source: n, Transfers: c})
			cum += c
		}
		for d < len(due) && due[d] <= n {
			d++
		}
		lead = max(lead, d-cum)
	}
	left := len(due) - lead
	for _, r := range room {
		if left == 0 {
			break
		}
		r.Transfers = min(r.Transfers, left)
		left -= r.Transfers
		inline = append(inline, r)
	}
	return lead, inline, nil
}

// p1FeeBound is an upper bound of the base fee along the replayed source
// blocks. A block's base fee follows from the gas used before its parent
// (deferred execution), or before the block itself when a gap block lies
// between; gap blocks only lower it. So the bound keeps both cases.
type p1FeeBound struct {
	cfg       *params.ChainConfig
	prev, cur *uint256.Int
	gasPerTx  uint64 // gas limit of one funder transfer
}

// newP1FeeBound starts at the base fee of the block after the head. The gas
// the head itself used isn't in that fee yet: it counts as a full block.
func newP1FeeBound(cfg *params.ChainConfig, baseFee *uint256.Int) (*p1FeeBound, error) {
	b := &p1FeeBound{cfg: cfg, prev: baseFee, cur: baseFee, gasPerTx: P1PreludeGasPerTx()}
	return b, b.add(cfg.HotStuff.GasLimit)
}

// max is the bound for the next source block.
func (b *p1FeeBound) max() *uint256.Int {
	if b.prev.Gt(b.cur) {
		return b.prev
	}
	return b.cur
}

// add takes the next source block, which uses at most gasUsed.
func (b *p1FeeBound) add(gasUsed uint64) error {
	limit := b.cfg.HotStuff.GasLimit
	next, overflow := uint256.FromBig(misc.CalcBaseFee(b.cfg, &block.Header{Number: uint256.NewInt(1),
		GasLimit: limit, GasUsed: min(gasUsed, limit), BaseFee: b.cur}))
	if overflow {
		next = new(uint256.Int).SetAllOne() // above every fee cap
	}
	b.prev, b.cur = b.cur, next
	return nil
}

// room is how many funder transfers fit at the start of the next source
// block, which holds txs, and moves the bound past that block.
func (b *p1FeeBound) room(txs []*transaction.Transaction, maxFee *uint256.Int) (n int, err error) {
	limit := b.cfg.HotStuff.GasLimit
	target := limit / params.ElasticityMultiplier
	used := uint64(0)
	for _, tx := range txs {
		used += min(tx.Gas(), limit-used)
	}
	if used < target && !b.max().Gt(maxFee) {
		n = int((target - used) / b.gasPerTx)
	}
	if n > 0 {
		used = target // the transfers may fill the block to the target
	}
	return n, b.add(used)
}

// p1SplitTransfers splits the signed transfers of an extension into its
// extension blocks and its inline transfers per source block.
func p1SplitTransfers(txs []*transaction.Transaction, inline []P1InlineBlock, perBlock int) ([][]*transaction.Transaction, map[uint64][]*transaction.Transaction) {
	lead := len(txs)
	for _, b := range inline {
		lead -= b.Transfers
	}
	blocks := PackP1Prelude(txs[:lead], perBlock)
	in := make(map[uint64][]*transaction.Transaction, len(inline))
	for _, b := range inline {
		in[b.Source] = txs[lead : lead+b.Transfers]
		lead += b.Transfers
	}
	return blocks, in
}

// P1RangePath inserts the source range into a per-run output path:
// stats.json becomes stats.<from>-<to>.json.
func P1RangePath(path string, from, to uint64) string {
	if path == "" {
		return ""
	}
	ext := filepath.Ext(path)
	return fmt.Sprintf("%s.%d-%d%s", strings.TrimSuffix(path, ext), from, to, ext)
}

// P1ExtensionRange returns the source range [H+1, H'] of this run's
// extension (new or resumed); ok is false when the run is no extension.
func (e *EngineV2) P1ExtensionRange() (from, to uint64, ok bool) {
	if e.p1ExtManifest == nil {
		return 0, 0, false
	}
	return e.p1ExtManifest.From + 1, e.p1ExtManifest.To, true
}

// P1PreludeFundedTo returns the funded source head carried by the prelude
// deltas (the SourceTo of a reward delta), 0 when none carries one.
func P1PreludeFundedTo(deltas ...*P1AllocDelta) (uint64, error) {
	var f uint64
	for _, d := range deltas {
		if d.SourceTo == 0 {
			continue
		}
		if f != 0 && f != d.SourceTo {
			return 0, fmt.Errorf("prelude: reward deltas end at different source blocks (%d, %d)", f, d.SourceTo)
		}
		f = d.SourceTo
	}
	return f, nil
}

// P1ExtensionDigest binds an extension: its range, the funder's start
// nonce, the prelude-style digest of funder, gas, fee cap and transfers, and
// the source blocks the transfers are placed in.
func P1ExtensionDigest(from, to, nonce uint64, funder types.Address, gasPerTx uint64, maxFee *uint256.Int, transfers []P1PreludeTransfer, inline []P1InlineBlock) types.Hash {
	d := P1PreludeDigest(funder, gasPerTx, maxFee, transfers)
	buf := make([]byte, 0, 24+32)
	buf = binary.BigEndian.AppendUint64(buf, from)
	buf = binary.BigEndian.AppendUint64(buf, to)
	buf = binary.BigEndian.AppendUint64(buf, nonce)
	buf = append(buf, d[:]...)
	for _, b := range inline {
		buf = binary.BigEndian.AppendUint64(buf, b.Source)
		buf = binary.BigEndian.AppendUint64(buf, uint64(b.Transfers))
	}
	return crypto.Keccak256Hash(buf)
}

// P1SourceRewards sums the body rewards of source blocks from..to per
// address into a reward delta (SourceTo = to). Every block must exist.
func P1SourceRewards(srcTx kv.Tx, from, to uint64) (*P1AllocDelta, error) {
	d := NewP1AllocDelta()
	d.SourceTo = to
	for n := from; n <= to; n++ {
		blk, err := rawdb.ReadBlockByNumber(srcTx, n)
		if err != nil || blk == nil {
			return nil, fmt.Errorf("source block %d missing: %v", n, err)
		}
		bd, ok := blk.Body().(*block.Body)
		if !ok || bd == nil {
			continue
		}
		if _, err := bd.Unread(); err != nil {
			return nil, fmt.Errorf("rewards of source block %d: %w", n, err)
		}
		d.source = n
		for _, r := range bd.Rewards {
			if r.Amount == nil || r.Amount.IsZero() {
				continue
			}
			en := d.entry(r.Address, n)
			en.Wei.Add(&en.Wei, r.Amount)
		}
	}
	return d, nil
}

// p1ExtendPrepare runs before the first batch. On a fresh target it checks
// that the run stays inside the prelude's funded head; on a reserve-mode
// target it refuses a run past the funded head without --p1-extend, and
// with --p1-extend plans the extension (new) or checks the recorded one
// (an interrupted extension run resumed). newExt reports a new extension.
func (e *EngineV2) p1ExtendPrepare(ctx context.Context, resumeBlock uint64) (newExt bool, err error) {
	if err := CheckP1ExtendFlags(&e.cfg); err != nil {
		return false, err
	}
	var fundedTo uint64
	var last *P1ExtensionManifest
	if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
		if v, _ := tx.GetOne(modules.QMDBMeta, p1FundedToKey); len(v) == 8 {
			fundedTo = binary.BigEndian.Uint64(v)
		}
		var err error
		last, err = p1ReadExtRecord(tx)
		return err
	}); err != nil {
		return false, err
	}
	to := e.cfg.ToBlock
	if resumeBlock == 0 {
		if e.cfg.Profile1Extend {
			return false, errors.New("--p1-extend needs a target that already holds replayed blocks")
		}
		f, err := P1PreludeFundedTo(e.cfg.Profile1PreludeDeltas...)
		if err != nil {
			return false, err
		}
		if f > 0 && to > f {
			return false, fmt.Errorf("the prelude pays source rewards through block %d; run --to %d, then extend with --p1-extend", f, f)
		}
		return false, nil
	}
	if fundedTo == 0 {
		if e.cfg.Profile1Extend {
			return false, errors.New("--p1-extend: the target has no funded source head (its genesis is not a replay-p1-genesis --funder-reserve genesis)")
		}
		return false, nil
	}
	// A reserve-mode target: every run uses the rules it was built with.
	if err := e.dstDB.View(ctx, func(tx kv.Tx) error { return e.p1CheckTargetRules(tx) }); err != nil {
		return false, err
	}
	// Skipped source blocks would leave their transactions out, and the
	// funder transfers placed in them unpaid.
	if from := e.cfg.FromBlock; from > resumeBlock+1 {
		return false, fmt.Errorf("--from %d skips source blocks: the target has replayed through block %d", from, resumeBlock)
	}
	if !e.cfg.Profile1Extend {
		if to > fundedTo {
			return false, fmt.Errorf("the target pays source rewards through block %d; --to %d needs --p1-extend", fundedTo, to)
		}
		if last != nil && last.To == fundedTo && resumeBlock > last.From {
			// A run inside or at the end of the last extension, without
			// --p1-extend: its blocks are written; the run completes it.
			if last.Mode != P1ExtensionModeAppend {
				return false, fmt.Errorf("the target is a probe copy (extension %d..%d); resume it with the probe command", last.From+1, last.To)
			}
			if e.cfg.Profile1RepairOut != "" && resumeBlock < last.To {
				return false, fmt.Errorf("--p1-repair-out inside the appended extension %d..%d; probe on a copy of the target before the append", last.From+1, last.To)
			}
			if err := e.p1CheckRecord(ctx, last, true); err != nil {
				return false, err
			}
			if k := len(last.InlineBlocks); k > 0 && last.InlineBlocks[k-1].Source > resumeBlock {
				return false, fmt.Errorf("the extension %d..%d still has funder transfers to pay after source block %d; resume with the --p1-extend command", last.From+1, last.To, resumeBlock)
			}
			e.p1ExtManifest = last
		}
		return false, nil
	}
	if to <= fundedTo {
		// A resumed extension run: the same range and the same transfers.
		if last == nil || last.To != fundedTo || to != last.To || resumeBlock <= last.From {
			return false, fmt.Errorf("--p1-extend: nothing to extend, the target is funded through block %d (checkpoint %d, --to %d)", fundedTo, resumeBlock, to)
		}
		maxFee, err := uint256.FromDecimal(last.MaxFee)
		if err != nil {
			return false, fmt.Errorf("extension record: maxFeePerGas %q: %w", last.MaxFee, err)
		}
		t, err := e.p1ExtendTransfers(ctx, last.From, last.To, maxFee, last.Version > 2 || len(last.InlineBlocks) > 0)
		if err != nil {
			return false, err
		}
		funder := crypto.PubkeyToAddress(e.cfg.Profile1PreludeKey.PublicKey)
		if P1ExtensionDigest(last.From, last.To, last.FunderNonce, funder, P1PreludeGasPerTx(), maxFee, t.transfers, t.inline) != last.Digest {
			return false, fmt.Errorf("--p1-extend: the credits, the funder or the placement of the transfers differ from the extension %d..%d the target recorded (begun by tool %s, commit %s); finish it with the same credits and that tool", last.From+1, last.To, last.ToolVersion, last.ToolCommit)
		}
		if err := e.p1CheckRecord(ctx, last, true); err != nil {
			return false, fmt.Errorf("--p1-extend: %w", err)
		}
		if mode := e.p1RunMode(); mode != last.Mode {
			return false, fmt.Errorf("--p1-extend: the extension %d..%d is a%s %s, this run is a%s %s (--p1-repair-out)",
				last.From+1, last.To, p1Article(last.Mode), last.Mode, p1Article(mode), mode)
		}
		if err := e.p1CheckModeFlags(); err != nil {
			return false, err
		}
		if r := e.cfg.Profile1ExtendProbe; r != nil && (r.HeadHash != last.ExpectedHeadHash || r.ExtensionDigest != last.Digest) {
			return false, fmt.Errorf("--p1-extend-probe: not the probe the extension %d..%d was appended with", last.From+1, last.To)
		}
		if resumeBlock < last.To {
			txs, err := BuildP1TransferTxs(e.cfg.ChainConfig.ChainID, e.cfg.Profile1PreludeKey, t.transfers, P1PreludeGasPerTx(), maxFee, last.FunderNonce)
			if err != nil {
				return false, err
			}
			_, e.p1Inline = p1SplitTransfers(txs, t.inline, e.p1TransfersPerBlock())
		}
		e.p1ExtManifest = last
		return false, nil
	}
	if resumeBlock != fundedTo {
		return false, fmt.Errorf("--p1-extend: the target's checkpoint %d is below its funded source head %d; finish that range first (same command without --p1-extend, --to %d)", resumeBlock, fundedTo, fundedTo)
	}
	if last != nil {
		// The previous extension: same rules, source and genesis, and the
		// target head is the head it ended at.
		if last.To != fundedTo {
			return false, fmt.Errorf("--p1-extend: the previous extension ends at source block %d, the funded head is %d", last.To, fundedTo)
		}
		if last.Mode != P1ExtensionModeAppend {
			return false, fmt.Errorf("--p1-extend: the target is a probe copy (extension %d..%d); extend the real target", last.From+1, last.To)
		}
		if err := e.p1CheckRecord(ctx, last, true); err != nil {
			return false, fmt.Errorf("--p1-extend: previous extension: %w", err)
		}
		// Complete the previous extension if a run stopped before marking
		// it complete, and write its missing manifest files or check the
		// present ones, before this run overwrites its record.
		if err := e.p1ExtendComplete(ctx, last); err != nil {
			return false, fmt.Errorf("--p1-extend: previous extension: %w", err)
		}
	}
	if err := e.p1CheckModeFlags(); err != nil {
		return false, err
	}
	if e.p1RunMode() == P1ExtensionModeAppend && e.cfg.Profile1ExtendProbe == nil {
		return false, errors.New("--p1-extend: an append needs --p1-extend-probe, the result of a probe (--p1-repair-out --p1-probe-out on a copy of the target) with the same credits that found no new credit")
	}
	plan, err := e.p1ExtendPlan(ctx, fundedTo, to)
	if err != nil {
		return false, err
	}
	if plan.manifest.Mode == P1ExtensionModeAppend {
		r := e.cfg.Profile1ExtendProbe
		if err := p1CheckProbe(r, plan.manifest); err != nil {
			return false, err
		}
		plan.manifest.ExpectedHeadNumber, plan.manifest.ExpectedHeadHash = r.HeadNumber, r.HeadHash
	}
	e.p1Ext, e.p1ExtManifest, e.p1Inline = plan, plan.manifest, plan.inline
	return true, nil
}

// CheckP1ExtendFlags checks the extension flags of a profile-1 run before
// it opens anything: --p1-probe-out is for a probe (--p1-extend with
// --p1-repair-out), --p1-extend-probe for an append (--p1-extend without
// --p1-repair-out).
func CheckP1ExtendFlags(cfg *ConfigV2) error {
	probe := cfg.Profile1RepairOut != ""
	switch {
	case cfg.Profile1ProbeOut != "" && (!cfg.Profile1Extend || !probe):
		return errors.New("--p1-probe-out needs --p1-extend and --p1-repair-out (a probe on a copy of the target)")
	case cfg.Profile1ExtendProbe != nil && (!cfg.Profile1Extend || probe):
		return errors.New("--p1-extend-probe needs --p1-extend without --p1-repair-out (the append)")
	case cfg.Profile1Extend && cfg.AutoTopup:
		return errors.New("--auto-topup cannot run with --p1-extend: it would credit senders silently, outside the probe and the post-append check")
	case cfg.Profile1ProbeOut != "" && cfg.Profile1ProbeOut == cfg.Profile1RepairOut:
		return errors.New("--p1-probe-out and --p1-repair-out must be different files")
	}
	return nil
}

// p1CheckModeFlags checks the flags of this run's mode: a probe writes a
// result (--p1-probe-out) and takes none; an append takes one
// (--p1-extend-probe, needed for a new append) and writes none.
func (e *EngineV2) p1CheckModeFlags() error {
	if e.p1RunMode() == P1ExtensionModeProbe {
		if e.cfg.Profile1ProbeOut == "" {
			return errors.New("--p1-extend with --p1-repair-out is a probe and needs --p1-probe-out")
		}
		if e.cfg.Profile1ExtendProbe != nil {
			return errors.New("--p1-extend-probe is for the append, not for a probe (--p1-repair-out)")
		}
		return nil
	}
	if e.cfg.Profile1ProbeOut != "" {
		return errors.New("--p1-probe-out needs --p1-repair-out (a probe on a copy of the target)")
	}
	return nil
}

func p1Article(mode string) string {
	if mode == P1ExtensionModeAppend {
		return "n"
	}
	return ""
}

// p1TransfersPerBlock is how many funder transfers an empty block takes.
func (e *EngineV2) p1TransfersPerBlock() int {
	return P1PreludeTxsPerBlock(e.cfg.ChainConfig.HotStuff.GasLimit, P1PreludeGasPerTx())
}

// p1ExtTransfers are the transfers of an extension in nonce order, by the
// source block that first needs them, then by address.
type p1ExtTransfers struct {
	transfers []P1PreludeTransfer
	inline    []P1InlineBlock // see P1ExtensionManifest.InlineBlocks
	rewards   *P1AllocDelta
	srcHash   types.Hash // source hash of block to
}

// p1ExtendTransfers sums the source rewards of from+1..to and the
// configured credits into the transfer list and, with inline, places the
// transfers into the source blocks. maxFee is their fee cap, P1PreludeMaxFee
// of the base fee after the head: twice that fee.
func (e *EngineV2) p1ExtendTransfers(ctx context.Context, from, to uint64, maxFee *uint256.Int, inline bool) (*p1ExtTransfers, error) {
	if e.cfg.Profile1PreludeKey == nil {
		return nil, errors.New("--p1-extend needs --p1-prelude-funder-key")
	}
	x := new(p1ExtTransfers)
	if err := e.srcDB.View(ctx, func(srcTx kv.Tx) error {
		var err error
		if x.rewards, err = P1SourceRewards(srcTx, from+1, to); err != nil {
			return err
		}
		if x.srcHash, err = rawdb.ReadCanonicalHash(srcTx, to); err != nil {
			return err
		}
		deltas := append([]*P1AllocDelta{x.rewards}, e.cfg.Profile1ExtendCredits...)
		x.transfers = P1PreludeTransfers(deltas...)
		funder := crypto.PubkeyToAddress(e.cfg.Profile1PreludeKey.PublicKey)
		for _, t := range x.transfers {
			if t.To == funder {
				return fmt.Errorf("the funder %s is a reward or credit address", funder.Hex())
			}
		}
		if !inline {
			return nil
		}
		x.inline, err = e.p1PlaceInline(srcTx, deltas, x.transfers, from, to, maxFee, P1PreludeGasPerTx())
		return err
	}); err != nil {
		return nil, fmt.Errorf("--p1-extend: %w", err)
	}
	return x, nil
}

// p1PlaceInline orders transfers by the source block that first needs them,
// then by address, and places them into the source blocks from+1..to.
func (e *EngineV2) p1PlaceInline(srcTx kv.Tx, deltas []*P1AllocDelta, transfers []P1PreludeTransfer, from, to uint64, maxFee *uint256.Int, gasPerTx uint64) ([]P1InlineBlock, error) {
	dueOf := make(map[types.Address]uint64, len(transfers))
	for _, d := range deltas {
		for a, en := range d.Entries {
			// An unknown source block counts as the first one.
			n := min(max(en.SourceBlock, from+1), to)
			if have, ok := dueOf[a]; !ok || n < have {
				dueOf[a] = n
			}
		}
	}
	sort.SliceStable(transfers, func(i, j int) bool { return dueOf[transfers[i].To] < dueOf[transfers[j].To] })
	due := make([]uint64, len(transfers))
	for i, t := range transfers {
		due[i] = dueOf[t.To]
	}
	// The gas limits of a block's source transactions plus its transfers
	// stay within the gas target: every source transaction still fits,
	// and the transfers never raise the base fee. The source
	// transactions of earlier blocks can: a block whose base fee might
	// exceed the fee cap takes no transfer.
	fee, err := newP1FeeBound(e.cfg.ChainConfig, new(uint256.Int).Rsh(maxFee, 1))
	if err != nil {
		return nil, err
	}
	fee.gasPerTx = gasPerTx
	_, inline, err := p1PlaceTransfers(due, from, to, func(n uint64) (int, error) {
		blk, err := rawdb.ReadBlockByNumber(srcTx, n)
		if err != nil || blk == nil {
			return 0, fmt.Errorf("source block %d missing: %v", n, err)
		}
		return fee.room(blk.Transactions(), maxFee)
	})
	return inline, err
}

// p1ExtendPlan plans a new extension of source from+1..to on the target's
// head: genesis check, transfers, fee cap, funder nonce and balance check,
// signed and packed transactions. It writes nothing.
func (e *EngineV2) p1ExtendPlan(ctx context.Context, from, to uint64) (*p1ExtPlan, error) {
	if e.cfg.Profile1PreludeKey == nil {
		return nil, errors.New("--p1-extend needs --p1-prelude-funder-key")
	}
	rules, err := e.p1Rules()
	if err != nil {
		return nil, err
	}
	var srcFromHash types.Hash
	if err := e.srcDB.View(ctx, func(srcTx kv.Tx) error {
		srcFromHash, err = rawdb.ReadCanonicalHash(srcTx, from)
		return err
	}); err != nil {
		return nil, fmt.Errorf("--p1-extend: %w", err)
	}
	key := e.cfg.Profile1PreludeKey
	funder := crypto.PubkeyToAddress(key.PublicKey)
	gas := P1PreludeGasPerTx()
	m := &P1ExtensionManifest{Version: P1ExtensionManifestVersion, From: from, To: to,
		ExtensionBlocks: []uint64{}, Funder: funder,
		ToolVersion: params.VersionWithMeta, ToolCommit: p1ToolCommit(), SourceFromHash: srcFromHash, Rules: rules,
		Mode: e.p1RunMode(), CreditsDigest: P1CreditsDigest(e.cfg.Profile1ExtendCredits...)}
	var maxFee *uint256.Int
	var balance uint256.Int
	if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
		var err error
		if m.GenesisHash, err = e.p1CheckGenesis(tx); err != nil {
			return err
		}
		if m.ReplayHeadBefore, m.HeadHashBefore, m.StateRootBefore, err = p1TargetHead(tx); err != nil {
			return err
		}
		head := rawdb.ReadHeaderByNumber(tx, m.ReplayHeadBefore)
		if head == nil {
			return fmt.Errorf("the target head %d has no header", m.ReplayHeadBefore)
		}
		bf, overflow := uint256.FromBig(misc.CalcBaseFee(e.cfg.ChainConfig, head))
		if overflow {
			return errors.New("base fee overflow")
		}
		maxFee = P1PreludeMaxFee(bf)
		acc, err := state.NewPlainStateReader(tx).ReadAccountData(funder)
		if err != nil {
			return err
		}
		if acc != nil {
			m.FunderNonce, balance = acc.Nonce, acc.Balance
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("--p1-extend: %w", err)
	}
	if p1ExtendVersion2 {
		m.Version = 2
	}
	t, err := e.p1ExtendTransfers(ctx, from, to, maxFee, m.Version > 2)
	if err != nil {
		return nil, err
	}
	transfers, rewards := t.transfers, t.rewards
	m.SourceHeadHash, m.InlineBlocks, m.Transfers = t.srcHash, t.inline, len(transfers)
	required := P1PreludeFunderBalance(transfers, gas, maxFee)
	m.FunderBefore, m.FunderRequired, m.MaxFee = balance.Dec(), required.Dec(), maxFee.Dec()
	if balance.Lt(required) {
		return nil, fmt.Errorf("--p1-extend %d..%d: the funder %s holds %s wei but the %d transfers need %s wei (values plus gas budget); nothing written",
			from+1, to, funder.Hex(), balance.Dec(), len(transfers), required.Dec())
	}
	credits := NewP1AllocDelta()
	for _, d := range e.cfg.Profile1ExtendCredits {
		for a, en := range d.Entries {
			c := credits.entry(a, en.FirstBlock)
			c.Wei.Add(&c.Wei, &en.Wei)
			c.Precreate = c.Precreate || en.Precreate
		}
	}
	for _, en := range credits.Entries {
		if en.Wei.IsZero() {
			continue
		}
		m.CreditAddresses++
		if en.Precreate {
			m.CreditPrecreates++
		}
	}
	m.CreditWei = credits.Total().Dec()
	m.RewardAddresses, m.RewardWei = len(rewards.Entries), rewards.Total().Dec()
	m.Digest = P1ExtensionDigest(from, to, m.FunderNonce, funder, gas, maxFee, transfers, t.inline)
	txs, err := BuildP1TransferTxs(e.cfg.ChainConfig.ChainID, key, transfers, gas, maxFee, m.FunderNonce)
	if err != nil {
		return nil, err
	}
	blocks, inline := p1SplitTransfers(txs, t.inline, e.p1TransfersPerBlock())
	e.log.Info("profile-1 extension planned", "range", fmt.Sprintf("%d-%d", from+1, to), "transfers", len(transfers),
		"blocks", len(blocks), "inlineBlocks", len(inline), "rewardWei", m.RewardWei, "creditWei", m.CreditWei,
		"funderBalance", m.FunderBefore, "required", m.FunderRequired)
	return &p1ExtPlan{manifest: m, blocks: blocks, inline: inline}, nil
}

// p1ExtendWrite writes the planned extension blocks on the target head
// (parentHash, block number) and records the extension; it returns the
// hash of the last block written and the next block number.
func (e *EngineV2) p1ExtendWrite(dstTx kv.RwTx, histAgg *state.HistoryAggregator, qmdbRC *commitment.QMDBRootComputer,
	parentHash types.Hash, number uint64) (types.Hash, uint64, error) {

	p := e.p1Ext
	m := p.manifest
	if number != m.ReplayHeadBefore+1 {
		return parentHash, number, fmt.Errorf("replay profile 1: extension planned on head %d, batch starts at %d", m.ReplayHeadBefore, number)
	}
	defer func() { e.p1PreludeBlock = nil }()
	for _, btxs := range p.blocks {
		e.p1PreludeBlock = btxs
		blk, err := e.p1Block(dstTx, histAgg, qmdbRC, number, parentHash, nil, 0)
		if err != nil {
			return parentHash, number, fmt.Errorf("extension block %d: %w", number, err)
		}
		m.ExtensionBlocks = append(m.ExtensionBlocks, number)
		parentHash = blk.Hash()
		number++
	}
	enc, err := json.Marshal(m)
	if err != nil {
		return parentHash, number, err
	}
	if err := dstTx.Put(modules.QMDBMeta, p1ExtKey, enc); err != nil {
		return parentHash, number, fmt.Errorf("write extension record: %w", err)
	}
	if err := putU64(dstTx, p1FundedToKey, m.To); err != nil {
		return parentHash, number, fmt.Errorf("write funded source head: %w", err)
	}
	// The post-append probe counts this extension from zero.
	if err := putU64(dstTx, p1ExtCheckKey, 0); err != nil {
		return parentHash, number, fmt.Errorf("write extension check: %w", err)
	}
	e.p1ExtCheckBase = 0
	if v, _ := dstTx.GetOne(modules.QMDBMeta, p1RulesKey); len(v) == 0 {
		// A target from before the rules record: the first extension
		// records them, later runs check them.
		if err := e.p1PutRules(dstTx); err != nil {
			return parentHash, number, err
		}
	}
	e.stats.P1Diag.Add("extension_blocks", uint64(len(p.blocks)))
	e.stats.P1Diag.Add("extension_inline_blocks", uint64(len(m.InlineBlocks)))
	e.stats.P1Diag.Add("extension_txs", uint64(m.Transfers))
	e.log.Info("profile-1 extension written", "range", fmt.Sprintf("%d-%d", m.From+1, m.To),
		"blocks", m.ExtensionBlocks, "inlineBlocks", len(m.InlineBlocks), "transfers", m.Transfers)
	e.p1Ext = nil
	return parentHash, number, nil
}

// p1ExtCheckOpen turns the post-append probe on for a run that appends
// an extension or continues an appended one: it counts what a repair pass
// would credit in the range, without changing any state, on top of the
// count the target holds.
func (e *EngineV2) p1ExtCheckOpen(ctx context.Context) error {
	m := e.p1ExtManifest
	if m == nil || m.Mode != P1ExtensionModeAppend || m.Complete || e.p1Repair != nil {
		return nil
	}
	if e.cfg.AutoTopup {
		return errors.New("--auto-topup cannot run inside an appended extension: the post-append check would not count its credits")
	}
	e.p1ExtCheckOn = true
	return e.dstDB.View(ctx, func(tx kv.Tx) error {
		e.p1ExtCheckBase = p1xMetaU64(tx, string(p1ExtCheckKey))
		return nil
	})
}

// p1ExtCheckFlush writes the post-append probe count with the batch.
func (e *EngineV2) p1ExtCheckFlush(tx kv.RwTx) error {
	if !e.p1ExtCheckOn {
		return nil
	}
	if err := putU64(tx, p1ExtCheckKey, e.p1ExtCheckBase+e.p1ExtCheckCount); err != nil {
		return fmt.Errorf("write extension check: %w", err)
	}
	return nil
}

func putU64(tx kv.RwTx, key []byte, v uint64) error {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return tx.Put(modules.QMDBMeta, key, b[:])
}

// p1ExtendVersion2, when set (tests), plans extensions as version 2 did: all
// transfers in extension blocks.
var p1ExtendVersion2 bool

// p1ExtendBeforeComplete, when set (tests), runs before an extension is
// marked complete; an error stands for a crash between the last batch and
// the manifest.
var p1ExtendBeforeComplete func() error

// p1ExtendBeforeManifest, when set (tests), runs after the record is marked
// complete and before the manifest files are written.
var p1ExtendBeforeManifest func() error

// p1ExtendFinish completes this run's extension once the target has
// replayed its last source block H'. Completion is the record in the
// target marked complete and the manifest files matching it: a run that
// finds the range replayed but the record not complete (a crash after the
// last batch) completes it, and a run that finds it complete writes
// missing manifest files and verifies present ones. It never reports
// success with the range replayed and no consistent manifest.
func (e *EngineV2) p1ExtendFinish(ctx context.Context) error {
	m := e.p1ExtManifest
	if m == nil {
		return nil
	}
	var srcHeight uint64
	if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
		srcHeight = p1xMetaU64(tx, "replay_src_height")
		return nil
	}); err != nil {
		return err
	}
	if srcHeight < m.To {
		if e.cfg.ToBlock >= m.To {
			return fmt.Errorf("extension %d..%d: the target has not replayed source block %d", m.From+1, m.To, m.To)
		}
		return nil // the run stops inside the range; a later run completes it
	}
	return e.p1ExtendComplete(ctx, m)
}

func p1xMetaU64(tx kv.Tx, key string) uint64 {
	v, _ := tx.GetOne(modules.QMDBMeta, []byte(key))
	if len(v) < 8 {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

// p1ExtendComplete marks the extension m complete in the target (when it
// is not yet) and writes or verifies its manifest files. The target must
// have replayed exactly through m.To.
func (e *EngineV2) p1ExtendComplete(ctx context.Context, m *P1ExtensionManifest) error {
	if !m.Complete {
		if p1ExtendBeforeComplete != nil {
			if err := p1ExtendBeforeComplete(); err != nil {
				return err
			}
		}
		if err := e.dstDB.Update(ctx, func(tx kv.RwTx) error {
			if h := p1xMetaU64(tx, "replay_src_height"); h != m.To {
				return fmt.Errorf("extension %d..%d: the target has replayed source block %d, not %d", m.From+1, m.To, h, m.To)
			}
			rec, err := p1ReadExtRecord(tx)
			if err != nil {
				return err
			}
			if rec == nil || rec.From != m.From || rec.To != m.To || rec.Digest != m.Digest {
				return fmt.Errorf("extension %d..%d: the target's extension record is another extension", m.From+1, m.To)
			}
			c := *m
			if c.ReplayHeadAfter, c.HeadHashAfter, c.StateRootAfter, err = p1TargetHead(tx); err != nil {
				return err
			}
			acc, err := state.NewPlainStateReader(tx).ReadAccountData(m.Funder)
			if err != nil {
				return err
			}
			after, nonce := new(uint256.Int), uint64(0)
			if acc != nil {
				after, nonce = &acc.Balance, acc.Nonce
			}
			// Each transfer takes one nonce of the funder.
			if want := m.FunderNonce + uint64(m.Transfers); nonce < want {
				return fmt.Errorf("extension %d..%d: the funder's nonce is %d, %d transfers from nonce %d need %d: transfers are unpaid; the extension is not complete (restore the target from its copy before the extension)",
					m.From+1, m.To, nonce, m.Transfers, m.FunderNonce, want)
			}
			c.FunderAfter = after.Dec()
			if c.Mode == P1ExtensionModeAppend {
				// The post-append probe must have found nothing, and the
				// append must have reached the probe's head.
				c.PostAppendNewCredits = p1xMetaU64(tx, string(p1ExtCheckKey))
				if c.PostAppendNewCredits != 0 {
					return fmt.Errorf("extension %d..%d: the post-append probe found %d transactions a repair pass would credit; the extension is not complete (restore the target from its copy before the append and probe again)",
						m.From+1, m.To, c.PostAppendNewCredits)
				}
				if c.ReplayHeadAfter != c.ExpectedHeadNumber || c.HeadHashAfter != c.ExpectedHeadHash {
					return fmt.Errorf("extension %d..%d: the append reached head %d %x, the probe expected %d %x; the extension is not complete (restore the target from its copy before the append)",
						m.From+1, m.To, c.ReplayHeadAfter, c.HeadHashAfter[:8], c.ExpectedHeadNumber, c.ExpectedHeadHash[:8])
				}
			}
			c.Complete = true
			enc, err := json.Marshal(&c)
			if err != nil {
				return err
			}
			if err := tx.Put(modules.QMDBMeta, p1ExtKey, enc); err != nil {
				return fmt.Errorf("write extension record: %w", err)
			}
			*m = c
			return nil
		}); err != nil {
			return err
		}
		e.log.Info("profile-1 extension complete", "range", fmt.Sprintf("%d-%d", m.From+1, m.To),
			"replayHeadAfter", m.ReplayHeadAfter, "headHashAfter", m.HeadHashAfter)
	} else if err := e.dstDB.View(ctx, func(tx kv.Tx) error {
		n, h, _, err := p1TargetHead(tx)
		if err != nil {
			return err
		}
		if n != m.ReplayHeadAfter || h != m.HeadHashAfter {
			return fmt.Errorf("extension %d..%d: the target head %d %x is not the recorded head %d %x",
				m.From+1, m.To, n, h[:8], m.ReplayHeadAfter, m.HeadHashAfter[:8])
		}
		return nil
	}); err != nil {
		return err
	}
	if m.Mode == P1ExtensionModeProbe {
		return e.p1WriteProbeResult(m)
	}
	if p1ExtendBeforeManifest != nil {
		if err := p1ExtendBeforeManifest(); err != nil {
			return err
		}
	}
	return e.p1ExtendWriteManifest(m)
}

// p1WriteProbeResult writes the result of a complete probe to
// --p1-probe-out (a present file must be the same result).
func (e *EngineV2) p1WriteProbeResult(m *P1ExtensionManifest) error {
	path := e.cfg.Profile1ProbeOut
	if path == "" || e.p1Repair == nil {
		return fmt.Errorf("extension %d..%d is a probe: rerun the probe command (--p1-repair-out, --p1-probe-out)", m.From+1, m.To)
	}
	r := &P1ProbeResult{Version: P1ProbeResultVersion, From: m.From, To: m.To, SourceFromHash: m.SourceFromHash,
		SourceHeadHash: m.SourceHeadHash, GenesisHash: m.GenesisHash, Rules: m.Rules, HeadHashBefore: m.HeadHashBefore,
		CreditsDigest: m.CreditsDigest, ExtensionDigest: m.Digest,
		NewCreditAddresses: len(e.p1Repair.Entries), NewCreditWei: e.p1Repair.Total().Dec(),
		HeadNumber: m.ReplayHeadAfter, HeadHash: m.HeadHashAfter, StateRoot: m.StateRootAfter,
		ToolVersion: m.ToolVersion, ToolCommit: m.ToolCommit}
	enc, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if b, err := os.ReadFile(path); err == nil {
		if string(b) != string(enc) {
			return fmt.Errorf("%s exists with another probe result; move it away and rerun", path)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := writeFileAtomic(path, enc); err != nil {
		return err
	}
	e.log.Info("profile-1 extension probe result written", "range", fmt.Sprintf("%d-%d", m.From+1, m.To),
		"newCredits", r.NewCreditAddresses, "headNumber", r.HeadNumber, "headHash", r.HeadHash, "out", path)
	return nil
}

// p1ReadExtRecord reads the extension record of the target, nil if none.
func p1ReadExtRecord(tx kv.Getter) (*P1ExtensionManifest, error) {
	v, _ := tx.GetOne(modules.QMDBMeta, p1ExtKey)
	if len(v) == 0 {
		return nil, nil
	}
	m := new(P1ExtensionManifest)
	if err := json.Unmarshal(v, m); err != nil {
		return nil, fmt.Errorf("read extension record: %w", err)
	}
	if m.Version < p1ExtensionManifestOldest || m.Version > P1ExtensionManifestVersion {
		return nil, fmt.Errorf("extension record %d..%d has format %d, this tool reads %d to %d", m.From+1, m.To, m.Version, p1ExtensionManifestOldest, P1ExtensionManifestVersion)
	}
	return m, nil
}

// p1ExtendWriteManifest writes the manifest of a complete extension into
// the target dir, p1-extension-<H+1>-<H'>.json and its entry in the
// cumulative list (one entry per extension, sorted by From). A file or
// entry already present must equal the record; a missing one is written.
func (e *EngineV2) p1ExtendWriteManifest(m *P1ExtensionManifest) error {
	dir := e.cfg.TargetPath
	enc, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, fmt.Sprintf("p1-extension-%d-%d.json", m.From+1, m.To))
	if b, err := os.ReadFile(path); err == nil {
		var have P1ExtensionManifest
		if err := json.Unmarshal(b, &have); err != nil || !p1ManifestEqual(&have, m) {
			return fmt.Errorf("%s differs from the extension recorded in the target; move it away and rerun", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if err := writeFileAtomic(path, enc); err != nil {
		return err
	}
	listPath := filepath.Join(dir, P1ExtensionsListFile)
	var list []P1ExtensionManifest
	if b, err := os.ReadFile(listPath); err == nil {
		if err := json.Unmarshal(b, &list); err != nil {
			return fmt.Errorf("%s: %w", listPath, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for i := range list {
		if list[i].From != m.From {
			continue
		}
		if !p1ManifestEqual(&list[i], m) {
			return fmt.Errorf("%s: the entry for %d..%d differs from the extension recorded in the target; move the file away and rerun", listPath, m.From+1, m.To)
		}
		return nil
	}
	list = append(list, *m)
	sort.Slice(list, func(i, j int) bool { return list[i].From < list[j].From })
	if enc, err = json.MarshalIndent(list, "", "  "); err != nil {
		return err
	}
	if err := writeFileAtomic(listPath, enc); err != nil {
		return err
	}
	e.log.Info("profile-1 extension manifest written", "range", fmt.Sprintf("%d-%d", m.From+1, m.To),
		"replayHeadBefore", m.ReplayHeadBefore, "replayHeadAfter", m.ReplayHeadAfter, "dir", dir)
	return nil
}

// p1ManifestEqual compares two manifests by their JSON encoding.
func p1ManifestEqual(a, b *P1ExtensionManifest) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

// writeFileAtomic writes data to path through a temporary file and rename.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
