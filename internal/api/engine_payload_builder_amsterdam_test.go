package api

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/bal"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
	"github.com/n42blockchain/N42/tests/eest"
)

// amsterdamBuildTest is an Amsterdam chain at genesis with three pending
// transfers, the second of which cannot pay for itself.
type amsterdamBuildTest struct {
	api      *API
	engine   *EngineAPIV1
	cfg      *params.ChainConfig
	genesis  *block.Block
	headHash types.Hash
	coinbase types.Address
	keys     []*amsterdamBuildKey
}

func newAmsterdamBuildTest(t *testing.T) *amsterdamBuildTest {
	t.Helper()
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() {
		kv.ChaindataTablesCfg = prevTables
	})

	cfg, err := eest.ChainConfig("Amsterdam", nil)
	require.NoError(t, err)
	db := memdb.NewTestDB(t)

	keys := make([]*amsterdamBuildKey, 3)
	alloc := conf.GenesisAlloc{}
	for i := range keys {
		k, err := crypto.GenerateKey()
		require.NoError(t, err)
		keys[i] = &amsterdamBuildKey{key: k, addr: crypto.PubkeyToAddress(k.PublicKey)}
	}
	// The second sender cannot pay for its transaction, so it fails
	// between two successful ones.
	alloc[keys[0].addr] = conf.GenesisAccount{Balance: "0x3635c9adc5dea00000"}
	alloc[keys[1].addr] = conf.GenesisAccount{Balance: "0x1"}
	alloc[keys[2].addr] = conf.GenesisAccount{Balance: "0x3635c9adc5dea00000"}
	for _, d := range internalcore.PragueSystemContractDeployments() {
		alloc[d.Address] = d.Account
	}
	alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}
	// The EIP-8282 queues only need to return no requests here.
	alloc[vm.BuilderDepositRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
	alloc[vm.BuilderExitRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
	coinbase := types.HexToAddress("0x1111111111111111111111111111111111111111")

	genesis := &internalcore.GenesisBlock{
		GenesisConfig: &conf.Genesis{
			Config:     cfg,
			Alloc:      alloc,
			GasLimit:   60_000_000,
			Difficulty: uint256.NewInt(0),
			Timestamp:  1,
			BaseFee:    uint256.NewInt(7),
			Coinbase:   coinbase,
		},
	}
	var genesisBlock *block.Block
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		blk, _, err := genesis.Write(tx)
		genesisBlock = blk
		return err
	}))

	// Each successful transaction sends value to a fresh account, so it
	// carries state gas as well as execution gas. Tips order the build:
	// sender 0, then the failing sender 1, then sender 2.
	signer := transaction.LatestSignerForChainID(big.NewInt(1))
	pending := map[types.Address][]*transaction.Transaction{}
	for i, k := range keys {
		to := types.Address{0xa0, byte(i)}
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID:   uint256.NewInt(1),
			GasTipCap: uint256.NewInt(uint64(30 - 10*i)),
			GasFeeCap: uint256.NewInt(1000),
			Gas:       1_000_000,
			To:        &to,
			Value:     uint256.NewInt(1),
		}), signer, k.key)
		require.NoError(t, err)
		tx.SetFrom(k.addr)
		pending[k.addr] = []*transaction.Transaction{tx}
	}

	chain := &canonicalCheckChainStub{
		header: genesisBlock.Header().(*block.Header),
		blk:    genesisBlock,
		config: cfg,
		db:     db,
	}
	api := &API{
		bc:            chain,
		db:            db,
		engine:        &apiTestEngine{},
		txspool:       &mockEngineTxPool{pending: pending},
		chainConfig:   cfg,
		engineOverlay: newEngineOverlay(),
	}
	return &amsterdamBuildTest{
		api:      api,
		engine:   NewEngineAPIV1(NewBlockChainAPI(api)),
		cfg:      cfg,
		genesis:  genesisBlock,
		headHash: ethCompatibleBlockHash(genesisBlock, cfg),
		coinbase: coinbase,
		keys:     keys,
	}
}

