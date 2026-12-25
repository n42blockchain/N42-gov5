// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/holiman/uint256"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// ffProducer places a commit by the stored headers, as the chain does.
type ffProducer struct{ db kv.RwDB }

func (ffProducer) TriggerBlockProduction(types.Hash) {}

func (p ffProducer) place(tx kv.Tx, h types.Hash) (known, on bool, num uint64, err error) {
	n := rawdb.ReadHeaderNumber(tx, h)
	if n == nil {
		return false, false, 0, nil
	}
	marker := rawdb.ReadHotStuffCommittedHead(tx)
	if marker == (types.Hash{}) { // no floor
		own, err := rawdb.ReadCanonicalHash(tx, *n)
		return true, own == h, *n, err
	}
	markerNum := *rawdb.ReadHeaderNumber(tx, marker)
	high, highNum, low, lowNum := h, *n, marker, markerNum
	if *n <= markerNum {
		high, highNum, low, lowNum = marker, markerNum, h, *n
	}
	for ; highNum > lowNum; highNum-- {
		hdr := rawdb.ReadHeader(tx, high, highNum)
		if hdr == nil {
			return true, false, *n, &consensus.MissingLinkError{Hash: high}
		}
		high = hdr.ParentHash
	}
	if high != low {
		return true, false, *n, &consensus.ConflictingCommitError{Target: h, TargetNumber: *n, Height: lowNum, Committed: high, Incoming: h,
			CommittedHead: marker, CommittedHeadNumber: markerNum}
	}
	return true, *n <= markerNum, *n, nil
}

func (p ffProducer) CommitLineage(h types.Hash) (on bool, err error) {
	_ = p.db.View(context.Background(), func(tx kv.Tx) error { _, on, _, err = p.place(tx, h); return nil })
	return on, err
}

func (p ffProducer) CommitToCanonical(h types.Hash) error {
	return p.db.Update(context.Background(), func(tx kv.RwTx) error {
		known, on, num, err := p.place(tx, h)
		if err != nil || on {
			return err
		}
		if !known {
			return errors.New("the block is not here")
		}
		rawdb.WriteHeadBlockHash(tx, h)
		// As the chain does: every block from the marker up becomes canonical.
		marker := rawdb.ReadHeaderNumber(tx, rawdb.ReadHotStuffCommittedHead(tx))
		if marker == nil { // damaged: only h
			below := num - 1
			marker = &below
		}
		for at := h; num > *marker; num-- {
			if err := rawdb.WriteCanonicalHash(tx, at, num); err != nil {
				return err
			}
			at = rawdb.ReadHeader(tx, at, num).ParentHash
		}
		return rawdb.WriteHotStuffCommittedHead(tx, h)
	})
}

// ffNet keeps the types of the messages this member sends.
type ffNet struct {
	P2PPublisher
	mu   sync.Mutex
	sent []ConsensusMsgType
}

func (n *ffNet) PublishToTopic(_ context.Context, _ string, data []byte, _ ...pubsub.PubOpt) error {
	if wire, err := snappy.Decode(nil, data); err == nil {
		if msg, err := DecodeConsensusMsg(wire); err == nil {
			n.mu.Lock()
			n.sent = append(n.sent, msg.Type)
			n.mu.Unlock()
		}
	}
	return nil
}

func (n *ffNet) has(types ...ConsensusMsgType) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, t := range types {
		if !slices.Contains(n.sent, t) {
			return false
		}
	}
	return true
}

func (n *ffNet) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.sent)
}

// ffMember is a member on disk that starts, stops and starts again. Blocks 1..4 of its
// chain are committed (views 18..21), 5..8 come later (views 27..30). k is a block at
// height 3 beside it, k1 its child.
type ffMember struct {
	t        *testing.T
	setup    *testSetup
	db       kv.RwDB
	votes    string
	haltDir  string
	separate bool
	started  bool
	floor    uint64               // the operator's, at the first start
	prepare  func(*Service)       // before a start
	flags    func(*Service) error // of the next starts
	s        *Service
	e        *ConsensusEngine
	net      *ffNet
	fetched  chan types.Hash
	answers  []TipCommitQC

	chain   []*block.Header
	commits []QuorumCertificate
	k, k1   *block.Header
	kQC     QuorumCertificate
}

func ffHeader(t *testing.T, num uint64, parent types.Hash, view ViewNumber, qc *QuorumCertificate) *block.Header {
	t.Helper()
	if qc == nil {
		g := GenesisQC()
		qc = &g
	}
	extra, err := BuildHeaderExtra(view, qc)
	if err != nil {
		t.Fatal(err)
	}
	return &block.Header{Number: uint256.NewInt(num), ParentHash: parent, Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0), Extra: extra}
}

func newFFMember(t *testing.T, separate bool, kView ViewNumber) *ffMember {
	dir := t.TempDir()
	m := &ffMember{t: t, setup: newTestSetup(t, 4), db: memdb.NewTestDB(t), votes: filepath.Join(dir, "hotstuff-votes"), haltDir: dir, separate: separate}
	parent := csHeader(t, m.db, 0, types.Hash{}, 0, nil)
	m.chain, m.commits = []*block.Header{nil}, []QuorumCertificate{{}}
	var last *QuorumCertificate
	for i := uint64(1); i <= 8; i++ {
		view := ViewNumber(17 + i)
		if i > 4 {
			view = ViewNumber(22 + i)
		}
		h := ffHeader(t, i, parent, view, last)
		qc := p1CommitQC(t, m.setup, csStartIdentity, view, h.Hash())
		m.chain, m.commits = append(m.chain, h), append(m.commits, qc)
		parent, last = h.Hash(), &qc
		if i <= 4 {
			m.store(h)
			m.update(func(tx kv.RwTx) error {
				rawdb.WriteHeadBlockHash(tx, h.Hash())
				if err := rawdb.WriteCanonicalHash(tx, h.Hash(), i); err != nil {
					return err
				}
				return rawdb.WriteHotStuffCommittedHead(tx, h.Hash())
			})
		}
	}
	m.k = ffHeader(t, 3, m.chain[2].Hash(), kView, nil)
	m.kQC = p1CommitQC(t, m.setup, csStartIdentity, kView, m.k.Hash())
	m.k1 = ffHeader(t, 4, m.k.Hash(), 27, &m.kQC)
	return m
}

