// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 transport: result 2 for a receiver that is not ready or does not
// know the committee of a Timeout's view (n42-52 rulings 2026-12-09), and
// the receiver order rate limit -> decode/AM36 -> not ready / committee ->
// verify slot -> BLS.

package hotstuff

import (
	"context"
	"encoding/binary"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

var (
	origConsensusMsgCommitteeKnown  = consensusMsgCommitteeKnown
	origConsensusMsgVerifySignature = consensusMsgVerifySignature
)

func restoreConsensusMsgHooks() {
	consensusMsgCommitteeKnown = origConsensusMsgCommitteeKnown
	consensusMsgVerifySignature = origConsensusMsgVerifySignature
}

func setConsensusMsgCommitteeKnown(t *testing.T, f func(*ConsensusEngine, ViewNumber) bool) {
	t.Helper()
	consensusMsgCommitteeKnown = f
	t.Cleanup(restoreConsensusMsgHooks)
}

// countConsensusMsgHooks wraps the committee lookup and the BLS check with
// counters; the real functions still run.
func countConsensusMsgHooks(t *testing.T) (committee, verify *atomic.Int64) {
	t.Helper()
	committee, verify = new(atomic.Int64), new(atomic.Int64)
	consensusMsgCommitteeKnown = func(ce *ConsensusEngine, v ViewNumber) bool {
		committee.Add(1)
		return origConsensusMsgCommitteeKnown(ce, v)
	}
	consensusMsgVerifySignature = func(ce *ConsensusEngine, to *TimeoutMessage) bool {
		verify.Add(1)
		return origConsensusMsgVerifySignature(ce, to)
	}
	t.Cleanup(restoreConsensusMsgHooks)
	return committee, verify
}

// withView returns a copy of envelope whose Timeout names view (the first
// payload field, also the rate-limit key).
func withView(envelope []byte, view uint64) []byte {
	out := append([]byte(nil), envelope...)
	binary.LittleEndian.PutUint64(out[h2V4HeaderSize+5:], view)
	return out
}

// v13EpochService is a receiver off profile 1 whose engine resolves sets
// through em (the vector's sender key is member 1 of the set).
func v13EpochService(t *testing.T, v *v13File, em func(*ValidatorSet) *EpochManager) (*Service, *ConsensusEngine, chan EngineOutput) {
	t.Helper()
	s, e, out := v13Service(t, v)
	e.mu.Lock()
	vs := e.epochManager.CurrentValidatorSet()
	e.p1Set = nil
	e.p1SetHint.Store(nil)
	e.epochManager = em(vs)
	e.mu.Unlock()
	return s, e, out
}

func limiterTotal(s *Service) int {
	s.consensusMsgLimit.mu.Lock()
	defer s.consensusMsgLimit.mu.Unlock()
	return s.consensusMsgLimit.total
}

func noOutput(t *testing.T, out chan EngineOutput) {
	t.Helper()
	select {
	case o := <-out:
		t.Fatalf("the engine produced output %+v", o)
	default:
	}
}

// (a) A receiver without an engine, or with its service stopped, answers a
// well-formed request 2 (it was 0 for a missing engine), after counting it
// once; a malformed one is still 1; nothing is verified or delivered.
func TestConsensusMsgNotReadyAnswersBusy(t *testing.T) {
	v := loadV13(t)
	env := unhex(t, v.Messages["timeout"].Envelope)
	t0 := time.Unix(1_800_000_000, 0)

	t.Run("no engine", func(t *testing.T) {
		s, _, out := v13Service(t, v)
		_, verify := countConsensusMsgHooks(t)
		s.engine = New(nil, nil) // InitEngine never ran: Engine() is nil
		if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgRateLimited {
			t.Fatalf("answer %d, want 2", got)
		}
		if n := limiterTotal(s); n != 1 {
			t.Fatalf("budget entries %d, want 1: the request counts once", n)
		}
		if got := s.handleConsensusMsgAt(env, "A", t0.Add(time.Millisecond)); got != consensusMsgRateLimited || limiterTotal(s) != 1 {
			t.Fatalf("repeat: answer %d, entries %d", got, limiterTotal(s))
		}
		if got := s.handleConsensusMsgAt(withView(env, ^uint64(0)), "A", t0); got != consensusMsgInvalid {
			t.Fatalf("malformed request: answer %d, want 1", got)
		}
		if verify.Load() != 0 || !s.consensusMsgSeen.empty() {
			t.Fatal("a not-ready request was verified or delivered")
		}
		noOutput(t, out)
	})

	t.Run("service stopped", func(t *testing.T) {
		s, _, out := v13Service(t, v)
		committee, verify := countConsensusMsgHooks(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s.ctx = ctx
		if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgRateLimited {
			t.Fatalf("answer %d, want 2", got)
		}
		if limiterTotal(s) != 1 || committee.Load() != 0 || verify.Load() != 0 || !s.consensusMsgSeen.empty() {
			t.Fatalf("entries %d committee %d verify %d", limiterTotal(s), committee.Load(), verify.Load())
		}
		noOutput(t, out)
	})

	t.Run("not serving", func(t *testing.T) {
		s, _, _ := v13Service(t, v)
		s.consensusMsgLimit = nil
		if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgRateLimited {
			t.Fatalf("answer %d, want 2", got)
		}
	})
}

// (b) Off profile 1, a well-formed Timeout whose view lies in an epoch the
// receiver has no committee for is answered 2: no BLS check, nothing
// delivered, one budget entry. A staged next set does not count (the
// transport verifies against the current set). A malformed request for
// such a view is 1. A view of the current epoch is verified as before.
func TestConsensusMsgUnknownCommitteeAnswersBusy(t *testing.T) {
	v := loadV13(t)
	env := unhex(t, v.Messages["timeout"].Envelope)
	view := v.Messages["timeout"].View
	const epochLen = 1000
	epoch := (view - 1) / epochLen
	t0 := time.Unix(1_800_000_000, 0)

	unknown := map[string]func(*ValidatorSet) *EpochManager{
		"epoch 0": func(vs *ValidatorSet) *EpochManager { return NewEpochManagerWithLength(vs, epochLen) },
		"previous epoch, next staged": func(vs *ValidatorSet) *EpochManager {
			em := NewEpochManagerFromEpoch(vs, epochLen, epoch-1)
			em.nextSet = vs
			return em
		},
		"later epoch": func(vs *ValidatorSet) *EpochManager { return NewEpochManagerFromEpoch(vs, epochLen, epoch+1) },
	}
	for name, em := range unknown {
		t.Run(name, func(t *testing.T) {
			s, _, out := v13EpochService(t, v, em)
			committee, verify := countConsensusMsgHooks(t)
			if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgRateLimited {
				t.Fatalf("answer %d, want 2", got)
			}
			if committee.Load() != 1 || verify.Load() != 0 || limiterTotal(s) != 1 {
				t.Fatalf("committee %d verify %d entries %d", committee.Load(), verify.Load(), limiterTotal(s))
			}
			if !s.consensusMsgSeen.empty() {
				t.Fatal("an unknown-committee Timeout entered the seen set")
			}
			noOutput(t, out)
			// Malformed (view 2^64-1, an epoch without a committee): 1.
			if got := s.handleConsensusMsgAt(withView(env, ^uint64(0)), "B", t0); got != consensusMsgInvalid {
				t.Fatalf("malformed request: answer %d, want 1", got)
			}
			if verify.Load() != 0 {
				t.Fatal("verified a malformed request")
			}
		})
	}

	t.Run("current epoch", func(t *testing.T) {
		s, _, _ := v13EpochService(t, v, func(vs *ValidatorSet) *EpochManager {
			return NewEpochManagerFromEpoch(vs, epochLen, epoch)
		})
		committee, verify := countConsensusMsgHooks(t)
		if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgTaken {
			t.Fatalf("answer %d, want 0", got)
		}
		if committee.Load() != 1 || verify.Load() != 1 {
			t.Fatalf("committee %d verify %d", committee.Load(), verify.Load())
		}
		if got := s.handleConsensusMsgAt(unhex(t, v.Messages["timeout_corrupted_signature"].Envelope), "B", t0); got != consensusMsgInvalid {
			t.Fatalf("corrupted signature: answer %d, want 1", got)
		}
	})
}

// The committee lookup itself: profile 1 knows every view; epochs disabled
// know every view; otherwise exactly [setSinceEpoch, currentEpoch].
func TestConsensusMsgCommitteeKnownLookup(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	if !e.consensusMsgCommitteeKnown(1 << 40) {
		t.Fatal("epochs disabled: the static set governs every view")
	}
	e.mu.Lock()
	em := NewEpochManagerFromEpoch(setup.vs, 10, 5) // views 51..60
	em.setSinceEpoch = 4                            // the set took over at view 41
	e.epochManager = em
	e.mu.Unlock()
	for view, want := range map[ViewNumber]bool{30: false, 40: false, 41: true, 60: true, 61: false, 1 << 40: false} {
		if got := e.consensusMsgCommitteeKnown(view); got != want {
			t.Fatalf("view %d: known %v, want %v", view, got, want)
		}
	}
	e.p1SetHint.Store(setup.vs)
	if !e.consensusMsgCommitteeKnown(1 << 40) {
		t.Fatal("profile 1: the genesis set governs every view")
	}
}

// (c) The rate limit comes first. Under the limit every future-epoch
// Timeout costs exactly one budget unit and one committee lookup; a peer at
// its limit is answered by the limiter and the lookup is not reached.
func TestConsensusMsgRateLimitBeforeCommitteeCheck(t *testing.T) {
	v := loadV13(t)
	env := unhex(t, v.Messages["timeout"].Envelope)
	view := v.Messages["timeout"].View
	s, _, out := v13EpochService(t, v, func(vs *ValidatorSet) *EpochManager { return NewEpochManagerWithLength(vs, 1000) })
	committee, verify := countConsensusMsgHooks(t)
	t0 := time.Unix(1_800_000_000, 0)
	window := time.Duration(v.WindowMs) * time.Millisecond
	from := peer.ID("A")

	for i := 0; i < consensusMsgPeerKeys; i++ {
		if got := s.handleConsensusMsgAt(withView(env, view+uint64(i)), from, t0); got != consensusMsgRateLimited {
			t.Fatalf("request %d: answer %d, want 2", i, got)
		}
		if n, c := limiterTotal(s), committee.Load(); n != i+1 || c != int64(i+1) {
			t.Fatalf("request %d: entries %d, lookups %d, want %d each", i, n, c, i+1)
		}
		// The same key again inside the window: the limiter answers.
		if got := s.handleConsensusMsgAt(withView(env, view+uint64(i)), from, t0.Add(time.Millisecond)); got != consensusMsgRateLimited {
			t.Fatalf("repeat %d: answer %d", i, got)
		}
		if n, c := limiterTotal(s), committee.Load(); n != i+1 || c != int64(i+1) {
			t.Fatalf("repeat %d reached the committee check: entries %d, lookups %d", i, n, c)
		}
	}
	// Over the per-peer budget: refused by the limiter, no lookup.
	for i := 0; i < 100; i++ {
		s.handleConsensusMsgAt(withView(env, view+1000+uint64(i)), from, t0.Add(time.Second))
	}
	if n, c := limiterTotal(s), committee.Load(); n != consensusMsgPeerKeys || c != consensusMsgPeerKeys {
		t.Fatalf("over the limit: entries %d, lookups %d, want %d each", n, c, consensusMsgPeerKeys)
	}
	// After the window the peer has a budget again: one unit, one lookup.
	if got := s.handleConsensusMsgAt(env, from, t0.Add(window+time.Millisecond)); got != consensusMsgRateLimited {
		t.Fatalf("after the window: answer %d", got)
	}
	if c := committee.Load(); c != consensusMsgPeerKeys+1 {
		t.Fatalf("after the window: lookups %d", c)
	}
	// A malformed future-epoch request is 1, not 2.
	if got := s.handleConsensusMsgAt(withView(env, ^uint64(0)), "B", t0); got != consensusMsgInvalid {
		t.Fatalf("malformed future-epoch request: answer %d, want 1", got)
	}
	if verify.Load() != 0 || !s.consensusMsgSeen.empty() {
		t.Fatal("an unknown-committee request was verified or delivered")
	}
	noOutput(t, out)
}
