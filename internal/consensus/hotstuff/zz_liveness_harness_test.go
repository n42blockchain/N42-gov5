// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Liveness harness (dropped commit, gossip flood, restart). Four member
// engines run real proposal / vote / PrepareQC / CommitVote / Decide /
// Timeout messages between them through an asynchronous router, in wall
// time. One member, M, is wired to a real Service (handleOutput,
// observeCommittedExecution, requestCommittedCatchUp, pendingCommits,
// NotifyBlockImported, the vote journal and recoverState) over its own
// store. The other three are honest engines whose block import is assumed.
//
// No in-process harness wires real HotStuff engines to a real chain and a
// real sync service (internal/sync/catchup_scenario_test.go says so too),
// so M's chain and sync layer are ltChain below: a model, written from
// internal/blockchain.go and internal/sync, of exactly the behaviour these
// tests depend on:
//
//   - a block is applied only onto an applied parent; a block whose parent
//     is not applied waits (future queue) and its parent is requested by
//     hash (passive parent fetch);
//   - the header lands in the store when the block is applied (that is
//     what Service.blockExecutionStatus reads), and BlockApplied answers
//     from the applied set (the QMDB applied-marker probe);
//   - CommitToCanonical refuses a block that is not applied (the QMDB
//     requireAppliedCommitLineage guard); a successful commit moves the
//     canonical head, which is what sync's CurrentBlock() returns on a
//     HotStuff chain (BlockChain.currentBlock is stored by
//     CommitToCanonicalWith);
//   - FetchBlockByHash is rate limited to one attempt per hash per 2 s
//     (fetchMissInterval) and aligns a stored-but-unapplied block;
//   - CatchUpTo(target) returns early when target <= the canonical head
//     (rpc_catchup.go), otherwise fetches canonical+1..target by range
//     (the real range starts at the canonical head and steps back on an
//     unknown ancestor; the model never needs that, its canonical head
//     cannot pass an unapplied block);
//   - CatchUpToHash fetches the hash and turns it into a range target once
//     its body (and so its number) is known;
//   - the catch-up tick runs every 8 s (catchUpInterval) toward the
//     highest height the peers advertise.
//
// The real-chain and real-sync halves of the question are tested in their
// own packages: internal/zz_liveness_commit_hole_test.go (BlockChain:
// can the canonical head pass an unapplied block?) and
// internal/sync/zz_liveness_early_return_test.go (sync: what CatchUpTo
// and the tick do when it has).

package hotstuff