func (m *ffMember) update(f func(tx kv.RwTx) error) {
	m.t.Helper()
	if err := m.db.Update(context.Background(), f); err != nil {
		m.t.Fatal(err)
	}
}

func (m *ffMember) store(h *block.Header) {
	m.t.Helper()
	m.update(func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, h)
		return rawdb.WriteQMDBApplied(tx, h.Number.Uint64(), h.Hash())
	})
}

func (m *ffMember) record(view ViewNumber, lock QuorumCertificate) {
	m.t.Helper()
	m.update(func(tx kv.RwTx) error {
		return SaveConsensusState(tx, &ConsensusState{View: view, LockedQC: lock, LastCommittedQC: m.commits[4], HighestTimeoutView: 1})
	})
}

func (m *ffMember) start() {
	m.t.Helper()
	if err := m.tryStart(); err != nil {
		m.t.Fatalf("Start: %v", err)
	}
}

func (m *ffMember) tryStart() error {
	m.t.Helper()
	h := p1StartHotStuff(m.t, m.setup, false)
	h.SetDataDir(m.haltDir)
	h.SetCommittedChain(NewDBCommittedChain(context.Background(), m.db))
	p0, _ := hsTMocknetPair(m.t)
	m.net = &ffNet{P2PPublisher: p0}
	m.s, m.e = NewService(h, m.net, m.db, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc"), h.Engine()
	if err := h.EnableH2V4(csStartIdentity); err != nil {
		m.t.Fatal(err)
	}
	m.s.SetH2V4Identity(csStartIdentity)
	if err := m.s.ConfigureVoteStore(m.votes, p1StartGenesis, m.separate); err != nil {
		m.t.Fatal(err)
	}
	m.fetched = make(chan types.Hash, 256)
	fetched, answers := m.fetched, m.answers
	m.s.SetBlockProducer(ffProducer{m.db})
	m.s.SetCommitQCSource(func(context.Context) []TipCommitQC { return answers }, nil, func(h types.Hash) {
		select {
		case fetched <- h:
		default:
		}
	})
	if !m.started {
		m.started = true
		if err := m.s.SetOperatorVoteFloor(m.floor); err != nil {
			m.t.Fatal(err)
		}
	}
	if m.prepare != nil {
		m.prepare(m.s)
	}
	if m.flags != nil {
		if err := m.flags(m.s); err != nil {
			m.t.Fatal(err)
		}
	}
	return m.s.Start()
}

// stop ends the service; with crash its last record is not written.
func (m *ffMember) stop(crash bool) {
	if !crash {
		m.s.Stop()
		return
	}
	m.s.cancel()
	m.s.wg.Wait()
	m.s.closeVoteStore()
}

func (m *ffMember) wait(what string, ok func() bool) {
	m.t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			m.t.Fatalf("not reached: %s; sent %v", what, m.net.sent)
		}
	}
}

func (m *ffMember) deliver(typ ConsensusMsgType, msg any) {
	m.t.Helper()
	if err := p1Deliver(m.e, typ, msg); err != nil {
		m.t.Fatalf("message %v: %v", typ, err)
	}
}

func (m *ffMember) decide(view ViewNumber, h types.Hash, qc QuorumCertificate) {
	m.t.Helper()
	m.deliver(MsgDecide, &Decide{View: view, BlockHash: h, CommitQC: qc})
}

// later commits block 5, which is here.
func (m *ffMember) later() {
	m.t.Helper()
	h := m.chain[5].Hash()
	m.store(m.chain[5])
	m.s.NotifyBlockImported(h, types.Hash{})
	m.decide(27, h, m.commits[5])
	m.wait("block 5 is committed", func() bool { on, _ := ffProducer{m.db}.CommitLineage(h); return on })
}

func (m *ffMember) asked(h types.Hash) bool {
	for {
		select {
		case got := <-m.fetched:
			if got == h {
				return true
			}
		default:
			return false
		}
	}
}

// haltFile is the halt file, after the writes of a halt were tried.
func (m *ffMember) haltFile() string {
	m.t.Helper()
	m.wait("the halt is written", func() bool { r := m.s.haltUnwritten.Load(); return r == nil || r.tried.Load() })
	body, err := os.ReadFile(SafetyHaltFilePath(m.haltDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		m.t.Fatal(err)
	}
	return string(body)
}

func (m *ffMember) adopt(view ViewNumber, h types.Hash) QuorumCertificate {
	m.t.Helper()
	qc := p1VoteQC(m.t, m.setup, csStartIdentity, view, h)
	m.e.mu.Lock()
	defer m.e.mu.Unlock()
	if _, err := m.e.adoptQC(&qc, adoptSrc{name: "timeout-highqc", carrierView: view + 1, carrierVerified: true}); err != nil {
		m.t.Fatal(err)
	}
	return qc
}

func (m *ffMember) leads(view ViewNumber) bool {
	return m.e.LeaderForView(view, m.e.CurrentValidatorSet()) == 0
}

// goOn is what the others send next: a certificate on parent, a proposal of its child and
// the certificate for that. Then the member leads a view and has a block, and the view
// after it runs out. Everything a member signs is asked of it.
func (m *ffMember) goOn(child *block.Header, stored bool) {
	m.t.Helper()
	parent, h := child.ParentHash, child.Hash()
	view := m.e.CurrentView() + 2
	for m.leads(view) {
		view++
	}
	justify := m.adopt(view-1, parent)
	_ = p1Deliver(m.e, MsgProposal, p1Proposal(m.setup, csStartIdentity, view, h, justify, int(m.e.LeaderForView(view, m.e.CurrentValidatorSet()))))
	p1Event(m.t, m.e, EventBlockHeaderKnown, h, parent)
	p1Event(m.t, m.e, EventBlockChecked, h, parent)
	if stored { // a child of k cannot be executed here
		m.store(child)
		_ = m.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h, ParentHash: parent, Executed: true})
	}
	_ = p1Deliver(m.e, MsgPrepareQC, &PrepareQCMsg{View: view, BlockHash: h, QC: p1VoteQC(m.t, m.setup, csStartIdentity, view, h)})
	for view = m.e.CurrentView() + 2; !m.leads(view); view++ {
	}
	m.adopt(view-1, parent)
	own := types.Hash{0xb1, byte(view)}
	p1NoteOwnSeal(m.e, own, view)
	_ = m.e.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: own})
	if err := timeoutNow(m.e); err != nil {
		m.t.Logf("OnTimeout: %v", err)
	}
}

