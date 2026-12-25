// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"fmt"
	"math"
	gosync "sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

// On profile 1 a block from the topic is passed on only after its header was
// read alone and found sealed by the leader of the header's own view. A block
// proposed again in a later view keeps its header and its seal. What can't be
// judged here is ignored: the node fetches a block it needs by hash.

// blockSealChecker is the part of the consensus layer the gate asks.
type blockSealChecker interface {
	HeaderViewGate
	// CheckBlockProposer is the part of CheckBlockSeal that costs no signature.
	CheckBlockProposer(h block.IHeader) error
	CheckBlockSeal(h block.IHeader) error
	// LeaderIndex is the index of the validator that leads view, when known.
	LeaderIndex(view uint64) (int, bool)
	// NearViews is BlockNamer.NearViews.
	NearViews() (first, last uint64)
	// GossipViewWindow gives the lowest header view that is passed on, the
	// highest one without a certificate in h, and the highest one if the
	// certificate in h is right. It costs no signature and waits for no lock.
	GossipViewWindow(h block.IHeader) (low, sure, high uint64)
}

var (
	_ blockSealChecker = (*hotstuff.Service)(nil)
	_ blockSealChecker = (*hotstuff.DecideFollower)(nil)
)

// refusal says why a block that nobody asked for is not taken.
type refusal struct {
	why    string // label of the counter; empty: not counted
	reject bool   // the block breaks a rule its sender could check
	note   bool   // the block gave way: fetched once a certificate names it
	err    error
}

func rejected(err error) *refusal             { return &refusal{reject: true, err: err} }
func ignored(why string, err error) *refusal  { return &refusal{why: why, err: err} }
func givesWay(why string, err error) *refusal { return &refusal{why: why, note: true, err: err} }

// unaskedHeader is the header of a block that nobody asked for, after the checks
// that cost no signature.
type unaskedHeader struct {
	*block.Header
	c    blockSealChecker
	hash types.Hash
	view uint64
	low  uint64 // the lowest view that is passed on
	sure uint64 // up to this view its certificate isn't looked at
}

// cheapHeaderCheck compares fields, one after the other, before the header is
// hashed; no signature is checked and no lock of the engine waited for. The lower
// end of the window and the blocks already passed on concern the topic alone.
func (s *Service) cheapHeaderCheck(h *block.Header, topic bool) (*unaskedHeader, *refusal) {
	if _, err := requireHeaderNumber(h, "header number unavailable"); err != nil {
		return nil, rejected(err)
	}
	if len(h.Extra) > hotstuff.MaxProfile1ExtraLen {
		return nil, rejected(fmt.Errorf("extra data of %d bytes", len(h.Extra)))
	}
	// The gas limit is fixed on profile 1 (A23).
	if cc, ok := s.cfg.chain.(interface{ Config() *params.ChainConfig }); ok {
		if hs := cc.Config().HotStuff; hs != nil && hs.GasLimit != 0 && h.GasLimit != hs.GasLimit {
			return nil, rejected(fmt.Errorf("gas limit %d, the chain's is %d", h.GasLimit, hs.GasLimit))
		}
	}
	x := &unaskedHeader{Header: h}
	var ok bool
	if x.c, ok = s.headerViewGate().(blockSealChecker); !ok {
		return nil, ignored("no consensus layer", errors.New("no consensus layer to check the seal"))
	}
	if x.view, ok = x.c.HeaderView(h); !ok {
		return nil, ignored("no consensus layer", errors.New("no consensus engine to judge the view"))
	}
	if x.view == math.MaxUint64 {
		return nil, rejected(errors.New("no view in the header"))
	}
	if err := refusedHeader(s.cfg.chain, h); err != nil {
		return nil, ignored("void view", err)
	}
	low, sure, high := x.c.GossipViewWindow(h)
	if topic && x.view < low {
		return nil, ignored("stale", nil)
	}
	if err := x.c.CheckBlockProposer(h); err != nil {
		return nil, rejected(err)
	}
	x.low, x.sure, x.hash = low, sure, h.Hash()
	if x.view > high {
		return x, x.tooFar()
	}
	return x, nil
}

func (x *unaskedHeader) tooFar() *refusal {
	return givesWay("too far ahead", fmt.Errorf("header view %d is too far ahead to be judged", x.view))
}