import (
	"context"
	"fmt"
	"sort"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const (
	ltEpochLength  = 1 << 40 // no epoch boundary inside a test
	ltFetchMiss    = 2 * time.Second
	ltTickInterval = 8 * time.Second
	ltLatency      = 20 * time.Millisecond
)

// ltBlock is one block of the shared chain.
type ltBlock struct {
	hdr    *block.Header
	hash   types.Hash
	parent types.Hash
	number uint64
	view   ViewNumber
}

// ltEvent is one observation on M's side, for the report.
type ltEvent struct {
	at     time.Time
	kind   string
	detail string
}

// ltNetwork is what the honest members hold and serve.
type ltNetwork struct {
	mu        gosync.Mutex
	byHash    map[types.Hash]*ltBlock
	byNum     map[uint64]*ltBlock
	committed uint64 // highest number any honest member committed (advertised height)
	// firstCommit is when the first honest member committed each block.
	firstCommit map[types.Hash]time.Time
	// unserved, when set, withholds a block from M's fetches.
	unserved func(b *ltBlock) bool
	// genesis is the parent of block 1 (zero, or the profile-1 genesis hash).
	genesis types.Hash
}

func (n *ltNetwork) serve(h types.Hash) *ltBlock {
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.byHash[h]
	if b == nil || (n.unserved != nil && n.unserved(b)) {
		return nil
	}
	return b
}

func (n *ltNetwork) serveNum(num uint64) *ltBlock {
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.byNum[num]
	if b == nil || (n.unserved != nil && n.unserved(b)) {
		return nil
	}
	return b
}

func (n *ltNetwork) number(h types.Hash) (uint64, bool) {
	if h == (types.Hash{}) || h == n.genesis {
		return 0, true
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.byHash[h]
	if b == nil {
		return 0, false
	}
	return b.number, true
}

// ltChain is M's chain + sync model (see the file comment). Its store (db)
// and its block sets survive a restart: they are the datadir.
type ltChain struct {
	net *ltNetwork
	db  kv.RwDB
	svc atomic.Pointer[Service]

	mu           gosync.Mutex
	stored       map[types.Hash]*ltBlock
	applied      map[types.Hash]bool
	arrivedBy    map[types.Hash]string // first path that delivered the body
	appliedAt    map[types.Hash]time.Time
	canonNum     uint64
	canonHash    types.Hash
	canonAt      map[uint64]time.Time // first time the canonical head reached >= number
	fetchMiss    map[types.Hash]time.Time
	byHashTarget map[types.Hash]string // CatchUpToHash targets waiting for a body
	events       []ltEvent
	// p1, when set, delivers the profile-1 notices of the deferred-execution
	// sync path: header seen (noteHeader, the engine step of
	// VoteGateHeaderCheck), NotifyBlockChecked once the parent is applied,
	// NotifyBlockExecuted (early, pre-persist) and NotifyBlockImported
	// (durable) when the block applies.
	p1         bool
	noteHeader func(b *ltBlock)
	ctx        context.Context
	cancel     context.CancelFunc
}

func newLTChain(net *ltNetwork, db kv.RwDB) *ltChain {
	ctx, cancel := context.WithCancel(context.Background())
	c := &ltChain{
		net: net, db: db,
		stored: map[types.Hash]*ltBlock{}, applied: map[types.Hash]bool{},
		arrivedBy: map[types.Hash]string{}, appliedAt: map[types.Hash]time.Time{},
		canonAt: map[uint64]time.Time{}, fetchMiss: map[types.Hash]time.Time{},
		byHashTarget: map[types.Hash]string{},
		ctx:          ctx, cancel: cancel,
	}
	go func() {
		t := time.NewTicker(ltTickInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.CatchUp()
			}
		}
	}()
	return c
}

func (c *ltChain) note(kind, format string, a ...any) {
	c.mu.Lock()
	c.events = append(c.events, ltEvent{at: time.Now(), kind: kind, detail: fmt.Sprintf(format, a...)})
	c.mu.Unlock()
}

func (c *ltChain) eventsOf(kind string) []ltEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []ltEvent
	for _, e := range c.events {
		if e.kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// receive stores a body that arrived by path, then applies what it can.
func (c *ltChain) receive(b *ltBlock, path string) {
	c.mu.Lock()
	if _, ok := c.stored[b.hash]; ok {
		c.mu.Unlock()
		c.align(b.hash)
		return
	}
	c.stored[b.hash] = b
	c.arrivedBy[b.hash] = path
	_, wanted := c.byHashTarget[b.hash]
	delete(c.byHashTarget, b.hash)
	c.mu.Unlock()
	if c.noteHeader != nil {
		c.noteHeader(b)
	}
	c.align(b.hash)
	if wanted {
		go c.rangeCatchUp(b.number, "commit-byhash-range")
	}
}

// align applies every stored block whose parent is applied, in order, and
// notifies the service; a stored block with an unknown parent asks for it.
func (c *ltChain) align(_ types.Hash) {
	var notify []*ltBlock
	var wantParent []types.Hash
	c.mu.Lock()
	for progress := true; progress; {
		progress = false
		for h, b := range c.stored {
			if c.applied[h] {
				continue
			}
			if b.parent == (types.Hash{}) || b.parent == c.net.genesis || c.applied[b.parent] {
				c.applied[h] = true
				c.appliedAt[h] = time.Now()
				notify = append(notify, b)
				progress = true
			}
		}
	}
	for h, b := range c.stored {
		if c.applied[h] {
			continue
		}
		if _, ok := c.stored[b.parent]; !ok {
			wantParent = append(wantParent, b.parent)
		}
	}
	c.mu.Unlock()
	for _, b := range notify {
		hdr := b.hdr
		_ = c.db.Update(context.Background(), func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, hdr)
			return nil
		})
		c.note("applied", "number=%d", b.number)
		if s := c.svc.Load(); s != nil {
			if c.p1 {
				s.NotifyBlockChecked(b.hash, b.parent)
				s.NotifyBlockExecuted(b.hash, types.Hash{}, b.parent, b.number, nil)
			}
			s.NotifyBlockImported(b.hash, types.Hash{})
		}
	}
	for _, p := range wantParent {
		c.fetchByHash(p, "parent-fetch")
	}
}