// A member that found two verified commits on different chains stays halted after a
// restart: it signs nothing, for either chain, although nobody serves the header any
// more, whatever commit came later, for both forms of the vote store and also when it
// did not stop in order.
func TestFoundForkOutlivesARestart(t *testing.T) {
	defer func(d time.Duration) { commitAskInterval = d }(commitAskInterval)
	commitAskInterval = 100 * time.Millisecond
	type tc struct {
		order           string
		peer            bool // k's certificate is a peer's answer, not a Decide
		separate, crash bool
		followK         bool
	}
	var cases []tc
	for _, order := range []string{"control", "alone", "a later commit", "a later commit without its block", "lock above"} {
		for i := range 16 {
			c := tc{order, i&1 != 0, i&2 != 0, i&4 != 0, i&8 != 0}
			if c.peer && (order == "control" || order == "lock above") || c.followK && order == "control" {
				continue // with a lock above, no peer is asked for a certificate
			}
			cases = append(cases, c)
		}
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/peer=%v/separate=%v/crash=%v/followK=%v", c.order, c.peer, c.separate, c.crash, c.followK), func(t *testing.T) {
			m := newFFMember(t, c.separate, 26)
			k := m.k.Hash()
			view, lock := ViewNumber(26), m.commits[4]
			if c.order == "lock above" {
				view, lock = 28, p1VoteQC(t, m.setup, csStartIdentity, 27, m.chain[5].Hash())
				m.store(m.chain[5])
			}
			if c.peer { // a member asks for certificates when it misses its lock's block
				lock = p1VoteQC(t, m.setup, csStartIdentity, 22, types.Hash{0x22})
				m.answers = []TipCommitQC{{QC: &m.kQC, Number: 3}}
			}
			m.record(view, lock)
			m.start()
			if c.order != "control" {
				if !c.peer {
					m.decide(26, k, m.kQC)
				}
				m.wait("the header is asked for", func() bool { return m.asked(k) })
				if m.s.SafetyHalted() || m.haltFile() != "" {
					t.Fatal("halted without the header")
				}
				m.s.NotifyCommittedHeader(m.k)
				if !m.s.SafetyHalted() {
					t.Fatal("not halted")
				}
				if body := m.haltFile(); !strings.Contains(body, k.Hex()) || !strings.Contains(body, m.chain[4].Hash().Hex()) {
					t.Fatalf("halt file %q", body)
				}
			}
			first := m.haltFile()
			switch c.order {
			case "a later commit":
				m.later()
			case "a later commit without its block":
				m.decide(28, m.chain[6].Hash(), m.commits[6])
			}
			m.answers = nil
			m.stop(c.crash)
			m.start()
			defer m.stop(false)
			if halted := m.s.SafetyHalted(); halted != (c.order != "control") {
				t.Fatalf("halted %v after the start", halted)
			}
			next := m.chain[5]
			if on, _ := (ffProducer{m.db}).CommitLineage(next.Hash()); on {
				next = m.chain[6]
			}
			if c.followK {
				next = m.k1
			}
			m.goOn(next, !c.followK)
			if c.order == "control" {
				m.wait("all kinds of messages", func() bool { return m.net.has(MsgVote, MsgCommitVote, MsgProposal, MsgTimeout) })
				return
			}
			time.Sleep(300 * time.Millisecond)
			if n := m.net.count(); n != 0 {
				t.Fatalf("%d messages sent: %v", n, m.net.sent)
			}
			if m.haltFile() != first {
				t.Fatal("the evidence was overwritten")
			}
		})
	}
}

