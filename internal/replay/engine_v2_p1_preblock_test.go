// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

// Profile-1 D5 (storage net change) on the replay-v2 per-block path. A slot
// first stored by the transaction that creates its contract has no captured
// start-of-block value, so the root reads it from the state reader. The
// reader must show the state at the START of the block, as on the node
// (every transaction finalized with a no-op writer, plain state written
// after the root). These tests run one such block through the replay path
// (p1Execute) and through the node's state processor and compare.

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

const (
	p1pbGasLimit = 30_000_000
	p1pbTime     = 1_000
)

// p1pbConfig is a Profile-1 chain config with every fork through Amsterdam
// active from genesis.
func p1pbConfig() *params.ChainConfig {
	zero := big.NewInt(0)
	return &params.ChainConfig{
		ChainID: big.NewInt(94), N42Profile: params.N42Profile1, Consensus: params.Faker,
		HomesteadBlock: zero, TangerineWhistleBlock: zero, SpuriousDragonBlock: zero,
		ByzantiumBlock: zero, ConstantinopleBlock: zero, PetersburgBlock: zero,
		IstanbulBlock: zero, BerlinBlock: zero, LondonBlock: zero,
		ShanghaiTime: zero, CancunTime: zero, PragueTime: zero, OsakaTime: zero, GlamsterdamTime: zero,
	}
}

// p1pbConstructorCode stores 0x11 at slot 1 and 0x22 at slot 2, sets slot 3
// to 5 and back to 0, and returns a one-byte runtime (STOP). Nothing writes
// these slots again.
var p1pbConstructorCode = []byte{
	0x60, 0x11, 0x60, 0x01, 0x55, // SSTORE(1, 0x11)
	0x60, 0x22, 0x60, 0x02, 0x55, // SSTORE(2, 0x22)
	0x60, 0x05, 0x60, 0x03, 0x55, // SSTORE(3, 5)
	0x60, 0x00, 0x60, 0x03, 0x55, // SSTORE(3, 0)
	0x60, 0x00, 0x60, 0x00, 0x53, // MSTORE8(0, 0)
	0x60, 0x01, 0x60, 0x00, 0xf3, // RETURN(0, 1)
}

// p1pbFixture is a target database holding a genesis state at block 0.
type p1pbFixture struct {
	cfg    *params.ChainConfig
	db     kv.RwDB
	key    *ecdsa.PrivateKey
	funder types.Address
	nonce  uint64
}

// p1pbNewFixture writes alloc plus a funded sender as the state of block 0
// (plain tables only; each root computer is seeded from them).
func p1pbNewFixture(t *testing.T, alloc map[types.Address]func(*state.IntraBlockState, types.Address)) *p1pbFixture {
	t.Helper()
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	f := &p1pbFixture{cfg: p1pbConfig(), db: memdb.NewTestDB(t), key: key, funder: crypto.PubkeyToAddress(key.PublicKey)}
	require.NoError(t, f.db.Update(context.Background(), func(tx kv.RwTx) error {
		ibs := state.New(state.NewPlainStateReader(tx))
		ibs.AddBalance(f.funder, new(uint256.Int).Mul(uint256.NewInt(1e18), uint256.NewInt(1000)))
		system := map[types.Address][]byte{
			params.BeaconRootsAddress:         params.BeaconRootsCode,
			vm2.BuilderDepositRequestsAddress: {0x00},
			vm2.BuilderExitRequestsAddress:    {0x00},
		}
		for _, d := range internal.PragueSystemContractDeployments() {
			system[d.Address] = d.Account.Code
		}
		for addr, code := range system {
			ibs.SetNonce(addr, 1)
			ibs.SetCode(addr, code)
		}
		for addr, set := range alloc {
			set(ibs, addr)
		}
		w := state.NewPlainStateWriter(tx, tx, 0)
		return ibs.CommitBlock(f.cfg.Rules(0), w)
	}))
	return f
}

// signed returns a signed dynamic-fee transaction from the funder.
func (f *p1pbFixture) signed(t *testing.T, to *types.Address, value uint64, data []byte) *transaction.Transaction {
	t.Helper()
	txn, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID: uint256.MustFromBig(f.cfg.ChainID), Nonce: f.nonce,
		GasTipCap: uint256.NewInt(1e9), GasFeeCap: uint256.NewInt(1e12), Gas: 1_000_000,
		To: to, Value: uint256.NewInt(value), Data: data,
	}), transaction.LatestSignerForChainID(f.cfg.ChainID), f.key)
	require.NoError(t, err)
	txn.SetFrom(f.funder)
	f.nonce++
	return txn
}

// header returns the block-1 header both paths execute under.
func (f *p1pbFixture) header() *block.Header {
	pbr := types.HexToHash("0xbeac")
	rewards := hash.DeriveSha(block.Rewards(nil))
	return &block.Header{
		Number: uint256.NewInt(1), Time: p1pbTime, GasLimit: p1pbGasLimit,
		BaseFee: uint256.NewInt(1e9), Difficulty: uint256.NewInt(0),
		Coinbase: types.Address{0xcb}, ParentBeaconRoot: &pbr, WithdrawalsHash: &rewards,
	}
}