// errFarView stands among the refused headers for one whose certificate doesn't
// lead to its view. It is judged again once this node's own view does.
var errFarView = errors.New("header view too far ahead")

// checkSeal checks the seal of x and then, if its view needs it, the certificate,
// once per header: its hash commits to both.
func (s *Service) checkSeal(ctx context.Context, lane blockLane, x *unaskedHeader) *refusal {
	g := &s.gossipSeals
	if r := g.refused(x); r != nil {
		return r
	}
	select {
	case g.slots[lane] <- struct{}{}:
		defer func() { <-g.slots[lane] }()
	case <-ctx.Done():
		return givesWay("no turn", ctx.Err())
	}
	if r := g.refused(x); r != nil { // by another copy, meanwhile
		return r
	}
	if err := x.c.CheckBlockSeal(x.Header); err != nil {
		g.bad.Add(x.hash, err)
		return rejected(err)
	}
	if x.view > x.sure && x.view > x.c.UnaskedViewLimit(x.Header) {
		g.bad.Add(x.hash, errFarView)
		return x.tooFar()
	}
	return nil
}

// validateBlockProfile1 judges a block from the topic on profile 1: the fields
// of the header, the seal, and only then the body, each decoded no sooner. A
// peer has one block at a time in the checks that cost something and a few that
// wait; what finds no room is ignored at no charge.
func (s *Service) validateBlockProfile1(ctx context.Context, pid peer.ID, msg *pubsub.Message) (pubsub.ValidationResult, error) {
	x, blk, r := s.judgeGossipBlock(ctx, pid, msg)
	if r == nil {
		msg.ValidatorData = blk
		log.Debug("Received block")
		return pubsub.ValidationAccept, nil
	}
	if r.why != "" {
		gossipBlocksNotTaken.WithLabelValues(r.why).Inc()
	}
	if r.note {
		s.noteGaveWay(pid, x.hash, !r.reject && x.view <= x.sure)
	}
	if r.reject {
		return s.refuseGossipBlock(pid, fmt.Errorf("gossip block: %w", r.err))
	}
	return pubsub.ValidationIgnore, r.err
}

