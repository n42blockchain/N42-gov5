// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import "testing"

type noted struct {
	view   ViewNumber
	sender ValidatorIndex
	count  int
}

// Profile 1: every newly collected current-view Timeout from another member
// is logged once with the collector count; repeats and future-view Timeouts
// are not.
func TestTimeoutReceivedLogged(t *testing.T) {
	const v = 6
	var got []noted
	prev := noteTimeoutReceived
	noteTimeoutReceived = func(view ViewNumber, sender ValidatorIndex, count int) {
		got = append(got, noted{view, sender, count})
	}
	t.Cleanup(func() { noteTimeoutReceived = prev })

	setup := newTestSetup(t, 7)
	e, _ := am33bEngine(t, setup, 0, v, true)

	t1 := am38Timeout(setup, e, v, 1, GenesisQC())
	for _, tm := range []*TimeoutMessage{t1, t1, am38Timeout(setup, e, v, 2, GenesisQC()), am38Timeout(setup, e, v+1, 3, GenesisQC())} {
		if err := am38Deliver(t, e, tm); err != nil {
			t.Fatal(err)
		}
	}
	want := []noted{{v, 1, 1}, {v, 2, 2}}
	if len(got) != len(want) {
		t.Fatalf("noted %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("noted %v, want %v", got, want)
		}
	}
}