// The first write of the halt fails. The member is halted all the same, and the file is
// there after a retry, or at the latest when the service stops.
func TestFoundForkHaltIsWrittenAgain(t *testing.T) {
	defer func(d time.Duration) { haltFileRetry = d }(haltFileRetry)
	for _, retry := range []time.Duration{20 * time.Millisecond, time.Hour} {
		haltFileRetry = retry
		m := newFFMember(t, true, 26)
		m.haltDir = filepath.Join(m.haltDir, "later")
		m.record(26, m.commits[4])
		m.start()
		m.decide(26, m.k.Hash(), m.kQC)
		m.wait("the header is asked for", func() bool { return m.asked(m.k.Hash()) })
		m.s.NotifyCommittedHeader(m.k)
		if !m.s.SafetyHalted() || m.haltFile() != "" {
			t.Fatalf("halted %v, file %q", m.s.SafetyHalted(), m.haltFile())
		}
		sent := m.net.count()
		m.goOn(m.chain[5], true)
		time.Sleep(200 * time.Millisecond)
		if n := m.net.count(); n != sent {
			t.Fatalf("%d messages after the halt: %v", n-sent, m.net.sent)
		}
		if err := os.Mkdir(m.haltDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if retry < time.Hour {
			m.wait("the file", func() bool { return m.haltFile() != "" })
		}
		m.stop(false)
		if m.haltFile() == "" {
			t.Fatal("no file after the stop")
		}
		m.start()
		if !m.s.SafetyHalted() {
			t.Fatal("not halted after the start")
		}
		m.stop(false)
	}
}

// Moving the halt file away alone does not free the member: the evidence is on disk, and the
// start halts again and names the commit of the other chain. Nothing is signed.
func TestFoundForkHaltsAgainWithoutTheFile(t *testing.T) {
	m := newFFMember(t, true, 26)
	m.record(26, m.commits[4])
	m.start()
	m.decide(26, m.k.Hash(), m.kQC)
	m.wait("the header is asked for", func() bool { return m.asked(m.k.Hash()) })
	m.s.NotifyCommittedHeader(m.k)
	m.later()
	m.stop(false)
	path := SafetyHaltFilePath(m.haltDir)
	if err := os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	m.start()
	defer m.stop(false)
	if body := m.haltFile(); !m.s.SafetyHalted() || !strings.Contains(body, m.k.Hash().Hex()) {
		t.Fatalf("halted %v, file %q", m.s.SafetyHalted(), body)
	}
	m.goOn(m.chain[6], true)
	time.Sleep(300 * time.Millisecond)
	if n := m.net.count(); n != 0 {
		t.Fatalf("%d messages sent: %v", n, m.net.sent)
	}
}

// The halt rests on headers that are bound to their hash and height. Damaged data may
// raise the alarm in memory, never the halt; a header that is missing for the proof is
// fetched, and then the halt comes.
func TestFoundForkNeedsProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		commit func(m *ffMember) (types.Hash, ViewNumber)
		damage func(m *ffMember, tx kv.RwTx) error
		linked int // the block whose parent the engine knows by itself
		halted bool
		fetch  int
	}{
		{name: "two chains", commit: ffCommitK, halted: true},
		{name: "a header record of another block", commit: ffCommitA2, damage: func(m *ffMember, tx kv.RwTx) error {
			other := ffHeader(m.t, 3, types.Hash{0xEE}, 20, nil)
			other.SetHash(m.chain[3].Hash())
			rawdb.WriteHeader(tx, other)
			return nil
		}},
		{name: "the marker's block at another height", commit: ffCommitA2, linked: 4, damage: func(m *ffMember, tx kv.RwTx) error {
			h := m.chain[4].Hash()
			raw, err := tx.GetOne(modules.Headers, modules.HeaderKey(4, h))
			if err != nil {
				return err
			}
			if err := tx.Put(modules.Headers, modules.HeaderKey(5, h), slices.Clone(raw)); err != nil {
				return err
			}
			return rawdb.WriteHeaderNumber(tx, h, 5)
		}},
		{name: "a header is missing", commit: ffCommitK, linked: 4, fetch: 4, damage: func(m *ffMember, tx kv.RwTx) error {
			return tx.Delete(modules.Headers, modules.HeaderKey(4, m.chain[4].Hash()))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFFMember(t, false, 26)
			m.store(m.k)
			if tc.damage != nil {
				m.update(func(tx kv.RwTx) error { return tc.damage(m, tx) })
			}
			h := p1StartHotStuff(t, m.setup, false)
			h.SetCommittedChain(NewDBCommittedChain(context.Background(), m.db))
			e := h.Engine()
			if err := h.EnableH2V4(csStartIdentity); err != nil {
				t.Fatal(err)
			}
			halts := 0
			e.setForkHalt(func(string) { halts++ })
			block, view := tc.commit(m)
			e.mu.Lock()
			if n := tc.linked; n != 0 {
				e.importedParents[m.chain[n].Hash()] = m.chain[n].ParentHash
			}
			e.noteCommitted(&QuorumCertificate{View: view, BlockHash: block})
			e.mu.Unlock()
			var need []types.Hash
			for range 3 {
				_, need, _ = e.WaitsForCommit()
			}
			e.mu.Lock()
			forked := e.ch.forked
			e.mu.Unlock()
			if forked != block {
				t.Fatal("no alarm")
			}
			if tc.fetch != 0 {
				if halts != 0 || !slices.Contains(need, m.chain[tc.fetch].Hash()) {
					t.Fatalf("%d halts, needs %x", halts, need)
				}
				e.takeHeaderLink(m.chain[tc.fetch])
				tc.halted = true
			}
			for range 3 {
				e.WaitsForCommit()
			}
			if want := map[bool]int{true: 1}[tc.halted]; halts != want {
				t.Fatalf("%d halts, want %d", halts, want)
			}
		})
	}
}

// A commit and a later lock are proof of two chains only by headers of their own hash, and
// halt the member only if the lock is a CommitQC too. Until then the votes wait and nothing
// is written; a repaired header ends the wait.
func TestCommitBesideTheLockNeedsProof(t *testing.T) {
	for _, kind := range []string{"two commits", "a lock of the first round", "a wrong header"} {
		beside, halt := kind != "a wrong header", kind == "two commits"
		m := newFFMember(t, false, 19)
		m.store(m.k)
		commit := m.commits[2] // of block 2, below the lock on block 4
		if beside {
			commit = m.kQC
		} else {
			wrong := ffHeader(t, 3, types.Hash{0xEE}, 20, nil)
			wrong.SetHash(m.chain[3].Hash())
			m.store(wrong)
			m.update(func(tx kv.RwTx) error { return rawdb.WriteCanonicalHash(tx, types.Hash{0xEE}, 2) })
		}
		h := p1StartHotStuff(t, m.setup, false)
		h.SetCommittedChain(NewDBCommittedChain(context.Background(), m.db))
		e := h.Engine()
		if err := h.EnableH2V4(csStartIdentity); err != nil {
			t.Fatal(err)
		}
		halts := 0
		e.setForkHalt(func(string) { halts++ })
		lock := p1VoteQC(t, m.setup, csStartIdentity, 27, m.chain[4].Hash())
		if halt {
			lock = p1CommitQC(t, m.setup, csStartIdentity, 27, m.chain[4].Hash())
		}
		e.mu.Lock()
		e.roundState.UpdateLockedQC(&lock)
		e.ch.src.known.hash, e.ch.src.known.view = commit.BlockHash, commit.View
		e.mu.Unlock()
		if err := e.commitAgainstLock(); (err != nil) != halt || halts != map[bool]int{true: 1}[halt] {
			t.Fatalf("%s: %v, %d halts", kind, err, halts)
		}
		m.store(m.chain[5])
		if v := chVerdict(e, m.chain[5].Hash()); v != headWait {
			t.Fatalf("beside %v: %v, want wait", beside, v)
		}
		if !beside {
			m.store(m.chain[3])
			if waits, _, err := e.WaitsForCommit(); waits || err != nil || halts != 0 || chVerdict(e, m.chain[5].Hash()) != headAllow {
				t.Fatalf("repaired: waits %v, %v, %d halts", waits, err, halts)
			}
		}
	}
}

func ffCommitK(m *ffMember) (types.Hash, ViewNumber)  { return m.k.Hash(), 26 }
func ffCommitA2(m *ffMember) (types.Hash, ViewNumber) { return m.chain[2].Hash(), 26 }

// ffLeads is a view from from on that the member does not lead, nor the one before it.
func (m *ffMember) ffLeads(from ViewNumber) ViewNumber {
	for m.leads(from) || m.leads(from-1) {
		from++
	}
	return from
}

func (m *ffMember) report() bool {
	_, ok := m.s.serveViewReport(NewViewReportServer(m.e, time.Nanosecond, nil))(types.Hash{0x77}, peer.ID("asker"))
	return ok
}

