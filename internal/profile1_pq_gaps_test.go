package internal

import (
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"
)

// The shared vectors of PQ-1 amendment 8: blocks of one type 0x05 transaction
// for chain id 1 with a base fee of 7. A refusal must have the reason the
// case's name gives.
func TestProfile1PQGapVectors(t *testing.T) {
	blob, err := os.ReadFile("testdata/profile1/pq/gaps.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Name         string
			GasLimit     uint64
			Transactions []hexutil.Bytes
			Valid        bool
		}
	}
	if err := json.Unmarshal(blob, &file); err != nil {
		t.Fatal(err)
	}
	reasons := map[string]string{
		"an empty string as a 14th field":                             "rlp",
		"an empty list as a 14th field":                               "rlp",
		"the same with the access list put in after the signature":    "signature",
		"the same with the access list taken out after the signature": "signature",
		"20,999 gas, one too few":                                     "intrinsic gas",
		"a fee of 6, one below the base fee":                          "fee",
	}
	if len(file.Cases) != 8 {
		t.Fatalf("%d cases, want 8", len(file.Cases))
	}
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) {
			err := judgePQGapBlock(t, c.GasLimit, c.Transactions)
			if (err == nil) != c.Valid {
				t.Fatalf("valid %v, want %v: %v", err == nil, c.Valid, err)
			}
			if want := reasons[c.Name]; !c.Valid && (want == "" || !strings.Contains(strings.ToLower(err.Error()), want)) {
				t.Fatalf("refused for %q, want %q", err, want)
			}
		})
	}
}

func judgePQGapBlock(t *testing.T, gasLimit uint64, raws []hexutil.Bytes) error {
	t.Helper()
	account := conf.GenesisAccount{Balance: "1000000000000000000"}
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{
		types.HexToAddress("0x7926ef8762a509d12e13a271d40781a08d0ea47e"): account,
		types.HexToAddress("0xc94e7ef1d61d8267f0a5c854f7e0447c008084c0"): account,
	})
	cfg := *r.cfg
	cfg.ChainID, cfg.PQTxBlock = big.NewInt(1), big.NewInt(0)
	header := &block.Header{
		ParentHash:       r.parent.Hash(),
		Coinbase:         r.coinbase,
		Number:           uint256.NewInt(1),
		GasLimit:         gasLimit,
		Time:             r.parent.Time + 1,
		BaseFee:          uint256.NewInt(7),
		Difficulty:       uint256.NewInt(0),
		ParentBeaconRoot: &types.Hash{},
	}
	var txs []*transaction.Transaction
	for _, raw := range raws {
		tx, err := transaction.DecodeEthereumTransaction(raw)
		if err != nil {
			return err
		}
		if err := CheckProfile1TxType(&cfg, 1, tx.Type()); err != nil {
			return err
		}
		txs = append(txs, tx)
	}
	if err := verifyBlockSendersWithHints(transaction.MakeSignerWithTimestamp(&cfg, big.NewInt(1), header.Time), txs, nil); err != nil {
		return err
	}
	ibs := state.New(state.NewPlainStateReader(r.tx))
	ibs.ApplyUnchangedAccountRule(&cfg, header.Time)
	gp := new(common.GasPool).AddGas(header.GasLimit)
	var used uint64
	for i, tx := range txs {
		ibs.Prepare(tx.Hash(), types.Hash{}, i)
		if _, _, err := ApplyTransaction(&cfg, func(uint64) types.Hash { return types.Hash{} }, nil, &r.coinbase, gp, ibs, state.NewNoopWriter(), header, tx, &used, vm2.Config{}); err != nil {
			return err
		}
	}
	return nil
}
