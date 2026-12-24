// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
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
	markerNum := *rawdb.ReadHeaderNumber(tx, marker)
	high, highNum, low, lowNum := h, *n, marker, markerNum
	if *n <= markerNum {
		high, highNum, low, lowNum = marker, markerNum, h, *n
	}
	for ; highNum > lowNum; highNum-- {
		high = rawdb.ReadHeader(tx, high, highNum).ParentHash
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
		if err := rawdb.WriteCanonicalHash(tx, h, num); err != nil {
			return err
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
		return SaveConsensusState(tx, &ConsensusState{View: view, LockedQC: lock, LastCommittedQC: m.commits[4]})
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
		if err := m.s.SetOperatorVoteFloor(0); err != nil {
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

func (m *ffMember) haltFile() string {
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
			t.Parallel()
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

// An operator lifts the halt by moving the file away: the member takes part again.
func TestFoundForkHaltIsLifted(t *testing.T) {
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
	if m.s.SafetyHalted() {
		t.Fatal("still halted")
	}
	m.goOn(m.chain[6], true)
	m.wait("all kinds of messages", func() bool { return m.net.has(MsgVote, MsgCommitVote, MsgProposal, MsgTimeout) })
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
			return rawdb.WriteHeaderNumber(tx, m.chain[4].Hash(), 5)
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

func ffCommitK(m *ffMember) (types.Hash, ViewNumber)  { return m.k.Hash(), 26 }
func ffCommitA2(m *ffMember) (types.Hash, ViewNumber) { return m.chain[2].Hash(), 26 }

func (m *ffMember) report() bool {
	_, ok := m.s.serveViewReport(NewViewReportServer(m.e, time.Nanosecond, nil))(types.Hash{0x77}, peer.ID("asker"))
	return ok
}

// Whatever a stop left of the halt file, the next start is halted: there is no other
// name it is written under.
func TestHaltFileCutShortIsAHalt(t *testing.T) {
	for _, body := range []string{"", "time: 2026"} {
		m := newFFMember(t, true, 26)
		m.record(26, m.commits[4])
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
