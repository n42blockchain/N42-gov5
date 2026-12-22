// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// p7702Engine is a consensus engine whose Finalize does nothing, so the
// committed state is exactly what the transactions produce.
type p7702Engine struct {
	transferTestEngine
	root *types.Hash // when set, Finalize records the state's root here
}

func (e p7702Engine) Finalize(_ consensus.ChainHeaderReader, _ block.IHeader, s *state.IntraBlockState, _ []*transaction.Transaction, _ []block.IHeader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
	if e.root != nil {
		*e.root = s.IntermediateRoot()
	}
	return nil, nil, s.Error()
}

// p7702Outcome is what one run leaves in the database.
type p7702Outcome struct {
	gas      uint64
	setup    bool                     // the parallel executor ran (its phase breakdown was published)
	accounts map[types.Address]string // nonce, balance, code hash per account row
	storage  map[string]string
	code     map[types.Hash]string // code rows
	root     types.Hash            // computed over the committed rows (empty accounts are not leaves)
	treeRoot types.Hash            // the QMDB tree's root at Finalize, as a node would seal it
}

// p7702Delegation is the EIP-7702 delegation designator for target.
func p7702Delegation(target types.Address) []byte {
	return append([]byte{0xef, 0x01, 0x00}, target[:]...)
}

func p7702Auth(t *testing.T, chainID uint64, key *ecdsa.PrivateKey, to types.Address, nonce uint64) *transaction.Authorization {
	t.Helper()
	return signAuthorization(t, key, &transaction.Authorization{ChainID: *uint256.NewInt(chainID), Address: to, Nonce: nonce})
}

// p7702Run executes blk on a fresh database seeded by seed, serially or
// through ProcessParallel, commits it through the real plain-state writer
// and returns the committed rows and a real state root computed over them.
func p7702Run(t *testing.T, cfg *params.ChainConfig, blk *block.Block, seed func(*state.IntraBlockState), parallel bool) p7702Outcome {
	t.Helper()
	db := newRealignTestDB(t)
	rules := cfg.RulesWithTimestamp(1, 1)
	require.NoError(t, db.Update(t.Context(), func(tx kv.RwTx) error {
		ibs := state.New(state.NewPlainStateReader(tx))
		seed(ibs)
		return ibs.CommitBlock(rules, state.NewPlainStateWriter(tx, tx, 0))
	}))

	var out p7702Outcome
	// The live QMDB tree is seeded from the committed pre-state, as on a
	// node, so Finalize's root sees every leaf the block creates, including
	// an empty one.
	rc := commitment.NewQMDBRootComputer()
	require.NoError(t, db.Update(t.Context(), func(tx kv.RwTx) error {
		pre := map[types.Address]*account.StateAccount{}
		c, err := tx.Cursor(modules.Account)
		if err != nil {
			return err
		}
		defer c.Close()
		for k, v, err := c.First(); k != nil; k, v, err = c.Next() {
			if err != nil {
				return err
			}
			var a account.StateAccount
			if err := a.DecodeForStorageV2(v); err != nil {
				return err
			}
			pre[types.BytesToAddress(k)] = &a
		}
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		if _, err := rc.ComputeRoot(pre, nil); err != nil {
			return err
		}
		_, err = rc.FlushTo(tx)
		return err
	}))
	rc.CommitFlushed()
	proc := NewStateProcessor(cfg, &BlockChain{ChainDB: db}, p7702Engine{root: &out.treeRoot})
	hashFn := func(uint64) types.Hash { return types.Hash{} }
	require.NoError(t, db.Update(t.Context(), func(tx kv.RwTx) error {
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		ibs := state.New(state.NewPlainStateReader(tx))
		ibs.SetRootComputer(rc)
		writer := state.NewPlainStateWriter(tx, tx, 1)
		var err error
		if parallel {
			_, _, _, out.gas, err = proc.ProcessParallel(blk, ibs, ibs.GetStateReader(), writer, hashFn)
		} else {
			_, _, _, out.gas, err = proc.Process(blk, ibs, ibs.GetStateReader(), writer, hashFn)
		}
		if err != nil {
			return err
		}
		if err := ibs.CommitBlock(rules, writer); err != nil {
			return err
		}
		if err := writer.WriteChangeSets(); err != nil {
			return err
		}
		if err := writer.WriteHistory(); err != nil {
			return err
		}
		_, err = rc.FlushTo(tx)
		return err
	}))
	rc.CommitFlushed()
	// Only the parallel run publishes Setup (worker readers and executor).
	out.setup = proc.LastPhases().Setup > 0

	out.accounts = map[types.Address]string{}
	out.storage = map[string]string{}
	out.code = map[types.Hash]string{}
	accts := map[types.Address]*account.StateAccount{}
	stor := map[types.Address]map[types.Hash]*uint256.Int{}
	require.NoError(t, db.View(t.Context(), func(tx kv.Tx) error {
		rows := func(table string, f func(k, v []byte) error) error {
			c, err := tx.Cursor(table)
			if err != nil {
				return err
			}
			defer c.Close()
			for k, v, err := c.First(); k != nil; k, v, err = c.Next() {
				if err != nil {
					return err
				}
				if err := f(k, v); err != nil {
					return err
				}
			}
			return nil
		}
		if err := rows(modules.Account, func(k, v []byte) error {
			var a account.StateAccount
			if err := a.DecodeForStorageV2(v); err != nil {
				return err
			}
			addr := types.BytesToAddress(k)
			out.accounts[addr] = fmt.Sprintf("nonce=%d balance=%s codehash=%x", a.Nonce, a.Balance.Dec(), a.CodeHash)
			accts[addr] = &a
			return nil
		}); err != nil {
			return err
		}
		if err := rows(modules.Storage, func(k, v []byte) error {
			out.storage[fmt.Sprintf("%x", k)] = fmt.Sprintf("%x", v)
			addr, slot := types.BytesToAddress(k[:20]), types.BytesToHash(k[20:])
			if stor[addr] == nil {
				stor[addr] = map[types.Hash]*uint256.Int{}
			}
			stor[addr][slot] = new(uint256.Int).SetBytes(v)
			return nil
		}); err != nil {
			return err
		}
		return rows(modules.Code, func(k, v []byte) error {
			out.code[types.BytesToHash(k)] = fmt.Sprintf("%x", v)
			return nil
		})
	}))
	// A real root: a fresh QMDB tree over every committed account and slot.
	var err error
	out.root, err = commitment.NewQMDBRootComputer().ComputeRoot(accts, stor)
	require.NoError(t, err)
	return out
}