// A certificate that shows two chains is looked at before the view it leads to is
// entered: when the call returns the member is halted, a proposal kept for that view got no
// vote, nothing is sent and no view report is answered, after a restart either. On one
// chain the same certificate moves the view and the proposal gets its vote at once.
func TestCommitIsComparedBeforeTheViewMoves(t *testing.T) {
	roads := map[string]func(m *ffMember, view ViewNumber, qc QuorumCertificate){
		"decide": func(m *ffMember, _ ViewNumber, qc QuorumCertificate) { m.decide(qc.View, qc.BlockHash, qc) },
		"new view": func(m *ffMember, _ ViewNumber, qc QuorumCertificate) {
			q := p1QC(m.t, m.setup.keys, m.setup.vs, qc.View, types.Hash{}, H2V4TimeoutSigningMessage(csStartIdentity, qc.View), 1, 2, 3)
			tc := TimeoutCertificate{View: qc.View, AggregateSignature: q.AggregateSignature, Signers: q.Signers, HighQC: qc}
			m.e.mu.Lock()
			view := m.e.viewAfterTC(tc.View)
			msg := m.e.newViewSigningMessage(view)
			m.e.mu.Unlock()
			l := m.e.LeaderForView(view, m.e.CurrentValidatorSet())
			m.deliver(MsgNewView, &NewViewMsg{View: view, TimeoutCert: tc, Leader: l, Signature: m.setup.keys[l].Sign(msg).Marshal()})
		},
		"timeout": func(m *ffMember, view ViewNumber, qc QuorumCertificate) {
			m.deliver(MsgTimeout, &TimeoutMessage{View: view, HighQC: qc, Sender: 2,
				Signature: m.setup.keys[2].Sign(H2V4TimeoutSigningMessage(csStartIdentity, view)).Marshal()})
		},
		"timeout with a TC": func(m *ffMember, view ViewNumber, qc QuorumCertificate) {
			q := p1QC(m.t, m.setup.keys, m.setup.vs, qc.View, types.Hash{}, H2V4TimeoutSigningMessage(csStartIdentity, qc.View), 1, 2, 3)
			m.deliver(MsgTimeout, &TimeoutMessage{View: view, HighQC: m.commits[4], Sender: 2,
				Signature: m.setup.keys[2].Sign(H2V4TimeoutSigningMessage(csStartIdentity, view)).Marshal(),
				HighTC:    &TimeoutCertificate{View: qc.View, AggregateSignature: q.AggregateSignature, Signers: q.Signers, HighQC: qc}})
		},
		"peer": func(m *ffMember, _ ViewNumber, qc QuorumCertificate) {
			if err := m.e.TakeCommitQC(&qc, "test"); err != nil {
				m.t.Fatal(err)
			}
		},
	}
	for road, bring := range roads {
		for _, fork := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/fork=%v", road, fork), func(t *testing.T) {
				m := newFFMember(t, true, 26)
				m.store(m.k)
				m.record(26, m.commits[4])
				m.start()
				marker, view := m.chain[4].Hash(), m.ffLeads(29)
				next := ffHeader(t, 5, marker, view, nil)
				m.adopt(view-2, marker)
				m.store(next)
				justify := p1VoteQC(t, m.setup, csStartIdentity, view-1, marker)
				m.deliver(MsgProposal, p1Proposal(m.setup, csStartIdentity, view, next.Hash(), justify, int(m.e.LeaderForView(view, m.e.CurrentValidatorSet()))))
				m.e.noteProfile1Header(next.Hash(), view, marker)
				_ = m.e.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: next.Hash(), ParentHash: marker})
				for _, h := range []*block.Header{m.chain[4], next} {
					if err := m.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: h.Hash(), ParentHash: h.ParentHash, Executed: true}); err != nil {
						t.Fatal(err)
					}
				}
				if !m.report() {
					t.Fatal("no view report before")
				}
				sent := m.net.count()
				committed := marker
				if fork {
					committed = m.k.Hash()
				}
				bring(m, view, p1CommitQC(t, m.setup, csStartIdentity, view-1, committed))
				m.e.mu.Lock()
				voted, _, _, _ := m.e.roundState.VoteCommitments()
				m.e.mu.Unlock()
				if fork && voted != 0 {
					t.Fatalf("a vote of view %d was signed", voted)
				}
				written, answered := m.haltFile() != "", m.report()
				if written != fork || answered == fork {
					t.Fatalf("halt written %v, view report answered %v", written, answered)
				}
				moves := !fork && road != "peer" // an answer of a peer for the present view only raises the lock
				if v := m.e.CurrentView(); moves && v != view {
					t.Fatalf("view %d, want %d", v, view)
				}
				if moves {
					m.wait("the vote", func() bool { return m.net.has(MsgVote) })
				} else if time.Sleep(200 * time.Millisecond); fork && m.net.count() != sent {
					t.Fatalf("sent %v", m.net.sent[sent:])
				}
				m.stop(true)
				if fork {
					// Nothing of the other chain is in the record: the member starts and is halted.
					m.start()
					defer m.stop(false)
					if last := m.e.LastCommittedQC(); !m.s.SafetyHalted() || m.net.count() != 0 || last.BlockHash == committed {
						t.Fatalf("halted %v, last commit %d, sent %v", m.s.SafetyHalted(), last.View, m.net.sent)
					}
					return
				}
				m.start()
				defer m.stop(false)
				if m.s.SafetyHalted() || !m.report() {
					t.Fatal("halted after the start")
				}
			})
		}
	}
}

