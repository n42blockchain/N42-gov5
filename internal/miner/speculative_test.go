// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"sync/atomic"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// TestTakeSpecTaskSemantics pins the parking-spot contract: a matching parent
// returns the task exactly once; any probe — hit or miss — clears the spot, so
// a stale guess can never be proposed later.
func TestTakeSpecTaskSemantics(t *testing.T) {
	w := &worker{}
	parent := types.Hash{0xaa}
	other := types.Hash{0xbb}
	parked := &task{}

	// Miss on empty.
	if got := w.takeSpecTask(parent); got != nil {
		t.Fatalf("empty spot returned a task")
	}

	// Hit clears.
	w.specMu.Lock()
	w.specTask, w.specParent = parked, parent
	w.specMu.Unlock()
	if got := w.takeSpecTask(parent); got != parked {
		t.Fatalf("matching parent did not return the parked task")
	}
	if got := w.takeSpecTask(parent); got != nil {
		t.Fatalf("second take returned a task; the spot must clear on hit")
	}

	// Mismatch clears too: the stale guess must not survive to a later view.
	w.specMu.Lock()
	w.specTask, w.specParent = parked, parent
	w.specMu.Unlock()
	if got := w.takeSpecTask(other); got != nil {
		t.Fatalf("mismatched parent returned the parked task")
	}
	if got := w.takeSpecTask(parent); got != nil {
		t.Fatalf("stale guess survived a mismatched probe")
	}
}

// The queue policy: a real trigger replaces a waiting speculative request and a real one
// on another parent, and is dropped when one on its own parent already waits.
func TestTriggerReplacesTheWaitingRequest(t *testing.T) {
	w := &worker{newWorkCh: make(chan *newWorkReq, 1), running: 1}
	m := &Miner{worker: w}

	// Slot held by a speculative request: the real trigger evicts it.
	w.newWorkCh <- &newWorkReq{speculative: true, interrupt: new(atomic.Int32)}
	m.TriggerBlockProduction(types.Hash{0x01})
	select {
	case got := <-w.newWorkCh:
		if got.speculative {
			t.Fatalf("speculative request survived a real trigger")
		}
		if got.parentHash != (types.Hash{0x01}) {
			t.Fatalf("queued request has wrong parent")
		}
	default:
		t.Fatalf("no request queued after eviction")
	}

	held := &newWorkReq{speculative: false, parentHash: types.Hash{0x02}, interrupt: new(atomic.Int32)}
	w.newWorkCh <- held
	m.TriggerBlockProduction(types.Hash{0x02})
	select {
	case got := <-w.newWorkCh:
		if got != held {
			t.Fatal("a second trigger on the same parent replaced the waiting request")
		}
	default:
		t.Fatalf("queued real request vanished")
	}
	w.newWorkCh <- held
	m.TriggerBlockProduction(types.Hash{0x03})
	select {
	case got := <-w.newWorkCh:
		if got.speculative || got.parentHash != (types.Hash{0x03}) {
			t.Fatalf("the later parent does not wait: got parent %x", got.parentHash)
		}
	default:
		t.Fatalf("no request waits")
	}
	if len(w.newWorkCh) != 0 {
		t.Fatal("two requests")
	}
}

// TestSpeculativeInterruptSignalled pins the pre-emption path: a real trigger
// must signal the interrupt of a speculative build on a different parent.
func TestSpeculativeInterruptSignalled(t *testing.T) {
	w := &worker{newWorkCh: make(chan *newWorkReq, 1), running: 1}
	m := &Miner{worker: w}

	specInt := new(atomic.Int32)
	w.activeSpecWork.Store(&newWorkReq{parentHash: types.Hash{0x03}, interrupt: specInt})
	m.TriggerBlockProduction(types.Hash{0x04})
	if specInt.Load() != commitInterruptNewHead {
		t.Fatalf("active speculative build was not interrupted: %d", specInt.Load())
	}
	// Drain for cleanliness.
	<-w.newWorkCh
}

// A view confirmation must not discard execution already underway on its
// parent. It still queues real work: speculation alone cannot seal a block.
func TestTriggerPreservesMatchingSpeculativeBuild(t *testing.T) {
	w := &worker{newWorkCh: make(chan *newWorkReq, 1), running: 1}
	m := &Miner{worker: w}
	parent := types.Hash{0x04}
	specInt := new(atomic.Int32)
	w.activeSpecWork.Store(&newWorkReq{parentHash: parent, interrupt: specInt})
	m.TriggerBlockProduction(parent)
	if specInt.Load() != commitInterruptNone {
		t.Fatal("matching speculative execution was interrupted")
	}
	req := <-w.newWorkCh
	if req.speculative || req.parentHash != parent || req.interrupt == specInt {
		t.Fatal("confirmation must queue independent real work for the parent")
	}
	// A later unpinned request cannot claim the old guess is confirmed.
	m.TriggerBlockProduction(types.Hash{})
	if specInt.Load() != commitInterruptNewHead {
		t.Fatal("unpinned production failed to interrupt a speculative guess")
	}
	<-w.newWorkCh
}
