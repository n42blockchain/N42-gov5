// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
)

// A leader build whose parent a committed block passed ends with ErrBuildPassed
// and without an alarm, whether the committed block is on the parent or beside
// it. The worker goes on with the next request. A build asked for on a parent
// beside the committed head gives the alarm.
func TestLeaderBuildPassedByACommit(t *testing.T) {
	f := leadNewQMDBFixture(t)
	alarms := prometheus.GetOrCreateCounter("chain_forked_from_applied_total", false)
	build := func(sender int, value uint64, parent types.Hash) block.IBlock {
		t.Helper()
		w := leadWorker(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[sender],
			f.mnTSignedTransfer(t, sender, f.Senders[3], uint256.NewInt(value)))})
		b, err := leadBuild(t, f, w, parent)
		require.NoError(t, err)
		return b
	}
	apply := func(b block.IBlock) {
		t.Helper()
		_, err := f.Chain.InsertChainAuthorized([]block.IBlock{b})
		require.NoError(t, err)
		require.True(t, f.Chain.AppliedHeadIsExactly(b.Hash(), b.Number64().Uint64()))
	}
	b1 := build(0, 1, types.Hash{})
	apply(b1)
	require.NoError(t, f.Chain.CommitToCanonical(b1.Hash()))
	a := build(1, 2, b1.Hash())
	c := build(2, 3, b1.Hash())
	apply(a)

	w := leadWorker(t, f, &mnTStubTxsPool{})
	base := w.committedBase()
	apply(c)
	require.NoError(t, f.Chain.CommitToCanonical(c.Hash()))
	before := alarms.Get()
	for _, parent := range []types.Hash{b1.Hash(), a.Hash()} {
		for _, speculative := range []bool{false, true} {
			err := w.commitWorkFrom(base, new(atomic.Int32), false, time.Now().Unix(), parent, speculative, time.Time{})
			if !speculative || parent == b1.Hash() {
				require.ErrorIs(t, err, internal.ErrBuildPassed)
			} else {
				require.Error(t, err)
			}
		}
	}
	require.Equal(t, before, alarms.Get())
	require.True(t, f.Chain.AppliedHeadIsExactly(c.Hash(), 2))

	// The worker builds the next request.
	ctx, cancel := context.WithCancel(context.Background())
	w.ctx, w.cancel = ctx, cancel
	w.newWorkCh = make(chan *newWorkReq, 2)
	reported := make(chan types.Hash, 2)
	fn := func(p types.Hash, _ error) { reported <- p }
	w.leaderBuildFailed.Store(&fn)
	w.newWorkCh <- &newWorkReq{interrupt: new(atomic.Int32), parentHash: a.Hash(), base: base, timestamp: time.Now().Unix()}
	w.newWorkCh <- &newWorkReq{interrupt: new(atomic.Int32), parentHash: c.Hash(), base: w.committedBase(), timestamp: time.Now().Unix()}
	done := make(chan struct{})
	go func() { defer close(done); _ = w.runLoop() }()
	select {
	case tk := <-w.taskCh:
		require.Equal(t, c.Hash(), tk.block.ParentHash())
	case <-time.After(30 * time.Second):
		t.Error("no build after the passed one")
	}
	cancel()
	<-done
	require.Empty(t, reported)
	require.Equal(t, before, alarms.Get())

	atomic.StoreInt32(&w.running, 1)
	w.ctx = context.Background()
	err := w.commitWork(nil, false, time.Now().Unix(), a.Hash(), false, time.Time{})
	require.Error(t, err)
	require.NotErrorIs(t, err, internal.ErrBuildPassed)
	require.Greater(t, alarms.Get(), before)
}

func TestBuildFailure(t *testing.T) {
	boom := errors.New("boom")
	for _, c := range []struct {
		speculative bool
		err, want   error
	}{{false, nil, nil}, {false, boom, boom}, {true, boom, nil}, {false, fmt.Errorf("import: %w", internal.ErrBuildPassed), nil}} {
		require.Equal(t, c.want, buildFailure(&newWorkReq{speculative: c.speculative}, c.err))
	}
}

// A trigger notes the committed head of its own time.
func TestTriggersNoteTheCommittedHead(t *testing.T) {
	f := leadNewQMDBFixture(t)
	w := leadWorker(t, f, &mnTStubTxsPool{})
	w.newWorkCh = make(chan *newWorkReq, 1)
	m := &Miner{worker: w}
	for _, trigger := range []func(types.Hash){m.TriggerBlockProduction, m.PrepareSpeculativeBlock} {
		trigger(types.Hash{1})
		require.Equal(t, f.Chain.CommittedBase(), (<-w.newWorkCh).base)
	}
}