func (s *Service) judgeGossipBlock(ctx context.Context, pid peer.ID, msg *pubsub.Message) (*unaskedHeader, *block.Block, *refusal) {
	topic, err := s.pubsubTopicFormat(msg)
	if err == nil && topic != p2p.BlockTopicFormat {
		err = errUnhandledTopic
	}
	if err != nil {
		return nil, nil, rejected(err)
	}
	head, total, err := encoder.DecodeSnappyHead(msg.Data, encoder.MaxGossipSize, maxHeaderBytes+32)
	if err != nil {
		return nil, nil, rejected(err)
	}
	h, err := peekHeadOfBlock(head, total)
	if err != nil {
		return nil, nil, rejected(err)
	}
	x, r := s.cheapHeaderCheck(h, true)
	if r != nil {
		return x, nil, r
	}

	// What is here already, or known. A block that is stored, or being imported
	// from a push, isn't passed on.
	number := h.Number.Uint64()
	if _, busy := s.pushInflight.Load(x.hash); busy || s.cfg.chain.HasBlock(x.hash, number) {
		return x, nil, ignored("", nil)
	}
	if s.hasBadBlock(x.hash) {
		return x, nil, ignored("known bad", nil)
	}
	if r := s.gossipSeals.refused(x); r != nil {
		return x, nil, r
	}
	passed := &s.passedBlocks
	if st := passed.state(x); st != passNew && (st != passFull || passed.warned(x)) {
		return x, nil, passed.refusal(st, x)
	}

	wire := uint64(len(msg.Data))
	if s.bodies.tooLong(total) || s.bodies.tooLongWire(wire) {
		return x, nil, givesWay("too long", errBodyTooLong)
	}
	place, ok := s.gossipSeals.enter(laneKey{pid, laneTopic})
	if !ok {
		return x, nil, givesWay("no place", errors.New("too many blocks of this peer wait for their check"))
	}
	defer place.leave()
	charge := s.chargeBody(pid, laneTopic, x.hash, wire)
	if charge == nil {
		charge = s.chargeOver(pid, x.hash, max(wire, total), x.view)
	}
	if charge == nil {
		return x, nil, givesWay("no room", errNoRoom)
	}
	handed := false
	defer func() {
		if !handed {
			s.bodyDone(charge)
		}
	}()
	if !place.wait(ctx) {
		return x, nil, givesWay("no turn", ctx.Err())
	}
	if passed.state(x) == passAgain { // another copy, meanwhile
		return x, nil, ignored("again", nil)
	}
	if r := s.checkSeal(ctx, laneTopic, x); r != nil {
		return x, nil, r
	}
	if r := passed.refusal(passed.state(x), x); r != nil {
		return x, nil, r
	}
	if s.hasBadBlock(h.ParentHash) {
		// The seal is right, so the mark is on a block that exists. What this
		// node knows of the parent the sender may not know.
		s.setBadBlock(ctx, x.hash)
		return x, nil, ignored("known bad", fmt.Errorf("block %#x has an invalid parent %#x", x.hash, h.ParentHash))
	}
	if err := captureArrivalTimeMetric(h.Time, time.Now(), s.futureTolerance()); err != nil {
		return x, nil, givesWay("too early", err)
	}

	// A body that doesn't decode or isn't the one the header commits to leaves no
	// mark on the hash, which belongs to the right body too.
	if size := max(wire, total); !s.growBody(charge, size, x.view) && !s.keepBody(charge, size, x.view) {
		return x, nil, givesWay("no room", errNoRoom)
	}
	release, ok := s.bodyWork.enter(ctx, bodyTurn{current: s.currentBody(h), member: s.ListedMember(pid)})
	if !ok {
		return x, nil, givesWay("no turn", ctx.Err())
	}
	defer release()
	raw := &rawSSZBytes{}
	if err := s.cfg.p2p.Encoding().DecodeGossip(msg.Data, raw); err != nil {
		return x, nil, &refusal{reject: true, note: true, err: err}
	}
	blk := new(block.Block)
	if err := rlp.DecodeBytes(raw.data, blk); err != nil {
		return x, nil, &refusal{reject: true, note: true, err: err}
	}
	if !s.bodyFits("gossip", blk) {
		return x, nil, &refusal{reject: true, note: true, err: errors.New("the body is not the one the header commits to")}
	}
	if s.cfg.chain.HasBlock(x.hash, number) {
		return x, nil, ignored("", nil)
	}
	// Copies in other encodings have other message ids. Only a block that passed
	// every check is noted: a copy with a wrong body keeps no other out. If the
	// parent is unknown the block is passed on too; the subscriber deals with it.
	if r := passed.refusal(passed.pass(x), x); r != nil {
		return x, nil, r
	}
	handed = true
	s.bodies.hand(charge, bodyHandover, func() { s.noteGaveWay(pid, x.hash, true) })
	return x, blk, nil
}

var errNoRoom = errors.New("no room for the body among those that came in unasked")

// errHeaderNotTaken marks the error of a pushed block that was dropped for its
// header.
var errHeaderNotTaken = errors.New("header not taken")

// pushedHeaderCheck is the check of a pushed block's header on profile 1, before
// its body is read. A block it doesn't take leaves no mark on its hash: the node
// fetches it by hash if it is named. The place is kept until the body is read.
// size bytes are charged for the body.
func (s *Service) pushedHeaderCheck(ctx context.Context, pid peer.ID, h *block.Header, size uint64) (*sealPlace, *bodyCharge, error) {
	x, r := s.cheapHeaderCheck(h, false)
	if r == nil && s.bodies.tooLong(size) {
		r = givesWay("too long", errBodyTooLong)
	}
	var place *sealPlace
	if r == nil {
		place, r = s.checkPushedSeal(ctx, pid, x)
	}
	if r == nil {
		if charge := s.chargeSealed(pid, place.key.lane, x.hash, size, x.view); charge != nil {
			return place, charge, nil
		}
		place.leave()
		r = givesWay("no room", errNoRoom)
	}
	if r.note {
		s.noteGaveWay(pid, x.hash, x.view <= x.sure)
	}
	return nil, nil, s.pushRefused(pid, r)
}

