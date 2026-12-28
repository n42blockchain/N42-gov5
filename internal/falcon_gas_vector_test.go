package internal

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/falcon"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

type falconGasCase struct {
	Name           string `json:"name"`
	RawTransaction string `json:"rawTransaction"`
	From           string `json:"from"`
	GasLimit       uint64 `json:"gasLimit"`
	OwedAtStart    uint64 `json:"owedAtStart"`
	Floor          uint64 `json:"floor"`
	Valid          bool   `json:"valid"`
	Status         uint64 `json:"status"`
	GasUsed        uint64 `json:"gasUsed"`
}

type falconGasVector struct {
	About    string          `json:"about"`
	ChainID  uint64          `json:"chainId"`
	Existing string          `json:"existingAccount"`
	Cases    []falconGasCase `json:"cases"`
}

// The gas of type 0x05 (standard PQ-1, amendment 5): 62,520 for key and
// signature at the start and in the floor. The figures below are worked out by
// hand; execution and the check before the vote must both reach them.
func TestFalconGasVector(t *testing.T) {
	const path = "testdata/profile1/pq/gas.json"
	raw, err := os.ReadFile(glamFixtureDir + "/n42_devnet_mobileanchor.json")
	require.NoError(t, err)
	gen := new(conf.Genesis)
	require.NoError(t, json.Unmarshal(raw, gen))
	cfg := params.NormalizeConsensus(gen.Config)
	cfg.PQTxBlock = big.NewInt(0)

	pk, sk, err := falcon.NewKeyFromSeed(make([]byte, falcon.SeedSize))
	require.NoError(t, err)
	from := types.BytesToAddress(crypto.Keccak256(pk.Bytes())[12:])
	existing, fresh, coinbase := glamAddr(0xee, 1), glamAddr(0xf1, 1), glamAddr(0xcb, 1)
	data := make([]byte, 100)
	for i := range data {
		data[i] = 0xab
	}
	v := falconGasVector{
		About:   "Standard PQ-1, amendment 5, under Amsterdam rules, base fee 7: owedAtStart is the regular intrinsic gas, floor the calldata floor, both with 62520 for key and signature. The transaction to a new account also needs 183600 state gas while it runs. existingAccount has balance 1, the sender 1000 ether and nonce 0; each case runs alone. Public test key, never fund it.",
		ChainID: cfg.ChainID.Uint64(), Existing: existing.Hex(),
	}
	stored, err := os.ReadFile(path)
	write := os.Getenv("N42_WRITE_FIXTURES") == "1"
	if !write {
		require.NoError(t, err)
		var old falconGasVector
		require.NoError(t, json.Unmarshal(stored, &old))
		require.Len(t, old.Cases, 5)
		v.Cases = old.Cases
	}
	for i, c := range []struct {
		name              string
		to                types.Address
		value             uint64
		data              []byte
		gas, owed, floor  uint64
		valid             bool
		status, usedAfter uint64
	}{
		{"value 1 to an existing account", existing, 1, nil, 83520, 83520, 83520, true, 1, 83520},
		{"value 1 to a new account", fresh, 1, nil, 267120, 83520, 83520, true, 1, 267120},
		{"value 0 to oneself", from, 0, nil, 74520, 74520, 74520, true, 1, 74520},
		{"100 data bytes, the floor is above the rest", existing, 1, data, 89920, 85120, 89920, true, 1, 89920},
		{"one gas below what is owed", existing, 1, nil, 83519, 83520, 83520, false, 0, 0},
	} {
		if write {
			p := &transaction.PostQuantumTx{ChainID: uint256.MustFromBig(cfg.ChainID), GasTipCap: uint256.NewInt(2), GasFeeCap: uint256.NewInt(100), Gas: c.gas, To: &c.to, Value: uint256.NewInt(c.value), Data: c.data, PubKeyData: pk.Bytes()}
			require.NoError(t, transaction.SignPQTransaction(p, sk))
			enc, err := transaction.EncodeEthereumTransaction(transaction.NewTx(p))
			require.NoError(t, err)
			v.Cases = append(v.Cases, falconGasCase{RawTransaction: glamHex(enc)})
		}
		got := &v.Cases[i]
		want := falconGasCase{c.name, got.RawTransaction, from.Hex(), c.gas, c.owed, c.floor, c.valid, c.status, c.usedAfter}
		if write {
			*got = want
		}
		require.Equal(t, want, *got)
		tx, err := transaction.DecodeEthereumTransaction(hexutil.MustDecode(got.RawTransaction))
		require.NoError(t, err)

		slot := uint64(1)
		header := &block.Header{Number: uint256.NewInt(1), Time: 1000, GasLimit: 30_000_000, BaseFee: uint256.NewInt(7), Difficulty: uint256.NewInt(0), Coinbase: coinbase, SlotNumber: &slot}
		reader := &glamMapReader{accounts: map[types.Address]*account.StateAccount{}, storage: map[types.Address]map[types.Hash][]byte{}, codes: map[types.Hash][]byte{}}
		for a, balance := range map[types.Address]*uint256.Int{from: new(uint256.Int).Mul(uint256.NewInt(1000), uint256.NewInt(1e18)), existing: uint256.NewInt(1), coinbase: uint256.NewInt(1)} {
			acc := account.NewAccount()
			acc.Initialised = true
			acc.Balance.Set(balance)
			acc.CodeHash = crypto.Keccak256Hash(nil)
			reader.accounts[a] = &acc
		}
		ibs := state.New(reader)
		ibs.SetHeight(1)
		ibs.Prepare(tx.Hash(), types.Hash{}, 0)
		var used uint64
		receipt, _, err := ApplyTransaction(cfg, func(uint64) types.Hash { return types.Hash{} }, coreTFakerEngine{}, &coinbase, new(common.GasPool).AddGas(header.GasLimit), ibs, state.NewNoopWriter(), header, tx, &used, vm2.Config{})

		sig := transaction.SignatureGas(tx.Type())
		ig, igErr := IntrinsicGas(tx.Data(), nil, nil, false, true, true, true, true, true, c.value > 0, c.to == from)
		require.NoError(t, igErr)
		require.Equal(t, c.owed, ig+sig, c.name)
		floorErr := CheckGlamsterdamFloorAndCap(from, tx.To(), tx.Value(), tx.Data(), nil, c.floor, c.owed, sig)
		require.NoError(t, floorErr, c.name)
		require.ErrorIs(t, CheckGlamsterdamFloorAndCap(from, tx.To(), tx.Value(), tx.Data(), nil, c.floor-1, c.owed, sig), ErrProfile1FloorGas, c.name)
		_, voteErr := newDeferredTxRules(cfg, header).check(0, tx, from)
		require.Equal(t, c.valid, voteErr == nil, "%s: check before the vote: %v", c.name, voteErr)
		if !c.valid {
			require.ErrorIs(t, err, ErrIntrinsicGas, c.name)
			continue
		}
		require.NoError(t, err, c.name)
		require.Equal(t, []uint64{c.status, c.usedAfter}, []uint64{receipt.Status, receipt.GasUsed}, c.name)
	}
	if write {
		out, err := json.MarshalIndent(v, "", " ")
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll("testdata/profile1/pq", 0o755))
		require.NoError(t, os.WriteFile(path, append(out, '\n'), 0o644))
	}
}
