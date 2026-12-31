package main

import (
	"context"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func tipReceipts(cumulative ...uint64) block.Receipts {
	var rs block.Receipts
	for _, c := range cumulative {
		r := &block.Receipt{Type: transaction.DynamicFeeTxType, Status: 1, CumulativeGasUsed: c}
		r.Bloom = block.CreateBloom(block.Receipts{r})
		rs = append(rs, r)
	}
	return rs
}

// Three transactions with three tips: a transfer, one whose calldata floor
// (22,080) is above what the source charged (21,432), one capped by its fee cap.
func TestBlockTip(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	var txs []*transaction.Transaction
	for i, x := range []struct{ tip, cap, data uint64 }{{3, 100, 0}, {5, 100, 27}, {50, 17, 0}} {
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{ChainID: uint256.NewInt(94), Nonce: uint64(i),
			GasTipCap: uint256.NewInt(x.tip), GasFeeCap: uint256.NewInt(x.cap), Gas: 30000, To: &types.Address{1}, Value: uint256.NewInt(0),
			Data: []byte(strings.Repeat("x", int(x.data)))}), transaction.LatestSignerForChainID(big.NewInt(94)), key)
		require.NoError(t, err)
		txs = append(txs, tx)
	}
	own := tipReceipts(21000, 42432, 63432)
	h := &block.Header{Number: uint256.NewInt(7), Difficulty: uint256.NewInt(0), GasLimit: 30_000_000, GasUsed: 63432, BaseFee: uint256.NewInt(7), Extra: make([]byte, 32)}
	h = block.NewBlockFromReceipt(h, txs, nil, own, nil).Header().(*block.Header) // with its roots
	require.Equal(t, hash.DeriveSha(own), h.ReceiptHash)
	seal, err := crypto.Sign(apos.SealHash(h).Bytes(), key)
	require.NoError(t, err)
	h.Extra = append(h.Extra, seal...)
	blk := block.NewBlockFromReceipt(h, txs, nil, own, nil).(*block.Block)

	for name, x := range map[string]struct {
		src, gas block.Receipts
		fails    string
	}{
		"the source's receipts":            {src: own},
		"a replay without the floor":       {gas: own},
		"a replay with floor and transfer": {gas: tipReceipts(21000, 42000, 64080, 85080)},
		"no receipts":                      {fails: "0 receipts for 3 transactions"},
		"too few in the source":            {src: own[:2], gas: own, fails: "2 receipts for 3 transactions"},
		"another gas":                      {gas: tipReceipts(21000, 42431, 63432), fails: "receipts root"},
	} {
		t.Run(name, func(t *testing.T) {
			dbs := []kv.RwDB{memdb.NewTestDB(t), memdb.NewTestDB(t)}
			for i, rs := range []block.Receipts{x.src, x.gas} {
				if len(rs) > 0 {
					require.NoError(t, dbs[i].Update(context.Background(), func(tx kv.RwTx) error { return rawdb.WriteReceipts(tx, 7, rs) }))
				}
			}
			src, err := dbs[0].BeginRo(context.Background())
			require.NoError(t, err)
			defer src.Rollback()
			gas, err := dbs[1].BeginRo(context.Background())
			require.NoError(t, err)
			defer gas.Rollback()
			who, tip, err := blockTip(src, gas, blk)
			if x.fails != "" {
				require.ErrorContains(t, err, "source block 7")
				require.ErrorContains(t, err, x.fails)
				return
			}
			require.NoError(t, err)
			require.Equal(t, crypto.PubkeyToAddress(key.PublicKey), who)
			require.Equal(t, uint64(21000*3+21432*5+21000*10), tip.Uint64())
		})
	}
	_, _, err = blockTip(nil, nil, block.NewBlockFromReceipt(&block.Header{Number: uint256.NewInt(8)}, nil, nil, nil, nil).(*block.Block))
	require.NoError(t, err) // no transactions: nothing is read
}

// The real source of chain 94, with the receipts of a chain replayed from it.
// The sums of the first part are also what the source's own state gives the
// three producers at block 11,904,401, with the one payment out of them.
func TestChain94SourceTips(t *testing.T) {
	src, gas := os.Getenv("N42_REPLAY_SOURCE"), os.Getenv("N42_REPLAY_GAS_FROM")
	if src == "" || gas == "" {
		t.Skip("N42_REPLAY_SOURCE and N42_REPLAY_GAS_FROM name no datadirs")
	}
	const stateEnd, to = 11_904_401, 14_801_923
	type part struct {
		who  string
		late bool
	}
	sums, first := map[part]*uint256.Int{}, map[string]uint64{}
	require.NoError(t, readSource(src, gas, to, func(b *sourceBlock) error {
		if b.tip.Amount.IsZero() {
			return nil
		}
		k := part{b.tip.Address.Hex(), b.number > stateEnd}
		if sums[k] == nil {
			sums[k] = new(uint256.Int)
		}
		if first[k.who] == 0 {
			first[k.who] = b.number
		}
		sums[k].Add(sums[k], b.tip.Amount)
		return nil
	}))
	got := map[part]string{}
	for k, v := range sums {
		got[k] = v.Dec()
	}
	const a, b, c = "0xa2142AB3f25eAa9985F22C3f5B1fF9FA378dac21", "0xB2a2d10a0b374d7f536dd403e8C0bcBeD6837666", "0x6E6d28153cFD8311494a765922bc0f38D30B6165"
	require.Equal(t, map[part]string{
		{a, false}: "1939683792043013996",
		{b, false}: "177908659646318384095",
		{c, false}: "290824437068049720314",
		{c, true}:  "162389659644800347480",
	}, got)
	require.Equal(t, map[string]uint64{a: 83, b: 746917, c: 5365941}, first)
}
