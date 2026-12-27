// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// headerMap is a header freezer that holds the given heights.
type headerMap map[uint64]*block.Header

func (m headerMap) ReadHeader(n uint64) (*block.Header, error) {
	if h := m[n]; h != nil {
		return h, nil
	}
	return nil, errors.New("not in the freezer")
}

// branchNode is an Engine API node over its own database.
type branchNode struct {
	db      kv.RwDB
	api     *API
	pool    *mockEngineTxPool
	engine  *EngineAPIV1
	adapter *EngineStateAdapter // nil in N42 mode
	genesis types.Hash
}

func newBranchNode(t *testing.T, cfg *params.ChainConfig, alloc conf.GenesisAlloc, ethEL bool) *branchNode {
	t.Helper()
	n := &branchNode{db: memdb.NewTestDB(t), pool: &mockEngineTxPool{}}
	genesis := &internalcore.GenesisBlock{GenesisConfig: &conf.Genesis{
		Config: cfg, Alloc: alloc, GasLimit: 30_000_000, Difficulty: uint256.NewInt(0), Timestamp: 1, BaseFee: uint256.NewInt(7),
	}}
	var blk *block.Block
	require.NoError(t, n.db.Update(context.Background(), func(tx kv.RwTx) (err error) {
		blk, _, err = genesis.Write(tx)
		return err
	}))
	n.api = &API{
		bc:            &canonicalCheckChainStub{header: blk.Header().(*block.Header), blk: blk, config: cfg, db: n.db},
		db:            n.db,
		engine:        &apiTestEngine{},
		txspool:       n.pool,
		chainConfig:   cfg,
		engineOverlay: newEngineOverlay(),
	}
	n.engine = NewEngineAPIV1(NewBlockChainAPI(n.api))
	if ethEL {
		n.adapter = NewEngineStateAdapter(n.db, nil, cfg, &apiTestEngine{})
		n.engine.SetStateAdapter(n.adapter)
	}
	n.genesis = ethCompatibleBlockHash(blk, cfg)
	return n
}

// build builds a payload on parent, imports it and makes it the head.
func (n *branchNode) build(t *testing.T, parent types.Hash, time uint64, seed byte, txs map[types.Address][]*transaction.Transaction) *ExecutionPayloadV1 {
	t.Helper()
	n.pool.pending = txs
	resp, err := n.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: parent}, &PayloadAttributesV1{
		Timestamp: hexutil.Uint64(time), PrevRandao: types.Hash{seed}, SuggestedFeeRecipient: types.Address{0xfe},
	})
	require.NoError(t, err)
	require.NotNil(t, resp.PayloadID)
	payload, err := n.engine.GetPayloadV1(context.Background(), *resp.PayloadID)
	require.NoError(t, err)
	require.Len(t, payload.Transactions, len(txs))
	n.requireValid(t, payload)
	resp, err = n.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: payload.BlockHash}, nil)
	require.NoError(t, err)
	require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
	return payload
}

func (n *branchNode) requireValid(t *testing.T, payload *ExecutionPayloadV1) {
	t.Helper()
	status, err := n.engine.NewPayloadV1(context.Background(), payload)
	require.NoError(t, err)
	reason := ""
	if status.ValidationError != nil {
		reason = *status.ValidationError
	}
	require.Equal(t, PayloadStatusValid, status.Status, reason)
}

