package main

import (
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"google.golang.org/protobuf/proto"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

func TestIsolateHistoricalGas(t *testing.T) {
	_, db := memdb.NewTestTx(t)
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	from := crypto.PubkeyToAddress(key.PublicKey)
	a := account.NewAccount()
	a.Initialised = true
	a.Balance.SetUint64(1e18)
	enc, err := proto.Marshal(a.ToProtoMessage())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put(modules.Account, from[:], enc); err != nil {
		t.Fatal(err)
	}
	old := *params.TestChainConfig
	old.GlamsterdamTime = big.NewInt(101)
	early := old
	early.GlamsterdamTime = big.NewInt(100)
	h := &block.Header{Number: uint256.NewInt(1), Time: 100, GasLimit: 30000000, Difficulty: uint256.NewInt(1)}
	contract := crypto.CreateAddress(from, 0)
	fresh := types.HexToAddress("0x12345")
	// Deploy 64 bytes of runtime code that sets slot zero to one.
	init := append([]byte{0x60, 64, 0x60, 12, 0x60, 0, 0x39, 0x60, 64, 0x60, 0, 0xf3}, make([]byte, 64)...)
	copy(init[12:], []byte{0x60, 1, 0x60, 0, 0x55})
	var txs []*transaction.Transaction
	for i, x := range []*transaction.LegacyTx{
		{Gas: 250000, Data: init},
		{To: &contract, Gas: 45000},
		{To: &contract, Gas: 30000},
		{To: &fresh, Gas: 21000, Value: uint256.NewInt(5)},
	} {
		x.Nonce = uint64(i)
		x.GasPrice = uint256.NewInt(1)
		if x.Value == nil {
			x.Value = new(uint256.Int)
		}
		tx, err := transaction.SignTx(transaction.NewTx(x), transaction.NewEIP155Signer(old.ChainID), key)
		if err != nil {
			t.Fatal(err)
		}

		txs = append(txs, tx)
	}
	b := block.NewBlock(h, txs).(*block.Block)
	for i, want := range []uint64{0, 0, 1, 0} {
		original, limit := txs[i].Hash(), txs[i].Gas()
		for _, tc := range []struct {
			name   string
			cfg    *params.ChainConfig
			status uint64
		}{{"source", &old, 1}, {"early", &early, want}} {
			r, err := run(tc.name, &old, tc.cfg, db, 1, h, b, i, true)
			if err != nil {
				t.Fatalf("%s tx %d: %v", tc.name, i, err)
			}
			if r.Status != tc.status {
				t.Errorf("%s tx %d status=%d want %d", tc.name, i, r.Status, tc.status)
			}
			if i == 2 && (r.GasUsed == 21000 || r.GasUsed == 15000) {
				t.Error("dependent call ran against missing code")
			}
			if txs[i].Hash() != original || txs[i].Gas() != limit {
				t.Fatal("changed signed transaction")
			}
		}
	}

	// An invalid intrinsic limit yields no receipt, unlike a failed SSTORE.
	low := transaction.NewTx(&transaction.LegacyTx{From: &from, To: &fresh, Gas: 20999, GasPrice: uint256.NewInt(1), Value: new(uint256.Int)})
	invalid := block.NewBlock(h, []*transaction.Transaction{low}).(*block.Block)
	if r, err := run("below intrinsic", &old, &old, db, 1, h, invalid, 0, true); r != nil || !errors.Is(err, internal.ErrIntrinsicGas) {
		t.Fatalf("receipt=%v err=%v", r, err)
	}
}

func TestCheckReceipt(t *testing.T) {
	got := &block.Receipt{Status: 1, CumulativeGasUsed: 21000}
	if err := checkReceipt(got, block.Receipts{got}, 0); err != nil {
		t.Fatal(err)
	}
	for _, stored := range []block.Receipts{nil, {nil}, {{Status: 0, CumulativeGasUsed: 21000}}, {{Status: 1, CumulativeGasUsed: 21001}}, {{Status: 1, CumulativeGasUsed: 21000, Logs: []*block.Log{{Data: []byte{1}}}}}} {
		if checkReceipt(got, stored, 0) == nil {
			t.Fatalf("accepted mismatched receipt %v", stored)
		}
	}
}
