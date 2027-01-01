// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package state

import "testing"

// A failed validation puts the transaction back at the next incarnation.
func TestSchedulerFailedValidationAborts(t *testing.T) {
	s := NewScheduler(3)

	if n := s.NumTxs(); n != 3 {
		t.Fatalf("NumTxs = %d, want 3", n)
	}

	task := s.NextTask()
	if task.Kind != TaskExecute || task.TxIdx != 0 {
		t.Fatalf("first task = %+v, want Execute tx 0", task)
	}
	s.FinishExecution(0, task.Incarnation)

	// Drive remaining executes so validation becomes available.
	for {
		task = s.NextTask()
		if task.Kind == TaskExecute {
			s.FinishExecution(task.TxIdx, task.Incarnation)
			continue
		}
		break
	}

	if task.Kind != TaskValidate || task.TxIdx != 0 {
		t.Fatalf("expected validate task for tx 0, got %+v", task)
	}
	s.FinishValidationFail(0, task.Incarnation)

	st, inc := s.Status(0)
	if st != TxStatusAborting || inc != 1 {
		t.Fatalf("Status(0) = %v, %d, want Aborting, 1", st, inc)
	}
}

// RewindValidationIdx moves validationIdx down and never up.
func TestSchedulerRewindValidationIdx(t *testing.T) {
	s := NewScheduler(5)
	s.validationIdx.Store(5)

	s.RewindValidationIdx(2)
	if got := s.validationIdx.Load(); got != 2 {
		t.Fatalf("validationIdx = %d, want 2", got)
	}

	s.RewindValidationIdx(4) // above the index: stays
	if got := s.validationIdx.Load(); got != 2 {
		t.Fatalf("validationIdx = %d, want 2", got)
	}
}