// An Amsterdam payload's header gas used is the EIP-8037 block figure,
// max(cumulative execution gas, cumulative state gas), and a transaction
// that fails during the build must not reset those counters. The built
// block is replayed through the import-side execution check, which
// compares the header's gas used with the re-executed figure.
func TestStatefulPayloadBuildAmsterdamGasUsed(t *testing.T) {
	bt := newAmsterdamBuildTest(t)
	engine, genesisBlock, headHash, coinbase, keys := bt.engine, bt.genesis, bt.headHash, bt.coinbase, bt.keys
	beaconRoot := types.Hash{0x42}
	attrs := &PayloadAttributesV1{Timestamp: 2, PrevRandao: types.Hash{0x11}, SuggestedFeeRecipient: coinbase}
	result := engine.buildExecutionPayloadStateful(genesisBlock, headHash, attrs, []*Withdrawal{}, &beaconRoot)
	require.NotNil(t, result)
	require.Len(t, result.block.Transactions(), 2)

	header := result.block.Header().(*block.Header)
	var cumulative uint64
	for _, r := range result.receipts {
		cumulative = r.CumulativeGasUsed
	}
	require.NotEqual(t, cumulative, header.GasUsed, "an Amsterdam header must not carry the receipts' cumulative gas")

	require.NoError(t, engine.validatePayloadExecution(result.block, headHash, &beaconRoot, result.executionRequests))

	// The header commits to the recorded EIP-7928 list, which leaves out
	// the sender whose transaction failed, and to the slot number.
	require.NotNil(t, header.BlockAccessListHash)
	require.Equal(t, crypto.Keccak256Hash(result.blockAccessList), *header.BlockAccessListHash)
	require.NotNil(t, header.SlotNumber)
	require.Equal(t, uint64(0), *header.SlotNumber)
	list, err := bal.Decode(result.blockAccessList)
	require.NoError(t, err)
	listed := map[types.Address]bool{}
	for _, acc := range list {
		listed[acc.Address] = true
	}
	require.True(t, listed[keys[0].addr])
	require.True(t, listed[keys[2].addr])
	require.True(t, listed[params.BeaconRootsAddress])
	require.False(t, listed[keys[1].addr], "the failed transaction's sender must not be listed")

	// Validation rebuilds the list and rejects a header committing to
	// another one.
	tampered := block.CopyHeader(header)
	otherHash := crypto.Keccak256Hash([]byte{0xc0})
	tampered.BlockAccessListHash = &otherHash
	err = engine.validatePayloadExecution(result.block.WithSeal(tampered), headHash, &beaconRoot, result.executionRequests)
	require.ErrorContains(t, err, "block access list hash mismatch")

	slot := uint64(9)
	result = engine.buildExecutionPayloadStatefulWithSlot(genesisBlock, headHash, attrs, []*Withdrawal{}, &beaconRoot, &slot, nil, nil)
	require.NotNil(t, result)
	require.Equal(t, slot, *result.block.Header().(*block.Header).SlotNumber)
}

type amsterdamBuildKey struct {
	key  *ecdsa.PrivateKey
	addr types.Address
}