func (c *ltChain) fetchByHash(h types.Hash, path string) {
	if h == (types.Hash{}) {
		return
	}
	c.mu.Lock()
	if last, ok := c.fetchMiss[h]; ok && time.Since(last) < ltFetchMiss {
		c.mu.Unlock()
		return
	}
	c.fetchMiss[h] = time.Now()
	_, have := c.stored[h]
	c.mu.Unlock()
	if have {
		c.align(h)
		return
	}
	go func() {
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(ltLatency):
		}
		if b := c.net.serve(h); b != nil {
			c.receive(b, path)
		} else {
			c.note("fetch-miss", "%s %x", path, h[:4])
		}
	}()
}

// rangeCatchUp fetches canonical+1..target in order (sync range catch-up).
func (c *ltChain) rangeCatchUp(target uint64, path string) {
	c.mu.Lock()
	from := c.canonNum + 1
	c.mu.Unlock()
	if target < from {
		return
	}
	select {
	case <-c.ctx.Done():
		return
	case <-time.After(ltLatency):
	}
	got := 0
	for n := from; n <= target; n++ {
		b := c.net.serveNum(n)
		if b == nil {
			c.note("range-gap", "%s at %d (target %d)", path, n, target)
			break
		}
		c.receive(b, path)
		got++
	}
	c.note("range", "%s %d..%d got %d", path, from, target, got)
}

// BlockFetcher.
func (c *ltChain) FetchBlockByHash(h types.Hash) { c.fetchByHash(h, "by-hash") }
func (c *ltChain) HeightBehind() uint64          { return 0 }

// CatchUp is the 8 s tick: catch up to the highest advertised height.
func (c *ltChain) CatchUp() {
	if c.svc.Load() == nil {
		return // the process is down
	}
	c.net.mu.Lock()
	target := c.net.committed
	c.net.mu.Unlock()
	c.mu.Lock()
	self := c.canonNum
	c.mu.Unlock()
	if target <= self {
		return
	}
	c.note("tick", "self=%d target=%d", self, target)
	c.rangeCatchUp(target, "tick")
}

// CatchUpTo mirrors sync.Service.CatchUpTo, including its early return.
func (c *ltChain) CatchUpTo(target uint64) {
	c.mu.Lock()
	self := c.canonNum
	c.mu.Unlock()
	if target <= self {
		c.note("catchupto-early-return", "target=%d canonical=%d", target, self)
		return
	}
	c.note("catchupto", "target=%d canonical=%d", target, self)
	c.rangeCatchUp(target, "commit-catchup")
}

// CatchUpToHash mirrors sync.Service.CatchUpToHash.
func (c *ltChain) CatchUpToHash(h types.Hash) {
	c.mu.Lock()
	b, have := c.stored[h]
	if !have {
		c.byHashTarget[h] = "commit-byhash"
	}
	c.mu.Unlock()
	c.note("catchuptohash", "%x have=%v", h[:4], have)
	if have {
		go c.rangeCatchUp(b.number, "commit-byhash-range")
		return
	}
	c.fetchByHash(h, "commit-byhash")
}

// BlockApplied is the applied-marker probe.
func (c *ltChain) BlockApplied(h types.Hash, _ uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h == c.net.genesis && h != (types.Hash{}) {
		return true
	}
	return c.applied[h]
}

// BlockProducer.
func (c *ltChain) TriggerBlockProduction(types.Hash) {}

func (c *ltChain) CommitToCanonical(h types.Hash) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.applied[h] {
		return fmt.Errorf("commit-to-canonical %x: not on the applied lineage", h[:4])
	}
	b := c.stored[h]
	if b.number > c.canonNum {
		for n := c.canonNum + 1; n <= b.number; n++ {
			if _, ok := c.canonAt[n]; !ok {
				c.canonAt[n] = time.Now()
			}
		}
		c.events = append(c.events, ltEvent{at: time.Now(), kind: "canon", detail: fmt.Sprintf("from=%d to=%d", c.canonNum, b.number)})
		c.canonNum, c.canonHash = b.number, h
	}
	return nil
}

