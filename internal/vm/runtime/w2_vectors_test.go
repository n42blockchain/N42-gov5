// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package runtime_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/runtime"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// W2 package vectors (/data/n42-build/perf/W2): the shared token runtime is
// executed on this EVM and compared with the vectors revm 43.0.3 produced.
// Skipped unless N42_W2_DIR points to the package directory.

type w2Case struct {
	ID string `json:"id"`
	Tx struct {
		From     string `json:"from"`
		To       string `json:"to"`
		Calldata string `json:"calldata"`
		Value    string `json:"value"`
		GasLimit uint64 `json:"gas_limit"`
	} `json:"tx"`
	Success    bool   `json:"success"`
	ReturnData string `json:"return_data"`
	Logs       []struct {
		Address string   `json:"address"`
		Topics  []string `json:"topics"`
		Data    string   `json:"data"`
	} `json:"logs"`
	Gas struct {
		Intrinsic  uint64 `json:"intrinsic"`
		Exec       uint64 `json:"execution_before_refund"`
		Refund     uint64 `json:"refund"`
		Floor      uint64 `json:"floor_gas"`
		TxGasUsed  uint64 `json:"tx_gas_used"`
		TxGasCancn uint64 `json:"tx_gas_used_cancun"`
	} `json:"gas"`
	Touched map[string]struct {
		Original string `json:"original"`
		Present  string `json:"present"`
	} `json:"token_storage_touched"`
}

type w2File struct {
	Cases    []w2Case `json:"cases"`
	PreState struct {
		Holders []struct {
			Address      string `json:"address"`
			EthBalance   string `json:"eth_balance"`
			TokenBalance string `json:"token_balance"`
			TokenSlot    string `json:"token_slot"`
		} `json:"holders"`
		TotalSupply string `json:"total_supply_slot_2"`
	} `json:"pre_state"`
}

