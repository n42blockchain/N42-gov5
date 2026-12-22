// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-3 failed-aggregate cache: what is cached, what is not, and that a hit
// never changes an accept/refuse outcome.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// junkQC is a QC on (view, h) whose aggregate is a genuine quorum signature
// over another block: canonical, fully resolvable, failing only the pairing.
func junkQC(s *testSetup, e *ConsensusEngine, view ViewNumber, h types.Hash) QuorumCertificate {
	other := types.Hash{0xee, byte(view)}
	return buildSignedQC(s.keys, view, h, e.voteSigningMessage(view, other), s.vs.QuorumSize(), int(s.vs.Len()))
}

// An embedded junk QC (a HighQC, a justify) fails both admissible domains
// once, then every replay in any carrier costs no pairing.
func TestFailedAggCacheEmbeddedReplay(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	bad := junkQC(setup, e, 30, types.Hash{0x30})

	if n := pairingsOf(func() {
		if e.verifyEmbeddedQC(&bad) == nil {
			t.Fatal("junk QC verified")
		}
	}); n != 2 {
		t.Fatalf("first embedded check ran %d pairings, want 2 (Vote and Commit domain)", n)
	}
	if got := e.certCache.failed.len(); got != 2 {
		t.Fatalf("failed cache holds %d entries, want 2 (one per domain)", got)
	}
	vs := e.resolveQCValidatorSet(bad.View, len(bad.Signers))
	for name, verify := range map[string]func() error{
		"embedded":    func() error { c := bad.Clone(); return e.verifyEmbeddedQC(&c) },
		"vote domain": func() error { return e.verifyQCWithSet(&bad, vs) },
		"commit":      func() error { return e.verifyCommitQCWithSet(&bad, vs) },
		"any domain":  func() error { return e.verifyQCAnyDomainWithSet(&bad, vs) },
	} {
		if n := pairingsOf(func() {
			if verify() == nil {
				t.Fatalf("%s: junk QC verified on replay", name)
			}
		}); n != 0 {
			t.Errorf("%s replay ran %d pairings, want 0", name, n)
		}
	}
	if e.certCache.len() != 0 {
		t.Fatalf("success cache holds %d entries, want 0", e.certCache.len())
	}
}

// A cache hit returns the same refusal a fresh check returns, and a valid
// QC sharing view, block and bitmap with a cached junk QC still verifies.
func TestFailedAggCacheOutcomeUnchanged(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	h := types.Hash{0x31}
	bad := junkQC(setup, e, 31, h)
	good := buildSignedQC(setup.keys, 31, h, e.voteSigningMessage(31, h), setup.vs.QuorumSize(), 4)

	fresh := e.verifyQC(&bad)
	var cached error
	if n := pairingsOf(func() { cached = e.verifyQC(&bad) }); n != 0 {
		t.Fatalf("replay ran %d pairings, want 0", n)
	}
	if fresh == nil || cached == nil || fresh.Error() != cached.Error() {
		t.Fatalf("cached refusal %v differs from the fresh one %v", cached, fresh)
	}
	if _, ok := cached.(*InvalidQCError); !ok {
		t.Fatalf("cached refusal has type %T, want *InvalidQCError", cached)
	}
	// Uncached reference: the predicate itself.
	if err := verifyAggregateSignature(&bad, setup.vs, e.voteSigningMessage(31, h), "QC"); err == nil || err.Error() != cached.Error() {
		t.Fatalf("recomputation %v, cached %v", err, cached)
	}
	if err := e.verifyQC(&good); err != nil {
		t.Fatalf("valid QC with the junk QC's view, block and bitmap: %v", err)
	}
}

// TC aggregates are cached the same way (base(4, tc.view)).
func TestFailedAggCacheTC(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	q := setup.vs.QuorumSize()
	bad := buildSignedTC(setup.keys, 40, e.timeoutSigningMessage(39), q, 4)
	good := buildSignedTC(setup.keys, 40, e.timeoutSigningMessage(40), q, 4)

	for i, want := range []uint64{1, 0, 0} {
		var err error
		if n := pairingsOf(func() { err = e.verifyTC(&bad) }); n != want || err == nil {
			t.Fatalf("junk TC check %d: %d pairings, err %v; want %d pairings and a refusal", i, n, err, want)
		}
		if _, ok := err.(*InvalidTCError); !ok {
			t.Fatalf("junk TC refusal has type %T", err)
		}
	}
	if err := e.verifyTC(&good); err != nil {
		t.Fatalf("valid TC with the junk TC's view and bitmap: %v", err)
	}
	if n := e.certCache.failed.len(); n != 1 {
		t.Fatalf("failed cache holds %d entries, want 1", n)
	}
}