func (c *ltChain) heads() (canon, applied uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for h := range c.applied {
		if b := c.stored[h]; b != nil && b.number > applied {
			applied = b.number
		}
	}
	return c.canonNum, applied
}

func (c *ltChain) canonicalReachedAt(n uint64) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.canonAt[n]
	return t, ok
}

func (c *ltChain) appliedTime(h types.Hash) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.appliedAt[h]
	return t, ok
}

func (c *ltChain) arrivalPath(h types.Hash) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.arrivedBy[h]
}

// ---------------------------------------------------------------------------
// Network of engines
// ---------------------------------------------------------------------------

type ltNode struct {
	idx   int
	e     *ConsensusEngine
	out   chan EngineOutput
	alive atomic.Bool
}

type ltSigned struct {
	kind ConsensusMsgType
	view ViewNumber
	hash types.Hash
	at   time.Time
}

type ltCommit struct {
	view ViewNumber
	hash types.Hash
	at   time.Time
}

type ltNet struct {
	t     *testing.T
	setup *testSetup
	nodes []*ltNode
	m     int
	net   *ltNetwork
	chain *ltChain
	db    kv.RwDB

	svcMu gosync.Mutex
	svc   *Service

	mu         gosync.Mutex
	mSigned    []ltSigned
	mCommits   []ltCommit
	dropped    []EngineOutput
	droppedAt  []time.Time
	dropCommit func(o EngineOutput) bool
	// withholdPush, when set, keeps a block's direct push from M.
	withholdPush func(b *ltBlock) bool
	// inbox, when set, receives every message addressed to M instead of a
	// direct ProcessEvent (the gossip flood test's subscription queue).
	inbox      func(msg ConsensusMsg)
	routerStop chan struct{}
	routerDone chan struct{}
	// timeoutViews records when step() had to time a view out.
	timeoutViews []time.Time
	// p1 runs every engine (and M's service) on profile 1.
	p1 bool
	// muteM discards everything M emits (M crashed before sending).
	muteM atomic.Bool
	// refusedLead counts views M led but ProductionRefused refused, by reason.
	refusedLead map[string]int
	// crashOnLead, when set and true for M's block, mutes M before it
	// proposes the block and kills it right after (a crash after the
	// proposal was journalled, before anything left the node).
	crashOnLead func(b *ltBlock) bool
	// mProposals are the proposals M sent.
	mProposals []ltSigned
	// links, when set, is the connection graph: a Broadcast floods along
	// it (gossip, every node forwarding what verifies, deduplicated), a
	// SendToValidator goes direct over a link and is always gossiped too
	// (handleSendToValidator). directSent / directDelivered count the
	// SendToValidator messages and those that reached their target.
	links           func(i, j int) bool
	directSent      atomic.Int64
	directDelivered atomic.Int64
	// excluded, when set, names members cut off from the fleet (a stale
	// peer id on everyone's connection allowlist): they are not waited for
	// and a view they lead is timed out.
	excluded func(i int) bool
	// onBroadcast, when set, sees every Broadcast output (node i's
	// message) before it is routed.
	onBroadcast func(i int, msg ConsensusMsg)
}

// out reports whether node i is cut off from the fleet (excluded).
func (n *ltNet) out(i int) bool { return n.excluded != nil && n.excluded(i) }

// flood delivers msg from i to every node reachable along n.links, once.
func (n *ltNet) flood(i int, msg ConsensusMsg, reached map[int]bool) {
	queue := []int{i}
	reached[i] = true
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		for j := range n.nodes {
			if reached[j] || !n.links(k, j) || !n.nodes[j].alive.Load() {
				continue
			}
			reached[j] = true
			n.deliver(j, msg)
			queue = append(queue, j)
		}
	}
}

func newLTNet(t *testing.T, n, m int) *ltNet { return newLTNetProfile(t, n, m, false) }

