// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/params"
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

// transfers returns the payments as transfers in nonce order, how many each
// source block starts with, and their fee cap.
func (f *P1Funding) transfers() ([]P1PreludeTransfer, []P1InlineBlock, *uint256.Int, error) {
	maxFee, err := uint256.FromDecimal(f.MaxFee)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("funding file: maxFeePerGas %q: %w", f.MaxFee, err)
	}
	ts := make([]P1PreludeTransfer, len(f.Payments))
	var blocks []P1InlineBlock
	for i, p := range f.Payments {
		wei, err := uint256.FromDecimal(p.Wei)
		if err != nil || wei.IsZero() {
			return nil, nil, nil, fmt.Errorf("funding file: payment %d to %s: wei %q", i, p.Address.Hex(), p.Wei)
		}
		ts[i] = P1PreludeTransfer{To: p.Address, Wei: *wei}
		last := len(blocks) - 1
		switch {
		case p.Block == 0 || p.Block > f.SourceTo || last >= 0 && p.Block < blocks[last].Source:
			return nil, nil, nil, fmt.Errorf("funding file: payment %d is in block %d: not 1..%d in ascending order", i, p.Block, f.SourceTo)
		case last >= 0 && p.Block == blocks[last].Source:
			blocks[last].Transfers++
		default:
			blocks = append(blocks, P1InlineBlock{Source: p.Block, Transfers: 1})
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
		if _, over := sum.AddOverflow(sum, &ts[i].Wei); over {
			return nil, errors.New("funding file: the payments overflow 256 bits")
		}
	}
	return sum, nil
}

// plan signs the payments.
func (f *P1Funding) plan(chainID *big.Int, key *ecdsa.PrivateKey) (*p1FirstFunding, error) {
	ts, blocks, maxFee, err := f.transfers()
	if err != nil {
		return nil, err
	}
	var txs []*transaction.Transaction
	if txs, err = BuildP1PreludeTxs(chainID, key, ts, f.GasPerTx, maxFee); err != nil {
		return nil, err
	}
	return &p1FirstFunding{txs: txs, inline: blocks, perBlock: 1,
		digest: P1ExtensionDigest(0, f.SourceTo, 0, crypto.PubkeyToAddress(key.PublicKey), f.GasPerTx, maxFee, ts, blocks)}, nil
}

// P1RoomBound tells how many funder transfers fit at the start of each source
// block, block 1 first (see p1FeeBound).
type P1RoomBound struct {
	fee    *p1FeeBound
	maxFee *uint256.Int
}

// NewP1RoomBound starts at the genesis base fee.
func NewP1RoomBound(cfg *params.ChainConfig, genesisBaseFee *uint256.Int, gasPerTx uint64) (*P1RoomBound, error) {
	maxFee := P1PreludeMaxFee(genesisBaseFee)
	fee, err := newP1FeeBound(cfg, new(uint256.Int).Rsh(maxFee, 1))
	if err != nil {
		return nil, err
	}
	fee.gasPerTx = gasPerTx
	return &P1RoomBound{fee: fee, maxFee: maxFee}, nil
}

// Next is the room of the next source block, which holds txs.
func (b *P1RoomBound) Next(txs []*transaction.Transaction) (int, error) {
	return b.fee.room(txs, b.maxFee)
}

// MaxFee is the fee cap of the transfers.
func (b *P1RoomBound) MaxFee() *uint256.Int { return b.maxFee }

// p1FundedTo is the source head the configured payments reach, 0 without any.
func (e *EngineV2) p1FundedTo() (uint64, error) {
	if e.cfg.Profile1Funding != nil {
		return e.cfg.Profile1Funding.SourceTo, nil
	}
	return P1PreludeFundedTo(e.cfg.Profile1PreludeDeltas...)
}
