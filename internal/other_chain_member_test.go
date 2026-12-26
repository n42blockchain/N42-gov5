// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const ocTop = 12

// ocChain is a chain of ocTop blocks and blocks beside it: s2 at the height before the
// last, s3 at the last, s4 on s3.
type ocChain struct {
	*internal.MemberChain
	s2, s3, s4 *block.Block
	byHash     map[types.Hash]*block.Block
	voteStore  bool   // members have a vote store of their own
	lastOther  bool   // the last block is the one on the other chain, s3 and s4 were carried out
	floor      uint64 // the vote floor given at a start, at least ocTop+1
	// givenFloor stands for floor where it is set: the floor given at the next start, if any.
	givenFloor func() (floor uint64, given bool)
	during     func(m *ocMember) // runs inside the start of the service
}

func (c ocChain) withVoteStore(on bool) *ocChain {
	c.voteStore = on
	return &c
}

func newOCChain(t *testing.T) *ocChain { return ocChainOn(t, internal.NewMemberChain(t, ocTop), 1) }

// newLaterOCChain has Next and s4 in the view of MemberChain.Later.
func newLaterOCChain(t *testing.T) *ocChain {
	return ocChainOn(t, internal.NewMemberChain(t, ocTop).Later(), 1+internal.LaterViews)
}

func ocChainOn(t *testing.T, mc *internal.MemberChain, s4Views byte) *ocChain {
	c := &ocChain{MemberChain: mc, byHash: map[types.Hash]*block.Block{}}
	c.s2, _ = c.Fork(t, ocTop-1)
	c.s3, c.s4 = c.ForkLater(t, ocTop, s4Views)
	for _, b := range append([]*block.Block{c.s2, c.s3, c.s4, c.Next}, c.Blocks...) {
		c.byHash[b.Hash()] = b
	}
	return c
}

// lastWithoutQC is the chain with s3 and s4 as its last blocks, whose headers name no commit,
// and the former last block beside them. A header that names the commit below it shows at once
// that a commit without a header is not between the two.
func (c ocChain) lastWithoutQC() *ocChain {
	mc := *c.MemberChain
	mc.Blocks = append(slices.Clone(mc.Blocks[:ocTop-1]), c.s3)
	c.s3, mc.Next, c.s4 = c.Blocks[ocTop-1], c.s4, nil
	c.MemberChain = &mc
	return &c
}

func (c *ocChain) at(n int) types.Hash { return c.Blocks[n-1].Hash() }

// other reports whether h is on the other chain.
func (c *ocChain) other(h types.Hash) bool {
	if c.lastOther {
		return h == c.at(ocTop)
	}
	return h == c.s2.Hash() || h == c.s3.Hash() || h == c.s4.Hash()
}

// ocMember is a member on a directory that outlives it.
type ocMember struct {
	*member
	ch      *ocChain
	db      kv.RwDB
	datadir string
	stopped bool
}

func (c *ocChain) start(t *testing.T, datadir, halt string, hold ...types.Hash) *ocMember {
	t.Helper()
	bc, db, hs := c.OpenDir(t, datadir)
	s, peer := fetchService(t, bc, c.byHash)
	for _, h := range hold {
		peer.hold(h, true)
	}
	m := &ocMember{member: &member{t: t, c: c.MemberChain, bc: bc, sync: s, peer: peer, dir: halt}, ch: c, db: db, datadir: datadir}
	hs.SetDataDir(halt)
	hs.SetCommittedChain(hotstuff.NewDBCommittedChain(context.Background(), db))
	m.net = voteNet{peer.net, make(chan types.Hash, 64)}
	var net hotstuff.P2PPublisher = m.net
	if c.during != nil {
		net = startNet{m.net, func() { c.during(m) }}
	}
	m.svc = hotstuff.NewService(hs, net, db, "/consensus", "/direct")
	m.svc.SetH2V4Identity(c.Identity)
	if err := m.svc.ConfigureVoteStore(filepath.Join(halt, "votes"), c.Identity.GenesisHash, c.voteStore); err != nil {
		t.Fatal(err)
	}
	if c.givenFloor != nil {
		if floor, given := c.givenFloor(); given {
			if err := m.svc.SetOperatorVoteFloor(floor); err != nil {
				t.Fatal(err)
			}
		}
	} else if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		// The member's vote record: it signed up to this view.
		st, err := hotstuff.LoadConsensusState(tx)
		if err != nil || st != nil {
			return err
		}
		top := max(ocTop+1, c.floor)
		return hotstuff.SaveConsensusState(tx, &hotstuff.ConsensusState{View: top, LockedQC: hotstuff.GenesisQC(), LastCommittedQC: hotstuff.GenesisQC(), HighestTimeoutView: top})
	}); err != nil {
		t.Fatal(err)
	}
	m.svc.SetBlockProducer(chainCommitter{bc})
	m.svc.SetCommitQCSource(s.RequestTipCommitQCs, s.CatchUpToCommitted, fetchForCommittedHead(s))
	bc.SetUnwoundHook(m.svc.NotifyBlocksUnwound)
	bc.SetExecuteGate(m.svc.MayExecuteBlock)
	m.svc.SetBlockFetcher(s)
	m.e = hs.Engine()
	if err := m.svc.Start(); err != nil {
		t.Fatal(err)
	}
	s.SetBlockImportNotifier(m.svc)
	bc.SetExecutedHook(m.svc.NotifyBlockExecuted)
	t.Cleanup(m.stop)
	return m
}

