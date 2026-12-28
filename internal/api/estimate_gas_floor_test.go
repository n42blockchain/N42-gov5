package api

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/internal"
)

// glamsterdamAPI runs the executed-chain fixture under Glamsterdam rules,
// where the calldata floor is EIP-7976's and a limit below it fails with
// ErrFloorDataGas rather than ErrIntrinsicGas.
func glamsterdamAPI(t *testing.T) (*API, *apiXChainFixture) {
	api, fx := pragueAPI(t)
	cfg := *api.chainConfig
	cfg.OsakaTime, cfg.GlamsterdamTime = big.NewInt(0), big.NewInt(0)
	api.chainConfig = &cfg
	return api, fx
}

// A calldata-heavy call to an EOA costs less to execute than its calldata
// floor. The estimate must be at least the floor, so a transaction sent with
// it is includable; before the fix the search bailed out on the floor error.
func TestDoEstimateGasCoversGlamsterdamCalldataFloor(t *testing.T) {
	api, fx := glamsterdamAPI(t)
	from, to := fx.Senders[0], fx.Senders[1]
	data := make(hexutil.Bytes, 160)
	for i := range data {
		data[i] = 0xab
	}
	args := TransactionArgs{
		From: avmtypes.FromastAddress(&from),
		To:   avmtypes.FromastAddress(&to),
		Data: &data,
	}
	gas, err := DoEstimateGas(context.Background(), api, args, apiXLatest(), rpcGasCap)
	require.NoError(t, err)
	require.NoError(t, internal.CheckGlamsterdamFloorAndCap(from, &to, nil, data, nil, uint64(gas), 0, 0),
		"estimate %d must meet the includability floor", gas)
	require.Error(t, internal.CheckGlamsterdamFloorAndCap(from, &to, nil, data, nil, uint64(gas)-1, 0, 0),
		"estimate %d must be the floor itself: the call executes for less", gas)
}

// Under Prague the floor error wraps ErrIntrinsicGas; the estimate still
// covers the EIP-7623 floor (21000 + 10 gas per token, 4 tokens per byte).
func TestDoEstimateGasCoversPragueCalldataFloor(t *testing.T) {
	api, fx := pragueAPI(t)
	from, to := fx.Senders[0], fx.Senders[1]
	data := make(hexutil.Bytes, 160)
	for i := range data {
		data[i] = 0xab
	}
	args := TransactionArgs{
		From: avmtypes.FromastAddress(&from),
		To:   avmtypes.FromastAddress(&to),
		Data: &data,
	}
	gas, err := DoEstimateGas(context.Background(), api, args, apiXLatest(), rpcGasCap)
	require.NoError(t, err)
	require.Equal(t, hexutil.Uint64(21000+160*4*10), gas)
}