// TestNewPayloadBlockHashFollowsItsOwnBranch: the transaction of payload B3
// stores BLOCKHASH(1). A node whose head is on the branch A1, A2 must read the
// hash of B1, which it has only staged, and not the one of its canonical A1.
// A node that lacks a header it needs gives no verdict.
func TestNewPayloadBlockHashFollowsItsOwnBranch(t *testing.T) {
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevTables })

	zero := func() *big.Int { return big.NewInt(0) }
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1), Consensus: params.Faker, HomesteadBlock: zero(), TangerineWhistleBlock: zero(),
		SpuriousDragonBlock: zero(), ByzantiumBlock: zero(), ConstantinopleBlock: zero(), PetersburgBlock: zero(),
		IstanbulBlock: zero(), BerlinBlock: zero(), LondonBlock: zero(),
	}
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender, probe := crypto.PubkeyToAddress(key.PublicKey), types.Address{0xcc}
	alloc := conf.GenesisAlloc{
		sender: {Balance: "0x3635c9adc5dea00000"},
		// SSTORE(0, BLOCKHASH(NUMBER-CALLDATALOAD(0)))
		probe: {Balance: "0x0", Nonce: 1, Code: []byte{0x60, 0, 0x35, 0x43, 0x03, 0x40, 0x60, 0, 0x55, 0x00}},
	}
	call := func(nonce uint64, back byte) map[types.Address][]*transaction.Transaction {
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.NewInt(1), Nonce: nonce, GasTipCap: uint256.NewInt(0), GasFeeCap: uint256.NewInt(7), Gas: 100_000,
			To: &probe, Value: uint256.NewInt(0), Data: types.Hash{31: back}.Bytes(),
		}), transaction.NewLondonSigner(big.NewInt(1)), key)
		require.NoError(t, err)
		return map[types.Address][]*transaction.Transaction{sender: {tx}}
	}

	for name, ethEL := range map[string]bool{"eth-el": true, "n42": false} {
		t.Run(name, func(t *testing.T) {
			b := newBranchNode(t, cfg, alloc, ethEL)
			b1 := b.build(t, b.genesis, 10, 0xb1, nil)
			b2 := b.build(t, b1.BlockHash, 20, 0xb2, nil)
			b3 := b.build(t, b2.BlockHash, 30, 0xb3, call(0, 2))
			b4 := b.build(t, b3.BlockHash, 40, 0xb4, call(1, 3))

			for _, freezer := range []bool{false, true} {
				if freezer && !ethEL {
					continue
				}
				a := newBranchNode(t, cfg, alloc, ethEL)
				a1 := a.build(t, a.genesis, 11, 0xa1, nil)
				a2 := a.build(t, a1.BlockHash, 21, 0xa2, nil)
				require.NotEqual(t, a1.BlockHash, b1.BlockHash)
				if freezer {
					a.adapter.SetHeaderHashReader(headerMap{1: a.engine.stagedHeader(a1.BlockHash), 2: a.engine.stagedHeader(a2.BlockHash)})
				}
				for _, p := range []*ExecutionPayloadV1{b1, b2, b3} {
					a.requireValid(t, p)
				}

				// B4 needs the headers of B3 and B2. Without B2 there is no
				// verdict, and with it again the payload is valid.
				ov := a.api.engineOverlay
				ov.mu.Lock()
				kept := ov.blocksByHash[b2.BlockHash]
				delete(ov.blocksByHash, b2.BlockHash)
				ov.mu.Unlock()
				status, err := a.engine.NewPayloadV1(context.Background(), b4)
				require.ErrorIs(t, err, internalcore.ErrAncestorHashUnknown)
				require.Nil(t, status)
				// Nor does a pool transaction that needs it stop the build on
				// a valid head: the payload goes out without it.
				a.pool.pending = call(1, 3)
				built := a.engine.buildExecutionPayloadStateful(ov.blockByHash(b3.BlockHash), b3.BlockHash,
					&PayloadAttributesV1{Timestamp: 40, PrevRandao: types.Hash{0xb4}}, nil, nil)
				require.NotNil(t, built)
				require.Empty(t, built.block.Transactions())
				ov.mu.Lock()
				ov.blocksByHash[b2.BlockHash] = kept
				ov.mu.Unlock()
				a.requireValid(t, b4)
			}
		})
	}
}