// TestParallelEIP7702DelegationClear compares ProcessParallel with the
// serial Process on blocks (more than four transactions, no fee-recipient
// touch, pre-Glamsterdam) that clear an EIP-7702 delegation: A sets and
// clears it inside one block, B clears one set in an earlier block. The
// comparison is over the committed account rows, code rows and a state root
// computed from them -- not ibs.IntermediateRoot(), which a parallel run
// leaves meaningless.
func TestParallelEIP7702DelegationClear(t *testing.T) {
	for _, tc := range []struct {
		name      string
		preDeleg  bool // the authority is delegated before the block
		authNonce []uint64
	}{
		{name: "A_set_then_clear_in_one_block", authNonce: []uint64{0, 1}},
		{name: "B_clear_of_earlier_delegation", preDeleg: true, authNonce: []uint64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testStateTransitionChainConfig()
			cfg.StorageNetChangeTime = big.NewInt(0) // without it the block runs serial
			cfg.OsakaTime = nil                      // Prague (type-4 transactions), not Glamsterdam
			target := types.Address{19: 0x42}

			const nSender = 6
			keys := make([]*ecdsa.PrivateKey, nSender)
			senders := make([]types.Address, nSender)
			for i := range keys {
				k, err := crypto.GenerateKey()
				require.NoError(t, err)
				keys[i], senders[i] = k, crypto.PubkeyToAddress(k.PublicKey)
			}
			authKey, err := crypto.GenerateKey()
			require.NoError(t, err)
			authority := crypto.PubkeyToAddress(authKey.PublicKey)

			signer := transaction.NewLondonSigner(cfg.ChainID)
			chainID := cfg.ChainID.Uint64()
			var txs []*transaction.Transaction
			for i, n := range tc.authNonce {
				to := target
				if tc.preDeleg || i == 1 {
					to = types.Address{} // clear
				}
				tx, err := transaction.SignTx(transaction.NewTx(&transaction.SetCodeTx{
					ChainID: uint256.NewInt(chainID), Nonce: 0, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(100),
					Gas: 200_000, To: &authority, Value: uint256.NewInt(0),
					AuthList: transaction.AuthorizationList{p7702Auth(t, chainID, authKey, to, n)},
				}), signer, keys[i])
				require.NoError(t, err)
				txs = append(txs, tx)
			}
			for i := len(tc.authNonce); i < nSender; i++ {
				to := types.Address{18: 0xE0, 19: byte(i)}
				tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
					ChainID: uint256.NewInt(chainID), Nonce: 0, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(100),
					Gas: 50_000, To: &to, Value: uint256.NewInt(1000),
				}), signer, keys[i])
				require.NoError(t, err)
				txs = append(txs, tx)
			}
			require.Greater(t, len(txs), 4)

			seed := func(ibs *state.IntraBlockState) {
				for _, s := range senders {
					ibs.AddBalance(s, uint256.NewInt(1_000_000_000_000_000_000))
				}
				for _, d := range PragueSystemContractDeployments() {
					ibs.SetNonce(d.Address, d.Account.Nonce)
					ibs.SetCode(d.Address, d.Account.Code)
				}
				ibs.SetCode(target, []byte{0x60, 0x01, 0x60, 0x00, 0x55, 0x00})
				if tc.preDeleg {
					ibs.SetNonce(authority, 1)
					ibs.SetCode(authority, p7702Delegation(target))
				}
			}
			header := &block.Header{
				Number: uint256.NewInt(1), Time: 1, GasLimit: 30_000_000, BaseFee: uint256.NewInt(7),
				Difficulty: uint256.NewInt(0), Coinbase: types.Address{18: 1},
			}
			// Discovery pass for the header's gas figure.
			var gas uint64
			dbd := newRealignTestDB(t)
			require.NoError(t, dbd.Update(t.Context(), func(tx kv.RwTx) error {
				s := state.New(state.NewPlainStateReader(tx))
				seed(s)
				if err := s.CommitBlock(cfg.RulesWithTimestamp(1, 1), state.NewPlainStateWriter(tx, tx, 0)); err != nil {
					return err
				}
				ibs := state.New(state.NewPlainStateReader(tx))
				gp := new(common.GasPool).AddGas(header.GasLimit)
				for i, txn := range txs {
					ibs.Prepare(txn.Hash(), types.Hash{}, i)
					if _, _, err := ApplyTransaction(cfg, func(uint64) types.Hash { return types.Hash{} }, p7702Engine{}, nil, gp, ibs, state.NewNoopWriter(), header, txn, &gas, vm2.Config{}); err != nil {
						return err
					}
				}
				return nil
			}))
			header.GasUsed = gas
			emptyRequests := types.Hash(sha256.Sum256(nil))
			header.RequestsHash = &emptyRequests
			blk := block.NewBlock(header, txs).(*block.Block)

			serial := p7702Run(t, cfg, blk, seed, false)
			par := p7702Run(t, cfg, blk, seed, true)

			require.False(t, serial.setup, "the serial run must not use the parallel executor")
			require.True(t, par.setup, "the parallel path did not run")
			require.NotEmpty(t, serial.accounts, "serial write set is empty: harness broken")
			require.Contains(t, serial.accounts[authority], fmt.Sprintf("nonce=%d ", tc.authNonce[len(tc.authNonce)-1]+1), "the authorizations were not applied")
			require.Contains(t, serial.accounts[authority], fmt.Sprintf("codehash=%x", crypto.Keccak256(nil)), "serial: the delegation must end cleared")
			require.NotEqual(t, types.Hash{}, serial.root)

			require.Equal(t, serial.gas, par.gas, "gas")
			require.Equal(t, serial.accounts, par.accounts, "account rows (nonce, balance, code hash)")
			require.Equal(t, serial.code, par.code, "code rows")
			require.Equal(t, serial.storage, par.storage, "storage rows")
			require.Equal(t, serial.root, par.root, "state root over the committed rows")
			require.NotEqual(t, types.Hash{}, serial.treeRoot)
			require.Equal(t, serial.treeRoot, par.treeRoot, "state root of the live tree")
		})
	}
}
