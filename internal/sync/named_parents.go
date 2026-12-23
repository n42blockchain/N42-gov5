// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"slices"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

const (
	// maxNamedParents bounds the names that certified blocks passed on to their
	// parents, the oldest out first. A walk down a chain needs only the last one
	// it gave, so a chain may be longer than this.
	maxNamedParents = 1024
	// maxWantedParents bounds the fetches that wait for a certificate.
	maxWantedParents = 64
	// wantedParentFor is how long such a fetch waits. The next request for the
	// child asks for the parent anew.
	wantedParentFor = 5 * time.Minute
)

// parentNames are the names that certified blocks passed on to their ancestors,
// kept in a record of their own.
type parentNames struct {
	names map[types.Hash]struct{}
	order []types.Hash
}

func (p *parentNames) add(hash types.Hash) {
	if _, ok := p.names[hash]; ok {
		return
	}
	if p.names == nil {
		p.names = make(map[types.Hash]struct{})
	}
	if len(p.order) >= maxNamedParents {
		delete(p.names, p.order[0])
		p.order = slices.Delete(p.order, 0, 1)
	}
	p.names[hash] = struct{}{}
	p.order = append(p.order, hash)
}

func (p *parentNames) has(hash types.Hash) bool {
	_, ok := p.names[hash]
	return ok
}

// wantedParent is a missing or unapplied parent that is fetched once a
// certificate names it or the child. It holds hashes only.
type wantedParent struct {
	child, parent types.Hash
	until         time.Time
	fetch         func()
}

// named reports whether the block is named.
func (g *unnamedGate) named(hash types.Hash) bool {
	return g.names.NamedBlock(hash) || g.parentNamed(hash)
}

// certified reports whether a certificate names the block or a descendant of
// it that this node knows.
func (g *unnamedGate) certified(hash types.Hash) bool {
	return g.names.CertifiedBlock(hash) || g.parentNamed(hash)
}

func (g *unnamedGate) parentNamed(hash types.Hash) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.parents.has(hash)
}

// nameParent is the whole rule for parents: a certified block names its parent,
// which is certified by that in turn; a block that only a proposal names does
// not. It reports whether the parent is certified. The caller has checked the
// child's seal or has the child by its hash.
func (g *unnamedGate) nameParent(child, parent types.Hash) bool {
	if g.certified(child) {
		g.mu.Lock()
		g.parents.add(parent)
		g.mu.Unlock()
		return true
	}
	return g.certified(parent)
}

// wantParent calls fetch, which gets the parent of child, now if the
// parent is certified, else as soon as it is.
func (g *unnamedGate) wantParent(child, parent types.Hash, fetch func()) {
	if g.nameParent(child, parent) {
		fetch()
		return
	}
	until := g.now().Add(wantedParentFor)
	g.mu.Lock()
	if !slices.ContainsFunc(g.wanted, func(w *wantedParent) bool { return w.child == child }) {
		if len(g.wanted) >= maxWantedParents {
			g.wanted = slices.Delete(g.wanted, 0, 1)
		}
		g.wanted = append(g.wanted, &wantedParent{child, parent, until, fetch})
	}
	g.mu.Unlock()
	g.wakeWanted() // a certificate may have come meanwhile
}

// wakeWanted fetches the wanted parents that are certified by now and forgets
// those that waited too long.
func (g *unnamedGate) wakeWanted() {
	now := g.now()
	g.mu.Lock()
	g.wanted = slices.DeleteFunc(g.wanted, func(w *wantedParent) bool { return now.After(w.until) })
	wanted := slices.Clone(g.wanted)
	g.mu.Unlock()
	for _, w := range wanted {
		if !g.nameParent(w.child, w.parent) {
			continue
		}
		g.mu.Lock()
		i := slices.Index(g.wanted, w)
		if i >= 0 {
			g.wanted = slices.Delete(g.wanted, i, i+1)
		}
		g.mu.Unlock()
		if i >= 0 {
			w.fetch()
		}
	}
}
