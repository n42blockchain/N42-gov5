// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The funding of a profile-1 replay. The genesis holds one funder; every
// other coin of the source is an ordinary signed transfer from it, at the
// start of the source block the funding file names (replay-p1-genesis finds
// them). Nonces run in file order. The transfers stay within the gas target,
// so they never raise the base fee and every source transaction still fits.
//
// The tip is one wei, not zero: a zero tip touches an empty coinbase without
// crediting it, so every transfer would delete it again (EIP-161), and each
// deletion drops the whole replay read cache (CachedStateWriter).

package replay

import (
	"context"
	"crypto/ecdsa"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

var (
	// p1FundingKey (QMDBMeta) records the funding a target was built with:
	// 0(8) || transfers(8) || digest(32). A resumed run checks it.
	p1FundingKey = []byte("replay_p1_prelude")
	// p1FundedToKey (QMDBMeta) is the last source block whose body rewards
	// the funder pays, 8 bytes big endian.
	p1FundedToKey = []byte("replay_p1_funded_to")
	// p1RulesKey (QMDBMeta) is the P1Rules JSON the target is built with.
	p1RulesKey = []byte("replay_p1_rules")
)

// P1FundingVersion is the format version of the funding file.
const P1FundingVersion = 1

// P1Payment is one transfer from the funder, at the start of source block
// Block. An address can have more than one.
type P1Payment struct {
	Block   uint64        `json:"block"`
	Address types.Address `json:"address"`
	Wei     string        `json:"wei"`
}

// P1Funding is every payment of a replay (replay-p1-genesis --funding-out),
// in nonce order: the source's genesis balances, the rewards and the tips,
// each at the block where the source has the account.
type P1Funding struct {
	Version  int         `json:"version"`
	SourceTo uint64      `json:"sourceTo"` // the rewards are paid through this source block
	GasPerTx uint64      `json:"gasPerTx"`
	MaxFee   string      `json:"maxFeePerGas"`
	Payments []P1Payment `json:"payments"`
}

// ReadP1Funding reads a funding file.
func ReadP1Funding(path string) (*P1Funding, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := new(P1Funding)
	if err := json.Unmarshal(raw, f); err != nil {
		return nil, fmt.Errorf("funding file %s: %w", path, err)
	}
	if f.Version != P1FundingVersion || f.SourceTo == 0 || f.GasPerTx < params.TxGas {
		return nil, fmt.Errorf("funding file %s: version %d, source head %d, gas %d", path, f.Version, f.SourceTo, f.GasPerTx)
	}
	_, _, _, err = f.transfers()
	return f, err
}

// p1Transfer is one payment, read.
type p1Transfer struct {
	to  types.Address
	wei uint256.Int
}

// p1Start is a source block whose replayed block starts with n transfers.
type p1Start struct {
	source uint64
	n      int
}

// transfers returns the payments as transfers in nonce order, how many each
// source block starts with, and their fee cap.
func (f *P1Funding) transfers() ([]p1Transfer, []p1Start, *uint256.Int, error) {
	maxFee, err := uint256.FromDecimal(f.MaxFee)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("funding file: maxFeePerGas %q: %w", f.MaxFee, err)
	}
	ts := make([]p1Transfer, len(f.Payments))
	var blocks []p1Start
	for i, p := range f.Payments {
		wei, err := uint256.FromDecimal(p.Wei)
		if err != nil || wei.IsZero() {
			return nil, nil, nil, fmt.Errorf("funding file: payment %d to %s: wei %q", i, p.Address.Hex(), p.Wei)
		}
		ts[i] = p1Transfer{to: p.Address, wei: *wei}
		last := len(blocks) - 1
		switch {
		case p.Block == 0 || p.Block > f.SourceTo || last >= 0 && p.Block < blocks[last].source:
			return nil, nil, nil, fmt.Errorf("funding file: payment %d is in block %d: not 1..%d in ascending order", i, p.Block, f.SourceTo)
		case last >= 0 && p.Block == blocks[last].source:
			blocks[last].n++
		default:
			blocks = append(blocks, p1Start{source: p.Block, n: 1})
		}
	}
	return ts, blocks, maxFee, nil
}

// Need is the balance the funder needs: every payment, and gas at the fee cap.
func (f *P1Funding) Need() (*uint256.Int, error) {
	ts, _, maxFee, err := f.transfers()
	if err != nil {
		return nil, err
	}
	sum := new(uint256.Int).Mul(maxFee, uint256.NewInt(f.GasPerTx))
	sum.Mul(sum, uint256.NewInt(uint64(len(ts))))
	for i := range ts {
		if _, over := sum.AddOverflow(sum, &ts[i].wei); over {
			return nil, errors.New("funding file: the payments overflow 256 bits")
		}
	}
	return sum, nil
}

// p1FunderMaxFee is the fee cap of a transfer: twice the genesis base fee.
func p1FunderMaxFee(genesisBaseFee *uint256.Int) *uint256.Int {
	bf := uint256.NewInt(1_000_000_000) // for a genesis without a base fee
	if genesisBaseFee != nil && !genesisBaseFee.IsZero() {
		bf = genesisBaseFee.Clone()
	}
	return bf.Lsh(bf, 1)
}

