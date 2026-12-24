// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"slices"
	gosync "sync"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
)

const (
	// maxPassedPerView is how many blocks of one header view the topic passes on.
	// A correct leader seals one block per view, and one more when it restarted
	// and built again.
	maxPassedPerView = 2
	// maxPassedViews bounds the views in the table, far above those the window
	// of the topic spans: a range below this member's view, which only timeouts
	// in a row make longer than a few tenures, and one above it.
	maxPassedViews = 1024
)

// passedBlocks remembers the blocks accepted from the topic, by header view, for
// the views inside the window.
type passedBlocks struct {
	mu    gosync.Mutex
	views map[uint64]*passedView
	floor uint64 // views below it had to leave the table: none is passed on
}

type passedView struct {
	hashes []types.Hash
	warned bool
}

type passState uint8

const (
	passNew   passState = iota // may be passed on
	passAgain                  // it was before
	passFull                   // its view has had its blocks
	passStale                  // its view has left the table
)

func (p *passedBlocks) state(x *unaskedHeader) passState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stateLocked(x)
}

func (p *passedBlocks) stateLocked(x *unaskedHeader) passState {
	v := p.views[x.view]
	switch {
	case x.view < p.floor:
		return passStale
	case v == nil:
		return passNew
	case slices.Contains(v.hashes, x.hash):
		return passAgain
	case len(v.hashes) >= maxPassedPerView:
		return passFull
	}
	return passNew
}

// pass takes a place of x's view for a block that passed every check, unless
// state says otherwise.
func (p *passedBlocks) pass(x *unaskedHeader) passState {
	p.mu.Lock()
	defer p.mu.Unlock()
	if st := p.stateLocked(x); st != passNew {
		return st
	}
	if p.views == nil {
		p.views = make(map[uint64]*passedView)
	}
	v := p.views[x.view]
	if v == nil {
		for view := range p.views {
			if view < x.low {
				delete(p.views, view)
			}
		}
		if len(p.views) >= maxPassedViews {
			lowest := x.view
			for view := range p.views {
				lowest = min(lowest, view)
			}
			p.floor = lowest + 1
			if lowest == x.view {
				return passStale
			}
			delete(p.views, lowest)
		}
		v = &passedView{}
		p.views[x.view] = v
	}
	v.hashes = append(v.hashes, x.hash)
	return passNew
}

// tooMany is the refusal of a block with the right seal whose view has had its
// blocks. The first one of a view gets a line that names the leader.
func (p *passedBlocks) tooMany(x *unaskedHeader) *refusal {
	p.mu.Lock()
	v := p.views[x.view]
	line := v != nil && !v.warned
	if line {
		v.warned = true
	}
	p.mu.Unlock()
	if line {
		index, _ := x.c.LeaderIndex(x.view)
		log.Warn("sync: a leader sealed more blocks for one view than the topic passes on; the others are to be had by push, hash and range",
			"view", x.view, "leader", x.Coinbase, "validator", index, "passed", maxPassedPerView, "hash", x.hash)
	}
	return givesWay("view has its blocks", nil)
}

// refusal is what st says against x, nil for passNew.
func (p *passedBlocks) refusal(st passState, x *unaskedHeader) *refusal {
	switch st {
	case passAgain:
		return ignored("again", nil)
	case passStale:
		return ignored("stale", nil)
	case passFull:
		return p.tooMany(x)
	}
	return nil
}

// warned reports whether the line about x's view was written: the seals of its
// blocks need no further look.
func (p *passedBlocks) warned(x *unaskedHeader) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.views[x.view]
	return v != nil && v.warned
}