// A CommitQC at or below the last commit raises no lock and moves no view. Whatever
// message shows it, its block is compared.
func TestOlderCommitOfAnyMessageIsCompared(t *testing.T) {
	roads := map[string]func(m *ffMember, view ViewNumber, qc QuorumCertificate) (ConsensusMsgType, any){
		"timeout of the view": func(m *ffMember, view ViewNumber, qc QuorumCertificate) (ConsensusMsgType, any) {
			return MsgTimeout, &TimeoutMessage{View: view, HighQC: qc, Sender: 2, Signature: m.setup.keys[2].Sign(H2V4TimeoutSigningMessage(csStartIdentity, view)).Marshal()}
		},
		"late timeout": func(m *ffMember, view ViewNumber, qc QuorumCertificate) (ConsensusMsgType, any) {
			return MsgTimeout, &TimeoutMessage{View: view - 1, HighQC: qc, Sender: 2, Signature: m.setup.keys[2].Sign(H2V4TimeoutSigningMessage(csStartIdentity, view-1)).Marshal()}
		},
		"late decide": func(_ *ffMember, _ ViewNumber, qc QuorumCertificate) (ConsensusMsgType, any) {
			return MsgDecide, &Decide{View: qc.View, BlockHash: qc.BlockHash, CommitQC: qc}
		},
	}
	for road, message := range roads {
		for _, fork := range []bool{true, false} {
			m := newFFMember(t, true, 19) // an older view than the marker's
			m.store(m.k)
			m.record(26, m.commits[4])
			m.start()
			qc := m.commits[3]
			if fork {
				qc = m.kQC
			}
			typ, payload := message(m, 26, qc)
			msg := ConsensusMsg{Type: typ, Payload: payload}
			if _, v := m.e.checkMessageEarly(&msg); v.failed() { // as the service does
				t.Fatalf("%s: %v %v", road, v.refuse, v.loose)
			}
			_ = m.e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
			if (m.haltFile() != "") != fork {
				t.Errorf("%s: fork %v, halted %v", road, fork, m.s.SafetyHalted())
			}
			m.stop(false)
		}
	}
}

// A message that was signed before the halt and waits for its sender does not leave after it.
func TestSignedMessageDoesNotLeaveAfterTheHalt(t *testing.T) {
	m := newFFMember(t, false, 26)
	m.record(26, m.commits[4])
	m.start()
	defer m.stop(false)
	vote := &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 26, BlockHash: m.chain[5].Hash(), Signature: m.commits[4].AggregateSignature}}
	send := func() {
		m.s.handleBroadcast(EngineOutput{Type: OutputBroadcast, Message: vote}, time.Now())
		m.s.handleSendToValidator(EngineOutput{Type: OutputSendToValidator, Message: vote, Target: 1}, time.Now())
	}
	send()
	m.wait("both leave", func() bool { return m.net.count() == 2 })
	m.s.haltOnFoundFork(m.haltDir)("test")
	send()
	time.Sleep(200 * time.Millisecond)
	if n := m.net.count(); n != 2 {
		t.Fatalf("%d messages left", n)
	}
}

// Whatever a stop left of the halt file, the next start is halted: there is no other
// name it is written under.
func TestHaltFileCutShortIsAHalt(t *testing.T) {
	for _, body := range []string{"", "time: 2026"} {
		m := newFFMember(t, true, 26)
		m.record(26, m.commits[4])
		m.started = true // no floor 0
		if err := os.WriteFile(SafetyHaltFilePath(m.haltDir), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		m.start()
		if !m.s.SafetyHalted() || m.report() {
			t.Fatalf("body %q: halted %v, view report answered %v", body, m.s.SafetyHalted(), m.report())
		}
		m.goOn(m.chain[5], true)
		time.Sleep(200 * time.Millisecond)
		if n := m.net.count(); n != 0 {
			t.Fatalf("sent %v", m.net.sent)
		}
		m.stop(false)
	}
}

// Two blocks far apart are compared in steps of at most chMaxWalk headers. Each call goes on
// where the last one stopped, also when the higher one has moved on, up to a missing header and
// past it once that is here. Then no way is gone again.
func TestLongComparisonGoesOnWhereItStopped(t *testing.T) {
	const top = 2*chMaxWalk + 500
	for _, beside := range []bool{false, true} {
		r := newWaitingRig(t)
		r.grow(0xA0, wcBlock(0xA0, 1), 2, top+10)
		low, missing := wcBlock(0xA0, 3), wcBlock(0xA0, 40)
		if beside {
			low = wcBlock(0xB0, 3)
			r.header(low, 3, wcBlock(0xB0, 2))
		}
		r.dropHeader(missing)
		calls := 0
		compare := func(high int) twoBlocks {
			t.Helper()
			before := r.chain.headerReads()
			r.a.e.mu.Lock()
			got := r.a.e.compareByHeaders(low, wcBlock(0xA0, high))
			r.a.e.mu.Unlock()
			if calls++; r.chain.headerReads()-before > chMaxWalk+10 {
				t.Fatalf("call %d reads %d headers", calls, r.chain.headerReads()-before)
			}
			return got
		}
		for i := range 2 {
			if got := compare(top + i); !got.paused || got.beside() {
				t.Fatalf("call %d: %+v", calls, got)
			}
		}
		if got := compare(top + 2); got.missing != missing || got.missingNum != 40 || got.beside() {
			t.Fatalf("the missing header: %+v", got)
		}
		r.header(missing, 40, wcBlock(0xA0, 39))
		if got := compare(top + 3); got.missing != (types.Hash{}) || got.beside() != beside || got.at != wcBlock(0xA0, 3) {
			t.Fatalf("at the end: %+v", got)
		}
		before := r.chain.headerReads()
		if got := compare(top + 4); got.beside() != beside || r.chain.headerReads()-before > 20 {
			t.Fatalf("again: %+v, %d headers read", got, r.chain.headerReads()-before)
		}
	}
}

// A member that abstains halts on a fork as others do, on disk too, and no commit ends
// its abstention from then on, before and after a restart, also without the halt file.
// Without a fork, a commit above the floor ends it.
func TestAbstentionDoesNotEndAfterTheHalt(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for _, order := range []string{"no fork", "stopped", "crashed"} {
			t.Run(fmt.Sprintf("%s/separate=%v", order, separate), func(t *testing.T) {
				fork := order != "no fork"
				m := newFFMember(t, separate, 26)
				m.started = true // no floor 0
				m.update(func(tx kv.RwTx) error {
					return SaveConsensusState(tx, &ConsensusState{View: 26, LockedQC: m.commits[4], LastCommittedQC: m.commits[4],
						VoteFloorPending: true, VoteFloorGiven: true, LeastVoteFloor: 27})
				})
				abstains := func() bool { _, pending := m.e.VoteFloor(); return pending }
				// commit brings block i, above the floor, with its CommitQC.
				commit := func(i int) {
					h := m.chain[i].Hash()
					m.store(m.chain[i])
					m.s.NotifyBlockImported(h, m.chain[i].ParentHash)
					_ = p1Deliver(m.e, MsgDecide, &Decide{View: ViewNumber(22 + i), BlockHash: h, CommitQC: m.commits[i]})
				}
				stays := func(what string) {
					t.Helper()
					for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
						if !abstains() {
							t.Fatalf("the abstention ends %s", what)
						}
					}
				}
				m.start()
				stop := func() { m.stop(order == "crashed") }
				defer func() { stop() }()
				m.store(m.chain[5])
				if fork {
					m.decide(26, m.k.Hash(), m.kQC)
					m.wait("the header is asked for", func() bool { return m.asked(m.k.Hash()) })
					m.s.NotifyCommittedHeader(m.k)
					if !m.s.SafetyHalted() || !strings.Contains(m.haltFile(), m.k.Hash().Hex()) {
						t.Fatalf("halted %v, halt file %q", m.s.SafetyHalted(), m.haltFile())
					}
				}
				commit(6)
				if !fork {
					m.wait("the end of the abstention", func() bool { return !abstains() })
					return
				}
				stays("after the halt")
				stop()
				m.start()
				if !m.s.SafetyHalted() {
					t.Fatal("not halted after the restart")
				}
				commit(7)
				stays("after a restart with the halt")
				if n := m.net.count(); n != 0 {
					t.Fatalf("%d messages sent", n)
				}
				stop()
				if err := os.Remove(SafetyHaltFilePath(m.haltDir)); err != nil {
					t.Fatal(err)
				}
				m.start() // the evidence in the stores halts it, too
				if !m.s.SafetyHalted() {
					t.Fatal("not halted without the file")
				}
				commit(8)
				stays("without the file")
			})
		}
	}
}

