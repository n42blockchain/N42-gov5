package api

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/params"
)

// callerReturnCode returns the 32-byte left-padded CALLER:
// CALLER PUSH1 0 MSTORE PUSH1 32 PUSH1 0 RETURN.
var callerReturnCode = hexutil.Bytes{0x33, 0x60, 0x00, 0x52, 0x60, 0x20, 0x60, 0x00, 0xf3}

// signedRPCAuth builds an RPCAuthorization for target, signed by key.
func signedRPCAuth(t *testing.T, key *ecdsa.PrivateKey, chainID *big.Int, target types.Address, nonce uint64) RPCAuthorization {
	t.Helper()
	a := &transaction.Authorization{ChainID: *uint256.MustFromBig(chainID), Address: target, Nonce: nonce}
	h := a.SigningHash()
	sig, err := crypto.Sign(h[:], key)
	require.NoError(t, err)
	yp := hexutil.Uint64(sig[64])
	return RPCAuthorization{
		ChainID: (*hexutil.Big)(chainID),
		Address: *avmtypes.FromastAddress(&target),
		Nonce:   hexutil.Uint64(nonce),
		YParity: &yp,
		R:       (*hexutil.Big)(new(big.Int).SetBytes(sig[:32])),
		S:       (*hexutil.Big)(new(big.Int).SetBytes(sig[32:64])),
	}
}

func TestTransactionArgsDecodesAuthorizationList(t *testing.T) {
	raw := `{"to":"0x00000000000000000000000000000000000000aa","authorizationList":[
		{"chainId":"0x539","address":"0x00000000000000000000000000000000000000bb","nonce":"0x1","yParity":"0x1","r":"0x5","s":"0x6"},
		{"chainId":"0x0","address":"0x00000000000000000000000000000000000000cc","nonce":"0x0","v":"0x0","r":"0x7","s":"0x8"}]}`
	var args TransactionArgs
	require.NoError(t, json.Unmarshal([]byte(raw), &args))
	require.Len(t, args.AuthorizationList, 2)

	msg, err := args.ToMessage(0, big.NewInt(1))
	require.NoError(t, err)
	require.True(t, msg.IsSetCodeTx())
	require.Equal(t, uint8(transaction.SetCodeTxType), msg.TxType())
	al := msg.AuthList()
	require.Len(t, al, 2)
	require.Equal(t, uint64(0x539), al[0].ChainID.Uint64())
	require.Equal(t, uint64(1), al[0].Nonce)
	require.Equal(t, uint64(1), al[0].V.Uint64())
	require.Equal(t, uint64(5), al[0].R.Uint64())
	require.Equal(t, types.HexToAddress("0xcc"), al[1].Address)
	require.Equal(t, uint64(0), al[1].V.Uint64())

	// Without the field the message stays a plain call.
	var plain TransactionArgs
	require.NoError(t, json.Unmarshal([]byte(`{"to":"0x00000000000000000000000000000000000000aa"}`), &plain))
	pm, err := plain.ToMessage(0, big.NewInt(1))
	require.NoError(t, err)
	require.False(t, pm.IsSetCodeTx())
	require.Empty(t, pm.AuthList())
}

func TestTransactionArgsAuthorizationListRejects(t *testing.T) {
	to := avmcommon.Address{0xaa}
	one := hexutil.Uint64(1)
	good := RPCAuthorization{ChainID: (*hexutil.Big)(big.NewInt(1)), YParity: &one, R: (*hexutil.Big)(big.NewInt(1)), S: (*hexutil.Big)(big.NewInt(1))}

	_, err := (&TransactionArgs{AuthorizationList: []RPCAuthorization{good}}).ToMessage(0, big.NewInt(1))
	require.ErrorContains(t, err, `requires a "to"`)

	noParity := good
	noParity.YParity = nil
	_, err = (&TransactionArgs{To: &to, AuthorizationList: []RPCAuthorization{noParity}}).ToMessage(0, big.NewInt(1))
	require.ErrorContains(t, err, "missing yParity")

	zero := hexutil.Uint64(0)
	conflict := good
	conflict.V = (*hexutil.Big)(big.NewInt(1))
	conflict.YParity = &zero
	_, err = (&TransactionArgs{To: &to, AuthorizationList: []RPCAuthorization{conflict}}).ToMessage(0, big.NewInt(1))
	require.ErrorContains(t, err, "disagree")
}