// forkchoiceUpdatedV4 starts an Amsterdam build from attributes carrying the
// slot number; getPayloadV6 returns the payload with its block access list
// and slot number, and newPayloadV5 accepts it as built. The Prague and
// Osaka getPayload methods refuse it.
func TestAmsterdamForkchoiceUpdatedV4GetPayloadV6RoundTrip(t *testing.T) {
	bt := newAmsterdamBuildTest(t)
	v4 := NewEngineAPIv4(NewBlockChainAPI(bt.api))
	ctx := context.Background()
	beaconRoot := types.Hash{0x42}
	attrs := &PayloadAttributesV4{
		Timestamp:             2,
		PrevRandao:            types.Hash{0x11},
		SuggestedFeeRecipient: bt.coinbase,
		Withdrawals:           []*Withdrawal{},
		ParentBeaconBlockRoot: &beaconRoot,
	}
	state := &ForkchoiceStateV1{HeadBlockHash: bt.headHash}

	_, err := v4.ForkchoiceUpdatedV4(ctx, state, attrs, nil)
	requireEngineErrorCode(t, err, -38003)

	slot := hexutil.Uint64(5)
	attrs.SlotNumber = &slot
	resp, err := v4.ForkchoiceUpdatedV4(ctx, state, attrs, nil)
	require.NoError(t, err)
	require.NotNil(t, resp.PayloadID)

	got, err := v4.GetPayloadV6(ctx, *resp.PayloadID)
	require.NoError(t, err)
	payload := got.ExecutionPayload
	require.NotNil(t, payload.SlotNumber)
	require.Equal(t, slot, *payload.SlotNumber)
	require.NotEmpty(t, payload.BlockAccessList)
	_, err = bal.Decode(payload.BlockAccessList)
	require.NoError(t, err)
	require.Len(t, payload.Transactions, 2)
	require.NotNil(t, got.BlobsBundle)
	require.NotNil(t, got.ExecutionRequests)

	_, err = v4.GetPayloadV4(ctx, *resp.PayloadID)
	requireEngineErrorCode(t, err, -38005)
	_, err = v4.GetPayloadV5(ctx, *resp.PayloadID)
	requireEngineErrorCode(t, err, -38005)

	// The payload hashes as newPayloadV5 rebuilds it, and imports.
	status, err := v4.NewPayloadV5(ctx, payload, []types.Hash{}, &beaconRoot, got.ExecutionRequests)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, status.Status, statusString(status))

	bodies, err := v4.GetPayloadBodiesByHashV2(ctx, []types.Hash{payload.BlockHash})
	require.NoError(t, err)
	require.Len(t, bodies, 1)
	require.NotNil(t, bodies[0])
	require.NotNil(t, bodies[0].BlockAccessList)
	require.Equal(t, payload.BlockAccessList, *bodies[0].BlockAccessList)
	require.Equal(t, payload.Transactions, bodies[0].Transactions)
	_, err = v4.ForkchoiceUpdatedV4(ctx, &ForkchoiceStateV1{HeadBlockHash: payload.BlockHash}, nil, nil)
	require.NoError(t, err)
	byRange, err := v4.GetPayloadBodiesByRangeV2(ctx, payload.BlockNumber, 1)
	require.NoError(t, err)
	require.Equal(t, bodies, byRange)

	// An access list that is not valid RLP, in a payload whose block hash
	// commits to it: INVALID with a null latestValidHash, though the parent is
	// known. A child of that payload names the last valid ancestor.
	malformed := *payload
	malformed.BlockAccessList = hexutil.Bytes{0xc1}
	blk, err := executionPayloadV4ToBlock(&malformed.ExecutionPayloadV4)
	require.NoError(t, err)
	blk = applyExecutionPayloadForkFields(blk, nil, nil, nil, &beaconRoot, got.ExecutionRequests)
	blk = (&amsterdamPayloadFields{blockAccessList: malformed.BlockAccessList, slotNumber: uint64(slot)}).apply(blk)
	requestsHash := executionRequestsHash(got.ExecutionRequests)
	malformed.BlockHash = ethCompatibleEngineBlockHash(blk, bt.api.chainConfig, enginePayloadHashOptions{
		includeWithdrawals: true, withdrawals: malformed.Withdrawals, includeBlobFields: true,
		parentBeaconRoot: &beaconRoot, requestsHash: &requestsHash,
	})
	status, err = v4.NewPayloadV5(ctx, &malformed, []types.Hash{}, &beaconRoot, got.ExecutionRequests)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusInvalid, status.Status)
	require.Contains(t, statusString(status), "invalid block access list")
	require.Nil(t, status.LatestValidHash)
	latestValid, rejected := v4.v1.rejectedAncestorLatestValidHash(malformed.BlockHash)
	require.True(t, rejected)
	require.Equal(t, bt.headHash, *latestValid)

	// A different access list breaks the block hash.
	tampered := *payload
	tampered.BlockAccessList = append(hexutil.Bytes(nil), payload.BlockAccessList...)
	tampered.BlockAccessList[len(tampered.BlockAccessList)-1] ^= 0x01
	status, err = v4.NewPayloadV5(ctx, &tampered, []types.Hash{}, &beaconRoot, got.ExecutionRequests)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusInvalid, status.Status)
}

// With ePBS the consensus client passes the gas limit it wants in the
// forkchoiceUpdatedV4 attributes: an Amsterdam payload's gas limit moves from
// the parent's towards targetGasLimit by at most the per-block bound, the
// target takes part in the payload id, and the payload imports.
func TestAmsterdamForkchoiceUpdatedV4TargetGasLimit(t *testing.T) {
	beaconRoot := types.Hash{0x42}
	shared := newAmsterdamBuildTest(t)
	parent := shared.genesis.GasLimit()
	bound := parent/params.GasLimitBoundDivisor - 1
	target := func(v uint64) *hexutil.Uint64 { h := hexutil.Uint64(v); return &h }
	ctx := context.Background()
	forkchoice := func(bt *amsterdamBuildTest, target *hexutil.Uint64) (*EngineAPIv4, PayloadID) {
		v4 := NewEngineAPIv4(NewBlockChainAPI(bt.api))
		slot := hexutil.Uint64(5)
		resp, err := v4.ForkchoiceUpdatedV4(ctx, &ForkchoiceStateV1{HeadBlockHash: bt.headHash}, &PayloadAttributesV4{
			Timestamp:             2,
			PrevRandao:            types.Hash{0x11},
			SuggestedFeeRecipient: bt.coinbase,
			Withdrawals:           []*Withdrawal{},
			ParentBeaconBlockRoot: &beaconRoot,
			SlotNumber:            &slot,
			TargetGasLimit:        target,
		}, nil)
		require.NoError(t, err)
		require.NotNil(t, resp.PayloadID)
		return v4, *resp.PayloadID
	}

	ids := map[PayloadID]bool{}
	for _, tc := range []struct {
		target *hexutil.Uint64
		want   uint64
	}{
		{nil, parent},
		{target(parent), parent},
		{target(parent * 2), parent + bound},
		{target(parent / 2), parent - bound},
		{target(parent + 10), parent + 10},
	} {
		// The same attributes on the same head, but another target.
		_, id := forkchoice(shared, tc.target)
		require.False(t, ids[id], "payload id reused for target %v", tc.target)
		ids[id] = true

		// A fresh chain, so the payload imports onto the head.
		v4, id := forkchoice(newAmsterdamBuildTest(t), tc.target)
		got, err := v4.GetPayloadV6(ctx, id)
		require.NoError(t, err)
		require.Equal(t, tc.want, uint64(got.ExecutionPayload.GasLimit), "target %v", tc.target)
		status, err := v4.NewPayloadV5(ctx, got.ExecutionPayload, []types.Hash{}, &beaconRoot, got.ExecutionRequests)
		require.NoError(t, err)
		require.Equal(t, PayloadStatusValid, status.Status, statusString(status))
	}
}