// Two commits far apart whose headers are here. The later certificate names the lower one: that
// is proof by itself, and the halt comes before the way between them is gone. With the views the
// other way round the headers have to show it, and the halt comes in a later round.
func TestLongForkIsProvenByTheHeights(t *testing.T) {
	const top = 3*chMaxWalk + 100
	for _, lowerIsLater := range []bool{true, false} {
		r := newWaitingRig(t)
		r.grow(0xA0, wcBlock(0xA0, 1), 2, top)
		low, high := wcBlock(0xB0, 3), wcBlock(0xA0, top)
		r.header(low, 3, wcBlock(0xB0, 2))
		var halts []string
		e := r.a.e
		e.setForkHalt(func(evidence string) { halts = append(halts, evidence) })
		lowView, highView := ViewNumber(30), ViewNumber(20)
		if !lowerIsLater {
			lowView, highView = 20, 30
		}
		e.mu.Lock()
		e.ch.commits.note(low, lowView, func(types.Hash) bool { return true })
		e.ch.commits.note(high, highView, func(types.Hash) bool { return true })
		e.noteForkedCommit(high, top, low, low)
		first := len(halts)
		for range 6 {
			e.proveFork()
		}
		e.mu.Unlock()
		if want := map[bool]int{true: 1}[lowerIsLater]; first != want || len(halts) != 1 {
			t.Fatalf("the lower one is later %v: %d halts at once, %d in the end", lowerIsLater, first, len(halts))
		}
		if !strings.Contains(halts[0], low.Hex()) || !strings.Contains(halts[0], high.Hex()) {
			t.Fatalf("evidence %q", halts[0])
		}
	}
}