// pushRefused is the error for a pushed block that r refuses, counted and named
// for a member. A push charges nobody.
func (s *Service) pushRefused(pid peer.ID, r *refusal) error {
	if r.why != "" {
		pushedBlocksNotTaken.WithLabelValues(r.why).Inc()
	}
	if r.reject {
		_, _ = s.refuseGossipBlock(pid, r.err)
	}
	return errors.Join(errHeaderNotTaken, r.err)
}

func (s *Service) checkPushedSeal(ctx context.Context, pid peer.ID, x *unaskedHeader) (*sealPlace, *refusal) {
	if s.hasBadBlock(x.hash) {
		return nil, ignored("known bad", errors.New("known bad block"))
	}
	if r := s.gossipSeals.refused(x); r != nil {
		return nil, r
	}
	lane := lanePush
	if s.pushesOwnBlock(pid, x) {
		lane = laneLeader
	}
	place, ok := s.gossipSeals.enter(laneKey{pid, lane})
	if !ok {
		return nil, givesWay("no place", errors.New("too many blocks of this peer are being read"))
	}
	var r *refusal
	if place.wait(ctx) {
		r = s.checkSeal(ctx, lane, x)
		place.yield()
	} else {
		r = givesWay("no turn", ctx.Err())
	}
	if r != nil {
		place.leave()
		return nil, r
	}
	return place, nil
}

// pushesOwnBlock reports whether pid is the member that leads the view of x and
// this node's view or the next one. It needs the validator index of the member
// ("<index>=<peer id>" in the list).
func (s *Service) pushesOwnBlock(pid peer.ID, x *unaskedHeader) bool {
	index, ok := s.memberIndex(pid)
	if !ok {
		return false
	}
	leads := func(view uint64) bool {
		i, known := x.c.LeaderIndex(view)
		return known && i == index
	}
	first, _ := x.c.NearViews()
	return first != 0 && leads(x.view) && (leads(first) || leads(first+1))
}

// blockLane separates what may not hold each other back: the blocks a peer
// passes on from the topic, those it pushes, and the push of the leader's own
// block. Each has its places, its turn and its signature checks.
type blockLane uint8

const (
	laneTopic blockLane = iota
	lanePush
	laneLeader
	blockLanes
)

type laneKey struct {
	pid  peer.ID
	lane blockLane
}

const (
	// maxGossipSealChecks is how many headers of the block topic are checked at
	// one time. Votes and Timeouts have a topic and workers of their own; this
	// leaves them the cores.
	maxGossipSealChecks = 2
	// maxPushSealChecks is the same for the lanes of pushes, each.
	maxPushSealChecks = 1
	// maxGossipSealWaiting is how many blocks of one peer may be judged in a lane
	// or wait for it, with their bodies. One more gives way.
	maxGossipSealWaiting = 4
	// maxRefusedSeals bounds the remembered refusals. The consensus layer
	// remembers the headers that passed.
	maxRefusedSeals = 4096
)

var gossipBlocksNotTaken = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "n42_sync_gossip_block_not_taken_total",
	Help: "Blocks from the topic on profile 1 that were ignored at no charge to the sender, by reason.",
}, []string{"why"})

var pushedBlocksNotTaken = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "n42_sync_pushed_block_not_taken_total",
	Help: "Pushed blocks on profile 1 that were dropped by their header without breaking a rule, by reason.",
}, []string{"why"})

// gossipSeals bounds the work on blocks that nobody asked for.
type gossipSeals struct {
	once  gosync.Once
	slots [blockLanes]chan struct{} // the signature checks of all peers

	mu    gosync.Mutex
	peers map[laneKey]*sealTurns

	bad *lru.Cache[types.Hash, error]
}

// sealTurns are the blocks of one peer in a lane that are judged or wait for it.
type sealTurns struct {
	waiting int
	turn    chan struct{} // one block at a time, so no peer has every slot
}

func (g *gossipSeals) init() {
	g.once.Do(func() {
		g.slots = [blockLanes]chan struct{}{laneTopic: make(chan struct{}, maxGossipSealChecks),
			lanePush: make(chan struct{}, maxPushSealChecks), laneLeader: make(chan struct{}, maxPushSealChecks)}
		g.peers = map[laneKey]*sealTurns{}
		g.bad, _ = lru.New[types.Hash, error](maxRefusedSeals)
	})
}

