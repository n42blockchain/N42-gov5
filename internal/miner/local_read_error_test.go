// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"context"
	"errors"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/modules/state"
)

var errDisk = errors.New("disk")

// failingReader fails every read of the accounts in bad.
type failingReader struct {
	state.StateReader
	bad map[types.Address]bool
}

func (r *failingReader) ReadAccountData(a types.Address) (*account.StateAccount, error) {
	if r.bad[a] {
		return nil, errDisk
	}
	return r.StateReader.ReadAccountData(a)
}

// A read of the own state that fails while transactions run stops the build at
// that transaction, and there is no block.
func TestFillStopsOnAFailedStateRead(t *testing.T) {
	f := mnTNewChainFixture(t)
	w := mnTNewIdleWorker(t, f, &mnTStubTxsPool{})
	w.setCoinbase(f.Coinbase)
	_, env := mnTPrepareEnvAndState(t, w, f)
	pending, bad := map[types.Address][]*transaction.Transaction{}, map[types.Address]bool{}
	for i := range f.Senders[:2] {
		pending[f.Senders[i]] = []*transaction.Transaction{f.mnTSignedTransfer(t, i, types.Address{0xbe}, uint256.NewInt(1))}
		bad[f.Senders[i]] = true
	}
	w.txsPool = &mnTStubTxsPool{pending: pending}
	rtx, err := f.DB.BeginRo(context.Background())
	require.NoError(t, err)
	defer rtx.Rollback()
	tried := 0
	fillExecRefusalHook = func(*transaction.Transaction, int, error) { tried++ }
	defer func() { fillExecRefusalHook = nil }()

	ibs := state.New(&failingReader{state.NewPlainStateReader(rtx), bad})
	err = w.fillTransactions(nil, env, ibs, func(types.Hash, uint64) *block.Header { return nil }, nil, newBuildStallWatchdog(false, ""), nil)
	require.ErrorIs(t, err, consensus.ErrInternal)
	require.ErrorIs(t, err, errDisk)
	require.Equal(t, 1, tried)
}

// A failed read of the includability check, which goes past the state of the
// build, costs its sender this block and nobody else.
func TestFillSkipsTheSenderOfAFailedCheck(t *testing.T) {
	d := newTwoDimFixture(t, 2)
	to := types.Address{0xbe, 0xef}
	d.untraced = func(r state.StateReader) state.StateReader {
		return &failingReader{r, map[types.Address]bool{d.addr[0]: true}}
	}
	refused := 0
	fillRefusalHook = func(_ *transaction.Transaction, _ int, err error) {
		require.ErrorIs(t, err, consensus.ErrInternal)
		refused++
	}
	defer func() { fillRefusalHook = nil }()
	env := d.fill(t, map[types.Address][]*transaction.Transaction{
		d.addr[0]: {d.sign(t, 0, 0, 9, 21_000, &to, nil), d.sign(t, 0, 1, 9, 21_000, &to, nil)},
		d.addr[1]: {d.sign(t, 1, 0, 1, 21_000, &to, nil)},
	})
	require.Equal(t, 1, refused, "the later nonces of the sender are not tried")
	require.Len(t, env.txs, 1)
}