// newLTNetP1 is newLTNet with every engine on profile 1 (H2-v4 domain,
// fixed genesis set, two-phase vote gate, durable commit vote), as
// newP1Engine sets them up, and M's service on a profile-1 chain config.
func newLTNetP1(t *testing.T, n, m int) *ltNet { return newLTNetProfile(t, n, m, true) }

func newLTNetProfile(t *testing.T, n, m int, p1 bool) *ltNet {
	t.Helper()
	net := &ltNet{
		t: t, setup: newTestSetup(t, n), m: m, p1: p1, refusedLead: map[string]int{},
		net: &ltNetwork{byHash: map[types.Hash]*ltBlock{}, byNum: map[uint64]*ltBlock{}},
		db:  memdb.NewTestDB(t),
	}
	if p1 {
		net.net.genesis = p1TestIdentity.GenesisHash
	}
	net.chain = newLTChain(net.net, net.db)
	net.chain.p1 = p1
	if p1 {
		net.chain.noteHeader = func(b *ltBlock) {
			if e, _ := net.member(); e != nil {
				ltNoteHeader(e, b.hash, b.view, b.parent)
			}
		}
	}
	t.Cleanup(net.chain.cancel)
	for i := 0; i < n; i++ {
		node := &ltNode{idx: i}
		net.nodes = append(net.nodes, node)
		if i == m {
			if err := net.startMember(new(uint64)); err != nil {
				t.Fatalf("member first start: %v", err)
			}
			continue
		}
		em := NewEpochManagerWithLength(net.setup.vs, ltEpochLength)
		node.out = make(chan EngineOutput, 4096)
		node.e = NewConsensusEngineWithEpochManager(ValidatorIndex(i), net.setup.keys[i], em, 1000, 10000, node.out)
		node.e.SetSelfAddress(net.setup.validators[i].Address)
		if p1 {
			node.e.EnableH2V4(p1TestIdentity)
			node.e.SetProfile1(net.setup.vs)
		}
		node.alive.Store(true)
	}
	if p1 {
		e, s := net.member()
		if !e.profile1() || !net.nodes[(m+1)%n].e.profile1() || !s.durableCommitVote() {
			t.Fatal("profile 1 not active on the engines or the member's service")
		}
	}
	net.routerStop, net.routerDone = make(chan struct{}), make(chan struct{})
	go net.router()
	t.Cleanup(net.stopRouter)
	return net
}

// startMember builds M's engine and Service over M's store and recovers
// through Service.recoverState, as a process start does (floor: the
// --consensus.vote-floor knob, nil = unset).
func (n *ltNet) startMember(floor *uint64) error {
	n.t.Helper()
	node := n.nodes[n.m]
	em := NewEpochManagerWithLength(n.setup.vs, ltEpochLength)
	out := make(chan EngineOutput, 4096)
	e := NewConsensusEngineWithEpochManager(ValidatorIndex(n.m), n.setup.keys[n.m], em, 1000, 10000, out)
	e.SetSelfAddress(n.setup.validators[n.m].Address)
	if n.p1 {
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(n.setup.vs)
	}
	ctx, cancel := context.WithCancel(context.Background())
	n.t.Cleanup(cancel)
	s := &Service{
		engine: ltHotStuff(e, n.t.TempDir(), n.p1), db: n.db, ctx: ctx, cancel: cancel,
		blockFetcher: n.chain, blockProducer: n.chain,
		pendingExecutions: make(map[types.Hash]struct{}),
		notifiedImports:   make(map[types.Hash]struct{}),
		notifiedEarly:     make(map[types.Hash]struct{}),
	}
	ltSetRestoreSink(e, s)
	if floor != nil {
		if err := s.SetOperatorVoteFloor(*floor); err != nil {
			return err
		}
	}
	err := s.recoverState()
	e.SetVoteJournal(s)
	n.svcMu.Lock()
	n.svc = s
	node.e, node.out = e, out
	n.svcMu.Unlock()
	n.chain.svc.Store(s)
	node.alive.Store(err == nil)
	return err
}

// stopMember models SIGKILL of M: the engine and service are dropped; the
// store and the chain (the datadir) stay.
func (n *ltNet) stopMember() {
	node := n.nodes[n.m]
	node.alive.Store(false)
	n.chain.svc.Store(nil)
	n.svcMu.Lock()
	if n.svc != nil {
		n.svc.cancel()
	}
	n.svcMu.Unlock()
}

