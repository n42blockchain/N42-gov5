package api

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/params"
)

// The block answer of a Profile 1 chain shows the rewards as withdrawals, each
// with an index of its own in the whole chain, and leaves the root alone.
func TestBlockAnswerShowsRewardsAsWithdrawals(t *testing.T) {
	coinbase, faucet := types.Address{1}, types.Address{2}
	config := func() *params.ChainConfig {
		return &params.ChainConfig{Consensus: params.HotStuffConsensus, N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{}, ShanghaiTime: big.NewInt(0)}
	}
	reward := func(a types.Address, gwei uint64) *block.Reward {
		return &block.Reward{Address: a, Amount: new(uint256.Int).Mul(uint256.NewInt(gwei), uint256.NewInt(params.GWei))}
	}
	answer := func(cfg *params.ChainConfig, n uint64, rewards ...*block.Reward) map[string]json.RawMessage {
		root := types.Hash{9}
		h := &block.Header{Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(7), Time: n, WithdrawalsHash: &root}
		b := block.NewBlockFromReceipt(h, nil, nil, nil, rewards).(*block.Block)
		fields, err := RPCMarshalBlock(b, newPreciseChainStub(cfg, nil, b), cfg, true, false, nil)
		require.NoError(t, err)
		raw, err := json.Marshal(fields)
		require.NoError(t, err)
		var out map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &out))
		require.JSONEq(t, fmt.Sprintf("%q", root.Hex()), string(out["withdrawalsRoot"]))
		return out
	}
	entry := func(index string, a types.Address, amount string) string {
		addr, err := json.Marshal(a)
		require.NoError(t, err)
		return fmt.Sprintf(`{"index":%q,"validatorIndex":"0x0","address":%s,"amount":%q}`, index, addr, amount)
	}

	cfg := config()
	for n, index := range map[uint64][2]string{10: {"0x14", "0x15"}, 11: {"0x16", "0x17"}} {
		out := answer(cfg, n, reward(coinbase, 1_000_000_000), reward(faucet, 5))
		require.JSONEq(t, "["+entry(index[0], coinbase, "0x3b9aca00")+","+entry(index[1], faucet, "0x5")+"]", string(out["withdrawals"]))
		var own []json.RawMessage
		require.NoError(t, json.Unmarshal(out["rewards"], &own))
		require.Len(t, own, 2)
	}
	// The factor stays 2 without a faucet.
	require.JSONEq(t, "["+entry("0x18", coinbase, "0x1")+"]", string(answer(cfg, 12, reward(coinbase, 1))["withdrawals"]))
	require.JSONEq(t, "[]", string(answer(cfg, 12)["withdrawals"]))

	// Chains with withdrawals of their own, and other profiles, answer as before.
	ethel := config()
	ethel.HotStuff.EthELCompat = true
	require.JSONEq(t, "[]", string(answer(ethel, 12, reward(coinbase, 1))["withdrawals"]))
	old := config()
	old.N42Profile = 0
	require.JSONEq(t, "[]", string(answer(old, 12, reward(coinbase, 1))["withdrawals"]))
}
