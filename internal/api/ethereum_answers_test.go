package api

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"
)

func TestStorageKeyForms(t *testing.T) {
	one := types.Hash{31: 1}
	for in, want := range map[string]string{
		"0x": "0x0", "0x0": "0x0", "0x01": "0x1", one.Hex(): one.Hex(), "0x" + one.Hex()[3:]: one.Hex(),
	} {
		got, err := canonicalStorageKey(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for in, want := range map[string]string{
		"0xzz":                `invalid hex in storage key: "0xzz"`,
		"0x0" + one.Hex()[2:]: `storage key too long (want at most 32 bytes): "0x0` + one.Hex()[2:] + `"`,
	} {
		_, err := decodeStorageKey(in)
		require.EqualError(t, err, want)
		require.Equal(t, -32602, err.(interface{ ErrorCode() int }).ErrorCode())
	}
}

// A call's fields have to be known to the fork of its block.
func TestCheckEthereumCall(t *testing.T) {
	cfg := &params.ChainConfig{ChainID: big.NewInt(1), Consensus: params.EtHashConsensus, BerlinBlock: big.NewInt(10), LondonBlock: big.NewInt(20)}
	at := func(n uint64) block.IHeader { return &block.Header{Number: uint256.NewInt(n)} }
	for _, c := range []struct {
		args string
		n    uint64
		want string
	}{
		{`{"accessList":[]}`, 9, "transaction type not supported"},
		{`{"accessList":[]}`, 10, ""},
		{`{"maxFeePerGas":"0x0"}`, 19, "not valid before London"},
		{`{"maxFeePerGas":"0x0"}`, 20, ""},
		{`{"maxFeePerBlobGas":"0x1"}`, 20, "without blobVersionedHashes"},
		{`{"maxFeePerBlobGas":"0x1","blobVersionedHashes":["0x0100000000000000000000000000000000000000000000000000000000000000"]}`, 20, ""},
	} {
		var args TransactionArgs
		require.NoError(t, json.Unmarshal([]byte(c.args), &args))
		err := args.checkEthereumCall(cfg, at(c.n))
		if c.want == "" {
			require.NoError(t, err, c.args)
		} else {
			require.ErrorContains(t, err, c.want, c.args)
		}
	}
}

// What only N42 has is not in Ethereum's answers.
func TestEthereumAnswerFields(t *testing.T) {
	header := &block.Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0), GasLimit: 1, BaseFee: uint256.NewInt(1)}
	fields, err := RPCMarshalBlock(block.NewBlock(header, nil), nil, &params.ChainConfig{ChainID: big.NewInt(1), Consensus: params.EtHashConsensus}, false, false, nil)
	require.NoError(t, err)
	for _, name := range []string{"rewards", "verifier", "totalDifficulty"} {
		require.NotContains(t, fields, name)
	}
	setCode := transaction.NewTx(&transaction.SetCodeTx{
		ChainID: uint256.NewInt(1), GasTipCap: new(uint256.Int), GasFeeCap: new(uint256.Int), To: &types.Address{}, Value: new(uint256.Int),
		AuthList: transaction.AuthorizationList{{ChainID: *uint256.NewInt(1), V: uint256.NewInt(1)}}, V: new(uint256.Int), R: new(uint256.Int), S: new(uint256.Int),
	})
	tx := func(consensus params.ConsensusType) *RPCTransaction {
		return newRPCTransaction(setCode, types.Hash{1}, 1, 5, 0, nil).forChain(&params.ChainConfig{Consensus: consensus})
	}
	require.Nil(t, tx(params.EtHashConsensus).AuthorizationList[0].V)
	require.NotNil(t, tx(params.HotStuffConsensus).AuthorizationList[0].V)
	require.Equal(t, hexutil.Uint64(5), *tx(params.EtHashConsensus).BlockTimestamp)
}

// A block argument that is left out is the latest block.
func TestDefaultBlockArgument(t *testing.T) {
	srv := jsonrpc.NewServer()
	defer srv.Stop()
	require.NoError(t, srv.RegisterName("t", defaultBlockService{}))
	client := jsonrpc.DialInProc(srv)
	defer client.Close()
	var got string
	require.NoError(t, client.Call(&got, "t_at", "0x1"))
	require.Equal(t, "latest", got)
	require.Error(t, client.Call(&got, "t_at"), "only the block may be left out")
}

type defaultBlockService struct{}

func (defaultBlockService) At(_ string, at jsonrpc.BlockNumberOrHash) string {
	if n, ok := at.Number(); ok && n == jsonrpc.LatestBlockNumber {
		return "latest"
	}
	return "other"
}
