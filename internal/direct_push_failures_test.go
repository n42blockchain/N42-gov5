// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	dto "github.com/prometheus/client_model/go"

	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/testlog"
)

// Pushes that peers don't take are counted, with one line at a bounded rate and no
// error; a block too large to be sent is an error each time, and so is every
// failure off profile 1.
func TestDirectPushFailureLines(t *testing.T) {
	var f directPushFailures
	pid := peer.ID("a peer with an id that is long enough")
	count := func() float64 {
		var m dto.Metric
		if err := directPushNotTaken.Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetCounter().GetValue()
	}
	push := func(text string, profile1 bool, size int) int {
		return len(testlog.Lines(t, text, func() {
			for n := range uint64(20) {
				f.failed(profile1, pid, n, size, network.ErrReset)
			}
		}))
	}
	before := count()
	if n := push("direct-push", true, 1000); n != 1 {
		t.Fatalf("%d lines for 20 blocks", n)
	}
	f.last = time.Now().Add(-directPushLogEvery)
	if n := push("notTakenSinceLastLine=20", true, 1000); n != 1 {
		t.Fatalf("%d lines after the interval", n)
	}
	if got := count() - before; got != 40 {
		t.Fatalf("%v counted", got)
	}
	const line = "direct-push encode failed"
	if n := push(line, true, int(encoder.MaxBlockChunkSize)+1); n != 20 {
		t.Fatalf("%d lines for blocks that are too large", n)
	}
	if n := push(line, false, 1000); n != 20 {
		t.Fatalf("%d lines off profile 1", n)
	}
	if got := count() - before; got != 40 {
		t.Fatalf("%v counted", got)
	}
}
