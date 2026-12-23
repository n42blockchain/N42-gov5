package main

import "testing"

// Generators with ranges of their own touch every recipient within one
// block's worth of transactions, wherever each of them stands in its run.
func TestRecipientBaseCoversItsRange(t *testing.T) {
	const floods, senders, perTx, each, share = 48, 166, 37650, 6354, 6791
	seen := map[int]bool{}
	for f := 0; f < floods; f++ {
		start := int64(f * 104729) // the generators have drifted apart
		for i := start; i < start+share; i++ {
			s, j := senderNonceAt(i, senders, perTx, true)
			seen[recipientIndex(s, j, senders, perTx, each, f*each, true)] = true
		}
	}
	if len(seen) != floods*each {
		t.Fatalf("%d recipients in one block, want %d", len(seen), floods*each)
	}
}

func TestRecipientIndexDefaultIsTheHistoricalStride(t *testing.T) {
	for _, interleave := range []bool{false, true} {
		if got, want := recipientIndex(7, 11, 166, 180000, 22857, -1, interleave), (7*180000+11)%22857; got != want {
			t.Fatalf("interleave %v: %d, want %d", interleave, got, want)
		}
	}
}
