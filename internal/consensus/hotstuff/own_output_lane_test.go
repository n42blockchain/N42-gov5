// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
)

// Own outputs: with the engine output channel full, an own Broadcast /
// SendToValidator takes the reserved lane instead of being dropped; other
// outputs are dropped as before.
func TestOwnNetOutputTakesReservedLane(t *testing.T) {
	setup := newTestSetup(t, 4)
	out := make(chan EngineOutput, 1)
	e := NewConsensusEngine(0, setup.keys[0], setup.vs, 1000, 10000, out)
	out <- EngineOutput{Type: OutputViewChanged} // full
	lane := make(chan EngineOutput, 4)
	e.SetOwnNetLane(lane)
	drops, ownDrops := mxOutputDrops.Get(), mxOwnOutputDrops.Get()
	for _, typ := range []EngineOutputType{OutputBroadcast, OutputSendToValidator} {
		if err := e.emit(EngineOutput{Type: typ}); err != nil {
			t.Fatalf("own %v: %v", typ, err)
		}
	}
	if len(lane) != 2 || mxOutputDrops.Get() != drops || mxOwnOutputDrops.Get() != ownDrops {
		t.Fatalf("lane %d, drops +%d, own drops +%d; want 2, 0, 0", len(lane),
			mxOutputDrops.Get()-drops, mxOwnOutputDrops.Get()-ownDrops)
	}
	if err := e.emit(EngineOutput{Type: OutputViewChanged}); err == nil || len(lane) != 2 {
		t.Fatal("a non-network output took the reserved lane")
	}
	// Both full: the loss is counted.
	lane <- EngineOutput{}
	lane <- EngineOutput{}
	if err := e.emit(EngineOutput{Type: OutputBroadcast}); err == nil || mxOwnOutputDrops.Get() != ownDrops+1 {
		t.Fatal("own drop with both lanes full not counted")
	}
}
