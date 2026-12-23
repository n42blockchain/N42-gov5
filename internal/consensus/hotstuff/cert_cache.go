// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Verified-certificate cache (AM22(b)). On a timed-out view every one of
// the n timeouts carries a HighQC, and most of them carry the SAME one;
// votes and NewView messages carry the same HighTC. Verifying each copy
// costs one pairing check, so the receive side was O(n) pairings per view
// per node for certificates it had already accepted. The cache remembers
// certificates that VERIFIED, keyed by every input of the verification, so
// a repeat costs a hash instead of a pairing.
//
// Soundness: the key covers the signing message (domain, chain identity,
// view, block hash), the aggregate signature bytes, the signer bitmap, the
// signers' public keys, the set width and the quorum size: a hit means this
// exact verification already succeeded.
//
// Failures live in a separate memo (failedAggCache, v1.4 V14-3): only an
// aggregate pairing check that returned false is remembered, keyed by the
// signing message, the aggregate, the bitmap and the set_id, so a junk
// certificate replayed in many messages costs one pairing. A forgery that
// shares view, block and bitmap with a valid certificate has another
// aggregate, hence another key, and the valid one is checked normally. A
// hit in either memo returns what a recomputation would.

package hotstuff

import (
	"container/list"
	"crypto/sha256"
	"encoding/binary"
	"sync"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

// verifiedCertCacheSize bounds the cache. A timed-out view needs a handful
// of entries (the HighQCs in flight plus one TC); the bound only has to
// cover the certificates that are live across a few views.
const verifiedCertCacheSize = 1024

const (
	certKindQC byte = 1
	certKindTC byte = 2
)

type certCacheKey [32]byte

// verifiedCertCache is a bounded LRU set of certificate verifications that
// succeeded, beside a bounded memo of aggregate checks that failed (failed,
// V14-3). A nil cache caches nothing.
type verifiedCertCache struct {
	mu    sync.Mutex
	cap   int
	ll    *list.List
	items map[certCacheKey]*list.Element
	hits  uint64

	failed *failedAggCache
}

func newVerifiedCertCache(capacity int) *verifiedCertCache {
	if capacity <= 0 {
		capacity = verifiedCertCacheSize
	}
	return &verifiedCertCache{
		cap:    capacity,
		ll:     list.New(),
		items:  make(map[certCacheKey]*list.Element, capacity),
		failed: newFailedAggCache(FailedAggregateCacheSize),
	}
}

// certKey derives the cache key of verifying (aggSig, signers) over msg
// against vs. ok is false when a signer has no public key in vs; the caller
// then verifies uncached (and fails).
func certKey(kind byte, msg, aggSig []byte, signers []bool, vs *ValidatorSet) (certCacheKey, bool) {
	if vs == nil {
		return certCacheKey{}, false
	}
	h := sha256.New()
	var hdr [17]byte
	hdr[0] = kind
	binary.LittleEndian.PutUint32(hdr[1:5], uint32(len(msg)))
	binary.LittleEndian.PutUint32(hdr[5:9], uint32(len(aggSig)))
	binary.LittleEndian.PutUint32(hdr[9:13], vs.Len())
	binary.LittleEndian.PutUint32(hdr[13:17], uint32(vs.QuorumSize()))
	h.Write(hdr[:])
	h.Write(msg)
	h.Write(aggSig)
	var bits [4]byte
	binary.LittleEndian.PutUint32(bits[:], uint32(len(signers)))
	h.Write(bits[:])
	bitmap := make([]byte, (len(signers)+7)/8)
	for i, s := range signers {
		if s {
			bitmap[i/8] |= 1 << (i % 8)
		}
	}
	h.Write(bitmap)
	for i, s := range signers {
		if !s {
			continue
		}
		pk, err := vs.GetPublicKey(ValidatorIndex(i))
		if err != nil || pk == nil {
			return certCacheKey{}, false
		}
		h.Write(pk.Marshal())
	}
	var k certCacheKey
	copy(k[:], h.Sum(nil))
	return k, true
}

func (c *verifiedCertCache) contains(k certCacheKey) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[k]
	if ok {
		c.ll.MoveToFront(el)
		c.hits++
	}
	return ok
}

func (c *verifiedCertCache) add(k certCacheKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[k]; ok {
		c.ll.MoveToFront(el)
		return
	}
	c.items[k] = c.ll.PushFront(k)
	for c.ll.Len() > c.cap {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.items, old.Value.(certCacheKey))
	}
}

func (c *verifiedCertCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}

// verifyQCCached is verifyAggregateSignature behind the cache: a verified
// success answers nil, a remembered failed aggregate check answers the same
// refusal a recomputation gives, without BLS work (V14-3).
func (c *verifiedCertCache) verifyQCCached(qc *QuorumCertificate, vs *ValidatorSet, msg []byte, certKind string) error {
	k, ok := certKey(certKindQC, msg, qc.AggregateSignature, qc.Signers, vs)
	if ok && c.contains(k) {
		return nil
	}
	fk, fok := c.failedKey(vs, msg, qc.AggregateSignature, qc.Signers)
	if fok && c.failed.contains(fk) {
		return qcAggregateFailed(qc.View, certKind)
	}
	pairingFailed, err := checkQCAggregate(qc, vs, msg, certKind)
	if err != nil {
		if pairingFailed && fok {
			c.failed.add(fk, qc.View)
		}
		return err
	}
	if ok {
		c.add(k)
	}
	return nil
}

// qcCached reports whether qc over msg against vs already verified.
func (c *verifiedCertCache) qcCached(qc *QuorumCertificate, vs *ValidatorSet, msg []byte) bool {
	if c == nil {
		return false
	}
	k, ok := certKey(certKindQC, msg, qc.AggregateSignature, qc.Signers, vs)
	return ok && c.contains(k)
}

