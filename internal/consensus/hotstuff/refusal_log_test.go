// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

type refusalLines struct{ lines [][]interface{} }

func (r *refusalLines) logf(_ string, ctx ...interface{}) { r.lines = append(r.lines, ctx) }

func (r *refusalLines) field(i int, key string) string {
	ctx := r.lines[i]
	for j := 0; j+1 < len(ctx); j += 2 {
		if ctx[j] == key {
			return fmt.Sprint(ctx[j+1])
		}
	}
	return ""
}

// A 10k-message flood from one peer is a handful of lines, each carrying
// the counts since the peer's previous line; the counters see every message.
func TestRefusalLogRateLimitedPerPeer(t *testing.T) {
	out := &refusalLines{}
	clock := time.Unix(1_800_000_000, 0)
	r := &refusalLogger{logf: out.logf, now: func() time.Time { return clock }}
	before := refusalCounters[refuseSignature].Get()
	for i := 0; i < 10_000; i++ {
		clock = clock.Add(time.Millisecond) // 10 s of flood
		r.note("flooder", refuseSignature, "gossip", errors.New("bad sig"))
	}
	if n := len(out.lines); n < 1 || n > 2 {
		t.Fatalf("10k refusals in 10 s logged %d lines, want 1 or 2", n)
	}
	if got := refusalCounters[refuseSignature].Get() - before; got != 10_000 {
		t.Fatalf("counter +%d, want 10000", got)
	}
	clock = clock.Add(refusalLogInterval)
	r.note("flooder", refuseMalformed, "rotor", nil)
	last := len(out.lines) - 1
	if c := out.field(last, "refused"); !strings.Contains(c, "malformed=1") || !strings.Contains(c, "bad_signature=") {
		t.Fatalf("line after the interval carries %q, want the counts since the previous line", c)
	}
	if out.field(last, "peer") != peer.ID("flooder").String() {
		t.Fatalf("line names peer %q", out.field(last, "peer"))
	}
}

// Many peer ids cannot multiply the volume: at most refusalLogGlobalMax
// lines per interval over all peers.
func TestRefusalLogGlobalCap(t *testing.T) {
	out := &refusalLines{}
	clock := time.Unix(1_800_000_000, 0)
	r := &refusalLogger{logf: out.logf, now: func() time.Time { return clock }}
	for i := 0; i < 10_000; i++ {
		r.note(peer.ID(fmt.Sprintf("sybil-%d", i)), refuseNonMember, "gossip", nil)
	}
	if n := len(out.lines); n != refusalLogGlobalMax {
		t.Fatalf("10k peers logged %d lines in one interval, want %d", n, refusalLogGlobalMax)
	}
	clock = clock.Add(refusalLogInterval)
	r.note("sybil-9999", refuseNonMember, "gossip", nil)
	if out.field(len(out.lines)-1, "linesSuppressed") == "" {
		t.Fatal("the next line does not report the suppressed lines")
	}
}

// End to end on the gossip validator: 10k malformed messages from a
// non-member and from a member, and 2k forged member messages, write a
// handful of lines.
func TestRefusalLogGossipFlood(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	s := vtfService(t, e)
	s.memberGate = newMemberGate(MemberGateConfig{Members: []peer.ID{"member"}, PeerRate: 1e9, PeerBurst: 1e9}, "self")
	out := &refusalLines{}
	s.refusals.logf = out.logf
	val := s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, make(chan lateGossip, 4))
	ctx := context.Background()
	garbage := vtfPubsubMsg([]byte{0xde, 0xad, 0xbe, 0xef}, false)
	forged := vtfGossip(t, gvForgedVote(setup, e, e.CurrentView(), 1, types.Hash{0x22}))
	for i := 0; i < 10_000; i++ {
		// A non-member is cut off after its failure budget (below pubsub,
		// so in a node nothing more arrives); what still reaches the
		// validator is judged on its content: Reject, all on its one line
		// per interval.
		if r := val(ctx, "stranger", garbage); r != pubsub.ValidationReject {
			t.Fatalf("non-member: %v", r)
		}
		if r := val(ctx, "member", garbage); r != pubsub.ValidationReject {
			t.Fatalf("malformed: %v", r)
		}
	}
	for i := 0; i < 2_000; i++ {
		if r := val(ctx, "member", vtfPubsubMsg(forged, false)); r != pubsub.ValidationIgnore {
			t.Fatalf("forged: %v", r)
		}
	}
	if n := len(out.lines); n > 4 {
		t.Fatalf("22k refused messages logged %d lines, want at most 4", n)
	}
	if want := uint64(20_000); s.decodeFailures.Load() != want {
		t.Fatalf("decode failures %d, want %d", s.decodeFailures.Load(), want)
	}
}

// The engine's refusal lines (no peer known there) are limited per line:
// a 10k forged flood writes one line, then one per interval with the count.
func TestEngineRefusalLogLimited(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	prevNow, prevLogf := engineRefusalLog.now, engineRefusalLogf
	engineRefusalLog.now = func() time.Time { return clock }
	out := &refusalLines{}
	engineRefusalLogf = out.logf
	t.Cleanup(func() { engineRefusalLog.now, engineRefusalLogf = prevNow, prevLogf })

	const msg = "test: rejecting timeout with invalid high_qc"
	for i := 0; i < 10_000; i++ {
		clock = clock.Add(100 * time.Microsecond)
		warnRefusal(refuseInvalid, msg, "view", i)
	}
	if len(out.lines) != 1 {
		t.Fatalf("10k engine refusals in 1 s logged %d lines, want 1", len(out.lines))
	}
	clock = clock.Add(refusalLogInterval)
	warnRefusal(refuseInvalid, msg, "view", 0)
	if len(out.lines) != 2 || out.field(1, "suppressedSinceLast") != "9999" {
		t.Fatalf("second line %v, want suppressedSinceLast=9999", out.lines)
	}
	// "timeout received" (unverified at that point): one line per sender
	// per second.
	n := 0
	for i := 0; i < 10_000; i++ {
		if ok, _ := engineRefusalLog.allow("timeout received/7", time.Second); ok {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("timeout received allowed %d times in one instant, want 1", n)
	}
}
