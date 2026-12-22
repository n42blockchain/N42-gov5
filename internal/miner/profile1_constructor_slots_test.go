// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

// Profile-1 D5 (storage net change) on the node's two block paths. A slot
// first stored by the transaction that creates its contract has no captured
// start-of-block value; the root reads it from the state reader, which on
// both paths still shows the start of the block (every transaction is
// finalized with a no-op writer). The builder (fillTransactions) and the
// importer (StateProcessor.Process) must put such slots in the QMDB tree and
// agree on the root. internal/replay checks its profile-1 block path against
// the importer on the same two cases (engine_v2_p1_preblock_test.go).

import (
	"context"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// p1csConstructorCode stores 0x11 at slot 1 and 0x22 at slot 2, sets slot 3
// to 5 and back to 0, and returns a one-byte runtime.
var p1csConstructorCode = []byte{
	0x60, 0x11, 0x60, 0x01, 0x55,
	0x60, 0x22, 0x60, 0x02, 0x55,
	0x60, 0x05, 0x60, 0x03, 0x55,
	0x60, 0x00, 0x60, 0x03, 0x55,
	0x60, 0x00, 0x60, 0x00, 0x53,
	0x60, 0x01, 0x60, 0x00, 0xf3,
}

// p1csFactoryCode: CREATE2(value=CALLVALUE, initcode=calldata, salt=0).
var p1csFactoryCode = []byte{
	0x36, 0x60, 0x00, 0x60, 0x00, 0x37,
	0x60, 0x00, 0x36, 0x60, 0x00, 0x34, 0xf5,
	0x50, 0x00,
}

// p1csMetamorphicInit: with no value, SSTORE(1, 0x11) and SELFDESTRUCT in the
// creating transaction; with value, SSTORE(2, 0x22) and a one-byte runtime.
var p1csMetamorphicInit = []byte{
	0x34, 0x60, 0x0c, 0x57,
	0x60, 0x11, 0x60, 0x01, 0x55,
	0x60, 0x00, 0xff,
	0x5b,
	0x60, 0x22, 0x60, 0x02, 0x55,
	0x60, 0x00, 0x60, 0x00, 0x53,
	0x60, 0x01, 0x60, 0x00, 0xf3,
}

var p1csFactory = types.HexToAddress("0xfac7")

// p1csSeededQMDB returns a QMDB root computer holding the plain state of tx.
func p1csSeededQMDB(t *testing.T, tx kv.Tx) *commitment.QMDBRootComputer {
	t.Helper()
	accounts := map[types.Address]*account.StateAccount{}
	require.NoError(t, tx.ForEach(modules.Account, nil, func(k, v []byte) error {
		var a account.StateAccount
		if err := a.DecodeForStorage(v); err != nil {
			return err
		}
		if a.CodeHash == (types.Hash{}) {
			a.CodeHash = crypto.Keccak256Hash(nil)
		}
		accounts[types.BytesToAddress(k)] = &a
		return nil
	}))
	storage := map[types.Address]map[types.Hash]*uint256.Int{}
	require.NoError(t, tx.ForEach(modules.Storage, nil, func(k, v []byte) error {
		addr, slot, ok := modules.SplitPlainStorageKey(k)
		require.True(t, ok)
		if storage[addr] == nil {
			storage[addr] = map[types.Hash]*uint256.Int{}
		}
		storage[addr][slot] = new(uint256.Int).SetBytes(v)
		return nil
	}))
	rc := commitment.NewQMDBRootComputer()
	_, err := rc.ComputeRoot(accounts, storage)
	require.NoError(t, err)
	return rc
}

func p1csTreeSlot(tree *qmdb.Tree, addr types.Address, slot uint64) (uint64, bool) {
	b, ok := tree.Get(qmdb.Hash(commitment.StorageKeyHash(addr, types.BigToHash(new(big.Int).SetUint64(slot)))))
	return new(uint256.Int).SetBytes(b).Uint64(), ok
}

func TestProfile1ConstructorSlotsBuilderAndImporterAgree(t *testing.T) {
	for _, tc := range []struct {
		name string
		// txs returns sender 0's transactions and the contract they create.
		txs     func(t *testing.T, f *mnTChainFixture) ([]*transaction.Transaction, types.Address)
		present map[uint64]uint64 // slot -> value in the tree
		absent  []uint64
	}{
		{
			name: "constructor-only slots",
			txs: func(t *testing.T, f *mnTChainFixture) ([]*transaction.Transaction, types.Address) {
				tx := p1csSigned(t, f, 0, nil, 0, p1csConstructorCode)
				return []*transaction.Transaction{tx}, crypto.CreateAddress(f.Senders[0], 0)
			},
			present: map[uint64]uint64{1: 0x11, 2: 0x22},
			absent:  []uint64{3},
		},
		{
			name: "contract destroyed and created again in the block",
			txs: func(t *testing.T, f *mnTChainFixture) ([]*transaction.Transaction, types.Address) {
				return []*transaction.Transaction{
						p1csSigned(t, f, 0, &p1csFactory, 0, p1csMetamorphicInit),
						p1csSigned(t, f, 1, &p1csFactory, 1, p1csMetamorphicInit),
					},
					crypto.CreateAddress2(p1csFactory, types.Hash{}, crypto.Keccak256(p1csMetamorphicInit))
			},
			present: map[uint64]uint64{2: 0x22},
			absent:  []uint64{1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := mnTNewChainFixtureWith(t, func(cfg *params.ChainConfig, alloc conf.GenesisAlloc) {
				cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime, cfg.OsakaTime = big.NewInt(0), big.NewInt(0), big.NewInt(0), big.NewInt(0)
				cfg.GlamsterdamTime = nil
				cfg.Consensus = params.HotStuffConsensus
				for _, d := range internal.PragueSystemContractDeployments() {
					alloc[d.Address] = d.Account
				}
				alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}
				alloc[vm2.BuilderDepositRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
				alloc[vm2.BuilderExitRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
				alloc[p1csFactory] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: p1csFactoryCode}
			})
			txs, contract := tc.txs(t, f)

			// Builder: fillTransactions between the block-start and block-end
			// system calls, as commitWork runs it, on a QMDB profile-1 state.
			w := mnTNewIdleWorker(t, f, &mnTStubTxsPool{})
			w.setCoinbase(f.Coinbase)
			ibs, env := mnTPrepareEnvAndState(t, w, f)
			// The fixture chain cannot start as Profile 1; switch the shared
			// config as TestFillTransactionsProfile1SkipsRefusedTypes does.
			f.Config.N42Profile = params.N42Profile1
			require.True(t, w.chainConfig.IsProfile1())
			pbr := types.HexToHash("0xbeac")
			env.header.ParentBeaconRoot = &pbr

			rtx, err := f.DB.BeginRo(context.Background())
			require.NoError(t, err)
			defer rtx.Rollback()
			builderRC := p1csSeededQMDB(t, rtx)
			ibs.SetRootComputer(builderRC)
			ibs.ApplyUnchangedAccountRule(w.chainConfig, env.header.Time)
			require.NoError(t, internal.ProcessExecutionBlockStart(env.header.ParentBeaconRoot, w.chainConfig, ibs, env.header, w.engine))
			w.txsPool = &mnTStubTxsPool{pending: map[types.Address][]*transaction.Transaction{f.Senders[0]: txs}}
			require.NoError(t, w.fillTransactions(nil, env, ibs, func(types.Hash, uint64) *block.Header { return nil }, nil, newBuildStallWatchdog(false, ""), nil))
			require.Len(t, env.txs, len(txs), "builder packed")
			for i, r := range env.receipts {
				require.Equal(t, block.ReceiptStatusSuccessful, r.Status, "builder tx %d", i)
			}
			_, err = internal.ProcessExecutionBlockEnd(env.receipts, w.chainConfig, ibs, env.header, w.engine)
			require.NoError(t, err)
			builderRoot := ibs.IntermediateRoot()

			// Importer: the same block through StateProcessor.Process.
			h := block.CopyHeader(env.header)
			rewards := hash.DeriveSha(block.Rewards(nil))
			h.WithdrawalsHash = &rewards
			h.Coinbase = f.Coinbase
			blk := block.NewBlock(h, env.txs).(*block.Block)
			importerRC := p1csSeededQMDB(t, rtx)
			reader := state.NewPlainStateReader(rtx)
			ibs2 := state.New(reader)
			ibs2.SetRootComputer(importerRC)
			ibs2.ApplyUnchangedAccountRule(f.Config, h.Time)
			sp := internal.NewStateProcessor(f.Config, f.Chain, f.Engine)
			receipts, _, _, _, err := sp.Process(blk, ibs2, reader, state.NewNoopWriter(), func(uint64) types.Hash { return types.Hash{} })
			require.NoError(t, err)
			for i, r := range receipts {
				require.Equal(t, block.ReceiptStatusSuccessful, r.Status, "importer tx %d", i)
			}
			importerRoot := ibs2.IntermediateRoot()

			for name, tree := range map[string]*qmdb.Tree{"builder": builderRC.Tree(), "importer": importerRC.Tree()} {
				for slot, want := range tc.present {
					v, ok := p1csTreeSlot(tree, contract, slot)
					require.True(t, ok && v == want, "%s QMDB slot %d = %#x (present %v), want %#x", name, slot, v, ok, want)
				}
				for _, slot := range tc.absent {
					_, ok := p1csTreeSlot(tree, contract, slot)
					require.False(t, ok, "%s QMDB holds slot %d", name, slot)
				}
			}
			require.Equal(t, importerRoot, builderRoot, "builder and importer roots")
		})
	}
}

// p1csSigned signs a dynamic-fee transaction from sender 0.
func p1csSigned(t *testing.T, f *mnTChainFixture, nonce uint64, to *types.Address, value uint64, data []byte) *transaction.Transaction {
	t.Helper()
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID: uint256.MustFromBig(f.Config.ChainID), Nonce: nonce,
		GasTipCap: uint256.NewInt(3e9), GasFeeCap: uint256.NewInt(1e12), Gas: 1_000_000,
		To: to, Value: uint256.NewInt(value), Data: data,
	}), transaction.LatestSignerForChainID(f.Config.ChainID), f.SenderKeys[0])
	require.NoError(t, err)
	tx.SetFrom(f.Senders[0])
	return tx
}
