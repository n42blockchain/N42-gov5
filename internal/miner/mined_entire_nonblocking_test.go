package miner

import (
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// An unread MinedEntireEvent subscriber (a minedBlock client that stopped
// reading) must not hold up worker.commit on the leader's build path.
func TestCommitNotBlockedByUnreadMinedEntireSubscriber(t *testing.T) {
	f := mnTNewChainFixtureWith(t, func(cfg *params.ChainConfig, _ conf.GenesisAlloc) {
		cfg.BeijingBlock = big.NewInt(0) // the Entire event is built from Beijing on
	})
	tx0 := f.mnTSignedTransfer(t, 0, f.Senders[1], uint256.NewInt(1_000))
	w := mnTBareWorker(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], tx0)})
	w.coinbase = f.Coinbase
	atomic.StoreInt32(&w.running, 1)

	unbuffered := make(chan common.MinedEntireEvent)
	full := make(chan common.MinedEntireEvent, 1)
	full <- common.MinedEntireEvent{}
	for _, ch := range []chan common.MinedEntireEvent{unbuffered, full} {
		sub, err := event.GlobalEvent.Subscribe(ch)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Unsubscribe)
	}

	env, ibs := mnTBuildFilledEnv(t, w, f)
	done := make(chan error, 1)
	go func() {
		done <- w.commit(env, state.NewNoopWriter(), ibs, time.Now(), nil, nil, nil, false, types.Hash{}, time.Time{}, time.Time{}, 0)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("commit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("commit blocked behind an unread MinedEntireEvent subscriber")
	}
	select {
	case <-w.taskCh:
	default:
		t.Fatal("commit did not send a task")
	}
	// The full subscriber's stale value was replaced by this block's event.
	if ev := <-full; ev.Entire == nil {
		t.Fatal("full subscriber still holds the stale event")
	}
}