func (m *ocMember) stop() {
	if !m.stopped {
		m.stopped = true
		m.svc.Stop()
		m.bc.Close()
		m.db.Close()
	}
}

func (m *ocMember) decide(view uint64, h types.Hash) {
	m.t.Helper()
	m.deliver(hotstuff.MsgDecide, &hotstuff.Decide{View: view, BlockHash: h, CommitQC: *m.c.CommitQC(view, h)})
}

// carried is what a commit moves.
type carried struct {
	heads
	latest types.Hash
	rows   [2]types.Hash // at the two highest heights of the chain
}

func (m *ocMember) carried() (c carried) {
	m.t.Helper()
	c.heads, c.latest = m.heads(), m.bc.CurrentBlock().Hash()
	if err := m.db.View(context.Background(), func(tx kv.Tx) (err error) {
		for i := range c.rows {
			if c.rows[i], err = rawdb.ReadCanonicalHash(tx, uint64(ocTop-1+i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		m.t.Fatal(err)
	}
	return c
}

// halted: the halt file has its text too, which is written just after the file is there.
func (m *ocMember) halted() bool {
	info, err := os.Stat(hotstuff.SafetyHaltFilePath(m.dir))
	return m.svc.SafetyHalted() && err == nil && info.Size() > 0
}

// record is the consensus record on disk.
func (m *ocMember) record() (st *hotstuff.ConsensusState) {
	m.t.Helper()
	if err := m.db.View(context.Background(), func(tx kv.Tx) (err error) {
		st, err = hotstuff.LoadConsensusState(tx)
		return err
	}); err != nil || st == nil {
		m.t.Fatalf("record %v, %v", st, err)
	}
	return st
}

// recordIsOwn reports whether no slot of the record names a block of the other chain.
func (m *ocMember) recordIsOwn() bool {
	st := m.record()
	for _, qc := range []*hotstuff.QuorumCertificate{&st.LockedQC, &st.LastCommittedQC, st.UndecidedCommit, st.EntryQC} {
		if qc != nil && m.ch.other(qc.BlockHash) {
			return false
		}
	}
	return true
}

func (m *ocMember) wantOwn(when string, lockToo bool) {
	m.t.Helper()
	if c := m.e.LastCommittedQC(); m.ch.other(c.BlockHash) {
		m.t.Fatalf("%s: the last commit is the other chain's, view %d", when, c.View)
	}
	if l := m.e.LockedQC(); lockToo && m.ch.other(l.BlockHash) {
		m.t.Fatalf("%s: the lock is the other chain's, view %d", when, l.View)
	}
	waitUntil(m.t, when+": the record names the own chain only", m.recordIsOwn)
}

func (m *ocMember) noVote(when string) {
	m.t.Helper()
	select {
	case h := <-m.net.votes:
		m.t.Fatalf("%s: a vote for %x", when, h)
	default:
	}
}

type ocState struct {
	name string
	// marker is the height of the committed head. The commit of the last block is known.
	marker int
	// header: that of the last block is here.
	header bool
	// executed: s3 was executed before.
	executed bool
}

// ocStart brings a member into the state, with the last block's commit at view.
func (c *ocChain) ocStart(t *testing.T, st ocState, view uint64, hold ...types.Hash) *ocMember {
	t.Helper()
	n, own := st.marker, c.at(ocTop)
	if n < ocTop {
		hold = append(hold, own)
	}
	m := c.start(t, c.Dir(t, n, n-2, n), t.TempDir(), hold...)
	if n < ocTop {
		m.decide(uint64(ocTop-1), c.at(ocTop-1))
	}
	if st.executed {
		if _, err := m.bc.InsertChain([]block.IBlock{c.s3}); err != nil {
			t.Fatal(err)
		}
	}
	if n < ocTop && st.header {
		if err := m.db.Update(context.Background(), func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, c.Blocks[ocTop-1].Header().(*block.Header))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	m.decide(view, own)
	waitUntil(t, "the commit is known", func() bool { return m.e.LastCommittedQC().BlockHash == own })
	time.Sleep(300 * time.Millisecond)
	return m
}

var (
	ocStates = []ocState{
		{"the last block is committed", ocTop, true, false},
		{"the last block is not executed", ocTop - 1, true, false},
		{"the other block was executed first", ocTop - 1, true, true},
	}
	// The commit of the last block has no place.
	ocStatesNoPlace = []ocState{
		{"the header of the last block is missing", ocTop - 1, false, false},
		{"the other block was executed first, no header", ocTop - 1, false, true},
	}
)

// inHeader is a commit certificate in the header of the next block.
func (c *ocChain) inHeader(m *ocMember, view uint64, b *block.Block) {
	qc, err := hotstuff.EncodeQC(c.CommitQC(view, b.Hash()))
	if err != nil {
		m.t.Fatal(err)
	}
	extra := append(append(append([]byte("N42H"), make([]byte, 8)...), qc...), make([]byte, 96)...)
	m.svc.NotifyBlockExecuted(types.Hash{9}, types.Hash{}, b.Hash(), b.Number64().Uint64()+1, extra)
}

// olderCommit brings a commit below the highest one. The certificate alone has the block
// fetched and executed, the next header carries it out.
func (c *ocChain) olderCommit(m *ocMember, view uint64, b *block.Block) {
	m.t.Helper()
	m.decide(view, b.Hash())
	waitUntil(m.t, "the older one is executed", func() bool { return m.heads().appliedHash == b.Hash() })
	c.inHeader(m, view, b)
}

// peerCert is a commit certificate that a peer sent on request.
func (c *ocChain) peerCert(m *ocMember, view uint64, h types.Hash) {
	m.t.Helper()
	if err := m.e.TakeCommitQC(c.CommitQC(view, h), "peer"); err != nil {
		m.t.Fatal(err)
	}
}

// A verified commit beside a commit that is known here moves nothing of what a commit
// moves, whichever road brings it. Once the headers show the two chains the member halts,
// and after each start, with the halt file and without it, the other chain's certificate is
// neither lock nor last commit.
func TestCommitOfAnotherChainMovesNothing(t *testing.T) {
	c := newOCChain(t)
	for _, road := range []struct {
		name string
		own  uint64 // the view of the last block's commit
		take func(m *ocMember, b *block.Block)
		late bool // the other block is served later
		// voteStore: with a vote store of its own.
		voteStore bool
	}{
		{"decide", 13, func(m *ocMember, b *block.Block) { m.decide(20, b.Hash()) }, false, false},
		{"decide, the header late", 13, func(m *ocMember, b *block.Block) { m.decide(20, b.Hash()) }, true, false},
		{"decide, the header late, own vote store", 13, func(m *ocMember, b *block.Block) { m.decide(20, b.Hash()) }, true, true},
		{"a certificate from a peer", 13, func(m *ocMember, b *block.Block) { c.peerCert(m, 20, b.Hash()) }, false, false},
		{"an older commit", 25, func(m *ocMember, b *block.Block) { m.decide(20, b.Hash()) }, false, false},
		{"in a header", 13, func(m *ocMember, b *block.Block) { c.inHeader(m, 20, b) }, false, false},
		{"only its hash", 13, func(m *ocMember, b *block.Block) { m.sync.CatchUpToHash(b.Hash()) }, false, false},
	} {
		c := c.withVoteStore(road.voteStore)
		for _, st := range ocStates {
			targets := map[string]*block.Block{"beside the last block": c.s3}
			if st.marker == ocTop {
				targets["beside the one before"] = c.s2
			}
			if !st.executed {
				targets["above, leaves below"] = c.s4
			}
			for what, b := range targets {
				t.Run(road.name+"/"+st.name+"/"+what, func(t *testing.T) {
					t.Parallel()
					var hold []types.Hash
					if road.late {
						hold = append(hold, b.Hash())
					}
					m := c.ocStart(t, st, road.own, hold...)
					before := m.carried()
					same := func(when string, got carried) {
						t.Helper()
						if got != before {
							t.Fatalf("%s: moved %+v, before %+v", when, got, before)
						}
					}
					road.take(m, b)
					if road.late {
						time.Sleep(time.Second)
						m.peer.hold(b.Hash(), false)
					}
					// In a header the certificate is seen once its block is executed, and without
					// one nothing is known of the block.
					if road.name != "only its hash" && (road.name != "in a header" || st.executed) {
						waitUntil(t, "the halt", m.halted)
						// Adopted while its header was missing, the lock stays.
						m.wantOwn("halted", st.executed)
					}
					time.Sleep(1500 * time.Millisecond)
					same("after", m.carried())
					m.noVote("after")
					halted := m.svc.SafetyHalted()
					m.stop()
					for _, file := range []bool{true, true, false, false} {
						if !file {
							_ = os.Remove(hotstuff.SafetyHaltFilePath(m.dir))
						}
						r := c.start(t, m.datadir, m.dir, c.at(ocTop))
						if halted && !r.svc.SafetyHalted() {
							t.Fatalf("with the file %v: not halted after a start", file)
						}
						time.Sleep(500 * time.Millisecond)
						if halted {
							r.wantOwn("restarted", true)
						}
						same("after a start", r.carried())
						r.stop()
					}
				})
			}
		}
	}
}

// haltNames waits for the halt and checks that its file names carried, the committed and
// the applied head, the other block, and before, the committed head before that, if this
// process moved it.
func (m *ocMember) haltNames(carried, other, before types.Hash) {
	m.t.Helper()
	names := []string{"carried out here, committed head: " + carried.Hex(), "applied head: ", other.Hex()}
	if before != (types.Hash{}) {
		names = append(names, "committed head before that: "+before.Hex())
	}
	waitUntil(m.t, "the halt, with both blocks in the file", func() bool {
		text, _ := os.ReadFile(hotstuff.SafetyHaltFilePath(m.dir))
		return m.svc.SafetyHalted() && !slices.ContainsFunc(names, func(n string) bool { return !strings.Contains(string(text), n) })
	})
}

// restart stops the member and starts it on the same directory.
func (m *ocMember) restart(hold ...types.Hash) *ocMember {
	m.t.Helper()
	m.stop()
	return m.ch.start(m.t, m.datadir, m.dir, hold...)
}

// The commit of the last block has no place, as its header is missing, and one of an earlier
// view comes that stands on the committed head: it is carried out. The first one is kept and asked for, also after a start. When its header comes and shows
// another chain the member halts, and the file says what was carried out here. That is not
// taken back, and the record names no certificate of the first one after that.
func TestCommitGoesOnWhileAnotherHasNoPlace(t *testing.T) {
	chain := newOCChain(t)
	chain.lastOther = true
	const own = 25 // the view of the last block's commit
	for _, v := range []struct {
		name               string
		restart, voteStore bool
	}{
		{"the older commit", false, false},
		{"the older commit, starts before the header", true, false},
		{"the older commit, starts before the header, own vote store", true, true},
	} {
		c := chain.withVoteStore(v.voteStore)
		for _, st := range ocStatesNoPlace {
			for what, b := range map[string]*block.Block{"beside it": c.s3, "above, leaves below": c.s4} {
				if st.executed && b == c.s4 {
					continue
				}
				t.Run(v.name+"/"+st.name+"/"+what, func(t *testing.T) {
					t.Parallel()
					view, own := uint64(own), c.at(ocTop)
					m := c.ocStart(t, st, view, own)
					from := m.carried().committedHash
					if v.restart {
						from = types.Hash{}
					}
					c.olderCommit(m, 20, b)
					out := func() bool { got := m.carried(); return got.committedHash == b.Hash() && got.latest == b.Hash() }
					waitUntil(t, "the commit is carried out", out)
					if v.restart {
						m = m.restart(own).restart(own)
					}
					asked := m.peer.requests(own)
					waitUntil(t, "the header is asked for", func() bool { return m.peer.requests(own) > asked+1 })
					m.noVote("without the header")
					before := m.carried()
					if m.svc.SafetyHalted() || !out() {
						t.Fatalf("halted %v, carried out %+v", m.svc.SafetyHalted(), before)
					}
					m.peer.hold(own, false)
					m.haltNames(b.Hash(), own, from)
					m.wantOwn("halted", false)
					m.noVote("halted")
					for _, file := range []bool{true, true, false, false} {
						m.stop()
						if !file {
							_ = os.Remove(hotstuff.SafetyHaltFilePath(m.dir))
						}
						if m = m.restart(own); !m.svc.SafetyHalted() {
							t.Fatalf("with the file %v: halted %v", file, m.svc.SafetyHalted())
						}
						time.Sleep(500 * time.Millisecond)
						m.wantOwn("restarted", true)
						if got := m.carried(); got != before {
							t.Fatalf("moved %+v, before %+v", got, before)
						}
					}
				})
			}
		}
	}
}

// The commit of the last block has no header here, and one of a later view comes that is
// beside it. The later one is not carried out and no vote leaves. Once its headers lead down
// to the committed head without the first commit these are two chains: the member halts,
// though the header of the first one never came. A start before that goes on waiting, and
// after it no vote leaves either, with the halt file and without it.
func TestLaterCommitBesideOneWithoutAHeader(t *testing.T) {
	chain := newOCChain(t)
	chain.lastOther = true
	for _, v := range []struct {
		name                     string
		peer, restart, voteStore bool
	}{
		{"a decide", false, false, false},
		{"from a peer", true, false, false},
		{"starts before the headers", false, true, false},
		{"starts before the headers, own vote store", false, true, true},
	} {
		c := chain.withVoteStore(v.voteStore)
		for _, st := range ocStatesNoPlace {
			for what, b := range map[string]*block.Block{"beside it": c.s3, "above, leaves below": c.s4} {
				if st.executed && (b == c.s4 || v.restart) {
					continue // its headers are here at once
				}
				t.Run(v.name+"/"+st.name+"/"+what, func(t *testing.T) {
					t.Parallel()
					own, later := c.at(ocTop), b.Hash()
					m := c.ocStart(t, st, 13, own, later)
					before := m.carried()
					quiet := func(when string) {
						t.Helper()
						m.deliver(hotstuff.MsgProposal, c.ProposeBlock(30, c.s4))
						time.Sleep(time.Second)
						m.noVote(when)
						if got := m.carried(); got.committedHash != before.committedHash || got.latest != before.latest || got.rows != before.rows {
							t.Fatalf("%s: moved %+v, before %+v", when, got, before)
						}
					}
					if v.peer {
						c.peerCert(m, 20, later)
					} else {
						m.decide(20, later)
					}
					if !st.executed {
						for i := range 3 {
							if i > 0 && !v.restart {
								break
							} else if i > 0 {
								m = m.restart(own, later)
							}
							asked := m.peer.requests(later)
							waitUntil(t, "the later one is asked for", func() bool { return m.peer.requests(later) > asked })
							quiet("without the headers")
							if m.svc.SafetyHalted() {
								t.Fatal("halted without the headers")
							}
						}
						m.peer.hold(later, false)
					}
					waitUntil(t, "the halt, with both blocks in the file", func() bool {
						text, _ := os.ReadFile(hotstuff.SafetyHaltFilePath(m.dir))
						return m.svc.SafetyHalted() && strings.Contains(string(text), own.Hex()) && strings.Contains(string(text), later.Hex())
					})
					quiet("halted")
					for _, file := range []bool{true, false, false} {
						m.stop()
						if !file {
							_ = os.Remove(hotstuff.SafetyHaltFilePath(m.dir))
						}
						if m = m.restart(own); !m.svc.SafetyHalted() {
							t.Fatalf("with the file %v: not halted", file)
						}
						quiet("started again")
					}
				})
			}
		}
	}
}

// The highest known commit has no header and an older one was carried out. No vote leaves
// for a block on the older one, before and after two starts, whichever way the highest one
// came. When its header comes the member halts, or, if it stands on the older one, votes on.
func TestHighestCommitHoldsVotesOverStarts(t *testing.T) {
	chain := newLaterOCChain(t)
	last := chain.at(ocTop)
	for _, way := range []string{"decide", "from a peer"} {
		for _, voteStore := range []bool{false, true} {
			for _, fits := range []bool{false, true} {
				c := chain.withVoteStore(voteStore)
				t.Run(fmt.Sprintf("%s/own vote store %v/on one chain %v", way, voteStore, fits), func(t *testing.T) {
					t.Parallel()
					older, next := c.s3, c.s4 // beside the last block
					n := ocTop - 1
					if fits {
						older, next = c.Blocks[ocTop-2], c.Next
						n = ocTop - 2
					}
					m := c.start(t, c.Dir(t, n, n), t.TempDir(), last)
					if way == "decide" {
						m.decide(ocTop+1, last)
					} else {
						c.peerCert(m, ocTop+1, last)
					}
					c.olderCommit(m, ocTop, older)
					waitUntil(t, "the older one is carried out", func() bool { return m.heads().committedHash == older.Hash() })
					for i := range 3 {
						if i > 0 {
							m = m.restart(last)
						}
						waitUntil(t, "the header is asked for", func() bool { return m.peer.requests(last) > 1 })
						if !fits { // Next stands on the last block
							m.propose(next, c.ProposeBlock(ocTop+2+internal.LaterViews, next))
						}
						time.Sleep(3 * time.Second)
						m.noVote("without the header")
						if m.svc.SafetyHalted() {
							t.Fatal("halted without the header")
						}
					}
					m.peer.hold(last, false)
					served := time.Now()
					if !fits {
						m.haltNames(older.Hash(), last, types.Hash{}) // started again since
						m.noVote("halted")
						return
					}
					waitUntil(t, "the last one is executed", func() bool { return m.heads().appliedHash == last }) // the next commit carries it out
					m.propose(c.Next, c.Propose())
					select {
					case h := <-m.net.votes:
						if h != next.Hash() {
							t.Fatalf("a vote for %x", h)
						}
					case <-time.After(30 * time.Second):
						t.Fatal("no vote")
					}
					t.Logf("the vote left %v after the header was served", time.Since(served).Round(time.Millisecond))
				})
			}
		}
	}
}

// A member far behind gets on while nobody serves the newest commit's header: 1,050 blocks
// by ranges with the commits in between, and 60 single blocks by their hash, which takes a
// round of requests for each.
func TestFarBehindWithoutTheNewestHeader(t *testing.T) {
	const top = 1060
	c := internal.NewMemberChain(t, top)
	byHash := map[types.Hash]*block.Block{}
	for _, b := range c.Blocks {
		byHash[b.Hash()] = b
	}
	for _, byRange := range []bool{true, false} {
		t.Run(fmt.Sprintf("by range %v", byRange), func(t *testing.T) {
			t.Parallel()
			behind, step := 1050, 105
			if !byRange {
				behind, step = 60, 10
			}
			oc := &ocChain{MemberChain: c, byHash: byHash, floor: top + 1}
			newest := c.Blocks[top-1].Hash()
			m := oc.start(t, c.Dir(t, top-behind, top-behind), t.TempDir(), newest)
			m.decide(top+1, newest)
			began := time.Now()
			reach := func(n uint64) {
				t.Helper()
				for end := time.Now().Add(4 * time.Minute); m.heads().committed < n; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("stands still at %+v, want %d", m.heads(), n)
					}
				}
			}
			for n := top - behind + step; n < top; n += step {
				if byRange {
					var blocks []block.IBlock
					for _, b := range c.Blocks[n-step : n] {
						blocks = append(blocks, b)
					}
					if _, err := m.bc.InsertChain(blocks); err != nil {
						t.Fatal(err)
					}
				}
				m.decide(uint64(n), c.Blocks[n-1].Hash())
				if byRange {
					reach(uint64(n - 1)) // by the certificate in the last header
				}
			}
			reach(uint64(top - behind + step*((behind-1)/step) - 1))
			t.Logf("%d blocks in %v", behind, time.Since(began).Round(time.Second))
			waitUntil(t, "the newest header is asked for again", func() bool { return m.peer.requests(newest) > 1 })
			if m.svc.SafetyHalted() {
				t.Fatal("halted")
			}
			m.noVote("without the newest header")
		})
	}
}

// Commits of one chain are carried out as before: two heights at once, before or after the
// commit below them, and also when an earlier one has no header at first.
func TestCommitsOfOneChainAreCarriedOut(t *testing.T) {
	c := newOCChain(t)
	last := c.at(ocTop)
	done := func(m *ocMember, h types.Hash) func() bool {
		return func() bool {
			got := m.heads()
			return got.committedHash == h && m.e.LastCommittedQC().BlockHash == h && m.bc.CurrentBlock().Hash() == h
		}
	}
	for name, f := range map[string]func(t *testing.T) *ocMember{
		"a jump of two heights": func(t *testing.T) *ocMember {
			m := c.start(t, c.Dir(t, ocTop, ocTop-2), t.TempDir())
			m.decide(20, last)
			return m
		},
		"a jump to blocks that are not here": func(t *testing.T) *ocMember {
			m := c.start(t, c.Dir(t, ocTop-3, ocTop-3), t.TempDir())
			m.decide(20, last)
			return m
		},
		"far behind, with a commit in between": func(t *testing.T) *ocMember {
			m := c.start(t, c.Dir(t, 3, 3), t.TempDir())
			m.decide(8, c.at(7))
			m.decide(20, last)
			return m
		},
		"the older commit comes later": func(t *testing.T) *ocMember {
			m := c.start(t, c.Dir(t, ocTop-3, ocTop-3), t.TempDir())
			m.decide(20, last)
			m.decide(12, c.at(ocTop-1))
			return m
		},
		// The marker and the rows wait for the header, and catch up without a restart.
		"an earlier one without its header": func(t *testing.T) *ocMember {
			held := c.at(ocTop - 1)
			m := c.start(t, c.Dir(t, ocTop-2, ocTop-2), t.TempDir(), held)
			m.decide(12, held)
			m.decide(20, last)
			waitUntil(t, "the header is asked for", func() bool { return m.peer.requests(held) > 1 })
			if got := m.heads(); got.committed != ocTop-2 {
				t.Fatalf("committed %d", got.committed)
			}
			m.peer.hold(held, false)
			return m
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := f(t)
			for end := time.Now().Add(90 * time.Second); !done(m, last)(); time.Sleep(50 * time.Millisecond) {
				if time.Now().After(end) { // no ranges are served here: one block in each round
					t.Fatalf("the last block is not committed: %+v", m.carried())
				}
			}
			if m.svc.SafetyHalted() {
				t.Fatal("halted")
			}
			m.stop()
			r := c.start(t, m.datadir, m.dir)
			if waitUntil(t, "the same after a start", done(r, last)); r.svc.SafetyHalted() {
				t.Fatal("halted after a start")
			}
		})
	}
}

// A stop between the halt file and the record: the next start puts the record right before
// anything is taken up, also when the file is gone.
func TestStartPutsTheRecordRight(t *testing.T) {
	chain := newOCChain(t)
	for _, v := range []struct{ file, voteStore bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		c, file := chain.withVoteStore(v.voteStore), v.file
		for _, st := range ocStates[:2] {
			for _, slot := range []string{"undecided", "entry", "lock"} {
				if slot == "undecided" && st.marker != ocTop {
					continue // the slot keeps the commit that was known first
				}
				t.Run(fmt.Sprintf("%s/%s, file %v, own vote store %v", st.name, slot, file, v.voteStore), func(t *testing.T) {
					t.Parallel()
					m := c.ocStart(t, st, 13)
					before := m.carried()
					m.decide(20, c.s3.Hash())
					waitUntil(t, "the halt", m.halted)
					m.stop()
					// As a stop right after the file leaves it.
					_, db, _ := c.OpenDir(t, m.datadir)
					if err := db.Update(context.Background(), func(tx kv.RwTx) error {
						if !file { // with the file its links are enough
							rawdb.WriteHeader(tx, c.s3.Header().(*block.Header))
						}
						rec, err := hotstuff.LoadConsensusState(tx)
						if err != nil {
							return err
						}
						switch qc := c.CommitQC(20, c.s3.Hash()); slot {
						case "undecided":
							rec.UndecidedCommit = qc
						case "entry":
							rec.EntryQC = qc
						case "lock":
							rec.LockedQC = *qc
						}
						return hotstuff.SaveConsensusState(tx, rec)
					}); err != nil {
						t.Fatal(err)
					}
					db.Close()
					if !file {
						if err := os.Remove(hotstuff.SafetyHaltFilePath(m.dir)); err != nil {
							t.Fatal(err)
						}
					}
					for range 2 {
						r := c.start(t, m.datadir, m.dir, c.at(ocTop))
						if !r.halted() {
							t.Fatal("not halted")
						}
						if l := r.record().LockedQC; slot == "lock" && l.BlockHash != c.s3.Hash() {
							t.Fatalf("the lock was lowered to view %d", l.View)
						} else if slot != "lock" {
							r.wantOwn("restarted", true)
						}
						if got := r.carried(); got != before {
							t.Fatalf("moved %+v, before %+v", got, before)
						}
						r.stop()
					}
					if slot == "lock" {
						return // it still names the other chain
					}
					// The record is clean, the evidence stays: without the file the member halts again.
					if err := os.Remove(hotstuff.SafetyHaltFilePath(m.dir)); err != nil {
						t.Fatal(err)
					}
					if r := c.start(t, m.datadir, m.dir, c.at(ocTop)); !r.halted() {
						t.Fatal("not halted without the file")
					}
				})
			}
		}
	}
}

// The member stopped between the halt file and the record, the file was taken away before
// any start, and nobody serves the other chain's block: nothing here shows that it is on
// another chain. The member asks for the header, votes for no block of either chain, moves
// nothing, and halts when the header comes. A certificate of a later view that raises its
// lock changes nothing of that; a member without that commit votes then.
func TestNoVoteWhileTheOtherHeaderIsMissing(t *testing.T) {
	const view = ocTop + 2 + internal.LaterViews // the view of the other commit has no other certificate
	chain := newLaterOCChain(t)
	next := chain.Next.Hash()
	prepared := &hotstuff.PrepareQCMsg{View: view, BlockHash: next, QC: chain.PrepareQC(view, next)}
	for _, voteStore := range []bool{false, true} {
		for name, b := range map[string]*block.Block{"on the own chain": chain.Next, "on the other chain": chain.s4} {
			c := chain.withVoteStore(voteStore)
			t.Run(fmt.Sprintf("a proposal %s, own vote store %v", name, voteStore), func(t *testing.T) {
				t.Parallel()
				other := c.s3.Hash()
				control := c.ocStart(t, ocStates[0], ocTop)
				control.decide(ocTop+1, c.at(ocTop))
				control.propose(c.Next, c.Propose())
				for _, round := range []string{"vote", "commit vote"} {
					select {
					case h := <-control.net.votes:
						if h != next {
							t.Fatalf("a %s for %x", round, h)
						}
					case <-time.After(30 * time.Second):
						t.Fatalf("no %s of a member without the other commit", round)
					}
					control.deliver(hotstuff.MsgPrepareQC, prepared)
				}
				m := c.ocStart(t, ocStates[0], ocTop, other)
				before := m.carried()
				m.decide(ocTop+1, other)
				for range 3 {
					waitUntil(t, "the header is asked for", func() bool { return m.peer.requests(other) > 1 })
					m.propose(b, c.ProposeBlock(view, b))
					time.Sleep(3 * time.Second)
					m.noVote("without the header")
					if got := m.carried(); got.committedHash != before.committedHash || got.rows != before.rows || got.latest != before.latest || m.svc.SafetyHalted() {
						t.Fatalf("halted %v, moved %+v, before %+v", m.svc.SafetyHalted(), got, before)
					}
					m.stop()
					m = c.start(t, m.datadir, m.dir, other)
				}
				m.propose(c.Next, c.Propose())
				m.deliver(hotstuff.MsgPrepareQC, prepared)
				waitUntil(t, "the lock is raised", func() bool { return m.e.LockedQC().View == view })
				time.Sleep(3 * time.Second)
				m.noVote("with a higher lock on the own chain")
				m.peer.hold(other, false)
				waitUntil(t, "the halt", m.halted)
				m.noVote("halted")
				m.wantOwn("halted", false)
			})
		}
	}
}

// A block of an older commit is fetched and its import finds no parent: its header goes to
// the rule all the same, the parent is asked for, and no vote leaves after the two chains
// are found. Without that commit the same proposal gets the vote.
func TestNoVoteAfterABlockWithoutParent(t *testing.T) {
	c := newOCChain(t)
	for _, other := range []bool{false, true} {
		t.Run(map[bool]string{false: "one chain", true: "two chains"}[other], func(t *testing.T) {
			t.Parallel()
			m := c.start(t, c.Dir(t, ocTop, ocTop-2), t.TempDir())
			m.decide(13, c.at(ocTop))
			waitUntil(t, "the last block is committed", func() bool { return m.carried().latest == c.at(ocTop) })
			before := m.carried()
			if other {
				m.decide(12, c.s4.Hash())
				waitUntil(t, "the halt", m.halted)
			}
			m.deliver(hotstuff.MsgProposal, c.Propose())
			if other {
				time.Sleep(3 * time.Second)
				m.noVote("after the proposal")
				// The proposed block stands on the own chain and may be executed.
				got := m.carried()
				if got.applied, got.appliedHash = before.applied, before.appliedHash; got != before {
					t.Fatalf("moved %+v, before %+v", got, before)
				}
				return
			}
			select {
			case h := <-m.net.votes:
				if h != c.Next.Hash() {
					t.Fatalf("a vote for %x", h)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("no vote")
			}
		})
	}
}