// p1pbSeededQMDB returns a QMDB root computer holding the plain state of tx.
func p1pbSeededQMDB(t *testing.T, tx kv.Tx) *commitment.QMDBRootComputer {
	t.Helper()
	accts, stor, err := (&EngineV2{}).readAllState(tx)
	require.NoError(t, err)
	rc := commitment.NewQMDBRootComputer()
	_, err = rc.ComputeRoot(accts, stor)
	require.NoError(t, err)
	return rc
}

// nodeRoot executes txs as block 1 through the node's state processor (each
// transaction finalized with a no-op writer) and returns the profile-1 state
// root and the QMDB tree it was computed on. Nothing is written.
func (f *p1pbFixture) nodeRoot(t *testing.T, txs []*transaction.Transaction) (types.Hash, *qmdb.Tree) {
	t.Helper()
	h := f.header()
	blk := block.NewBlock(h, txs).(*block.Block)
	var root types.Hash
	var tree *qmdb.Tree
	require.NoError(t, f.db.View(context.Background(), func(tx kv.Tx) error {
		rc := p1pbSeededQMDB(t, tx)
		reader := state.NewPlainStateReader(tx)
		ibs := state.New(reader)
		ibs.SetRootComputer(rc)
		ibs.ApplyUnchangedAccountRule(f.cfg, h.Time)
		sp := internal.NewStateProcessor(f.cfg, &internal.BlockChain{}, rpTFakerEngine{}) // Process reads bc.senderHints
		receipts, _, _, _, err := sp.Process(blk, ibs, reader, state.NewNoopWriter(), func(uint64) types.Hash { return types.Hash{} })
		if err != nil {
			return err
		}
		for i, r := range receipts {
			require.Equal(t, block.ReceiptStatusSuccessful, r.Status, "node tx %d", i)
		}
		root = ibs.IntermediateRoot()
		tree = rc.Tree()
		return nil
	}))
	return root, tree
}

// replayEngine is a profile-1 replay engine with no source, enough for
// p1Execute.
func (f *p1pbFixture) replayEngine() *EngineV2 {
	return &EngineV2{
		cfg:        ConfigV2{ChainConfig: f.cfg, Profile1Genesis: &conf.Genesis{}},
		stats:      NewStats(),
		log:        log2.New(),
		topups:     make(map[types.Address]*uint256.Int),
		p1Dropped:  make(map[types.Address]struct{}),
		p1Unfunded: make(map[types.Address]struct{}),
	}
}

// replayRoot executes txs as block 1 through the replay-v2 profile-1 block
// path, committing its writes, and returns the root and the QMDB tree.
func (f *p1pbFixture) replayRoot(t *testing.T, txs []*transaction.Transaction) (types.Hash, *qmdb.Tree) {
	t.Helper()
	h := f.header()
	e := f.replayEngine()
	var root types.Hash
	var tree *qmdb.Tree
	require.NoError(t, f.db.Update(context.Background(), func(tx kv.RwTx) error {
		rc := p1pbSeededQMDB(t, tx)
		x, err := e.p1Execute(tx, nil, rc, 1, h, *h.ParentBeaconRoot, nil, txs, false)
		if err != nil {
			return err
		}
		require.Len(t, x.applied, len(txs), "replay applied")
		for i, r := range x.receipts {
			require.Equal(t, block.ReceiptStatusSuccessful, r.Status, "replay tx %d", i)
		}
		root, tree = x.root, rc.Tree()
		return nil
	}))
	return root, tree
}

// plainStorage reads one slot from the plain Storage table.
func (f *p1pbFixture) plainStorage(t *testing.T, addr types.Address, slot types.Hash) uint256.Int {
	t.Helper()
	var v uint256.Int
	require.NoError(t, f.db.View(context.Background(), func(tx kv.Tx) error {
		enc, err := state.NewPlainStateReader(tx).ReadAccountStorage(addr, &slot)
		v.SetBytes(enc)
		return err
	}))
	return v
}

// treeSlot reads one slot from a QMDB tree (ok false when absent).
func treeSlot(tree *qmdb.Tree, addr types.Address, slot types.Hash) (uint256.Int, bool) {
	var v uint256.Int
	b, ok := tree.Get(qmdb.Hash(commitment.StorageKeyHash(addr, slot)))
	v.SetBytes(b)
	return v, ok
}

