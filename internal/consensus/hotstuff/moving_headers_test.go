// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
)

// movingChain is a chain on which something is stored or carried out by another goroutine
// right before the read at, of whatever kind.
type movingChain struct {
	*fakeCommittedChain
	reads, at int
	do        func()
}

func (c *movingChain) tick() {
	if c.reads++; c.reads == c.at {
		c.do()
	}
}

func (c *movingChain) CommittedHead() (uint64, types.Hash, bool, error) {
	c.tick()
	return c.fakeCommittedChain.CommittedHead()
}

func (c *movingChain) HeaderInfo(h types.Hash) (uint64, types.Hash, bool) {
	c.tick()
	return c.fakeCommittedChain.HeaderInfo(h)
}

func (c *movingChain) CanonicalHash(n uint64) (types.Hash, bool) {
	c.tick()
	return c.fakeCommittedChain.CanonicalHash(n)
}

func (c *movingChain) AtGenesis() (bool, error) {
	c.tick()
	return c.fakeCommittedChain.AtGenesis()
}

// movingCase: the marker is at start, known are the commits noted, and before the read at the
// missing header of block gap is stored and the marker moves to commitTo; 0 is none.
type movingCase struct {
	start, gap, commitTo, at int
	known                    []int
	beside                   bool // block 8 is on another chain, from 7 on
}

// run does op on a member in that state and says whether the read was reached.
func (c movingCase) run(t *testing.T, op func(r *waitingRig, h types.Hash)) (r *waitingRig, halts int, reached bool) {
	r = newWaitingRig(t)
	r.chain = newFakeCommittedChain(p1TestIdentity.GenesisHash)
	block := func(n int) types.Hash {
		if n == 0 {
			return p1TestIdentity.GenesisHash
		}
		if c.beside && n >= 7 {
			return wcBlock(0xB0, n)
		}
		return wcBlock(0xA0, n)
	}
	for n := 1; n <= 9; n++ {
		if n != c.gap {
			r.header(block(n), uint64(n), block(n-1))
		}
	}
	if c.beside {
		r.header(wcBlock(0xA0, 7), 7, block(6))
	}
	if c.start != 0 {
		r.chain.commit(block(c.start))
	}
	m := &movingChain{fakeCommittedChain: r.chain, at: -1}
	m.do = func() {
		if c.gap != 0 {
			r.header(block(c.gap), uint64(c.gap), block(c.gap-1))
		}
		if c.commitTo > c.start {
			r.chain.commit(block(c.commitTo))
		}
	}
	r.a.e.SetCommittedChain(m)
	r.a.e.setForkHalt(func(string) { halts++ })
	for _, n := range c.known {
		r.commit(wcBlock(0xA0, n), ViewNumber(10*n))
	}
	m.reads, m.at = 0, c.at
	op(r, block(8))
	reached, m.at = m.reads >= c.at, -1
	return r, halts, reached
}

// Headers are stored and commits carried out while the vote rule reads. On one chain no fork
// is noted then, before whatever read that happens and whoever asks, and a commit on it can
// be carried out afterwards.
func TestNoForkOnOneChainWhileHeadersCome(t *testing.T) {
	ops := map[string]func(r *waitingRig, h types.Hash){
		"vote":  func(r *waitingRig, h types.Hash) { chVerdict(r.a.e, h) },
		"place": func(r *waitingRig, h types.Hash) { _ = r.a.e.commitPlace(h) },
		"round": func(r *waitingRig, h types.Hash) { r.a.e.WaitsForCommit(); r.a.e.compareLateCommits() },
		"fetched": func(r *waitingRig, h types.Hash) {
			r.a.e.HoldCommittedBlock(ffHeader(r.a.t, 8, wcBlock(0xA0, 7), 80, nil))
		},
		"pulled": func(r *waitingRig, h types.Hash) {
			hdr := ffHeader(r.a.t, 9, h, 90, nil)
			r.a.e.ch.pulled.noteCertified([]types.Hash{hdr.Hash()}, namedCert{hash: hdr.Hash()}, nil)
			_ = r.a.e.takePulled(hdr)
		},
		"a commit above": func(r *waitingRig, h types.Hash) { r.commit(wcBlock(0xA0, 7), 70) },
		"a commit below": func(r *waitingRig, h types.Hash) { r.commit(wcBlock(0xA0, 4), 40) },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			runs := 0
			for _, start := range []int{0, 2} {
				for _, known := range [][]int{{3}, {3, 5}, {8, 3}, {5, 8, 3}} {
					for gap := 0; gap <= 8; gap++ {
						for _, commitTo := range []int{0, 3, 5} {
							if gap == 0 && commitTo == 0 || gap != 0 && (gap <= start || commitTo >= gap) {
								continue
							}
							for at := 1; ; at++ {
								c := movingCase{start: start, gap: gap, commitTo: commitTo, at: at, known: known}
								r, halts, reached := c.run(t, op)
								if !reached {
									break
								}
								runs++
								if _, _, forked := r.state(); forked != (types.Hash{}) || halts != 0 {
									t.Fatalf("%+v: forked %x, %d halts", c, forked, halts)
								}
								if err := r.a.e.commitPlace(wcBlock(0xA0, 8)); err != nil {
									t.Fatalf("%+v: block 8 afterwards: %v", c, err)
								}
							}
						}
					}
				}
			}
			if runs < 100 {
				t.Fatalf("%d runs", runs)
			}
		})
	}
}

