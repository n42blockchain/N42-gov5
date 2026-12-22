// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-3 of the adopted v1.4 draft (rs 20dc9b60f): the failed-aggregate
// cache, run against production code (verifiedCertCache.verifyQCCached and
// its failedAggCache) with the vectors' QCs, keys and five-step sequence.

package hotstuff

import (
	"bytes"
	"testing"
)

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

	// The production key and set_id reproduce the vectors' cache keys.
	setID, ok := f.vs.SetID()
	if !ok || !bytes.Equal(setID[:], f.setID()) {
		t.Fatalf("ValidatorSet.SetID %x, want %x", setID, f.setID())
	}
	msg := H2V4VoteSigningMessage(f.id, 20, h20)
	for name, q := range map[string]struct {
		qc  *QuorumCertificate
		vec v14QCVector
	}{"bad": {bad, it.Bad}, "good_other_bitmap": {other, it.GoodOtherBitmap}, "good_same_bitmap": {same, it.GoodSameBitmap}} {
		k := FailedAggregateKey(setID, msg, q.qc.AggregateSignature, packBoolBitmap(q.qc.Signers))
		v14Bytes(t, name+" FailedAggregateKey", k[:], v14Hex(t, name+".cache_key", q.vec.CacheKey))
	}

	// The five-step sequence (1/0/1/1/1 pairing checks).
	c := newVerifiedCertCache(16)
	step := func(n int, qc *QuorumCertificate, wantOK bool, wantChecks uint64) {
		t.Helper()
		before := PairingChecks()
		err := c.verifyQCCached(qc, f.vs, msg, "QC")
		if got := PairingChecks() - before; (err == nil) != wantOK || got != wantChecks {
			t.Errorf("step %d: ok=%v checks=%d, want ok=%v checks=%d (err %v)", n, err == nil, got, wantOK, wantChecks, err)
		}
	}
	step(1, bad, false, 1)  // miss, one check, false, insert
	step(2, bad, false, 0)  // hit, zero checks
	step(3, other, true, 1) // miss, one check, true, not inserted
	step(4, same, true, 1)  // miss, one check, true
	if n := c.failed.len(); n != 1 {
		t.Errorf("failed cache holds %d entries, want 1 (only bad)", n)
	}
	c = newVerifiedCertCache(16) // restart: in memory only
	step(5, bad, false, 1)
}