func hexb(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func u256(t *testing.T, s string) uint256.Int {
	t.Helper()
	var v uint256.Int
	v.SetBytes(hexb(t, s))
	return v
}

func TestW2Vectors(t *testing.T) {
	dir := os.Getenv("N42_W2_DIR")
	if dir == "" {
		t.Skip("N42_W2_DIR not set")
	}
	rtHex, err := os.ReadFile(dir + "/runtime.hex")
	if err != nil {
		t.Fatal(err)
	}
	runtimeCode := hexb(t, strings.TrimSpace(string(rtHex)))
	if len(runtimeCode) != 221 {
		t.Fatalf("runtime %d bytes", len(runtimeCode))
	}
	if sum := sha256.Sum256(runtimeCode); !strings.HasPrefix(hex.EncodeToString(sum[:]), "3d1759b5") {
		t.Fatalf("runtime sha256 %x", sum)
	}
	raw, err := os.ReadFile(dir + "/vectors/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); !strings.HasPrefix(hex.EncodeToString(sum[:]), "89261ad9") {
		t.Fatalf("vectors sha256 %x", sum)
	}
	var vf w2File
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatal(err)
	}
	if len(vf.Cases) != 11 {
		t.Fatalf("%d cases", len(vf.Cases))
	}
	for _, c := range vf.Cases {
		t.Run(c.ID, func(t *testing.T) {
			db := memdb.NewTestDB(t)
			tx := memdb.BeginRw(t, db)
			ibs := state.New(state.NewPlainState(tx, 1))
			for nn := 0; nn < 16; nn++ {
				var a types.Address
				a = types.BytesToAddress(hexb(t, "0x4242424242424242424242424242424242420000"))
				a[19] = byte(nn)
				ibs.CreateAccount(a, true)
				ibs.SetCode(a, runtimeCode)
				ibs.SetNonce(a, 1)
				for _, h := range vf.PreState.Holders {
					k := types.BytesToHash(hexb(t, h.TokenSlot))
					ibs.SetState(a, &k, u256(t, h.TokenBalance))
				}
				k2 := types.BytesToHash(make([]byte, 32))
				k2[31] = 2
				ibs.SetState(a, &k2, u256(t, vf.PreState.TotalSupply))
			}
			for _, h := range vf.PreState.Holders {
				bal := u256(t, h.EthBalance)
				ibs.SetBalance(types.BytesToAddress(hexb(t, h.Address)), &bal)
			}
			// Commit the pre-state so each slot's committed (EIP-2200 "original")
			// value equals its seeded value; otherwise nonzero->nonzero SSTOREs
			// are priced as if the original were zero.
			if err := ibs.FinalizeTx(&params.Rules{IsSpuriousDragon: true, IsCancun: true}, state.NewNoopWriter()); err != nil {
				t.Fatal(err)
			}
			input := hexb(t, c.Tx.Calldata)
			var intrinsic uint64 = 21000
			for _, b := range input {
				if b == 0 {
					intrinsic += 4
				} else {
					intrinsic += 16
				}
			}
			if intrinsic != c.Gas.Intrinsic {
				t.Errorf("intrinsic %d want %d", intrinsic, c.Gas.Intrinsic)
			}
			val := u256(t, c.Tx.Value)
			cfg := &runtime.Config{GasLimit: c.Tx.GasLimit - intrinsic, Origin: types.BytesToAddress(hexb(t, c.Tx.From)), State: ibs, Value: &val}
			to := types.BytesToAddress(hexb(t, c.Tx.To))
			ret, left, err := runtime.Call(to, input, cfg)
			ok := err == nil
			if !ok && !errors.Is(err, vm.ErrExecutionReverted) {
				t.Errorf("unexpected error %v", err)
			}
			if ok != c.Success {
				t.Errorf("success %v want %v (err %v)", ok, c.Success, err)
			}
			if got, want := hex.EncodeToString(ret), strings.TrimPrefix(c.ReturnData, "0x"); got != want {
				t.Errorf("return %s want %s", got, want)
			}
			exec := cfg.GasLimit - left
			refund := ibs.GetRefund()
			if !ok {
				refund = 0
			}
			if exec != c.Gas.Exec {
				t.Errorf("execution gas %d want %d", exec, c.Gas.Exec)
			}
			if refund != c.Gas.Refund {
				t.Errorf("refund %d want %d", refund, c.Gas.Refund)
			}
			total := intrinsic + exec
			cut := min(refund, total/5)
			cancun := total - cut
			prague := max(cancun, c.Gas.Floor)
			if cancun != c.Gas.TxGasCancn || prague != c.Gas.TxGasUsed {
				t.Errorf("tx gas cancun %d (want %d) prague %d (want %d)", cancun, c.Gas.TxGasCancn, prague, c.Gas.TxGasUsed)
			}
			logs := ibs.Logs()
			if !ok {
				logs = nil
			}
			if len(logs) != len(c.Logs) {
				t.Fatalf("%d logs want %d", len(logs), len(c.Logs))
			}
			for i, l := range logs {
				w := c.Logs[i]
				if !bytes.Equal(l.Address[:], hexb(t, w.Address)) || !bytes.Equal(l.Data, hexb(t, w.Data)) || len(l.Topics) != len(w.Topics) {
					t.Errorf("log %d differs: %x %x vs %s %s", i, l.Address, l.Data, w.Address, w.Data)
					continue
				}
				for j, tp := range l.Topics {
					if !bytes.Equal(tp[:], hexb(t, w.Topics[j])) {
						t.Errorf("log %d topic %d %x want %s", i, j, tp, w.Topics[j])
					}
				}
			}
			for slot, w := range c.Touched {
				k := types.BytesToHash(hexb(t, slot))
				var v uint256.Int
				ibs.GetState(to, &k, &v)
				if want := u256(t, w.Present); !ok {
					want = u256(t, w.Original)
					if v != want {
						t.Errorf("reverted slot %s = %s want original", slot, v.Hex())
					}
				} else if v != want {
					t.Errorf("slot %s = %s want %s", slot, v.Hex(), want.Hex())
				}
			}
		})
	}
}
