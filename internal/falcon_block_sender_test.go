package internal

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// A block's type 0x05 transactions are checked by their signature under the
// signer of the block's own height, also when the block declares the sender.
func TestVerifyBlockSendersFalcon(t *testing.T) {
	blob, err := os.ReadFile("../common/transaction/testdata/falcon512_wallet_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct{ RawTransaction string }
	if err := json.Unmarshal(blob, &v); err != nil {
		t.Fatal(err)
	}
	config := &params.ChainConfig{ChainID: big.NewInt(94), HomesteadBlock: big.NewInt(0), BerlinBlock: big.NewInt(0), LondonBlock: big.NewInt(0), PQTxBlock: big.NewInt(10)}
	tx := func(change func([]byte)) *transaction.Transaction {
		wire := hexutil.MustDecode(v.RawTransaction)
		if change != nil {
			change(wire)
		}
		tx, err := transaction.DecodeEthereumTransaction(wire)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	sender, err := transaction.Sender(transaction.NewFalconTransactionSigner(config.ChainID), tx(nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		height   int64
		change   func([]byte)
		declared types.Address
		want     bool
	}{
		{name: "good", height: 10, declared: sender, want: true},
		{name: "before pqTxBlock", height: 9, declared: sender},
		{name: "signature changed", height: 10, declared: sender, change: func(b []byte) { b[len(b)-300] ^= 1 }},
		{name: "other sender declared", height: 10, declared: types.Address{0xab}},
	} {
		tx := tx(tc.change)
		tx.SetFrom(tc.declared)
		err := verifyBlockSendersWithHints(transaction.MakeSignerWithTimestamp(config, big.NewInt(tc.height), 0), []*transaction.Transaction{tx}, nil)
		if (err == nil) != tc.want {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