func (n *ltNet) member() (*ConsensusEngine, *Service) {
	n.svcMu.Lock()
	defer n.svcMu.Unlock()
	if n.m >= len(n.nodes) {
		return nil, nil
	}
	return n.nodes[n.m].e, n.svc
}

func (n *ltNet) stopRouter() {
	select {
	case <-n.routerStop:
	default:
		close(n.routerStop)
		<-n.routerDone
	}
}

func (n *ltNet) router() {
	defer close(n.routerDone)
	for {
		select {
		case <-n.routerStop:
			return
		default:
		}
		progress := false
		for i, node := range n.nodes {
			n.svcMu.Lock()
			out := node.out
			n.svcMu.Unlock()
			for _, o := range drainOutputs(out) {
				progress = true
				if i == n.m && n.muteM.Load() {
					continue
				}
				if node.alive.Load() {
					n.route(i, o)
				}
			}
		}
		if !progress {
			time.Sleep(200 * time.Microsecond)
		}
	}
}

func (n *ltNet) deliver(j int, msg ConsensusMsg) {
	node := n.nodes[j]
	if !node.alive.Load() {
		return
	}
	if j == n.m {
		n.mu.Lock()
		inbox := n.inbox
		n.mu.Unlock()
		if inbox != nil {
			inbox(msg)
			return
		}
		e, _ := n.member()
		_ = e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
		return
	}
	_ = node.e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: msg})
}

func (n *ltNet) route(i int, o EngineOutput) {
	if i == n.m && o.Message != nil && (o.Type == OutputBroadcast || o.Type == OutputSendToValidator) {
		switch p := o.Message.Payload.(type) {
		case *Proposal:
			if int(p.Proposer) == n.m {
				n.mu.Lock()
				n.mProposals = append(n.mProposals, ltSigned{MsgProposal, p.View, p.BlockHash, time.Now()})
				n.mu.Unlock()
			}
		case *Vote:
			if int(p.Voter) == n.m {
				n.mu.Lock()
				n.mSigned = append(n.mSigned, ltSigned{MsgVote, p.View, p.BlockHash, time.Now()})
				n.mu.Unlock()
			}
		case *CommitVote:
			if int(p.Voter) == n.m {
				n.mu.Lock()
				n.mSigned = append(n.mSigned, ltSigned{MsgCommitVote, p.View, p.BlockHash, time.Now()})
				n.mu.Unlock()
			}
		}
	}
	switch o.Type {
	case OutputBroadcast:
		if n.onBroadcast != nil {
			n.onBroadcast(i, *o.Message)
		}
		if n.links != nil {
			n.flood(i, *o.Message, map[int]bool{})
			return
		}
		for j := range n.nodes {
			if j != i {
				n.deliver(j, *o.Message)
			}
		}
	case OutputSendToValidator:
		if n.links != nil {
			target := int(o.Target)
			n.directSent.Add(1)
			reached := map[int]bool{}
			direct := target == i || n.links(i, target)
			if direct {
				n.deliver(target, *o.Message)
			}
			n.flood(i, *o.Message, reached)
			if direct || reached[target] {
				n.directDelivered.Add(1)
			}
			return
		}
		n.deliver(int(o.Target), *o.Message)
	case OutputBlockCommitted:
		if i != n.m {
			if num, ok := n.net.number(o.Hash); ok {
				n.net.mu.Lock()
				if num > n.net.committed {
					n.net.committed = num
				}
				if n.net.firstCommit == nil {
					n.net.firstCommit = map[types.Hash]time.Time{}
				}
				if _, ok := n.net.firstCommit[o.Hash]; !ok {
					n.net.firstCommit[o.Hash] = time.Now()
				}
				n.net.mu.Unlock()
			}
			return
		}
		n.mu.Lock()
		drop := n.dropCommit != nil && n.dropCommit(o)
		if drop {
			n.dropped = append(n.dropped, o)
			n.droppedAt = append(n.droppedAt, time.Now())
		} else {
			n.mCommits = append(n.mCommits, ltCommit{o.View, o.Hash, time.Now()})
		}
		n.mu.Unlock()
		if drop {
			return
		}
		_, s := n.member()
		s.handleOutput(o, time.Now())
	case OutputExecuteBlock:
		if i == n.m {
			_, s := n.member()
			s.handleOutput(o, time.Now())
		}
	}
}

