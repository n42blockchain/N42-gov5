// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"math"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/log"
)

// Rule 5e (iii): a member that lost its vote record takes a floor that covers
// every header on its disk, and the proposer chooses the view in a header. So
// a block is stored only while its header view is plausible for the way it
// came in; a faulty leader then raises such a floor by a few views only. A
// refusal is no verdict on the block: it is not marked bad, and it is fetched
// again when a proposal or a certificate names it.

// HeaderViewGate is implemented by a consensus layer whose headers carry a
// view that has to be bounded before a block is stored (profile 1).
type HeaderViewGate interface {
	// HeaderView is the view of a header; false: there is nothing to bound.
	HeaderView(h block.IHeader) (uint64, bool)
	// UnaskedViewLimit is the highest header view with which h may be stored
	// when nobody asked for it.
	UnaskedViewLimit(h block.IHeader) uint64
}

// anyView is the limit of a fetch that a certificate or the operator named.
const anyView = uint64(math.MaxUint64)

var refusedHeaderViews = promauto.NewCounter(prometheus.CounterOpts{
	Name: "n42_sync_header_view_refused_total",
	Help: "Blocks not stored because their header view is too high for the way they came in (rule 5e).",
})

func (s *Service) headerViewGate() HeaderViewGate {
	g, _ := s.cfg.blockImportNotifier.(HeaderViewGate)
	return g
}

// unaskedViewOK reports whether a pushed or gossiped block may be stored.
func (s *Service) unaskedViewOK(how string, blk block.IBlock) bool {
	g := s.headerViewGate()
	if g == nil {
		return true
	}
	return s.headerViewAtMost(how, blk, g.UnaskedViewLimit(blk.Header()))
}

// headerViewAtMost reports whether blk's header view is at most limit.
func (s *Service) headerViewAtMost(how string, blk block.IBlock, limit uint64) bool {
	g := s.headerViewGate()
	if g == nil || limit == anyView {
		return true
	}
	view, ok := g.HeaderView(blk.Header())
	if !ok || view <= limit {
		return true
	}
	refusedHeaderViews.Inc()
	log.Warn("sync: block not stored, its header view is too high for the way it came in (rule 5e)",
		"how", how, "headerView", view, "limit", limit, "number", blk.Number64(), "hash", blk.Hash())
	return false
}

// parentViewLimit is the highest header view of child's parent: views rise
// along a chain.
func (s *Service) parentViewLimit(child block.IBlock) uint64 {
	if g := s.headerViewGate(); g != nil {
		if view, ok := g.HeaderView(child.Header()); ok && view > 0 {
			return view - 1
		}
	}
	return anyView
}
