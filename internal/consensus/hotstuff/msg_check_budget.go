// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// checkBudget charges the time of every failed signature or certificate check
// to the peer that delivered the message. It never drops anything: a peer above its budget waits (due), and whoever holds its
// messages decides what happens to new ones meanwhile.
//
// Each configured peer (members, --p2p.allow-peers, --p2p.peer) has a bucket
// of its own; all other peers share one, so that more connections buy a
// stranger nothing. The number of buckets is fixed by the configuration.
type checkBudget struct {
	mu        sync.Mutex
	peers     map[peer.ID]*checkBucket
	strangers checkBucket

	lines        map[peer.ID]*checkLine // msg_wait.go
	strangerLine *checkLine

	lies *goodChecks // held messages that were false, by their bytes

	charged map[peer.ID]checkCharges                // since the last log line, nil without a charge
	after   func(time.Duration, func()) *time.Timer // time.AfterFunc, but for tests
}

const (
	// A configured peer may cost a quarter of one CPU, all strangers together a
	// fifth, after a burst of the time below.
	checkShareConfigured = 4
	checkShareStrangers  = 5
	checkBurst           = 100 * time.Millisecond
	// checkDebt bounds what a peer can owe. Many checks that began within the
	// budget may fail together, and each is charged the time it took beside the
	// others: without a bound one burst would keep out all messages of a relay
	// for seconds. At this one it is 0.4 s for a configured peer.
	checkDebt = 100 * time.Millisecond
)

// checkBucket is a token bucket counted in time. left may go below zero: the
// cost of a check is known only after it.
type checkBucket struct {
	share int64 // refilled with 1/share of the time that passes
	left  time.Duration
	at    time.Time
}

// A nil budget limits nobody: a Service put together by hand has none.
// NewService always makes one.
func newCheckBudget(configured []peer.ID, now time.Time) *checkBudget {
	b := &checkBudget{
		peers:     make(map[peer.ID]*checkBucket, len(configured)),
		strangers: checkBucket{share: checkShareStrangers, left: checkBurst, at: now},

		lines:        make(map[peer.ID]*checkLine, len(configured)),
		strangerLine: newCheckLine(),
		lies:         &goodChecks{have: make(map[[32]byte]struct{}), limit: falseBytesMax},
		after:        time.AfterFunc,
	}
	for _, id := range configured {
		b.peers[id] = &checkBucket{share: checkShareConfigured, left: checkBurst, at: now}
		b.lines[id] = newCheckLine()
	}
	return b
}

func (b *checkBudget) bucketLocked(from peer.ID) *checkBucket {
	if k := b.peers[from]; k != nil {
		return k
	}
	return &b.strangers
}

func (k *checkBucket) refill(now time.Time) {
	if d := now.Sub(k.at); d > 0 {
		k.at = now
		k.left = min(k.left+d/time.Duration(k.share), checkBurst)
	}
}

// failed charges the cost of a failed check to the peer that delivered the
// message, not to the member it names.
func (b *checkBudget) failed(from peer.ID, cost time.Duration, now time.Time) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	k := b.bucketLocked(from)
	k.refill(now)
	k.left = max(k.left-cost, -checkDebt)
	b.noteChargeLocked(from, cost)
}

// due returns how long the messages of a peer have to wait before the next
// one may be checked; 0 when it is within its budget.
func (b *checkBudget) due(from peer.ID, now time.Time) time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	k := b.bucketLocked(from)
	k.refill(now)
	if k.left >= 0 {
		return 0
	}
	return -k.left * time.Duration(k.share)
}

// goodChecks remembers the last signatures and certificates that verified, so
// that what was checked outside the engine is not checked again inside it. A
// failed check is never stored there (checkBudget.lies is a store of its own). The oldest entry makes room for a new one. A
// nil store remembers nothing.
type goodChecks struct {
	mu   sync.Mutex
	have map[[32]byte]struct{}
	ring [][32]byte
	next int

	limit int
}

// goodChecksMax covers the messages of many views: in a set of 7 a view has
// fewer than 40 signatures and certificates.
const goodChecksMax = 4096

func newGoodChecks() *goodChecks {
	return &goodChecks{have: make(map[[32]byte]struct{}), limit: goodChecksMax}
}

func (g *goodChecks) add(key [32]byte) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.have[key]; ok {
		return
	}
	if len(g.ring) < g.limit {
		g.ring = append(g.ring, key)
	} else {
		delete(g.have, g.ring[g.next])
		g.ring[g.next] = key
		g.next = (g.next + 1) % g.limit
	}
	g.have[key] = struct{}{}
}

// forget empties the store.
func (g *goodChecks) forget() {
	g.mu.Lock()
	defer g.mu.Unlock()
	clear(g.have)
	g.ring, g.next = nil, 0
}

func (g *goodChecks) has(key [32]byte) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.have[key]
	return ok
}

// goodKey names one check completely: its kind, the key or keys it was made
// against, the signed bytes and the signature. Every part is preceded by its
// length, so that no two checks have the same name.
func goodKey(kind byte, parts ...[]byte) (key [32]byte) {
	h := sha256.New()
	h.Write([]byte{kind})
	for _, p := range parts {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write(p)
	}
	h.Sum(key[:0])
	return key
}