// honestView is the highest view among the honest members.
func (n *ltNet) honestView() ViewNumber {
	var v ViewNumber
	for i, node := range n.nodes {
		if i != n.m && !n.out(i) && node.e.CurrentView() > v {
			v = node.e.CurrentView()
		}
	}
	return v
}

func (n *ltNet) honestParent() types.Hash {
	var parent QuorumCertificate
	for i, node := range n.nodes {
		if i == n.m || n.out(i) {
			continue
		}
		if lq := node.e.LockedQC(); lq.View >= parent.View {
			parent = lq
		}
	}
	return parent.BlockHash
}

func (n *ltNet) waitHonestPast(v ViewNumber, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		past := true
		for i, node := range n.nodes {
			if i != n.m && !n.out(i) && node.e.CurrentView() <= v {
				past = false
			}
		}
		if past {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

func (n *ltNet) timeoutAll() {
	n.mu.Lock()
	n.timeoutViews = append(n.timeoutViews, time.Now())
	n.mu.Unlock()
	for i, node := range n.nodes {
		if !node.alive.Load() {
			continue
		}
		e := node.e
		if i == n.m {
			e, _ = n.member()
		}
		_ = timeoutNow(e)
	}
}

// step runs one view: the leader proposes a new block on the honest lock
// (or, when the leader is M and M cannot build on it, every member times
// out). It returns the block, or nil for a timeout view.
func (n *ltNet) step() *ltBlock {
	n.t.Helper()
	v := n.honestView()
	leader := n.leaderFor(v)
	parent := n.honestParent()
	if parent == (types.Hash{}) {
		parent = n.net.genesis
	}
	if n.out(leader) {
		// A leader cut off from the fleet: its proposal reaches nobody.
		n.timeoutAll()
		n.waitHonestPast(v, 2*time.Second)
		return nil
	}
	if leader == n.m {
		e, _ := n.member()
		ok := n.nodes[n.m].alive.Load() && e.CurrentView() == v && n.chain.BlockApplied(parent, 0)
		if parent == (types.Hash{}) {
			ok = n.nodes[n.m].alive.Load() && e.CurrentView() == v
		}
		if ok && n.p1 {
			// The service's production gate (triggerBlockProduction).
			if reason := e.ProductionRefused(v); reason != "" {
				n.mu.Lock()
				n.refusedLead[reason]++
				n.mu.Unlock()
				ok = false
			}
		}
		if !ok {
			n.timeoutAll()
			n.waitHonestPast(v, 2*time.Second)
			return nil
		}
	}
	pnum, _ := n.net.number(parent)
	hdr := &block.Header{Number: uint256.NewInt(pnum + 1), ParentHash: parent, Difficulty: uint256.NewInt(1), Extra: []byte(fmt.Sprintf("lt-view-%d", v))}
	b := &ltBlock{hdr: hdr, hash: hdr.Hash(), parent: parent, number: pnum + 1, view: v}
	n.net.mu.Lock()
	n.net.byHash[b.hash] = b
	n.net.byNum[b.number] = b
	n.net.mu.Unlock()
	for i, node := range n.nodes {
		if i == n.m || !node.alive.Load() {
			continue
		}
		if n.p1 {
			// p1Smoke.imported: header view, deferred check, executed import.
			ltNoteHeader(node.e, b.hash, v, parent)
			_ = node.e.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: b.hash, ParentHash: parent})
			_ = node.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: b.hash, ParentHash: parent, Executed: true})
			continue
		}
		_ = node.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: b.hash, ParentHash: parent})
	}
	if n.nodes[n.m].alive.Load() && (n.withholdPush == nil || !n.withholdPush(b)) {
		n.chain.receive(b, "push")
	}
	le := n.nodes[leader].e
	if leader == n.m {
		le, _ = n.member()
	}
	crash := leader == n.m && n.crashOnLead != nil && n.crashOnLead(b)
	if crash {
		n.muteM.Store(true)
	}
	if err := le.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: b.hash}); err != nil {
		n.t.Logf("view %d: leader %d block ready: %v", v, leader, err)
	}
	if crash {
		n.stopMember()
		n.timeoutAll()
		n.waitHonestPast(v, 2*time.Second)
		return b
	}
	if !n.waitHonestPast(v, 2*time.Second) {
		n.t.Logf("view %d: no progress, timing out", v)
		n.timeoutAll()
		n.waitHonestPast(v, 2*time.Second)
	}
	return b
}

