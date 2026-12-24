// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"slices"
	gosync "sync"

	"github.com/n42blockchain/N42/common/block"
)

const (
	// maxBodyWork is how many bodies that came in on profile 1, unasked or by hash,
	// are decoded, with their roots, at one time.
	maxBodyWork = 3
	// maxOtherBodyWork is how many of them may be of another view than the current
	// one, and how many may come from peers that aren't listed members.
	maxOtherBodyWork = 2
)

// bodyTurn says whose body waits to be decoded.
type bodyTurn struct {
	current bool // of the view this node is in, or of its proposal
	leader  bool // the leader's push of its own block
	member  bool // from a listed member, or asked for by hash
}

// rank orders those that wait: the lowest goes first.
func (t bodyTurn) rank() (r int) {
	if !t.current {
		r += 4
	}
	if !t.leader {
		r += 2
	}
	if !t.member {
		r++
	}
	return r
}

type bodyWaiter struct {
	bodyTurn
	start chan struct{}
}

// bodyWork gives out the places in which bodies are decoded. Whoever has one decodes,
// computes the roots and looks up the pool and the database, and waits for no peer
// and no other bound.
type bodyWork struct {
	mu      gosync.Mutex
	runs    []bodyTurn
	waiting []*bodyWaiter // by rank, in order of arrival within one
}

// enter waits until a body may be decoded. It reports false when ctx is done first.
func (w *bodyWork) enter(ctx context.Context, t bodyTurn) (release func(), ok bool) {
	me := &bodyWaiter{bodyTurn: t, start: make(chan struct{})}
	w.mu.Lock()
	i := len(w.waiting)
	for i > 0 && w.waiting[i-1].rank() > t.rank() {
		i--
	}
	w.waiting = slices.Insert(w.waiting, i, me)
	w.startLocked()
	w.mu.Unlock()
	release = gosync.OnceFunc(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.runs = slices.Delete(w.runs, slices.Index(w.runs, t), slices.Index(w.runs, t)+1)
		w.startLocked()
	})
	select {
	case <-me.start:
		return release, true
	case <-ctx.Done():
	}
	w.mu.Lock()
	i = slices.Index(w.waiting, me)
	if i >= 0 {
		w.waiting = slices.Delete(w.waiting, i, i+1)
	}
	w.mu.Unlock()
	if i < 0 { // it got the place at the same time
		release()
	}
	return nil, false
}

func (w *bodyWork) startLocked() {
	for i := 0; i < len(w.waiting); {
		if next := w.waiting[i]; w.mayLocked(next.bodyTurn) {
			w.runs = append(w.runs, next.bodyTurn)
			w.waiting = slices.Delete(w.waiting, i, i+1)
			close(next.start)
			continue
		}
		i++
	}
}

func (w *bodyWork) mayLocked(t bodyTurn) bool {
	others, strangers := 0, 0
	for _, r := range w.runs {
		if !r.current {
			others++
		}
		if !r.member {
			strangers++
		}
	}
	return len(w.runs) < maxBodyWork && (t.current || others < maxOtherBodyWork) && (t.member || strangers < maxOtherBodyWork)
}

// currentBody reports whether h is a header of the view this node is in, or of the
// block that a proposal of that view names.
func (s *Service) currentBody(h *block.Header) bool {
	g := s.unnamed.Load()
	if g == nil {
		return false
	}
	if view, ok := g.names.HeaderView(h); ok && g.current(view) {
		return true
	}
	view, ok := g.names.ProposedIn(h.Hash())
	return ok && g.current(view)
}
