// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"math"

	"github.com/holiman/uint256"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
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
	// HeaderView is the view of a header; false: there is nothing to bound on
	// this chain. A header whose view cannot be read, or is 0, has the view
	// math.MaxUint64: no limit admits it.
	HeaderView(h block.IHeader) (uint64, bool)
	// UnaskedViewLimit is the highest header view with which h may be stored
	// when nobody asked for it.
	UnaskedViewLimit(h block.IHeader) uint64
}

// anyView is the limit of a fetch that a certificate or the operator named.
const anyView = uint64(math.MaxUint64)

// unaskedView stands for UnaskedViewLimit of the header in question.
const unaskedView = anyView - 1

var refusedHeaderViews = promauto.NewCounter(prometheus.CounterOpts{
	Name: "n42_sync_header_view_refused_total",
	Help: "Blocks not stored because their header view is too high for the way they came in (rule 5e).",
})

// refusedHeader is the chain's refusal of a block by its header alone (its void views);
// the chain counts and logs it. It is no fault of the peer.
func refusedHeader(chain any, h block.IHeader) error {
	if c, ok := chain.(interface{ RefusesHeader(block.IHeader) error }); ok {
		return c.RefusesHeader(h)
	}
	return nil
}

func (s *Service) headerViewGate() HeaderViewGate {
	if n := s.cfg.blockNamer; n != nil {
		return n
	}
	g, _ := s.cfg.blockImportNotifier.(HeaderViewGate)
	return g
}

// unaskedViewOK reports whether a pushed or gossiped block may be stored.
func (s *Service) unaskedViewOK(how string, blk block.IBlock) bool {
	return s.headerViewAtMost(how, blk, unaskedView)
}

// blockBodyChecker is the chain's check of a body against its header.
type blockBodyChecker interface {
	CheckBlockBody(blk block.IBlock) error
}

var _ blockBodyChecker = (*internal.BlockChain)(nil)

var refusedBodies = promauto.NewCounter(prometheus.CounterOpts{
	Name: "n42_sync_wrong_body_dropped_total",
	Help: "Copies of a block dropped on profile 1 because the body is not the one the header commits to.",
})

// bodyFits reports whether the body of blk is the one its header commits to. A
// copy that fails is dropped and leaves no mark on the hash: the same hash is
// taken from another peer.
func (s *Service) bodyFits(how string, blk block.IBlock) bool {
	c, ok := s.cfg.chain.(blockBodyChecker)
	if !ok || !s.profile1Chain() {
		return true
	}
	err := c.CheckBlockBody(blk)
	if err != nil {
		refusedBodies.Inc()
		log.Debug("sync: copy of a block dropped, wrong body", "how", how, "number", blk.Number64(), "hash", blk.Hash(), "err", err)
	}
	return err == nil
}

// headerViewAtMost reports whether blk's header view is at most limit. A block
// of number 0 is taken from no peer on profile 1: every node makes its own.
func (s *Service) headerViewAtMost(how string, blk block.IBlock, limit uint64) bool {
	if refusedHeader(s.cfg.chain, blk.Header()) != nil {
		return false
	}
	if blk.Number64().IsZero() && s.profile1Chain() {
		return false
	}
	view, limit, ok := s.headerViewWithin(blk.Header(), limit)
	if !ok {
		s.refuseHeaderView(how, blk.Number64(), blk.Hash(), view, limit)
	}
	return ok
}

// headerViewWithin compares the view of h with limit and returns both, the limit as
// a number.
func (s *Service) headerViewWithin(h block.IHeader, limit uint64) (view, most uint64, ok bool) {
	if refusedHeader(s.cfg.chain, h) != nil {
		return 0, limit, false
	}
	g := s.headerViewGate()
	if g == nil || limit == anyView {
		return 0, limit, true
	}
	if limit == unaskedView {
		limit = g.UnaskedViewLimit(h)
	}
	view, ok = g.HeaderView(h)
	return view, limit, !ok || view <= limit
}

func (s *Service) refuseHeaderView(how string, number *uint256.Int, hash types.Hash, view, limit uint64) {
	refusedHeaderViews.Inc()
	s.noteRefusedForView(hash)
	log.Warn("sync: block not stored, its header view is too high for the way it came in (rule 5e)",
		"how", how, "headerView", view, "limit", limit, "number", number, "hash", hash)
}

// parentViewLimit is the highest header view of the parent of child, which
// came in under limit: views rise along a chain. A child without a readable
// view lifts no bound: limit stays in force for the parent, and that of an
// unasked block if there was none.
func (s *Service) parentViewLimit(child block.IBlock, limit uint64) uint64 {
	g := s.headerViewGate()
	if g == nil {
		return anyView
	}
	view, ok := g.HeaderView(child.Header())
	switch {
	case !ok:
		return anyView
	case view == 0 || view == math.MaxUint64:
		return min(limit, unaskedView)
	}
	return min(limit, view-1)
}
