// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-3 of the adopted v1.4 draft (rs 20dc9b60f): a local cache of failed
// aggregate checks. gov5 has none (verifiedCertCache memoizes successes
// only); the cache below is test-local.

package hotstuff

import "testing"

type v14FailCache struct {
	f      *v14Fixture
	failed map[string]uint64 // key -> view, so entries at or below the lock can be dropped
	checks int               // aggregate (pairing) checks actually run
}

func (c *v14FailCache) verify(qc *QuorumCertificate) (ok bool, hit bool) {
	msg := H2V4VoteSigningMessage(c.f.id, qc.View, qc.BlockHash)
	k := string(v14FailKey(c.f.setID(), msg, qc))
	if _, bad := c.failed[k]; bad {
		return false, true
	}
	c.checks++
	if err := verifyAggregateSignature(qc, c.f.vs, msg, "QC"); err != nil {
		c.failed[k] = qc.View
		return false, false
	}
	return true, false
}

func TestV14DraftFailedAggregateCache(t *testing.T) {
	f := loadV14Fixture(t)
	it := f.v.Item3
	bad := f.checkQCVector(t, "bad", it.Bad)
	other := f.checkQCVector(t, "good_other_bitmap", it.GoodOtherBitmap)
	same := f.checkQCVector(t, "good_same_bitmap", it.GoodSameBitmap)
	h20 := v14Keccak("n42-v14-vector-block-20")
	for _, q := range []*QuorumCertificate{bad, other, same} {
		if q.View != 20 || q.BlockHash != h20 {
			t.Errorf("item3 QC: view %d block %s", q.View, q.BlockHash.Hex())
		}
	}
	v14Bytes(t, "bad (gov5 blst, aggregate over the junk hash)", v14EncQC(t, f.voteQC(20, h20, v14Keccak("n42-v14-vector-junk"), 0, 1, 2)), v14EncQC(t, *bad))
	v14Bytes(t, "good_other_bitmap (gov5 blst)", v14EncQC(t, f.voteQC(20, h20, h20, 1, 2, 3)), v14EncQC(t, *other))
	v14Bytes(t, "good_same_bitmap (gov5 blst)", v14EncQC(t, f.voteQC(20, h20, h20, 0, 1, 2)), v14EncQC(t, *same))

	c := &v14FailCache{f: f, failed: map[string]uint64{}}
	step := func(n int, qc *QuorumCertificate, wantOK, wantHit bool, wantChecks int) {
		t.Helper()
		before := c.checks
		ok, hit := c.verify(qc)
		if ok != wantOK || hit != wantHit || c.checks-before != wantChecks {
			t.Errorf("step %d: ok=%v hit=%v checks=%d, want ok=%v hit=%v checks=%d",
				n, ok, hit, c.checks-before, wantOK, wantHit, wantChecks)
		}
	}
	step(1, bad, false, false, 1)
	step(2, bad, false, true, 0)
	step(3, other, true, false, 1)
	step(4, same, true, false, 1)
	if len(c.failed) != 1 {
		t.Errorf("cache holds %d entries, want 1 (only bad)", len(c.failed))
	}
	c = &v14FailCache{f: f, failed: map[string]uint64{}} // restart
	step(5, bad, false, false, 1)

	// gov5 today: every replay of bad costs a pairing check.
	pc := newVerifiedCertCache(16)
	msg := H2V4VoteSigningMessage(f.id, 20, h20)
	before := PairingChecks()
	for i := 0; i < 3; i++ {
		if err := pc.verifyQCCached(bad, f.vs, msg, "QC"); err == nil {
			t.Fatal("bad QC verified")
		}
	}
	t.Logf("gov5 verifiedCertCache: %d pairing checks for 3 replays of bad (no failure memo)", PairingChecks()-before)
}