// Cheap refusals (bitmap width, fewer than quorum signers, an aggregate that
// is not a G2 point, a view out of range) never enter the cache.
func TestFailedAggCacheCheapRefusalsNotCached(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	h := types.Hash{0x32}
	msg := e.voteSigningMessage(32, h)
	q := setup.vs.QuorumSize()

	narrow := buildSignedQC(setup.keys, 32, h, msg, q, 3)
	few := buildSignedQC(setup.keys, 32, h, msg, q-1, 4)
	notPoint := buildSignedQC(setup.keys, 32, h, msg, q, 4)
	notPoint.AggregateSignature = make([]byte, len(notPoint.AggregateSignature))
	notPoint.AggregateSignature[0] = 0x5a
	overflow := buildSignedQC(setup.keys, ViewNumber(^uint64(0)), h, msg, q, 4)
	for name, qc := range map[string]QuorumCertificate{"narrow bitmap": narrow, "below quorum": few, "not a G2 point": notPoint, "view overflow": overflow} {
		for i := 0; i < 2; i++ {
			if err := e.certCache.verifyQCCached(&qc, setup.vs, msg, "QC"); err == nil {
				t.Fatalf("%s verified", name)
			}
		}
	}
	tcFew := buildSignedTC(setup.keys, 33, e.timeoutSigningMessage(33), q-1, 4)
	if err := e.verifyTC(&tcFew); err == nil {
		t.Fatal("below-quorum TC verified")
	}
	if n := e.certCache.failed.len(); n != 0 {
		t.Fatalf("failed cache holds %d entries after cheap refusals, want 0", n)
	}
}

// The key carries set_id: a failure against one set does not refuse the
// same bytes against another set of the same width.
func TestFailedAggCacheScopedBySet(t *testing.T) {
	a := newTestSetup(t, 4)
	b := newTestSetup(t, 4)
	e, _ := newTestEngine(t, a, 0)
	h := types.Hash{0x34}
	msg := e.voteSigningMessage(34, h)
	// Signed by set b: junk against set a, genuine against set b.
	qc := buildSignedQC(b.keys, 34, h, msg, b.vs.QuorumSize(), 4)
	if err := e.certCache.verifyQCCached(&qc, a.vs, msg, "QC"); err == nil {
		t.Fatal("QC of set b verified against set a")
	}
	if n := pairingsOf(func() {
		if err := e.certCache.verifyQCCached(&qc, b.vs, msg, "QC"); err != nil {
			t.Fatalf("QC of set b refused against set b: %v", err)
		}
	}); n != 1 {
		t.Fatalf("check against set b ran %d pairings, want 1 (a miss)", n)
	}
	idA, okA := a.vs.SetID()
	idB, okB := b.vs.SetID()
	if !okA || !okB || idA == idB {
		t.Fatalf("set ids %x (%v) and %x (%v)", idA, okA, idB, okB)
	}
	if _, ok := NewValidatorSet([]ValidatorInfo{{}}, 0).SetID(); ok {
		t.Fatal("a set with a missing public key has a set_id")
	}
}

// Entries at or below the lock are dropped when the engine changes view.
func TestFailedAggCacheDropsAtOrBelowLock(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	junk := map[ViewNumber]QuorumCertificate{}
	for _, v := range []ViewNumber{3, 8, 12} {
		junk[v] = junkQC(setup, e, v, types.Hash{byte(v)})
		qc := junk[v]
		if e.verifyQC(&qc) == nil {
			t.Fatalf("junk QC %d verified", v)
		}
	}
	if n := e.certCache.failed.len(); n != 3 {
		t.Fatalf("failed cache holds %d entries, want 3", n)
	}
	h8 := types.Hash{0x08, 0x08}
	lock := buildSignedQC(setup.keys, 8, h8, e.voteSigningMessage(8, h8), setup.vs.QuorumSize(), 4)
	e.roundState.UpdateLockedQC(&lock)
	if err := e.advanceToView(e.roundState.CurrentView() + 1); err != nil {
		t.Fatal(err)
	}
	if n := e.certCache.failed.len(); n != 1 {
		t.Fatalf("failed cache holds %d entries after the lock reached 8, want 1 (view 12)", n)
	}
	for v, want := range map[ViewNumber]uint64{12: 0, 8: 1, 3: 1} {
		qc := junk[v]
		if n := pairingsOf(func() { _ = e.verifyQC(&qc) }); n != want {
			t.Errorf("junk QC %d after the drop: %d pairings, want %d", v, n, want)
		}
	}
}

func TestFailedAggCacheCapacity(t *testing.T) {
	if FailedAggregateCacheSize != 4096 {
		t.Fatalf("FailedAggregateCacheSize = %d, want 4096 (V14-3 default)", FailedAggregateCacheSize)
	}
	if c := newVerifiedCertCache(0); c.failed == nil || c.failed.cap != FailedAggregateCacheSize {
		t.Fatal("the engine's cert cache has no failed-aggregate cache of the default capacity")
	}
	f := newFailedAggCache(2)
	for i := 0; i < 3; i++ {
		f.add(certCacheKey{byte(i)}, ViewNumber(10+i))
	}
	if f.len() != 2 || f.contains(certCacheKey{0}) || !f.contains(certCacheKey{2}) {
		t.Fatalf("LRU bound: len %d, oldest kept %v", f.len(), f.contains(certCacheKey{0}))
	}
	var nilCache *verifiedCertCache
	if err := nilCache.verifyQCCached(&QuorumCertificate{View: 1}, NewValidatorSet(nil, 0), nil, "QC"); err == nil {
		t.Fatal("nil cache verified an empty QC")
	}
}