// verifyTCCached is verifyTCAgainstMessage behind the cache (successes and,
// V14-3, failed aggregate checks, as verifyQCCached).
func (c *verifiedCertCache) verifyTCCached(tc *TimeoutCertificate, vs *ValidatorSet, msg []byte) error {
	k, ok := certKey(certKindTC, msg, tc.AggregateSignature, tc.Signers, vs)
	if ok && c.contains(k) {
		return nil
	}
	fk, fok := c.failedKey(vs, msg, tc.AggregateSignature, tc.Signers)
	if fok && c.failed.contains(fk) {
		return tcAggregateFailed(tc.View)
	}
	pairingFailed, err := checkTCAggregate(tc, vs, msg)
	if err != nil {
		if pairingFailed && fok {
			c.failed.add(fk, tc.View)
		}
		return err
	}
	if ok {
		c.add(k)
	}
	return nil
}

// failedKey is the V14-3 key of an aggregate check, or ok=false when this
// cache keeps no failures (nil cache) or vs has no set_id.
func (c *verifiedCertCache) failedKey(vs *ValidatorSet, msg, aggSig []byte, signers []bool) (certCacheKey, bool) {
	if c == nil || c.failed == nil || vs == nil {
		return certCacheKey{}, false
	}
	setID, ok := vs.SetID()
	if !ok {
		return certCacheKey{}, false
	}
	return FailedAggregateKey(setID, msg, aggSig, packBoolBitmap(signers)), true
}

// dropFailedAtOrBelow drops the remembered failures of certificates at or
// below the lock view (V14-3): those are not verified for the lock
// again (on profile 1 once more, as a possible commit).
func (c *verifiedCertCache) dropFailedAtOrBelow(lock ViewNumber) {
	if c == nil {
		return
	}
	c.failed.dropAtOrBelow(lock)
}

// ============================================================================
// V14-3: failed aggregate checks
// ============================================================================

// FailedAggregateCacheSize is the capacity of the failed-aggregate cache
// (V14-3; n42-58 round 3, item F: a configuration constant, default 4,096
// entries, ~160 KiB with views).
const FailedAggregateCacheSize = 4096

// failedAggKeyTag prefixes every V14-3 key.
var failedAggKeyTag = []byte("N42V14QCFAIL")

// FailedAggregateKey is the V14-3 cache key of an aggregate check:
//
//	keccak256("N42V14QCFAIL" || set_id || u32 LE len(msg) || msg ||
//	          aggregate_signature || signers_bitmap)
//
// msg is the exact signing message the aggregate was checked against
// (domain, chain identity, view, block, changes_hash; base(4, view) for a
// TC), bitmap the canonical wire bitmap (packBoolBitmap) and setID the
// ValidatorSet.SetID of the set the bitmap was resolved against.
func FailedAggregateKey(setID types.Hash, msg, aggSig, bitmap []byte) [32]byte {
	var n [4]byte
	binary.LittleEndian.PutUint32(n[:], uint32(len(msg)))
	var k [32]byte
	copy(k[:], crypto.Keccak256(failedAggKeyTag, setID[:], n[:], msg, aggSig, bitmap))
	return k
}

type failedAggEntry struct {
	key  certCacheKey
	view ViewNumber
}

// failedAggCache remembers aggregate checks that FAILED (V14-3), so a junk
// certificate replayed inside many different messages costs one pairing,
// not one per copy. It is a memo of a deterministic predicate: an entry is
// added only after checkQCAggregate / checkTCAggregate returned
// pairingFailed (canonical input, bitmap fully resolved against the set
// named by the key's set_id), never for a cheap refusal or a local fault,
// so a hit returns exactly the refusal a recomputation would. In memory
// only, bounded (LRU), and entries at or below the lock are dropped.
type failedAggCache struct {
	mu       sync.Mutex
	cap      int
	ll       *list.List
	items    map[certCacheKey]*list.Element
	hits     uint64
	dropped  ViewNumber // highest lock already pruned at
	haveDrop bool
}

func newFailedAggCache(capacity int) *failedAggCache {
	if capacity <= 0 {
		capacity = FailedAggregateCacheSize
	}
	return &failedAggCache{cap: capacity, ll: list.New(), items: make(map[certCacheKey]*list.Element)}
}

func (f *failedAggCache) contains(k certCacheKey) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	el, ok := f.items[k]
	if ok {
		f.ll.MoveToFront(el)
		f.hits++
	}
	return ok
}

func (f *failedAggCache) add(k certCacheKey, view ViewNumber) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if el, ok := f.items[k]; ok {
		f.ll.MoveToFront(el)
		return
	}
	f.items[k] = f.ll.PushFront(failedAggEntry{key: k, view: view})
	for f.ll.Len() > f.cap {
		old := f.ll.Back()
		f.ll.Remove(old)
		delete(f.items, old.Value.(failedAggEntry).key)
	}
}

func (f *failedAggCache) dropAtOrBelow(lock ViewNumber) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// The lock is monotonic: scan once per lock advance. An entry added at
	// or below an already-pruned lock waits for the next advance (the
	// capacity bounds it meanwhile).
	if f.haveDrop && lock <= f.dropped {
		return
	}
	f.dropped, f.haveDrop = lock, true
	for el := f.ll.Front(); el != nil; {
		next := el.Next()
		if e := el.Value.(failedAggEntry); e.view <= lock {
			f.ll.Remove(el)
			delete(f.items, e.key)
		}
		el = next
	}
}

func (f *failedAggCache) len() int {
	if f == nil {
		return 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ll.Len()
}