// The embedded consensus client in cmd/eth-el imports an Amsterdam payload
// through NewPayloadV4AnyFork, with the access list it received or, on a
// historical import, only the header's hash of it. Without the Amsterdam
// fields the call is refused instead of failing on the block hash.
func TestNewPayloadV4AnyForkAmsterdam(t *testing.T) {
	for _, hashOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("hashOnly=%v", hashOnly), func(t *testing.T) {
			bt := newAmsterdamBuildTest(t)
			v4 := NewEngineAPIv4(NewBlockChainAPI(bt.api))
			ctx := context.Background()
			beaconRoot := types.Hash{0x42}
			slot := hexutil.Uint64(5)
			resp, err := v4.ForkchoiceUpdatedV4(ctx, &ForkchoiceStateV1{HeadBlockHash: bt.headHash}, &PayloadAttributesV4{
				Timestamp:             2,
				PrevRandao:            types.Hash{0x11},
				SuggestedFeeRecipient: bt.coinbase,
				Withdrawals:           []*Withdrawal{},
				ParentBeaconBlockRoot: &beaconRoot,
				SlotNumber:            &slot,
			}, nil)
			require.NoError(t, err)
			got, err := v4.GetPayloadV6(ctx, *resp.PayloadID)
			require.NoError(t, err)
			payload := got.ExecutionPayload

			_, err = NewPayloadV4AnyFork(v4, &payload.ExecutionPayloadV4, []types.Hash{}, &beaconRoot, got.ExecutionRequests, nil)
			requireEngineErrorCode(t, err, -32602)

			fields := &AmsterdamPayloadFields{SlotNumber: uint64(*payload.SlotNumber)}
			if hashOnly {
				balHash := crypto.Keccak256Hash(payload.BlockAccessList)
				fields.BlockAccessListHash = &balHash
			} else {
				fields.BlockAccessList = payload.BlockAccessList
			}
			status, err := NewPayloadV4AnyFork(v4, &payload.ExecutionPayloadV4, []types.Hash{}, &beaconRoot, got.ExecutionRequests, fields)
			require.NoError(t, err)
			require.Equal(t, PayloadStatusValid, status.Status, statusString(status))

			// The slot number is part of the block hash.
			wrong := *fields
			wrong.SlotNumber++
			status, err = NewPayloadV4AnyFork(v4, &payload.ExecutionPayloadV4, []types.Hash{}, &beaconRoot, got.ExecutionRequests, &wrong)
			require.NoError(t, err)
			require.Equal(t, PayloadStatusInvalid, status.Status)
		})
	}
}

// The two Prague system calls at a block's end must not leave an empty system
// address in Ethereum's state root; an N42 chain keeps it.
func TestEthereumBlockEndRemovesEmptySystemAddress(t *testing.T) {
	bt := newAmsterdamBuildTest(t)
	cfg, err := eest.ChainConfig("Osaka", nil)
	require.NoError(t, err)
	native := *cfg
	native.Consensus = params.HotStuffConsensus
	for _, tc := range []struct {
		cfg  *params.ChainConfig
		kept bool
	}{{cfg, false}, {&native, true}} {
		header := &block.Header{Number: uint256.NewInt(1), Time: 2, GasLimit: 60_000_000, BaseFee: uint256.NewInt(7), Difficulty: new(uint256.Int), ExcessBlobGas: new(uint64)}
		require.NoError(t, withParentState(bt.api.db, 0, nil, nil, func(_ kv.Tx, _ state.StateReader, ibs *state.IntraBlockState) error {
			_, err := processEthereumBlockEnd(nil, tc.cfg, ibs, header, bt.api.engine)
			require.Equal(t, tc.kept, ibs.Exist(state.SystemAddress))
			return err
		}))
	}
}
