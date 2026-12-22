package hotstuff

import (
	"testing"
	"time"
)

// TestRestoreFirstTimerIsBase pins AM33's restart rule: a restored
// consecutive-timeout count c does not stretch the first view timer after a
// restart (it is the base), while later arms use timeout(c).
func TestRestoreFirstTimerIsBase(t *testing.T) {
	setup := newTestSetup(t, 4)
	engine, _ := newTestEngine(t, setup, 0)
	pm := engine.Pacemaker()

	const c = 3
	base := pm.TimeoutDuration(0)
	backoff := pm.TimeoutDuration(c)
	if backoff <= base {
		t.Fatalf("test needs timeout(%d)=%v > base %v (n=4, g=2)", c, backoff, base)
	}

	engine.RestoreState(ViewNumber(40), QuorumCertificate{}, QuorumCertificate{}, c)
	if got := engine.ConsecutiveTimeouts(); got != c {
		t.Fatalf("restored count %d, want %d", got, c)
	}
	first := time.Until(pm.Deadline())
	t.Logf("n=4 base=%v timeout(c=%d)=%v first armed timer after restore=%v", base, c, backoff, first)
	if first > base+50*time.Millisecond || first < base-500*time.Millisecond {
		t.Fatalf("first timer after restore = %v, want base %v (not timeout(c)=%v)", first, base, backoff)
	}
}
