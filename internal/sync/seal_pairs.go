// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	gosync "sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/log"
)

const (
	// maxSealPairs is how many pairs are kept, the oldest out first.
	maxSealPairs = 64
	// sealPairsBehind and sealPairsAhead bound the views whose first header is
	// kept for a comparison. Ahead is what rule 5e lets in without a request.
	sealPairsBehind = 16
	sealPairsAhead  = 50
)

var sealedTwice = promauto.NewCounter(prometheus.CounterOpts{
	Name: "n42_sync_views_sealed_twice_total",
	Help: "Views for which two different headers with valid seals of the leader were seen.",
})

// SeenHeader is a sealed header and when it was first seen.
type SeenHeader struct {
	Header *block.Header
	At     time.Time
}

// SealPair is the first two different sealed headers of a view. It is no proof
// of a fault: an honest leader that builds anew seals twice.
type SealPair struct {
	View          uint64
	First, Second SeenHeader
}

// sealPairs keeps the first pair of each view for the operator. It is fed only
// with headers whose seal was checked.
type sealPairs struct {
	mu    gosync.Mutex
	first map[uint64]SeenHeader
	done  map[uint64]struct{} // views that have their pair
	pairs []SealPair
}

// note records h, a header of view sealed by its leader. current is the view
// of this member, 0 if unknown.
func (p *sealPairs) note(view uint64, h *block.Header, current uint64, now time.Time) {
	if current == 0 || view+sealPairsBehind < current || view > satAddView(current, sealPairsAhead) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.done[view]; ok {
		return
	}
	first, ok := p.first[view]
	if !ok {
		if p.first == nil {
			p.first, p.done = make(map[uint64]SeenHeader), make(map[uint64]struct{})
		}
		for v := range p.first {
			if v+sealPairsBehind < current {
				delete(p.first, v)
			}
		}
		for v := range p.done {
			if v+sealPairsBehind < current {
				delete(p.done, v)
			}
		}
		p.first[view] = SeenHeader{h, now}
		return
	}
	if first.Header.Hash() == h.Hash() {
		return
	}
	delete(p.first, view)
	p.done[view] = struct{}{}
	if len(p.pairs) >= maxSealPairs {
		p.pairs = append(p.pairs[:0:0], p.pairs[1:]...)
	}
	p.pairs = append(p.pairs, SealPair{View: view, First: first, Second: SeenHeader{h, now}})
	sealedTwice.Inc()
	log.Warn("sync: a leader sealed two different blocks of one view (no fault by itself)", "view", view,
		"leader", h.Coinbase, "hash1", first.Header.Hash(), "seen1", first.At, "hash2", h.Hash(), "seen2", now)
}

func (p *sealPairs) list() []SealPair {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]SealPair(nil), p.pairs...)
}

func satAddView(a, b uint64) uint64 {
	if a > ^uint64(0)-b {
		return ^uint64(0)
	}
	return a + b
}