// TestForkchoiceValidatesPayloadsThatCameBeforeTheirParents: a syncing node
// gets the target first and its ancestors later. Until they are there the
// update answers SYNCING and asks for the missing one, also with a known
// finalized block; then it executes what was waiting.
func TestForkchoiceValidatesPayloadsThatCameBeforeTheirParents(t *testing.T) {
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevTables })

	zero := func() *big.Int { return big.NewInt(0) }
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1), Consensus: params.Faker, HomesteadBlock: zero(), TangerineWhistleBlock: zero(),
		SpuriousDragonBlock: zero(), ByzantiumBlock: zero(), ConstantinopleBlock: zero(), PetersburgBlock: zero(),
		IstanbulBlock: zero(), BerlinBlock: zero(), LondonBlock: zero(),
	}
	b := newBranchNode(t, cfg, nil, true)
	b1 := b.build(t, b.genesis, 10, 0xb1, nil)
	b2 := b.build(t, b1.BlockHash, 20, 0xb2, nil)
	b3 := b.build(t, b2.BlockHash, 30, 0xb3, nil)

	for _, badTarget := range []bool{false, true} {
		target := *b3
		if badTarget {
			target.StateRoot = types.Hash{0xbd}
			blk, err := executionPayloadV1ToBlock(&target)
			require.NoError(t, err)
			target.BlockHash = ethCompatibleBlockHash(blk, cfg)
		}
		a := newBranchNode(t, cfg, nil, true)
		var asked []types.Hash
		a.engine.SetMissingAncestorObserver(func(hash types.Hash) { asked = append(asked, hash) })
		update := func() PayloadStatusV1 {
			resp, err := a.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{
				HeadBlockHash: target.BlockHash, SafeBlockHash: target.BlockHash, FinalizedBlockHash: a.genesis,
			}, nil)
			require.NoError(t, err)
			return resp.PayloadStatus
		}
		for _, p := range []*ExecutionPayloadV1{&target, b2} {
			status, err := a.engine.NewPayloadV1(context.Background(), p)
			require.NoError(t, err)
			require.Equal(t, PayloadStatusSyncing, status.Status)
		}
		asked = nil
		require.Equal(t, PayloadStatusSyncing, update().Status)
		require.Equal(t, []types.Hash{b1.BlockHash}, asked)
		require.Equal(t, a.genesis, a.adapter.CurrentHeadHash())

		a.requireValid(t, b1)
		status := update()
		if badTarget {
			require.Equal(t, PayloadStatusInvalid, status.Status)
			require.Equal(t, b2.BlockHash, *status.LatestValidHash)
			require.Equal(t, a.genesis, a.adapter.CurrentHeadHash())
			continue
		}
		require.Equal(t, PayloadStatusValid, status.Status)
		require.Equal(t, target.BlockHash, a.adapter.CurrentHeadHash())
	}
}

// TestNewPayloadBlockHashAboveASnapshot: a node that starts at a snapshot has
// the canonical row of its start block and no header there. The Engine API
// answers BLOCKHASH below it with the header freezer, and with an error, not
// with INVALID, without one.
func TestNewPayloadBlockHashAboveASnapshot(t *testing.T) {
	modules.N42Init()
	tx := memdb.BeginRw(t, memdb.NewTestDB(t))
	defer tx.Rollback()
	freezer, parent := headerMap{}, types.Hash{}
	for n := uint64(0); n <= 100; n++ {
		h := &block.Header{Number: uint256.NewInt(n), ParentHash: parent, Difficulty: uint256.NewInt(0)}
		parent = h.Hash()
		freezer[n] = h
	}
	require.NoError(t, rawdb.WriteCanonicalHash(tx, parent, 100))
	staged := &block.Header{Number: uint256.NewInt(101), ParentHash: parent, Difficulty: uint256.NewInt(0)}
	ref := &block.Header{Number: uint256.NewInt(102), ParentHash: staged.Hash()}
	ancestors := payloadAncestors{tx: tx, cfg: params.TestChainConfig, staged: func(h types.Hash) *block.Header {
		if h == staged.Hash() {
			return staged
		}
		return nil
	}}

	with := newFreezerBlockHashes(ref, freezer, ancestors, false)
	require.Equal(t, freezer[97].Hash(), with.Get(97))
	require.Equal(t, parent, with.Get(100))
	require.NoError(t, with.Err())

	without := internalcore.NewBlockHashes(ref, ancestors.header)
	require.Equal(t, parent, without.Get(100))
	require.NoError(t, without.Err())
	require.Zero(t, without.Get(97))
	require.ErrorIs(t, without.Err(), internalcore.ErrAncestorHashUnknown)
}