func TestTransactionArgsToTransactionSetCode(t *testing.T) {
	to := avmcommon.Address{0xaa}
	one := hexutil.Uint64(1)
	nonce, gas := hexutil.Uint64(3), hexutil.Uint64(100000)
	args := TransactionArgs{
		To: &to, Nonce: &nonce, Gas: &gas,
		MaxFeePerGas: (*hexutil.Big)(big.NewInt(10)), MaxPriorityFeePerGas: (*hexutil.Big)(big.NewInt(1)),
		Value: new(hexutil.Big), ChainID: (*hexutil.Big)(big.NewInt(1337)),
		AuthorizationList: []RPCAuthorization{{ChainID: (*hexutil.Big)(big.NewInt(1337)), Address: avmcommon.Address{0xbb}, YParity: &one, R: (*hexutil.Big)(big.NewInt(1)), S: (*hexutil.Big)(big.NewInt(2))}},
	}
	tx, err := args.toTransaction()
	require.NoError(t, err)
	require.Equal(t, uint8(transaction.SetCodeTxType), tx.Type())
	require.Len(t, tx.AuthList(), 1)
}

// pragueAPI returns an API over the shared fixture with Prague active.
func pragueAPI(t *testing.T) (*API, *apiXChainFixture) {
	fx := apiXGetChainFixture(t)
	api := apiXNewAPIForFixture(fx)
	cfg := *fx.Config
	cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime = big.NewInt(0), big.NewInt(0), big.NewInt(0)
	api.chainConfig = &cfg
	return api, fx
}

func authorityKeyAndAddr(t *testing.T) (*ecdsa.PrivateKey, types.Address) {
	k, err := crypto.GenerateKey()
	require.NoError(t, err)
	return k, crypto.PubkeyToAddress(k.PublicKey)
}

func TestDoCallAppliesAuthorizationList(t *testing.T) {
	api, fx := pragueAPI(t)
	target := types.HexToAddress("0x00000000000000000000000000000000000000dd")
	key, authority := authorityKeyAndAddr(t)
	from := fx.Senders[0]

	override := &StateOverride{*avmtypes.FromastAddress(&target): OverrideAccount{Code: &callerReturnCode}}
	args := TransactionArgs{
		From: avmtypes.FromastAddress(&from),
		To:   avmtypes.FromastAddress(&authority),
		AuthorizationList: []RPCAuthorization{
			signedRPCAuth(t, key, api.chainConfig.ChainID, target, 0),
		},
	}
	res, err := DoCall(context.Background(), api, args, apiXLatest(), override, 0, rpcGasCap)
	require.NoError(t, err)
	require.False(t, res.Failed(), "%v", res.Err)
	require.Equal(t, common32(from), res.Return(), "delegated code must see the caller")

	// Same call without the list is a plain call to an EOA: empty return.
	args.AuthorizationList = nil
	res, err = DoCall(context.Background(), api, args, apiXLatest(), override, 0, rpcGasCap)
	require.NoError(t, err)
	require.Empty(t, res.Return())
}

func common32(a types.Address) []byte {
	out := make([]byte, 32)
	copy(out[12:], a[:])
	return out
}

func TestDoEstimateGasIncludesAuthorizationCost(t *testing.T) {
	api, fx := pragueAPI(t)
	key, authority := authorityKeyAndAddr(t)
	from := fx.Senders[0]
	args := TransactionArgs{
		From: avmtypes.FromastAddress(&from),
		To:   avmtypes.FromastAddress(&authority),
	}
	base, err := DoEstimateGas(context.Background(), api, args, apiXLatest(), rpcGasCap)
	require.NoError(t, err)
	require.Equal(t, hexutil.Uint64(params.TxGas), base)

	args.AuthorizationList = []RPCAuthorization{signedRPCAuth(t, key, api.chainConfig.ChainID, fx.ContractAddr, 0)}
	withAuth, err := DoEstimateGas(context.Background(), api, args, apiXLatest(), rpcGasCap)
	require.NoError(t, err)
	require.GreaterOrEqual(t, uint64(withAuth), uint64(params.TxGas+params.PerAuthBaseCost),
		"estimate must include the per-authorization intrinsic cost")
}
