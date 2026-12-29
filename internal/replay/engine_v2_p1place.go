// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Where the funder's transfers go in the replayed source blocks, and the
// range and rules a funded target is bound to.

package replay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

var (
	// p1FundedToKey (QMDBMeta) is the last source block whose body rewards
	// the funder pays, 8 bytes big endian.
	p1FundedToKey = []byte("replay_p1_funded_to")
	// p1RulesKey (QMDBMeta) is the P1Rules JSON the target is built with.
	p1RulesKey = []byte("replay_p1_rules")
)

// p1CheckRange keeps every run on a funded target inside the source blocks
// whose rewards the funder pays, under the rules the target was built with.
func (e *EngineV2) p1CheckRange(ctx context.Context, resumeBlock uint64) error {
	to := e.cfg.ToBlock
	if resumeBlock == 0 {
		f, err := e.p1FundedTo()
		if err != nil {
			return err
		}
		if f > 0 && to > f {
			return fmt.Errorf("the funder pays source rewards through block %d; --to %d goes past it", f, to)
		}
		return nil
	}
	return e.dstDB.View(ctx, func(tx kv.Tx) error {
		fundedTo := p1xMetaU64(tx, string(p1FundedToKey))
		if fundedTo == 0 {
			return nil
		}
		if err := e.p1CheckTargetRules(tx); err != nil {
			return err
		}
		// Skipped source blocks would leave their transactions out, and the
		// funder transfers placed in them unpaid.
		if from := e.cfg.FromBlock; from > resumeBlock+1 {
			return fmt.Errorf("--from %d skips source blocks: the target has replayed through block %d", from, resumeBlock)
		}
		if to > fundedTo {
			return fmt.Errorf("the funder pays source rewards through block %d; --to %d goes past it", fundedTo, to)
		}
		return nil
	})
}

// P1Rules are the run settings that decide the replayed blocks beyond the
// genesis: every run on a reserve-mode target must use the same ones.
type P1Rules struct {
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
	r := P1Rules{SourceRewards: e.cfg.Profile1SourceRewards,
		FillGaps: e.cfg.FillGaps, GapPeriod: e.cfg.GapPeriod, GapTolerance: e.cfg.GapTolerance, GapMaxBlocks: e.cfg.GapMaxBlocks}
	var err error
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
	have, err := e.p1Rules()
	if err != nil {
		return err
	}
	if have != want {
		return fmt.Errorf("the run's rules differ from the ones the target was built with (same --p1-genesis, --p1-source-rewards and gap flags needed): run %+v, recorded %+v", have, want)
	}
	return nil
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

func p1xMetaU64(tx kv.Tx, key string) uint64 {
	v, _ := tx.GetOne(modules.QMDBMeta, []byte(key))
	if len(v) < 8 {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

func putU64(tx kv.RwTx, key []byte, v uint64) error {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	return tx.Put(modules.QMDBMeta, key, b[:])
}