// refused is what an earlier check of the same header found against it.
func (g *gossipSeals) refused(x *unaskedHeader) *refusal {
	g.init()
	err, known := g.bad.Get(x.hash)
	switch {
	case !known, err == errFarView && x.view <= x.sure:
		return nil
	case err == errFarView:
		return x.tooFar()
	}
	return rejected(err)
}

// sealPlace is the place of one block. It is kept until the block is judged.
type sealPlace struct {
	g      *gossipSeals
	key    laneKey
	p      *sealTurns
	inTurn bool
}

// enter takes a place. It reports false at once when the peer has its share.
func (g *gossipSeals) enter(key laneKey) (*sealPlace, bool) {
	g.init()
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.peers[key]
	if p == nil {
		p = &sealTurns{turn: make(chan struct{}, 1)}
		g.peers[key] = p
	}
	if p.waiting >= maxGossipSealWaiting {
		return nil, false
	}
	p.waiting++
	return &sealPlace{g: g, key: key, p: p}, true
}

// wait takes the turn of the peer. It reports false when ctx is done first.
func (l *sealPlace) wait(ctx context.Context) bool {
	select {
	case l.p.turn <- struct{}{}:
		l.inTurn = true
	case <-ctx.Done():
	}
	return l.inTurn
}

// yield gives the turn back and keeps the place.
func (l *sealPlace) yield() {
	if l.inTurn {
		l.inTurn = false
		<-l.p.turn
	}
}

func (l *sealPlace) leave() {
	l.yield()
	l.g.mu.Lock()
	defer l.g.mu.Unlock()
	if l.p.waiting--; l.p.waiting == 0 {
		delete(l.g.peers, l.key)
	}
}

// memberRejectLogEvery spaces the lines about blocks refused from members.
const memberRejectLogEvery = time.Minute

var memberBlockRejects = promauto.NewCounter(prometheus.CounterOpts{
	Name: "n42_sync_member_gossip_block_refused_total",
	Help: "Blocks from the topic refused on profile 1 that a listed consensus member passed on. The member is not charged.",
})

// gossipMembers are the listed consensus members. A block that one of them
// passed on and this node refuses isn't passed on, and the member keeps its
// score: an older version passes on what this one refuses.
type gossipMembers struct {
	mu      gosync.Mutex
	ids     map[peer.ID]int // the validator index, -1 when the list names none
	lastLog time.Time
}

// SetMemberPeers gives the peer ids of the consensus members and the validator
// index of those that have one in the list.
func (s *Service) SetMemberPeers(ids []peer.ID, indexes map[peer.ID]int) {
	set := make(map[peer.ID]int, len(ids))
	for _, id := range ids {
		set[id] = -1
		if i, ok := indexes[id]; ok {
			set[id] = i
		}
	}
	s.gossipMembers.mu.Lock()
	defer s.gossipMembers.mu.Unlock()
	s.gossipMembers.ids = set
}

func (s *Service) memberIndex(pid peer.ID) (int, bool) {
	s.gossipMembers.mu.Lock()
	defer s.gossipMembers.mu.Unlock()
	i, ok := s.gossipMembers.ids[pid]
	return i, ok && i >= 0
}

// ListedMember reports whether pid is a listed consensus member.
func (s *Service) ListedMember(pid peer.ID) bool {
	s.gossipMembers.mu.Lock()
	defer s.gossipMembers.mu.Unlock()
	_, ok := s.gossipMembers.ids[pid]
	return ok
}

// refuseGossipBlock is the result for a block of pid that breaks a rule its
// sender could check: a reject, which charges pid, or for a listed member of a
// profile-1 chain an ignore, which doesn't.
func (s *Service) refuseGossipBlock(pid peer.ID, err error) (pubsub.ValidationResult, error) {
	m := &s.gossipMembers
	m.mu.Lock()
	_, member := m.ids[pid]
	member = member && s.profile1Chain()
	line := member && time.Since(m.lastLog) >= memberRejectLogEvery
	if line {
		m.lastLog = time.Now()
	}
	m.mu.Unlock()
	if !member {
		return pubsub.ValidationReject, err
	}
	memberBlockRejects.Inc()
	if line {
		log.Warn("sync: block from a consensus member refused and not passed on; the member is not charged", "peer", pid, "err", err)
	}
	return pubsub.ValidationIgnore, err
}