// Block 8 is on another chain than the commit at 7, and the missing header that shows it comes
// before any of the reads: the commit of 8 is not carried out, at the latest when it is asked
// for again.
func TestCommitBesideIsFoundWhileHeadersCome(t *testing.T) {
	for gap := 3; gap <= 7; gap++ {
		for at := 1; ; at++ {
			c := movingCase{start: 2, gap: gap, at: at, known: []int{7}, beside: true}
			var err error
			r, _, reached := c.run(t, func(r *waitingRig, h types.Hash) { err = r.a.e.commitPlace(h) })
			if !reached {
				break
			}
			if again := r.a.e.commitPlace(wcBlock(0xB0, 8)); again == nil {
				t.Fatalf("%+v: carried out, the first time %v", c, err)
			}
			if _, _, forked := r.state(); forked == (types.Hash{}) {
				t.Fatalf("%+v: no fork is noted", c)
			}
		}
	}
}

// Two commits noted as being on two chains whose headers show one: the note stays, and an error
// line says what to do, once in holdLogEvery and again after that.
func TestNoteThatTheHeadersDisproveIsSaid(t *testing.T) {
	r := newWaitingRig(t)
	e, halts := r.a.e, 0
	e.setForkHalt(func(string) { halts++ })
	r.grow(0xA0, wcBlock(0xA0, 1), 2, 9)
	lines := func() int {
		return len(testlog.Lines(t, "but the headers show them on one", func() {
			for range 3 {
				e.WaitsForCommit()
			}
		}))
	}
	first := testlog.Lines(t, "but the headers show them on one", func() {
		e.mu.Lock()
		e.noteForkedCommit(wcBlock(0xA0, 5), 5, wcBlock(0xA0, 7), wcBlock(0xA0, 7))
		e.mu.Unlock()
	})
	if len(first) != 1 || !strings.Contains(first[0], "restart this member") {
		t.Fatalf("the log says %q", first)
	}
	if n := lines(); n != 0 {
		t.Fatalf("%d more lines at once", n)
	}
	e.mu.Lock()
	e.ch.fork.disprovedSaid = time.Now().Add(-holdLogEvery)
	e.mu.Unlock()
	if n := lines(); n != 1 {
		t.Fatalf("%d lines later", n)
	}
	if _, _, forked := r.state(); forked != wcBlock(0xA0, 5) || halts != 0 {
		t.Fatalf("forked %x, %d halts", forked, halts)
	}
	if v := chVerdict(e, wcBlock(0xA0, 9)); v == headAllow {
		t.Fatal("a vote is given")
	}
}

// The view of the marker becomes known while many commits wait, in the order that costs most:
// those whose header came meanwhile are before those without one. Each header is read once.
func TestSidesOfManyCommitsAreSetInOnePass(t *testing.T) {
	const n = 500
	r, _ := lateRig(t, 30)
	r.forgetMarker()
	e := r.a.e
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := range n {
		here, missing := types.Hash{0xE0, byte(i >> 8), byte(i)}, types.Hash{0xE1, byte(i >> 8), byte(i)}
		e.ch.waiting.add(waitingCommit{hash: here, view: ViewNumber(10 + i%80), walk: newLineWalk(here)})
		e.ch.waiting.add(waitingCommit{hash: missing, view: ViewNumber(100 + i%300), walk: newLineWalk(missing)})
		r.header(here, 1000+uint64(i), types.Hash{0xDD})
	}
	e.raisePersistedCommitted(&QuorumCertificate{View: 405, BlockHash: wcBlock(0xA0, 40)})
	before := r.chain.headerReads()
	e.setLate()
	if reads := r.chain.headerReads() - before; reads > 2*n+10 {
		t.Fatalf("%d headers read for %d commits", reads, 2*n)
	}
	late, missing := 0, 0
	for _, c := range e.ch.waiting.list {
		if c.hash[0] == 0xE1 {
			missing++
		}
		if c.late {
			late++
		}
	}
	if late != maxLateCommits || missing != maxLateCommits || len(e.ch.waiting.index) != len(e.ch.waiting.list) || len(e.ch.waiting.list) != n+maxLateCommits {
		t.Fatalf("%d late, %d without a header, %d on the list, %d in the index", late, missing, len(e.ch.waiting.list), len(e.ch.waiting.index))
	}
}
