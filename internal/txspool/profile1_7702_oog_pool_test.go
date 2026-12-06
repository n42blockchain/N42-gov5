package txspool

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/params"
)

// The pool side of the n42-p1-7702-oog/2 vector (see
// internal/profile1_7702_oog_test.go): on the Profile-1 standard config with
// chainId 94, the transaction at exactly the intrinsic gas is admitted and
// the one a gas under it is refused as intrinsic gas too low.
func TestValidateTx_Profile17702OOGVector(t *testing.T) {
	raw, err := os.ReadFile("../testdata/profile1/vectors/P1_7702_OOG/p1_7702_oog_vector.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != "ddd46cf5fd546feb5ddc5afa2d9ce7911fa8daa82b61bb39aa224434174a0f3c" {
		t.Fatalf("vector sha256 %x", sum)
	}
	var v struct {
		Expected struct {
			Raw hexutil.Bytes `json:"raw"`
		} `json:"expected"`
		Under struct {
			Raw hexutil.Bytes `json:"raw"`
		} `json:"oneUnderIntrinsic"`
		Tx struct {
			Sender types.Address `json:"sender"`
		} `json:"tx"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	gRaw, err := os.ReadFile("../testdata/profile1/standard_genesis.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Config *params.ChainConfig `json:"config"`
	}
	if err := json.Unmarshal(gRaw, &g); err != nil {
		t.Fatal(err)
	}
	g.Config.ChainID = big.NewInt(94)
	if !g.Config.IsProfile1() || !g.Config.IsGlamsterdam(0) {
		t.Fatal("config is not Profile 1 with Amsterdam at 0")
	}

	validate := func(rawTx []byte) error {
		tx, err := transaction.DecodeEthereumTransaction(rawTx)
		if err != nil {
			t.Fatal(err)
		}
		from, err := transaction.Sender(transaction.LatestSignerForChainID(g.Config.ChainID), tx)
		if err != nil {
			t.Fatal(err)
		}
		if from != v.Tx.Sender {
			t.Fatalf("sender %s, vector %s", from, v.Tx.Sender)
		}
		tx.SetFrom(from)
		pool := g49NewValidationPool()
		pool.chainconfig = g.Config
		pool.all = newTxLookup()
		pool.currentState.(*mockReadState).balances[from] = uint256.MustFromHex("0xde0b6b3a7640000")
		return pool.validateTx(tx, true, nil)
	}
	err = validate(v.Under.Raw)
	if !errors.Is(err, internal.ErrIntrinsicGas) {
		t.Fatalf("22815: err = %v, want ErrIntrinsicGas", err)
	}
	t.Logf("pool refused 22815: %q", err)
	if err := validate(v.Expected.Raw); err != nil {
		t.Fatalf("22816: err = %v, want admitted", err)
	}
	t.Logf("pool admitted 22816")
}
