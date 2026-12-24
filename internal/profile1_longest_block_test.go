// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/lib/common/fixedgas"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/params"
)

// Full blocks of every kind that has many bytes for its gas pass the vote check, are
// executed, and are no longer than Profile1LongestBlock, by a factor of two and more.
func TestProfile1LongestBlock(t *testing.T) {
	const maxTx = fixedgas.MaxTxnGasLimit
	key, sender := v3Key(t)
	wide := new(uint256.Int).Lsh(uint256.NewInt(1), 127)  // of a fee field
	value := new(uint256.Int).Lsh(uint256.NewInt(1), 232) // the sum of all has to fit
	other := types.Address{0x01, 0x02}
	// An authorization of full width that doesn't count: it is paid for all the same.
	ff := new(uint256.Int).SetAllOne()
	auth := &transaction.Authorization{ChainID: *ff, Address: other, Nonce: 1<<64 - 1, V: uint256.NewInt(255), R: ff, S: ff}

	const base = params.TxBaseCostEIP2780 // a transaction to its sender
	const perKey = params.TxAccessListStorageKeyGasEIP8038 + params.AccessListStorageKeyBytes*params.AccessListBytesSurchargeEIP7981
	kinds := []struct {
		name string
		gas  uint64 // of one transaction, at most
		tx   func(nonce, gas uint64) transaction.TxData
	}{
		{"zero calldata", maxTx, func(nonce, gas uint64) transaction.TxData {
			return &transaction.DynamicFeeTx{ChainID: uint256.NewInt(0), Nonce: nonce, GasTipCap: uint256.NewInt(1), GasFeeCap: wide, Gas: gas,
				To: &sender, Value: uint256.NewInt(0), Data: make([]byte, (gas-base)/64)}
		}},
		{"zero calldata and authorizations", maxTx, func(nonce, gas uint64) transaction.TxData {
			zeros := (gas - base) / 64
			auths := make([]*transaction.Authorization, (gas-base-4*zeros)/params.TxAuthBaseCostEIP2780)
			for i := range auths {
				auths[i] = auth
			}
			if len(auths) == 0 {
				auths, zeros = append(auths, auth), 0
			}
			return &transaction.SetCodeTx{ChainID: uint256.NewInt(0), Nonce: nonce, GasTipCap: uint256.NewInt(1), GasFeeCap: wide, Gas: gas,
				To: &sender, Value: uint256.NewInt(0), Data: make([]byte, zeros), AuthList: auths}
		}},
		{"zero calldata and access list", maxTx, func(nonce, gas uint64) transaction.TxData {
			keys := make([]types.Hash, (gas-base)/2/perKey)
			return &transaction.DynamicFeeTx{ChainID: uint256.NewInt(0), Nonce: nonce, GasTipCap: uint256.NewInt(1), GasFeeCap: wide, Gas: gas,
				To: &sender, Value: uint256.NewInt(0), AccessList: transaction.AccessList{{Address: other, StorageKeys: keys}},
				Data: make([]byte, ((gas-base)/2-1280)/64)}
		}},
		{"transfers", 21000, func(nonce, gas uint64) transaction.TxData {
			return &transaction.LegacyTx{Nonce: nonce, GasPrice: uint256.NewInt(2e9), Gas: gas, To: &other, Value: uint256.NewInt(1)}
		}},
		{"transfers to the sender, all fields wide", base, func(nonce, gas uint64) transaction.TxData {
			return &transaction.DynamicFeeTx{ChainID: uint256.NewInt(0), Nonce: nonce, GasTipCap: uint256.NewInt(1), GasFeeCap: wide, Gas: gas,
				To: &sender, Value: value}
		}},
	}
	for _, gasLimit := range []uint64{30_000_000, 480_000_000} {
		for _, k := range kinds {
			t.Run(fmt.Sprintf("%dM/%s", gasLimit/1_000_000, k.name), func(t *testing.T) {
				r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{sender: {Balance: "0x7" + string(bytes.Repeat([]byte("0"), 63))}})
				chainID, _ := uint256.FromBig(r.cfg.ChainID)
				var txs []*transaction.Transaction
				least := k.gas
				if k.gas == maxTx {
					least = base + 20_000
				}
				left := gasLimit
				for left >= least {
					data := k.tx(uint64(len(txs)), minGas(k.gas, left))
					switch d := data.(type) {
					case *transaction.DynamicFeeTx:
						d.ChainID = chainID
					case *transaction.SetCodeTx:
						d.ChainID = chainID
					}
					tx, err := transaction.SignTx(transaction.NewTx(data), r.signer, key)
					require.NoError(t, err)
					txs, left = append(txs, tx), left-tx.Gas()
				}
				hdr := isoundHeader(r)
				hdr.GasLimit = gasLimit
				hdr.Extra = bytes.Repeat([]byte{0xff}, 4096) // B1
				require.NoError(t, isoundCheck(r, hdr, txs))
				receipts, failed, err, _ := isoundImport(r, hdr, txs)
				require.NoError(t, err)
				require.Equal(t, -1, failed)
				require.Len(t, receipts, len(txs))

				rewards, ok := Profile1HeaderRewards(r.cfg, hdr)
				require.True(t, ok)
				size := func(txs []*transaction.Transaction) uint64 {
					enc, err := rlp.EncodeToBytes(block.NewBlockFromReceipt(hdr, txs, nil, receipts, rewards))
					require.NoError(t, err)
					return uint64(len(enc))
				}
				all, fixed := size(txs), size(nil)
				longest := params.Profile1LongestBlock(gasLimit, params.Profile1MaxBlockBytes)
				t.Logf("%d transactions, %d bytes, %d of them without gas, one for %.1f gas; the bound is %d",
					len(txs), all, fixed, float64(gasLimit)/float64(all-fixed), longest)
				require.Less(t, fixed, uint64(8<<10))
				require.Less(t, 2*all, longest)
				require.Less(t, float64(all-fixed), 0.0405*float64(gasLimit))
			})
		}
	}
}

func TestProfile1LongestBlockFormula(t *testing.T) {
	const most = params.Profile1MaxBlockBytes
	require.Equal(t, uint64(3_131_072), params.Profile1LongestBlock(30_000_000, most))
	require.Equal(t, uint64(48_131_072), params.Profile1LongestBlock(480_000_000, most))
	require.Equal(t, uint64(most), params.Profile1LongestBlock(1<<62, most))
}
