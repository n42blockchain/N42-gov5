// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// mxv131 view 430: a restarted gov5 member led the view 3 s after start. The
// miner worker only started after the first DownloaderFinishEvent plus a fixed
// 5 s sleep, and TriggerBlockProduction dropped the leader trigger that came
// in before then: no proposal, the view went to a TC. Under a leader-driven
// engine the worker now starts without the sleep, and a trigger that arrived
// early is handed to the leader-build-failed hook once the worker runs, so
// consensus rebuilds while the view still allows a proposal.

package miner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	event "github.com/n42blockchain/N42/modules/event/v2"
)

type earlyHookCall struct {
	parent types.Hash
	err    error
}

func newEarlyTriggerMiner(engine consensus.Engine) (*Miner, chan earlyHookCall) {
	w := &worker{startCh: make(chan struct{}, 1), newWorkCh: make(chan *newWorkReq, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Miner{worker: w, engine: engine, startCh: make(chan types.Address, 1), stopCh: make(chan struct{}), ctx: ctx, cancel: cancel}
	calls := make(chan earlyHookCall, 4)
	m.SetLeaderBuildFailedHook(func(p types.Hash, err error) { calls <- earlyHookCall{p, err} })
	return m, calls
}

func TestEarlyLeaderTriggerReplayedOnceAtWorkerStart(t *testing.T) {
	m, calls := newEarlyTriggerMiner(leadHSEngine{})
	parent := types.HexToHash("0x430")
	m.TriggerBlockProduction(parent)
	select {
	case c := <-calls:
		t.Fatalf("hook fired before the worker started: %+v", c)
	default:
	}
	m.worker.start()
	m.replayEarlyTrigger()
	select {
	case c := <-calls:
		if c.parent != parent || !errors.Is(c.err, errWorkerNotStarted) {
			t.Fatalf("replayed %x err %v, want %x / errWorkerNotStarted", c.parent[:4], c.err, parent[:4])
		}
	default:
		t.Fatal("early trigger not replayed at worker start")
	}
	m.replayEarlyTrigger()
	select {
	case c := <-calls:
		t.Fatalf("early trigger replayed twice: %+v", c)
	default:
	}
}

// The latest early trigger wins: an older parent must never be rebuilt.
func TestEarlyLeaderTriggerKeepsOnlyTheLatest(t *testing.T) {
	m, calls := newEarlyTriggerMiner(leadHSEngine{})
	m.TriggerBlockProduction(types.HexToHash("0x429"))
	latest := types.HexToHash("0x430")
	m.TriggerBlockProduction(latest)
	m.worker.start()
	m.replayEarlyTrigger()
	if c := <-calls; c.parent != latest {
		t.Fatalf("replayed %x, want the latest trigger %x", c.parent[:4], latest[:4])
	}
}

// A trigger while the worker runs is queued as before and leaves nothing to replay.
func TestRunningWorkerTriggerLeavesNoEarlyTrigger(t *testing.T) {
	m, _ := newEarlyTriggerMiner(leadHSEngine{})
	m.worker.start()
	m.TriggerBlockProduction(types.HexToHash("0x431"))
	if p := m.earlyTrigger.Load(); p != nil {
		t.Fatalf("trigger on a running worker stored as early: %x", p[:4])
	}
	select {
	case <-m.worker.newWorkCh:
	default:
		t.Fatal("trigger on a running worker not queued")
	}
}

// A restarted leader: the trigger arrives before the first DownloaderFinish;
// under HotStuff the worker starts on that event with no fixed delay and the
// trigger is replayed well inside the 24 s view timeout (the old path slept 5 s).
func TestRestartedHotStuffLeaderReplaysTriggerWithoutStartDelay(t *testing.T) {
	m, calls := newEarlyTriggerMiner(leadHSEngine{})
	m.group = nil
	done := make(chan struct{})
	go func() { defer close(done); _ = m.runLoop() }()
	t.Cleanup(func() { m.cancel(); <-done })

	m.startCh <- types.HexToAddress("0x0af682426022f37276f3576c7560158a4070d8b2")
	parent := types.HexToHash("0x430")
	m.TriggerBlockProduction(parent)
	start := time.Now()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case c := <-calls:
			if c.parent != parent {
				t.Fatalf("replayed %x, want %x", c.parent[:4], parent[:4])
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("replay took %v; the worker start still waits", d)
			}
			if !m.Mining() {
				t.Fatal("worker not running after the replay")
			}
			return
		case <-tick.C:
			// runLoop subscribes asynchronously; resend until it has.
			event.GlobalEvent.Send(common.DownloaderFinishEvent{})
		case <-time.After(4 * time.Second):
			t.Fatal("early trigger not replayed after DownloaderFinish")
		}
	}
}
