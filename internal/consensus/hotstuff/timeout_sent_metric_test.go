// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import "testing"

// Every Timeout this node broadcasts is counted in
// hotstuff_timeout_sent_total{cause}: timer fires (first send and
// re-broadcast), the AM42 behind-leader give-up (announce) and the AM42
// catch-up exit (catchup).
func TestTimeoutSentCountedByCause(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, out := newTestEngine(t, setup, 0)
	get := func(c string) uint64 { return metricTimeoutSent(c).Get() }
	timer0, ann0, cu0 := get(timeoutCauseTimer), get(timeoutCauseAnnounce), get(timeoutCauseCatchup)

	view := e.CurrentView()
	if err := e.OnCaughtUp(); err != nil { // no proposal: announces with a Timeout
		t.Fatal(err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("OnCaughtUp sent %d Timeouts, want 1", n)
	}
	if err := timeoutNow(e); err != nil { // timer re-broadcast in the same view
		t.Fatal(err)
	}
	drainOutputs(out)
	if get(timeoutCauseCatchup)-cu0 != 1 || get(timeoutCauseTimer)-timer0 != 1 {
		t.Fatalf("catchup %d timer %d, want 1 and 1", get(timeoutCauseCatchup)-cu0, get(timeoutCauseTimer)-timer0)
	}

	e.mu.Lock()
	err := e.advanceToView(view + 1)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	if err := e.TimeoutViewNow(view + 1); err != nil {
		t.Fatal(err)
	}
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 1 {
		t.Fatalf("TimeoutViewNow sent %d Timeouts, want 1", n)
	}
	if get(timeoutCauseAnnounce)-ann0 != 1 {
		t.Fatalf("announce counted %d, want 1", get(timeoutCauseAnnounce)-ann0)
	}
}
