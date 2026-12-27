// eest_transaction_test.go runs the EEST transaction_tests fixtures: raw
// transactions that a network accepts, or must refuse, on their own.

package api

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/tests/eest"
)

type eestTransactionFixture struct {
	TxBytes hexutil.Bytes `json:"txbytes"`
	Result  map[string]struct {
		Hash         types.Hash    `json:"hash"`
		Sender       types.Address `json:"sender"`
		IntrinsicGas eest.Uint64   `json:"intrinsicGas"`
		Exception    string        `json:"exception"`
	} `json:"result"`
}

func TestEESTTransactionTests(t *testing.T) {
	dir := eest.Dir()
	if dir == "" {
		t.Skipf("set %s to an extracted EEST fixtures directory to run", eest.EnvDir)
	}
	root, files, err := eest.FixtureFiles(dir, "transaction_tests")
	if err != nil {
		t.Fatalf("list transaction_tests: %v", err)
	}
	forks := eest.SelectedForks()
	report, err := eest.OpenReporter()
	if err != nil {
		t.Fatalf("open report: %v", err)
	}
	defer report.Close()

	var pass, fail int
	for _, rel := range files {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		var fixtures map[string]eestTransactionFixture
		if err := json.Unmarshal(raw, &fixtures); err != nil {
			t.Fatalf("decode %s: %v", rel, err)
		}
		for name, fx := range fixtures {
			for network, want := range fx.Result {
				if !forks[network] {
					continue
				}
				err := eest.Guard(func() error {
					sender, hash, gas, err := checkEESTTransaction(network, fx.TxBytes)
					switch {
					case want.Exception != "" && err == nil:
						return fmt.Errorf("expected %s, transaction was accepted", want.Exception)
					case want.Exception != "":
						return nil
					case err != nil:
						return err
					case sender != want.Sender || hash != want.Hash || gas != uint64(want.IntrinsicGas):
						return fmt.Errorf("got sender %s hash %s gas %d, want %s %s %d", sender, hash, gas, want.Sender, want.Hash, want.IntrinsicGas)
					}
					return nil
				})
				if err != nil {
					fail++
					report.Record("transaction", network, rel, name, "fail", err.Error())
					t.Errorf("%s [%s]: %v", name, network, err)
					continue
				}
				pass++
				report.Record("transaction", network, rel, name, "pass", "")
			}
		}
	}
	t.Logf("EEST transaction tests: %d passed, %d failed, 0 skipped", pass, fail)
}

// checkEESTTransaction takes a raw transaction through the checks a payload's
// transactions get before execution, then recovers its sender with the
// network's signer and computes its intrinsic gas.
func checkEESTTransaction(network string, raw []byte) (sender types.Address, hash types.Hash, gas uint64, err error) {
	cfg, err := eest.ChainConfig(network, nil)
	if err != nil {
		return sender, hash, 0, err
	}
	tx, err := transaction.DecodeEthereumTransaction(raw)
	if err != nil {
		return sender, hash, 0, err
	}
	rules := cfg.RulesWithTimestamp(0, 0)
	if err = validateExecutionPayloadTransaction(tx, rules, new(uint256.Int), new(uint256.Int), math.MaxUint64); err != nil {
		return sender, hash, 0, err
	}
	if sender, err = transaction.Sender(transaction.MakeSignerWithTimestamp(cfg, new(big.Int), 0), tx); err != nil {
		return sender, hash, 0, err
	}
	gas, err = internalcore.IntrinsicGas(tx.Data(), tx.AccessList(), tx.AuthList(), tx.To() == nil, rules.IsHomestead, rules.IsIstanbul, rules.IsShanghai, rules.IsPrague, rules.IsGlamsterdam, !tx.Value().IsZero(), tx.To() != nil && *tx.To() == sender)
	return sender, tx.Hash(), gas, err
}