// sign returns the signed transfers by source block, and the digest that
// binds the funder, the gas parameters and every payment with its block.
func (f *P1Funding) sign(chainID *big.Int, key *ecdsa.PrivateKey) (map[uint64][]*transaction.Transaction, types.Hash, error) {
	ts, starts, maxFee, err := f.transfers()
	if err != nil {
		return nil, types.Hash{}, err
	}
	cid, overflow := uint256.FromBig(chainID)
	if overflow {
		return nil, types.Hash{}, errors.New("funding: chain id overflow")
	}
	funder, signer := crypto.PubkeyToAddress(key.PublicKey), transaction.LatestSignerForChainID(chainID)
	txs := make([]*transaction.Transaction, len(ts))
	fee := maxFee.Bytes32()
	list := append(binary.BigEndian.AppendUint64(append([]byte(nil), funder[:]...), f.GasPerTx), fee[:]...)
	for i := range ts {
		if ts[i].to == funder {
			return nil, types.Hash{}, fmt.Errorf("funding: the funder %s is to be paid itself", funder.Hex())
		}
		txs[i], err = transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID:   cid.Clone(),
			Nonce:     uint64(i),
			GasTipCap: uint256.NewInt(1),
			GasFeeCap: maxFee.Clone(),
			Gas:       f.GasPerTx,
			To:        &ts[i].to,
			Value:     ts[i].wei.Clone(),
		}), signer, key)
		if err != nil {
			return nil, types.Hash{}, fmt.Errorf("funding: sign transfer %d: %w", i, err)
		}
		wei := ts[i].wei.Bytes32()
		list = append(append(list, ts[i].to[:]...), wei[:]...)
	}
	in := make(map[uint64][]*transaction.Transaction, len(starts))
	listed := crypto.Keccak256Hash(list)
	head := append(binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(make([]byte, 8, 56), f.SourceTo), 0), listed[:]...)
	for _, b := range starts {
		in[b.source], txs = txs[:b.n:b.n], txs[b.n:]
		head = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(head, b.source), uint64(b.n))
	}
	return in, crypto.Keccak256Hash(head), nil
}

// p1Fund signs this run's transfers for p1Block, once per run. A fresh target
// records them and the rules it is built with; a target that has blocks must
// have been built with the same ones.
func (e *EngineV2) p1Fund(tx kv.RwTx, fresh bool) error {
	if e.p1Funded {
		return nil
	}
	have, err := tx.GetOne(modules.QMDBMeta, p1FundingKey)
	if err != nil {
		return err
	}
	f := e.cfg.Profile1Funding
	if f == nil {
		if len(have) > 0 {
			return errors.New("replay profile 1: the target was built with a funding file; pass the same --p1-funding and --p1-prelude-funder-key")
		}
		e.p1Funded = true
		return nil
	}
	var digest types.Hash
	if e.p1Transfers, digest, err = f.sign(e.cfg.ChainConfig.ChainID, e.cfg.Profile1FunderKey); err != nil {
		return err
	}
	if !fresh {
		if len(have) != 48 || types.BytesToHash(have[16:]) != digest {
			return errors.New("replay profile 1: the target's funding differs from --p1-funding / --p1-prelude-funder-key")
		}
		e.p1Funded = true
		return nil
	}
	mark := binary.BigEndian.AppendUint64(make([]byte, 8, 48), uint64(len(f.Payments)))
	if err := tx.Put(modules.QMDBMeta, p1FundingKey, append(mark, digest[:]...)); err != nil {
		return fmt.Errorf("write funding marker: %w", err)
	}
	if err := putU64(tx, p1FundedToKey, f.SourceTo); err != nil {
		return fmt.Errorf("write funded source head: %w", err)
	}
	if err := e.p1PutRules(tx); err != nil {
		return err
	}
	e.p1Funded = true
	e.stats.P1Diag.Add("funding_blocks", uint64(len(e.p1Transfers)))
	e.stats.P1Diag.Add("funding_txs", uint64(len(f.Payments)))
	e.log.Info("profile-1 funding", "blocks", len(e.p1Transfers), "transfers", len(f.Payments),
		"funder", crypto.PubkeyToAddress(e.cfg.Profile1FunderKey.PublicKey).Hex())
	return nil
}

// p1CheckRange keeps every run on a funded target inside the source blocks
// whose rewards the funder pays, under the rules the target was built with.
func (e *EngineV2) p1CheckRange(ctx context.Context, resumeBlock uint64) error {
	to := e.cfg.ToBlock
	if resumeBlock == 0 {
		if f := e.cfg.Profile1Funding; f != nil && to > f.SourceTo {
			return fmt.Errorf("the funder pays source rewards through block %d; --to %d goes past it", f.SourceTo, to)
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
// genesis: every run on a funded target must use the same ones.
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

// P1RoomBound tells how many funder transfers fit at the start of each source
// block, block 1 first (see p1FeeBound).
type P1RoomBound struct {
	fee    *p1FeeBound
	maxFee *uint256.Int
}

// NewP1RoomBound starts at the genesis base fee.
func NewP1RoomBound(cfg *params.ChainConfig, genesisBaseFee *uint256.Int, gasPerTx uint64) (*P1RoomBound, error) {
	maxFee := p1FunderMaxFee(genesisBaseFee)
	fee, err := newP1FeeBound(cfg, new(uint256.Int).Rsh(maxFee, 1), gasPerTx)
	if err != nil {
		return nil, err
	}
	return &P1RoomBound{fee: fee, maxFee: maxFee}, nil
}

// Next is the room of the next source block, which holds txs.
func (b *P1RoomBound) Next(txs []*transaction.Transaction) (int, error) {
	return b.fee.room(txs, b.maxFee)
}

// MaxFee is the fee cap of the transfers.
func (b *P1RoomBound) MaxFee() *uint256.Int { return b.maxFee }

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
func newP1FeeBound(cfg *params.ChainConfig, baseFee *uint256.Int, gasPerTx uint64) (*p1FeeBound, error) {
	b := &p1FeeBound{cfg: cfg, prev: baseFee, cur: baseFee, gasPerTx: gasPerTx}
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
