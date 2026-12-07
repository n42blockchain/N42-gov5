// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// gatedVCNet holds ViewCertPeers until released, so a test can line an ask
// up against the engine lock.
type gatedVCNet struct {
	*vcNet
	entered chan struct{}
	release chan struct{}
}

func (n *gatedVCNet) ViewCertPeers() []peer.ID {
	n.entered <- struct{}{}
	<-n.release
	return n.vcNet.ViewCertPeers()
}

// mx7702b 2026-12-07: the engine entered a view under e.mu and called
// viewEntered (c.mu) while an ask timer held c.mu and called
// CurrentValidatorSet (e.mu). Both waited for ever; m0 stopped voting and
// timing out at VIEW 8. The ask must not hold c.mu while it reads the
// engine, so the engine's view entry goes through.
func TestViewCertClientAskDoesNotHoldLockAcrossEngine(t *testing.T) {
	for _, tc := range []struct {
		name string
		ask  func(c *ViewCertClient, gen uint64)
	}{
		{"scheduledAsk", func(c *ViewCertClient, gen uint64) { c.scheduledAsk(gen, 5, 0, 60*time.Second) }},
		{"startScan", func(c *ViewCertClient, gen uint64) { c.startScan(gen, 5) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			e, _ := vcAsker(t, setup, 5)
			clock := &vcClock{}
			net := &gatedVCNet{vcNet: newVCNet(clock, "m1", "u1"), entered: make(chan struct{}), release: make(chan struct{})}
			c := NewViewCertClient(e, net)
			c.clock = clock
			c.spawn = func(f func()) { f() }
			if !c.Start() {
				t.Fatal("client did not start on a profile-1 member")
			}
			defer c.Stop()
			c.mu.Lock()
			c.startAsk = true
			gen := c.gen
			c.mu.Unlock()

			done := make(chan struct{})
			go func() { defer close(done); tc.ask(c, gen) }()
			<-net.entered // the ask is between its two c.mu sections

			e.mu.Lock() // the engine is processing an event
			close(net.release)
			time.Sleep(50 * time.Millisecond) // let the ask reach the engine lock
			entered := make(chan struct{})
			go func() { c.viewEntered(6); close(entered) }() // advanceToView, under e.mu
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				e.mu.Unlock()
				t.Fatal("viewEntered blocked under e.mu: the ask holds c.mu while waiting for e.mu (lock-order deadlock)")
			}
			e.mu.Unlock()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("ask did not finish after the engine lock was released")
			}
			if n := len(net.requests()); n != 0 {
				t.Fatalf("%d requests sent for view 5 after the advance to 6, want 0", n)
			}
		})
	}
}