// run steps views for d, one view per gap, and returns the blocks made.
func (n *ltNet) run(d, gap time.Duration, each func(b *ltBlock)) []*ltBlock {
	var out []*ltBlock
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		t0 := time.Now()
		b := n.step()
		if b != nil {
			out = append(out, b)
			if each != nil {
				each(b)
			}
		}
		if rest := gap - time.Since(t0); rest > 0 {
			time.Sleep(rest)
		}
	}
	return out
}

func (n *ltNet) memberSignedSince(t0 time.Time) []ltSigned {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []ltSigned
	for _, s := range n.mSigned {
		if !s.at.Before(t0) {
			out = append(out, s)
		}
	}
	return out
}

func (n *ltNet) memberCommitsBetween(a, b time.Time) []ltCommit {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []ltCommit
	for _, c := range n.mCommits {
		if !c.at.Before(a) && c.at.Before(b) {
			out = append(out, c)
		}
	}
	return out
}

func (n *ltNet) honestHeight() uint64 {
	n.net.mu.Lock()
	defer n.net.mu.Unlock()
	return n.net.committed
}

func ltSkipShort(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("wall-time liveness scenario (30-60 s); skipped with -short")
	}
}

// memberCommitLag reports, for M's commits in [a, b), how long after the
// first honest member M committed the same block (median and max).
func (n *ltNet) memberCommitLag(a, b time.Time) (median, worst time.Duration, count int) {
	cs := n.memberCommitsBetween(a, b)
	n.net.mu.Lock()
	var lags []time.Duration
	for _, c := range cs {
		if t0, ok := n.net.firstCommit[c.hash]; ok {
			lags = append(lags, c.at.Sub(t0))
		}
	}
	n.net.mu.Unlock()
	if len(lags) == 0 {
		return 0, 0, 0
	}
	sort.Slice(lags, func(i, j int) bool { return lags[i] < lags[j] })
	return lags[len(lags)/2], lags[len(lags)-1], len(lags)
}

func (n *ltNet) timeoutsBetween(a, b time.Time) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, t := range n.timeoutViews {
		if !t.Before(a) && t.Before(b) {
			c++
		}
	}
	return c
}

// memberInStepAfter is how long after t M first committed a block within
// tol of the first honest commit of it (M back in step with the network).
func (n *ltNet) memberInStepAfter(t time.Time, tol time.Duration) time.Duration {
	cs := n.memberCommitsBetween(t, time.Now())
	n.net.mu.Lock()
	defer n.net.mu.Unlock()
	for _, c := range cs {
		if t0, ok := n.net.firstCommit[c.hash]; ok && c.at.Sub(t0) <= tol {
			return c.at.Sub(t)
		}
	}
	return -1
}

// leaderFor is the leader of view v under the honest engines' schedule
// (profile 1 uses leader tenure).
func (n *ltNet) leaderFor(v ViewNumber) int {
	for i, node := range n.nodes {
		if i != n.m {
			return int(LeaderForViewWithTenure(v, n.setup.vs, node.e.leaderTenure))
		}
	}
	return int(LeaderForView(v, n.setup.vs))
}

// memberUnexecutedVotes counts M's signed votes and commit votes, since t0,
// for blocks M had not applied when it signed them.
func (n *ltNet) memberUnexecutedVotes(t0 time.Time) (round1, commit int) {
	for _, s := range n.memberSignedSince(t0) {
		at, ok := n.chain.appliedTime(s.hash)
		if ok && !at.After(s.at) {
			continue
		}
		if s.kind == MsgVote {
			round1++
		} else {
			commit++
		}
	}
	return round1, commit
}