// The regression: a contract created in the block whose constructor stores
// slots nothing writes again. Its slots must reach the QMDB tree, and the
// replay root must equal the node's.
func TestP1ReplayConstructorSlotsReachQMDB(t *testing.T) {
	f := p1pbNewFixture(t, nil)
	deploy := f.signed(t, nil, 0, p1pbConstructorCode)
	contract := crypto.CreateAddress(f.funder, deploy.Nonce())
	txs := []*transaction.Transaction{deploy}

	nodeRoot, nodeTree := f.nodeRoot(t, txs)
	replayRoot, replayTree := f.replayRoot(t, txs)

	s1, s2, s3 := types.BigToHash(big.NewInt(1)), types.BigToHash(big.NewInt(2)), types.BigToHash(big.NewInt(3))
	for _, c := range []struct {
		slot types.Hash
		want uint64
	}{{s1, 0x11}, {s2, 0x22}} {
		v, ok := treeSlot(nodeTree, contract, c.slot)
		require.True(t, ok && v.Uint64() == c.want, "node QMDB slot %x = %v (present %v), want %#x", c.slot, v.Uint64(), ok, c.want)
		v, ok = treeSlot(replayTree, contract, c.slot)
		require.True(t, ok && v.Uint64() == c.want, "replay QMDB slot %x = %v (present %v), want %#x", c.slot, v.Uint64(), ok, c.want)
		pv := f.plainStorage(t, contract, c.slot)
		require.Equal(t, c.want, pv.Uint64(), "replay plain slot %x", c.slot)
	}
	_, ok := treeSlot(replayTree, contract, s3)
	require.False(t, ok, "set-and-reset slot 3 must not be in the replay QMDB tree")
	require.Equal(t, nodeRoot, replayRoot, "replay root must equal the node's state-processor root")
}

// p1pbFactoryCode is a factory's runtime: CREATE2(value=CALLVALUE,
// initcode=calldata, salt=0).
var p1pbFactoryCode = []byte{
	0x36, 0x60, 0x00, 0x60, 0x00, 0x37, // CALLDATACOPY(0, 0, CALLDATASIZE)
	0x60, 0x00, 0x36, 0x60, 0x00, 0x34, 0xf5, // CREATE2(CALLVALUE, 0, CALLDATASIZE, 0)
	0x50, 0x00, // POP, STOP
}

// p1pbMetamorphicInit is init code whose constructor, created with no value,
// stores 0x11 at slot 1 and self-destructs (in its creating transaction, so
// the account is destroyed under EIP-6780); created with value, it stores
// 0x22 at slot 2 and returns a one-byte runtime. The same init code and
// salt give the same address both times.
var p1pbMetamorphicInit = []byte{
	0x34, 0x60, 0x0c, 0x57, // JUMPI(12, CALLVALUE)
	0x60, 0x11, 0x60, 0x01, 0x55, // SSTORE(1, 0x11)
	0x60, 0x00, 0xff, // SELFDESTRUCT(0)
	0x5b,                         // 12: JUMPDEST
	0x60, 0x22, 0x60, 0x02, 0x55, // SSTORE(2, 0x22)
	0x60, 0x00, 0x60, 0x00, 0x53, // MSTORE8(0, 0)
	0x60, 0x01, 0x60, 0x00, 0xf3, // RETURN(0, 1)
}

// A contract created, destroyed and created again at the same address in
// one block: every creation registers a storage wipe (captureWipedSlots
// enumerates the reader), and the surviving contract's slots go through the
// wiped branch of the net-change rule. The replay path must commit what the
// node commits: the second incarnation's slot, not the first's.
func TestP1ReplayRecreatedContractMatchesNode(t *testing.T) {
	factory := types.HexToAddress("0xfac7")
	f := p1pbNewFixture(t, map[types.Address]func(*state.IntraBlockState, types.Address){
		factory: func(ibs *state.IntraBlockState, a types.Address) {
			ibs.SetNonce(a, 1)
			ibs.SetCode(a, p1pbFactoryCode)
		},
	})
	created := crypto.CreateAddress2(factory, types.Hash{}, crypto.Keccak256(p1pbMetamorphicInit))
	txs := []*transaction.Transaction{
		f.signed(t, &factory, 0, p1pbMetamorphicInit), // create, store slot 1, destroy
		f.signed(t, &factory, 1, p1pbMetamorphicInit), // create again, store slot 2
	}

	nodeRoot, nodeTree := f.nodeRoot(t, txs)
	replayRoot, replayTree := f.replayRoot(t, txs)

	s1, s2 := types.BigToHash(big.NewInt(1)), types.BigToHash(big.NewInt(2))
	for name, tree := range map[string]*qmdb.Tree{"node": nodeTree, "replay": replayTree} {
		v, ok := treeSlot(tree, created, s2)
		require.True(t, ok && v.Uint64() == 0x22, "%s QMDB slot 2 = %v (present %v), want 0x22", name, v.Uint64(), ok)
		_, ok = treeSlot(tree, created, s1)
		require.False(t, ok, "%s QMDB holds the destroyed incarnation's slot 1", name)
	}
	pv := f.plainStorage(t, created, s2)
	require.Equal(t, uint64(0x22), pv.Uint64(), "replay plain slot 2")
	pv = f.plainStorage(t, created, s1)
	require.True(t, pv.IsZero(), "replay plain slot 1 = %v, want none", pv.Uint64())
	require.Equal(t, nodeRoot, replayRoot, "replay root must equal the node's state-processor root")
}
