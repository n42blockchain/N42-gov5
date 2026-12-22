// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"
)

// flushersForTest counts the goroutines inside flushCoalesced.
func flushersForTest() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Count(string(buf[:n]), "hotstuff.(*Service).flushCoalesced(")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// TestHSStateCoalesceSlowStore: while the journal store's writer lock is
// held for many idle times, persists go on arriving; only one idle flush
// waits for the lock, and the record that arrived last is written after it
// is released.
func TestHSStateCoalesceSlowStore(t *testing.T) {
	defer SetHSStateJournalForTest(true)()
	defer SetHSStateCoalesceForTest(true, time.Millisecond)()
	s, jdb := coalesceService(t)
	defer s.stopCoalesce()
	ce := s.engine.Engine()

	held, release, released := make(chan error, 1), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(released)
		tx, err := jdb.BeginRw(context.Background())
		held <- err
		if err != nil {
			return
		}
		<-release
		tx.Rollback()
	}()
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	const last = ViewNumber(60)
	most := 0
	for v := ViewNumber(2); v <= last; v++ {
		ce.RestoreState(v, qc(v-1), qc(v-2), 0)
		s.persistState()
		time.Sleep(3 * time.Millisecond)
		if n := flushersForTest(); n > most {
			most = n
		}
	}
	close(release)
	<-released
	if most != 1 {
		t.Errorf("%d idle flushes waited for the store at once, want 1", most)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if st := vjLoad(t, jdb); st != nil && st.View == last && st.LockedQC.View == last-1 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the last record was never written: %+v", vjLoad(t, jdb))
		}
	}
}