// Floor 0 and a replayed head end an abstention without a commit. A halted member is
// refused with either before anything is written, and starts halted without the flag.
// With its record it needs neither: the flag ends nothing, and it starts halted.
func TestHaltedStartWithoutACommitIsRefused(t *testing.T) {
	floor := func(f uint64) func(*Service) error {
		return func(s *Service) error { return s.SetOperatorVoteFloor(f) }
	}
	for _, separate := range []bool{false, true} {
		for _, c := range []struct {
			name, flag string
			set        func(m *ffMember)
		}{
			{"floor 0, empty datadir", "--consensus.vote-floor 0", func(m *ffMember) {
				m.db, m.flags = memdb.NewTestDB(t), floor(0)
			}},
			{"replayed head", "--consensus.first-start-head", func(m *ffMember) {
				m.update(func(tx kv.RwTx) error {
					rawdb.WriteHeadHeaderHash(tx, m.chain[4].Hash())
					if marked, err := SaveReplayState(tx, 4, rhState(m.commits[4])); err != nil || !marked {
						return fmt.Errorf("marked %v, %w", marked, err)
					}
					return nil
				})
				m.flags = func(s *Service) error {
					return errors.Join(s.SetOperatorVoteFloor(24), s.SetFirstStartHead(NamedHead{Number: m.chain[4].Number.Uint64(), Hash: m.chain[4].Hash()}))
				}
			}},
		} {
			t.Run(fmt.Sprintf("%s/separate=%v", c.name, separate), func(t *testing.T) {
				m := newFFMember(t, separate, 26)
				m.t, m.started = t, true
				c.set(m)
				if err := os.WriteFile(SafetyHaltFilePath(m.haltDir), []byte("time: 2026\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				store := func() string {
					b, err := os.ReadFile(filepath.Join(m.votes, "mdbx.dat"))
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					return fmt.Sprintf("%v %x", err == nil, sha256.Sum256(b))
				}
				table, votes := rsTable(t, m.db), store()
				err := m.tryStart()
				if err == nil {
					m.stop(false)
				}
				if !errors.Is(err, ErrHaltedStart) || !strings.Contains(err.Error(), c.flag) || !strings.Contains(err.Error(), SafetyHaltFilePath(m.haltDir)) {
					t.Fatalf("%v, want refused for %s", err, c.flag)
				}
				if !bytes.Equal(table, rsTable(t, m.db)) || votes != store() {
					t.Fatal("the refused start wrote")
				}
				if _, err := os.Stat(m.votes); votes[0] == 'f' && !os.IsNotExist(err) {
					t.Fatalf("the refused start made the vote store (%v)", err)
				}
				m.flags = nil
				m.start()
				defer m.stop(false)
				if !m.s.SafetyHalted() || m.net.count() != 0 {
					t.Fatalf("without the flag: halted %v, %d messages sent", m.s.SafetyHalted(), m.net.count())
				}
			})
		}
	}
}

// While nobody has the header that is missing for the two commits of the alarm, the other
// commits held are compared. Two of them on two chains are the proof, on one chain not.
func TestFoundForkIsProvenByOtherCommits(t *testing.T) {
	for _, beside := range []bool{true, false} {
		m := newFFMember(t, false, 26)
		m.store(m.k)
		m.update(func(tx kv.RwTx) error {
			return tx.Delete(modules.Headers, modules.HeaderKey(4, m.chain[4].Hash()))
		})
		h := p1StartHotStuff(t, m.setup, false)
		h.SetCommittedChain(NewDBCommittedChain(context.Background(), m.db))
		e := h.Engine()
		if err := h.EnableH2V4(csStartIdentity); err != nil {
			t.Fatal(err)
		}
		var evidence []string
		e.setForkHalt(func(s string) { evidence = append(evidence, s) })
		k, other := m.k.Hash(), m.k.ParentHash
		if beside {
			other = m.chain[3].Hash()
		}
		e.mu.Lock()
		e.importedParents[m.chain[4].Hash()] = m.chain[4].ParentHash
		e.noteCommitted(&QuorumCertificate{View: 26, BlockHash: k})
		e.mu.Unlock()
		for range 5 {
			e.WaitsForCommit()
		}
		e.mu.Lock()
		if e.ch.forked != k || len(evidence) != 0 {
			t.Fatalf("precondition: alarm for %x, %d halts", e.ch.forked, len(evidence))
		}
		e.ch.waiting.add(waitingCommit{hash: types.Hash{0xEE}, view: 11}) // without a header
		e.ch.waiting.add(waitingCommit{hash: other, view: 12, walk: newLineWalk(other)})
		e.mu.Unlock()
		for range 20 {
			e.WaitsForCommit()
		}
		if want := map[bool]int{true: 1}[beside]; len(evidence) != want {
			t.Fatalf("beside %v: %d halts, want %d", beside, len(evidence), want)
		}
		if beside && (!strings.Contains(evidence[0], k.Hex()) || !strings.Contains(evidence[0], other.Hex())) {
			t.Fatalf("evidence %q", evidence[0])
		}
	}
}

// countedChain has, beside the headers in the database, a chain of blocks up to top with one
// header missing.
type countedChain struct {
	*DBCommittedChain
	top, hole uint64
}

func (c countedChain) hash(n uint64) (h types.Hash) {
	h[0] = 0xA5
	binary.BigEndian.PutUint64(h[24:], n)
	return h
}

func (c countedChain) BoundHeader(h types.Hash) (uint64, types.Hash, bool) {
	n := binary.BigEndian.Uint64(h[24:])
	if h != c.hash(n) {
		return c.DBCommittedChain.BoundHeader(h)
	}
	return n, c.hash(n - 1), n <= c.top && n != c.hole
}

// The way of another pair can be longer than one call goes, and the pair of the alarm asks for
// a way to the same block in every call. The way is still gone to its end.
func TestFoundForkIsProvenByAnotherPairOnALongWay(t *testing.T) {
	m := newFFMember(t, false, 26)
	h := p1StartHotStuff(t, m.setup, false)
	other := uint64(3 * chMaxWalk)
	c := countedChain{NewDBCommittedChain(context.Background(), m.db), other + 4*walkNear, other + 2*walkNear}
	h.SetCommittedChain(c)
	e := h.Engine()
	if err := h.EnableH2V4(csStartIdentity); err != nil {
		t.Fatal(err)
	}
	var evidence []string
	e.setForkHalt(func(s string) { evidence = append(evidence, s) })
	marker := m.chain[4].Hash()
	e.mu.Lock()
	defer e.mu.Unlock()
	f := &e.ch.fork
	e.ch.forked, f.a, f.b, f.missing = c.hash(c.top), marker, c.hash(c.top), c.hash(c.hole)
	e.ch.waiting.add(waitingCommit{hash: c.hash(other), view: 12, walk: newLineWalk(c.hash(other))})
	for range 12 {
		e.proveFork()
	}
	if len(evidence) != 1 || !strings.Contains(evidence[0], marker.Hex()) || !strings.Contains(evidence[0], c.hash(other).Hex()) {
		t.Fatalf("evidence %q", evidence)
	}
}

// The evidence on disk names the pair that proved the fork, with a certificate of each, and not
// the block of the alarm whose header nobody has.
func TestEvidenceOnDiskNamesTheOtherPair(t *testing.T) {
	m := newFFMember(t, false, 26)
	m.record(26, m.commits[4])
	m.start()
	defer func() { m.stop(false) }()
	m.store(m.k)
	marker, k, missing := m.chain[4].Hash(), m.k.Hash(), types.Hash{0xEE}
	m.e.mu.Lock()
	e, f := m.e, &m.e.ch.fork
	e.noteViews(&m.kQC)
	e.keepCommit(&m.kQC)
	e.ch.waiting.add(waitingCommit{hash: k, view: 26, walk: newLineWalk(k)})
	e.ch.forked, f.a, f.b, f.missing = missing, marker, missing, missing
	for range 3 {
		e.proveFork()
	}
	m.e.mu.Unlock()
	m.wait("the evidence", func() bool { return m.s.SafetyHalted() && len(m.evidence()) != 0 && m.haltFile() != "" })
	m.haltedBy(k, marker)
	certs, text, err := decodeForkEvidence(m.evidence())
	if err != nil || len(certs) != 2 || strings.Contains(text, missing.Hex()) {
		t.Fatalf("%d certificates, %v, evidence %q", len(certs), err, text)
	}
}

func TestHaltedMemberWithItsRecordStarts(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for name, flags := range map[string]func(m *ffMember) func(*Service) error{
			"floor 0": func(*ffMember) func(*Service) error {
				return func(s *Service) error { return s.SetOperatorVoteFloor(0) }
			},
			"replayed head": func(m *ffMember) func(*Service) error {
				return func(s *Service) error {
					return errors.Join(s.SetOperatorVoteFloor(24), s.SetFirstStartHead(NamedHead{Number: m.chain[4].Number.Uint64(), Hash: m.chain[4].Hash()}))
				}
			},
		} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				m := newFFMember(t, separate, 26)
				m.t, m.started = t, true
				m.record(26, m.commits[4])
				m.start()
				m.stop(false)
				if err := os.WriteFile(SafetyHaltFilePath(m.haltDir), []byte("time: 2026\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				m.flags = flags(m)
				m.start()
				defer m.stop(false)
				if m.abstains() || !m.s.SafetyHalted() || m.net.count() != 0 {
					t.Fatalf("abstains %v, halted %v, %d messages sent", m.abstains(), m.s.SafetyHalted(), m.net.count())
				}
			})
		}
	}
}
