// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
)

// diskLatch sets the latch the way a node does, without the engine lock.
func diskLatch(e *ConsensusEngine) {
	h := New(nil, nil)
	e.diskLow = &h.diskLow
	h.LatchDiskSpace()
}

// Each path is driven up to its signature and called directly, as in
// am50_latch_test.go. The control run shows the same call does sign.
func TestDiskLatchStopsEverySignature(t *testing.T) {
	paths := map[string]func(t *testing.T, latched bool) int{
		"proposal": func(t *testing.T, latched bool) int {
			setup := newTestSetup(t, 4)
			e, out := newTestEngine(t, setup, 0)
			var v ViewNumber
			for v = 2; LeaderForView(v, setup.vs) != 0; v++ {
			}
			e.mu.Lock()
			defer e.mu.Unlock()
			if err := e.advanceToView(v); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
			if latched {
				diskLatch(e)
			}
			_ = e.onBlockReady(types.Hash{0xB1}, types.Hash{})
			return am50Sent(out, MsgProposal)
		},
		"vote": func(t *testing.T, latched bool) int {
			setup := newTestSetup(t, 4)
			e, out := newTestEngine(t, setup, 0)
			v := am48Base(t, setup)
			e.mu.Lock()
			defer e.mu.Unlock()
			if err := e.advanceToView(v); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
			if latched {
				diskLatch(e)
			}
			_ = e.sendVote(v, am48B)
			return am50Sent(out, MsgVote)
		},
		"commit vote": func(t *testing.T, latched bool) int {
			setup := newTestSetup(t, 4)
			e, out, v := am50Follower(t, setup)
			drainOutputs(out)
			pqc := &PrepareQCMsg{View: v, BlockHash: am48B, QC: am48QC(t, setup, "legacy", v, am48B)}
			e.mu.Lock()
			defer e.mu.Unlock()
			if latched {
				diskLatch(e)
			}
			_ = e.processPrepareQC(pqc, msgTiming{})
			return am50Sent(out, MsgCommitVote)
		},
		"timeout": func(t *testing.T, latched bool) int {
			setup := newTestSetup(t, 4)
			e, out := newTestEngine(t, setup, 0)
			e.mu.Lock()
			defer e.mu.Unlock()
			if err := e.advanceToView(5); err != nil {
				t.Fatal(err)
			}
			drainOutputs(out)
			if latched {
				diskLatch(e)
			}
			// The second call takes the repeat path.
			_ = e.sendTimeout(5, timeoutCauseTimer)
			_ = e.sendTimeout(5, timeoutCauseTimer)
			return am50Sent(out, MsgTimeout)
		},
		"new view": func(t *testing.T, latched bool) int {
			setup := newTestSetup(t, 4)
			const v ViewNumber = 6
			next := int(LeaderForView(v+1, setup.vs))
			e, out := am33bEngine(t, setup, next, v, false)
			drainOutputs(out)
			e.mu.Lock()
			defer e.mu.Unlock()
			if latched {
				diskLatch(e)
			}
			for s := 0; s < 4 && e.roundState.CurrentView() == v; s++ {
				if s != next {
					_ = e.processTimeout(am38Timeout(setup, e, v, s, GenesisQC()))
				}
			}
			return am50Sent(out, MsgNewView)
		},
	}
	for name, run := range paths {
		for _, latched := range []bool{false, true} {
			t.Run(fmt.Sprint(name, " latched=", latched), func(t *testing.T) {
				if n := run(t, latched); (n > 0) == latched {
					t.Fatalf("latched %v: %d messages", latched, n)
				}
			})
		}
	}
}

// The latch of a node reaches its engine, its seal and what is already signed.
func TestDiskLatchOfTheNode(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, h := newTestServiceWithDB(t, setup)
	vote := EngineOutput{Type: OutputSendToValidator}
	if s.haltDropsOutput(vote) {
		t.Fatal("control: the output was dropped")
	}
	h.LatchDiskSpace()
	e := h.Engine()
	e.mu.Lock()
	_, err := e.signLocked([]byte("m"))
	e.mu.Unlock()
	if !errors.Is(err, ErrDiskSpaceLatched) {
		t.Fatalf("signed while latched: %v", err)
	}
	for _, typ := range []EngineOutputType{OutputSendToValidator, OutputBroadcast} {
		if !s.haltDropsOutput(EngineOutput{Type: typ}) {
			t.Fatalf("output %v left a latched node", typ)
		}
	}
	extra, err := buildHeaderExtra(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := block.NewBlockFromReceipt(&block.Header{Number: uint256.NewInt(1), Extra: extra}, nil, nil, nil, nil)
	if err := h.Seal(nil, b, make(chan block.IBlock, 1), nil); !errors.Is(err, ErrDiskSpaceLatched) {
		t.Fatalf("sealed while latched: %v", err)
	}
}

// Nothing of the latch is on disk: the next start on the same record signs
// again, above what it signed before.
func TestDiskLatchIsNotKeptForTheNextStart(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := am48Base(t, setup)
	s, h := newTestServiceWithDB(t, setup)
	e := h.Engine()
	e.mu.Lock()
	if err := e.advanceToView(v); err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	h.LatchDiskSpace()
	s.persistStateCtx(context.Background())

	h2 := New(nil, nil)
	h2.Authorize(setup.validators[0].Address, setup.keys[0])
	if err := h2.InitEngine(setup.validators, setup.f); err != nil {
		t.Fatal(err)
	}
	var st *ConsensusState
	if err := s.db.View(context.Background(), func(tx kv.Tx) (err error) {
		st, err = LoadConsensusState(tx)
		return err
	}); err != nil || st == nil {
		t.Fatal("no record", err)
	}
	e2 := h2.Engine()
	e2.RestoreState(st.View, st.LockedQC, st.LastCommittedQC, st.ConsecutiveTimeouts)
	e2.mu.Lock()
	defer e2.mu.Unlock()
	if e2.roundState.CurrentView() < v {
		t.Fatalf("view %d below the old mark %d", e2.roundState.CurrentView(), v)
	}
	if _, err := e2.signLocked([]byte("m")); err != nil {
		t.Fatalf("the next start signs nothing: %v", err)
	}
}

// A halt that is not on disk yet keeps the node up; once written it does not.
func TestEvidenceUnwritten(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, _ := newTestServiceWithDB(t, setup)
	if s.EvidenceUnwritten() {
		t.Fatal("unwritten without a halt")
	}
	dir := filepath.Join(t.TempDir(), "not-there")
	s.haltInMemory()
	s.writeHalt(s.newHalt(true, dir, "evidence", "", nil, nil), true)
	if !s.EvidenceUnwritten() {
		t.Fatal("a halt that could not be written counts as written")
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	s.writeHaltAgain()
	if s.EvidenceUnwritten() {
		t.Fatal("still unwritten with the file there")
	}
}