// TestFreezerBlockHashes: every distance of a branch and of the canonical chain,
// and what is reported when a hash is not there.
func TestFreezerBlockHashes(t *testing.T) {
	modules.N42Init()
	tx := memdb.BeginRw(t, memdb.NewTestDB(t))
	defer tx.Rollback()
	link := func(from, to uint64, parent types.Hash, seed byte) []*block.Header {
		var out []*block.Header
		for n := from; n <= to; n++ {
			h := &block.Header{Number: uint256.NewInt(n), ParentHash: parent, Difficulty: uint256.NewInt(0), Extra: []byte{seed}}
			parent = h.Hash()
			out = append(out, h)
		}
		return out
	}
	canon := link(0, 299, types.Hash{}, 0xa)
	branch := link(296, 299, canon[295].Hash(), 0xb)
	freezer := headerMap{}
	for _, h := range canon[:290] {
		freezer[h.Number.Uint64()] = h
	}
	for _, h := range canon[290:] {
		require.NoError(t, rawdb.WriteCanonicalHash(tx, h.Hash(), h.Number.Uint64()))
	}
	staged := map[types.Hash]*block.Header{}
	for _, h := range branch {
		staged[h.Hash()] = h
	}
	source := func(parent types.Hash, onCanonical bool) *freezerBlockHashes {
		ref := &block.Header{Number: uint256.NewInt(300), ParentHash: parent}
		return newFreezerBlockHashes(ref, freezer, payloadAncestors{tx: tx, cfg: params.TestChainConfig,
			staged: func(h types.Hash) *block.Header { return staged[h] }}, onCanonical)
	}
	want := func(n uint64, onBranch bool) types.Hash {
		if onBranch && n >= 296 {
			return branch[n-296].Hash()
		}
		return canon[n].Hash()
	}
	for _, onBranch := range []bool{false, true} {
		parent := want(299, onBranch)
		all := source(parent, false)
		for n := uint64(44); n < 300; n++ { // the whole window, deepest first
			require.Equal(t, want(n, onBranch), source(parent, false).Get(n), "block %d alone", n)
			require.Equal(t, want(n, onBranch), all.Get(n), "block %d", n)
		}
		for _, n := range []uint64{0, 43, 300, 301} {
			require.Zero(t, all.Get(n), "block %d is outside the window", n)
		}
		require.NoError(t, all.Err())
	}
	require.Equal(t, want(100, false), source(canon[299].Hash(), true).Get(100))

	// After a reorg below the freezer's head the rows decide.
	for _, h := range canon {
		freezer[h.Number.Uint64()] = h
	}
	for _, h := range branch {
		require.NoError(t, rawdb.WriteCanonicalHash(tx, h.Hash(), h.Number.Uint64()))
	}
	require.Equal(t, branch[1].Hash(), source(branch[3].Hash(), true).Get(297))
	// A payload on the abandoned branch: it meets the freezer above the
	// last row and stays on it.
	require.NoError(t, rawdb.TruncateCanonicalHash(tx, 298, false))
	old := source(canon[299].Hash(), false)
	for n := uint64(44); n < 300; n++ {
		require.Equal(t, canon[n].Hash(), old.Get(n), "block %d of the abandoned branch", n)
	}
	require.NoError(t, old.Err())
	// The branch of the rows is still answered by the rows.
	cur := source(branch[3].Hash(), false)
	for n := uint64(44); n < 300; n++ {
		require.Equal(t, want(n, true), cur.Get(n), "block %d of the new branch", n)
	}
	require.NoError(t, cur.Err())
	for _, h := range canon[296:] {
		delete(freezer, h.Number.Uint64())
		require.NoError(t, rawdb.WriteCanonicalHash(tx, h.Hash(), h.Number.Uint64()))
	}

	delete(staged, branch[1].Hash())
	lost := source(branch[3].Hash(), false)
	require.Equal(t, branch[1].Hash(), lost.Get(297)) // named by its child
	require.NoError(t, lost.Err())
	require.Zero(t, lost.Get(296))
	require.ErrorIs(t, lost.Err(), internalcore.ErrAncestorHashUnknown)

	delete(freezer, 200)
	lost = source(canon[299].Hash(), true)
	require.Zero(t, lost.Get(200))
	require.ErrorIs(t, lost.Err(), internalcore.ErrAncestorHashUnknown)
}
