package internal

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/tests/eest"
)

// TestEESTTransactionsOnProfile1 takes the EEST transaction tests of Osaka and
// Amsterdam through the decoder and the vote check's rules for a block's
// transactions: each is accepted or refused as the fixture says.
func TestEESTTransactionsOnProfile1(t *testing.T) {
	if eest.Dir() == "" {
		t.Skipf("set %s to an extracted EEST fixtures directory to run", eest.EnvDir)
	}
	root, files, err := eest.FixtureFiles(eest.Dir(), "transaction_tests")
	if err != nil {
		t.Fatal(err)
	}
	cases := 0
	for _, rel := range files {
		amsterdam := strings.HasPrefix(rel, "for_amsterdam/")
		if !amsterdam && !strings.HasPrefix(rel, "for_osaka/") {
			continue
		}
		g, err := loadProfile1Genesis(t, filepath.Join(profile1Dir, profile1StandardFile))
		if err != nil {
			t.Fatal(err)
		}
		g.Config.ChainID = big.NewInt(1) // the fixtures are signed for it
		if !amsterdam {
			g.Config.AmsterdamTime, g.Config.GlamsterdamTime = nil, nil
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		var fixtures map[string]struct {
			TxBytes hexutil.Bytes `json:"txbytes"`
			Result  map[string]struct {
				Hash      types.Hash    `json:"hash"`
				Sender    types.Address `json:"sender"`
				Exception string        `json:"exception"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &fixtures); err != nil {
			t.Fatal(err)
		}
		header := &block.Header{Number: uint256.NewInt(1), Time: 1, GasLimit: 1 << 40, BaseFee: new(uint256.Int), Difficulty: new(uint256.Int)}
		for name, fx := range fixtures {
			for _, want := range fx.Result {
				cases++
				var plan []*deferredSender
				tx, err := transaction.DecodeEthereumTransaction(fx.TxBytes)
				if err == nil {
					plan, err = deferredTxPlan(g.Config, header, []*transaction.Transaction{tx})
				}
				switch {
				case (err != nil) != (want.Exception != ""):
					t.Errorf("%s: answer %v, want exception %q", name, err, want.Exception)
				case err == nil && (plan[0].addr != want.Sender || tx.Hash() != want.Hash):
					t.Errorf("%s: sender %s hash %s, want %s %s", name, plan[0].addr, tx.Hash(), want.Sender, want.Hash)
				}
			}
		}
	}
	if cases != 188 { // EEST v21.0.3
		t.Errorf("%d cases, want 188", cases)
	}
}
