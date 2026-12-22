// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// A Profile-1 leader puts its parent's executed EIP-7685 requests hash into
// the header it seals, also when the parent made requests (AM25, A10). Block 1
// calls the EIP-7002 and/or EIP-7251 contract: its own header carries genesis's
// sha256(""), its stored result the hash of its requests, and block 2's header
// carries that hash, whether the leader sealed the parent itself or imported
// it. Block 2 makes no request, so its own result is sha256("") again.
func TestProfile1LeaderCarriesParentRequestsHash(t *testing.T) {
	source, target := bytes.Repeat([]byte{0xa1}, 48), bytes.Repeat([]byte{0xb2}, 48)
	const amount = uint64(1_000_000_000)
	noRequests := types.Hash(sha256.Sum256(nil))

	for _, tc := range []struct {
		name                      string
		withdrawal, consolidation bool
	}{
		{"withdrawal request (7002)", true, false},
		{"consolidation request (7251)", false, true},
		{"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := mnTNewChainFixtureWith(t, func(cfg *params.ChainConfig, alloc conf.GenesisAlloc) {
				cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime = big.NewInt(0), big.NewInt(0), big.NewInt(0)
				for _, d := range internal.PragueSystemContractDeployments() {
					alloc[d.Address] = d.Account
				}
			})
			// The fixture chain cannot start as Profile 1 (it has no QMDB
			// state); the config it shares with the worker is switched now.
			f.Config.N42Profile = params.N42Profile1
			saved := block.DeferredExecutionTime
			block.DeferredExecutionTime = 1
			t.Cleanup(func() { block.DeferredExecutionTime = saved })

			// What the two contracts return at the block's end, and its
			// EIP-7685 hash, written out here independently of the node.
			sender := f.Senders[0]
			var txs []*transaction.Transaction
			var digests []byte
			add := func(to types.Address, input, request []byte) {
				txs = append(txs, p1csSigned(t, f, uint64(len(txs)), &to, 1, input))
				d := sha256.Sum256(request)
				digests = append(digests, d[:]...)
			}
			if tc.withdrawal {
				add(vm2.WithdrawalRequestsAddress,
					binary.BigEndian.AppendUint64(bytes.Clone(source), amount),
					binary.LittleEndian.AppendUint64(bytes.Join([][]byte{{0x01}, sender[:], source}, nil), amount))
			}
			if tc.consolidation {
				add(vm2.ConsolidationRequestsAddress,
					bytes.Join([][]byte{source, target}, nil),
					bytes.Join([][]byte{{0x02}, sender[:], source, target}, nil))
			}
			want := types.Hash(sha256.Sum256(digests))

			// build runs one leader build on parent with the steps of
			// commitWork and returns the task handed to the sealer.
			build := func(w *worker, parent types.Hash, pending []*transaction.Transaction) *task {
				t.Helper()
				env, err := w.prepareWork(&generateParams{timestamp: uint64(time.Now().Unix()), coinbase: f.Coinbase, parentHash: parent})
				require.NoError(t, err)
				rtx, err := f.DB.BeginRo(context.Background())
				require.NoError(t, err)
				defer rtx.Rollback()
				ibs := state.New(state.NewPlainStateReader(rtx))
				require.NoError(t, internal.ProcessExecutionBlockStart(env.header.ParentBeaconRoot, w.chainConfig, ibs, env.header, w.engine))
				w.txsPool = &mnTStubTxsPool{pending: map[types.Address][]*transaction.Transaction{sender: pending}}
				require.NoError(t, w.fillTransactions(nil, env, ibs, func(types.Hash, uint64) *block.Header { return nil }, nil, newBuildStallWatchdog(false, ""), nil))
				require.Len(t, env.txs, len(pending))
				for i, r := range env.receipts {
					require.Equal(t, block.ReceiptStatusSuccessful, r.Status, "tx %d", i)
				}
				requests, err := internal.ProcessExecutionBlockEnd(env.receipts, w.chainConfig, ibs, env.header, w.engine)
				require.NoError(t, err)
				require.Len(t, requests, len(pending))
				internal.StampRequestsHash(w.chainConfig, env.header, requests)
				require.NoError(t, w.commit(env, state.NewNoopWriter(), ibs, time.Now(), nil, nil, nil, false, types.Hash{}, time.Time{}, time.Time{}, 0))
				select {
				case tk := <-w.taskCh:
					require.NotNil(t, tk.exec)
					return tk
				default:
					t.Fatal("commit sent no task")
					return nil
				}
			}
			carried := func(tk *task) types.Hash {
				t.Helper()
				rh := tk.block.Header().(*block.Header).RequestsHash
				require.NotNil(t, rh)
				return *rh
			}

			leader := mnTBareWorker(t, f, nil)
			atomic.StoreInt32(&leader.running, 1)
			first := build(leader, types.Hash{}, txs)
			require.Equal(t, noRequests, carried(first), "block 1 carries genesis's")
			require.Equal(t, want, first.exec.RequestsHash, "block 1's own requests")

			// The same leader extends its own sealed block.
			leader.pendingTasks[leader.engine.SealHash(first.block.Header())] = first
			leader.rememberSealed(first.block)
			own := build(leader, first.block.Hash(), nil)
			require.Equal(t, first.block.Hash(), own.block.ParentHash())
			require.Equal(t, want, carried(own), "block 2 on the leader's own block 1")
			require.Equal(t, noRequests, own.exec.RequestsHash)

			// Another leader holds block 1 and its result from the import.
			require.NoError(t, f.DB.Update(context.Background(), func(tx kv.RwTx) error {
				rawdb.WriteHeader(tx, first.block.Header().(*block.Header))
				return rawdb.WriteExecutedResult(tx, first.block.Hash(), *first.exec)
			}))
			other := mnTBareWorker(t, f, nil)
			atomic.StoreInt32(&other.running, 1)
			other.sealedByHash[first.block.Hash()] = first.block // for prepareWork only: no sealedExec entry
			imported := build(other, first.block.Hash(), nil)
			require.Equal(t, want, carried(imported), "block 2 on an imported block 1")
		})
	}
}
