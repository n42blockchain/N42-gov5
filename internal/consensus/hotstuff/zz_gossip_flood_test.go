// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Flood test for the consensus gossip guard
// (docs/design/consensus-gossip-verify-before-forward.md sections 7, 9 and
// 10; internal/p2p/consensus_gossip_guard.go, gossip_guard.go). A timed
// measurement: run it only inside gov5's own perf SLOT.lock turn.
//
// LAYER: seven members, each a real p2p.Service (TCP on 127.0.0.1, the
// production pubsub options, message id, topic name and connection
// allowlist) in a full mesh. Six honest members run the real hotstuff
// consensus topic validator (registerConsensusTopicValidator, so inline and
// BLS-verifying when the guard is on) on a profile-1 H2-v4 engine with real
// BLS keys. The engines are not started: the view hint is advanced by the
// test, and the subscription is drained by a recorder instead of the
// handler, so what is measured is the gossip path alone (pubsub + the
// validator), and a slow engine cannot add drops of its own. The seventh
// member is Byzantine: it holds a member key and floods the topic.
//
// Run (about two minutes; not part of the ordinary suite):
//
//	N42_GOSSIP_FLOOD=1 go test -tags nosqlite,noboltdb ./internal/consensus/hotstuff/ \
//	    -run TestConsensusGossipFlood -count=1 -v -timeout 20m
//
// Optional: N42_GOSSIP_FLOOD_RATE (msgs/s, default 3500),
// N42_GOSSIP_FLOOD_VIEWS (default 20), N42_GOSSIP_FLOOD_VIEW_MS (default 1000).

package hotstuff

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

const (
	floodN         = 7
	floodByz       = floodN - 1
	floodWarmViews = 3 // views before the flood starts
	floodTailViews = 2 // views after it stops
)

func floodEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// floodP2P is alP2P plus the guard switch the node adapter forwards.
type floodP2P struct{ alP2P }

func (f floodP2P) ConsensusGossipGuardEnabled() bool { return f.svc.ConsensusGossipGuardEnabled() }

func (f floodP2P) SetConsensusSignerLane(decode func(string, []byte) (int, bool), peerIndex map[peer.ID]int) bool {
	return f.svc.SetConsensusSignerLane(decode, peerIndex)
}

// floodOpt selects the own-lane case: the flooder relays only (forged and
// rewrapped copies naming honest signers, none signed by itself) at the
// flood rate, which empties its relay lane, and publishes its own honest
// Vote, CommitVote and Timeout every view. ownLaneOff turns the guard's
// own-signed lane off on every member (the contrast run). The equivocation,
// re-sent Timeout and re-wrap cases are skipped in this mode.
type floodOpt struct {
	relayOnly  bool
	ownLaneOff bool
}

func floodNewP2P(t *testing.T, guard bool) *p2p.Service {
	t.Helper()
	dir := t.TempDir()
	cfg := &conf.P2PConfig{DataDir: dir, LocalIP: "127.0.0.1", MaxPeers: 40, NoDiscovery: true, ConsensusGossipGuard: guard}
	s, err := p2p.NewService(context.Background(), p1TestIdentity.GenesisHash, cfg, conf.NodeConfig{DataDir: dir})
	if err != nil {
		t.Fatalf("p2p.NewService: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Stop()
		_ = s.Host().Close()
	})
	return s
}

// floodKeys holds the per-view honest messages and certificates.
type floodKeys struct {
	setup *testSetup
	ref   *ConsensusEngine // signing domains (H2-v4)
}

func (k *floodKeys) sign(i int, msg []byte) []byte {
	return k.setup.keys[i].Sign(msg).Marshal()
}

func (k *floodKeys) aggregate(msg []byte, signers []int) ([]byte, []bool) {
	sigs := make([]common.Signature, 0, len(signers))
	bm := make([]bool, floodN)
	for _, i := range signers {
		sigs = append(sigs, k.setup.keys[i].Sign(msg))
		bm[i] = true
	}
	return bls.AggregateSignatures(sigs).Marshal(), bm
}

var floodQuorum = []int{0, 1, 2, 3, 4} // 2f+1 = 5 of 7, honest only

func floodBlock(v ViewNumber) types.Hash {
	var h types.Hash
	h[0] = 0xb1
	binary.BigEndian.PutUint64(h[8:], uint64(v))
	return h
}

func (k *floodKeys) voteQC(v ViewNumber) QuorumCertificate {
	sig, bm := k.aggregate(k.ref.voteSigningMessage(v, floodBlock(v)), floodQuorum)
	return QuorumCertificate{View: v, BlockHash: floodBlock(v), AggregateSignature: sig, Signers: bm}
}

func (k *floodKeys) commitQC(v ViewNumber) QuorumCertificate {
	sig, bm := k.aggregate(k.ref.commitSigningMessage(v, floodBlock(v)), floodQuorum)
	return QuorumCertificate{View: v, BlockHash: floodBlock(v), AggregateSignature: sig, Signers: bm}
}

func (k *floodKeys) tc(v ViewNumber, high QuorumCertificate) TimeoutCertificate {
	sig, bm := k.aggregate(k.ref.timeoutSigningMessage(v), floodQuorum)
	return TimeoutCertificate{View: v, AggregateSignature: sig, Signers: bm, HighQC: high}
}

// floodMsg is one honest message: its origin, wire bytes and content hash.
type floodMsg struct {
	origin int
	msg    *ConsensusMsg
	wire   []byte
	hash   [32]byte
}

func floodContentHash(t testing.TB, msg *ConsensusMsg) [32]byte {
	raw, err := EncodeConsensusMsg(msg)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(raw)
}

// honestView builds view v's honest burst: every honest member's Vote,
// CommitVote and Timeout, and the leader's Proposal, PrepareQCMsg, NewView
// and the Decide of v-1: 3*6 + 4 = 22, which with the Byzantine member's
// own three is the 3n+4 = 25 of section 3 rule 5.
func (k *floodKeys) honestView(t testing.TB, v ViewNumber, certs map[ViewNumber]QuorumCertificate) []floodMsg {
	return k.honestViewOpt(t, v, certs, false)
}

// honestViewOpt is honestView; noProposal leaves the proposal out (the
// equivocation view, where the Byzantine member proposes).
func (k *floodKeys) honestViewOpt(t testing.TB, v ViewNumber, certs map[ViewNumber]QuorumCertificate, noProposal bool) []floodMsg {
	leader := int(v % floodByz)
	b := floodBlock(v)
	var out []floodMsg
	add := func(origin int, m *ConsensusMsg) {
		wire := vtfGossipTB(t, m)
		out = append(out, floodMsg{origin: origin, msg: m, wire: wire, hash: floodContentHash(t, m)})
	}
	prev := certs[v-1]
	if !noProposal {
		add(leader, &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: v, BlockHash: b, JustifyQC: prev, Proposer: ValidatorIndex(leader),
			Signature: k.sign(leader, k.ref.proposalSigningMessage(v, b))}})
	}
	for i := 0; i < floodByz; i++ {
		add(i, &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: b, Voter: ValidatorIndex(i),
			Signature: k.sign(i, k.ref.voteSigningMessage(v, b))}})
	}
	add(leader, &ConsensusMsg{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: b, QC: certs[v]}})
	for i := 0; i < floodByz; i++ {
		add(i, &ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: v, BlockHash: b, Voter: ValidatorIndex(i),
			Signature: k.sign(i, k.ref.commitSigningMessage(v, b))}})
	}
	add(leader, &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: v - 1, BlockHash: floodBlock(v - 1), CommitQC: k.commitQC(v - 1)}})
	for i := 0; i < floodByz; i++ {
		add(i, &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: prev, Sender: ValidatorIndex(i),
			Signature: k.sign(i, k.ref.timeoutSigningMessage(v))}})
	}
	add(leader, &ConsensusMsg{Type: MsgNewView, Payload: &NewViewMsg{View: v, TimeoutCert: k.tc(v-1, certs[v-2]), Leader: ValidatorIndex(leader),
		Signature: k.sign(leader, k.ref.newViewSigningMessage(v))}})
	return out
}

func vtfGossipTB(t testing.TB, msg *ConsensusMsg) []byte {
	raw, err := EncodeConsensusMsg(msg)
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	if _, err := (&encoder.SszNetworkEncoder{}).EncodeGossip(&buf, &rawSSZMarshaler{data: raw}); err != nil {
		t.Fatal(err)
	}
	return []byte(buf.String())
}

// floodRecorder records, per honest member, the first arrival of each
// honest message (by content hash) through the subscription or the late
// (local-delivery) path.
type floodRecorder struct {
	mu       sync.Mutex
	pubAt    map[[32]byte]time.Time
	origin   map[[32]byte]int
	got      [floodN]map[[32]byte]time.Time
	other    [floodN]uint64 // non-honest deliveries (flood copies)
	viaLocal [floodN]uint64 // honest messages first seen on the local path
	eqViews  [2]ViewNumber
	// Re-wrap attack on member floodVictim's Timeout at attackView: the
	// highest HighQC view of it handed to each member's engine.
	attackView ViewNumber
	victimHigh [floodN]ViewNumber
	eqRoots    [2][floodN][3]map[string]struct{}
}

// floodVictim is the honest member whose Timeout the flooder re-wraps.
const floodVictim = 4

// noteVictim records the HighQC of the victim's attack-view Timeout handed
// to member i's engine (gossip delivery or the late path).
func (r *floodRecorder) noteVictim(i int, msg *ConsensusMsg) {
	tm, ok := msg.Payload.(*TimeoutMessage)
	if !ok || tm.Sender != floodVictim {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.attackView != 0 && tm.View == r.attackView && tm.HighQC.View > r.victimHigh[i] {
		r.victimHigh[i] = tm.HighQC.View
	}
}

// noteEq records a flooder proposal / vote / commit vote of the
// equivocation view delivered to member i.
func (r *floodRecorder) noteEq(i int, e *ConsensusEngine, msg *ConsensusMsg) {
	c := -1
	for n, v := range r.eqViews {
		if v != 0 && messageView(*msg) == v {
			c = n
		}
	}
	if c < 0 {
		return
	}
	k, _, _, signing := gossipGuardKey(e, msg)
	if k.signer != floodByz || signing == nil {
		return
	}
	slot := -1
	switch msg.Type {
	case MsgProposal:
		slot = 0
	case MsgVote:
		slot = 1
	case MsgCommitVote:
		slot = 2
	}
	if slot < 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.eqRoots[c][i][slot] == nil {
		r.eqRoots[c][i][slot] = map[string]struct{}{}
	}
	r.eqRoots[c][i][slot][string(signing)] = struct{}{}
}

func newFloodRecorder() *floodRecorder {
	r := &floodRecorder{pubAt: map[[32]byte]time.Time{}, origin: map[[32]byte]int{}}
	for i := range r.got {
		r.got[i] = map[[32]byte]time.Time{}
	}
	return r
}

func (r *floodRecorder) record(i int, h [32]byte, local bool) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.origin[h]; !ok {
		r.other[i]++
		return
	}
	if _, ok := r.got[i][h]; !ok {
		r.got[i][h] = now
		if local {
			r.viaLocal[i]++
		}
	}
}

type floodRun struct {
	name  string
	guard bool
	flood bool
	opt   floodOpt
	// Own-lane case: the flooder's own honest messages delivered to and
	// expected at each honest member (not in delivered/expected).
	ownDelivered [floodN]int
	ownExpected  [floodN]int
	rate         int
	views        int
	viewDur      time.Duration
	delivered    [floodN]int
	expected     [floodN]int
	lat          []time.Duration
	other        [floodN]uint64
	viaLocal     [floodN]uint64
	drops        [floodN]p2p.GossipDropCounts
	budget       [floodN]p2p.ConsensusGossipGuardStats
	guardSt      [floodN]gossipGuardStats

	// Equivocation cases (flood runs): at eqView[c] the flooder signs
	// three distinct proposals, votes and commit votes (two, then a
	// third). Case 0 is in the middle of the flood, case 1 in the first
	// quiet view after it, published mid-view.
	eqView      [2]ViewNumber
	eqForwarded [2][floodN][3]int // roots the guard forwarded per type (P, V, CV)
	eqDelivered [2][floodN][3]int // distinct roots delivered (gossip or late path)
	eqEvidence  [2][floodN]uint64 // engine OutputEquivocationDetected for the flooder (proposal)
	// eqVoteEvidence: the engine's non-leader side record evidence for the
	// flooder's votes and commit votes; eqLeader marks the view's leader
	// (whose leader-path tracker these unstarted engines do not run).
	eqVoteEvidence [2][floodN][2]uint64
	eqLeader       [2][floodN]bool
	// Timeout re-sent twice with a higher HighQC by member 0 at eqView.
	resendReforwards [floodN]int
	// Re-wrap attack (flood runs): at attackView the flooder re-wraps the
	// victim's Timeout with HighQC v and v+1 (burning both re-forwards),
	// then relays the victim's own copy with HighQC v+2 before the victim
	// publishes it. victimHigh is the highest HighQC of that Timeout
	// handed to each member's engine.
	attackView ViewNumber
	victimHigh [floodN]ViewNumber
	// Certificate-only case (amendment 2 point A, flood runs): at certView,
	// before the honest burst, the flooder publishes forged PrepareQC (at
	// certView) and Decide (at certView-1) copies. certRoots is the roots
	// each member's guard forwarded per type (PrepareQC, Decide): the
	// genuine one only. certDelivered: the genuine copy reached the member.
	certView      ViewNumber
	certRoots     [floodN][2]int
	certBadCert   [floodN]uint64 // guard BadCert delta over the certificate-only view
	certForgedN   int            // forged copies published
	certDelivered [floodN][2]bool
	sideStalls    [floodN]uint64 // side-record queue full (sender waited)
	floodSent     uint64
	floodWall     time.Duration
	wall          time.Duration

	// Snapshots at the start and end of the flood views.
	guardAtStart, guardAtEnd     [floodN]gossipGuardStats
	handlerAtStart, handlerAtEnd [floodN]time.Duration
	windowStart                  time.Time
	window                       time.Duration
}

// byzPool is the Byzantine member's material, pre-signed so the flood loop
// only encodes.
type byzPool struct {
	foreignSigs [][]byte // valid G2 points that verify for nothing they are put on
	own         map[ViewNumber][]*ConsensusMsg
}

func newByzPool(k *floodKeys, views int, first ViewNumber) *byzPool {
	p := &byzPool{own: map[ViewNumber][]*ConsensusMsg{}}
	for i := 0; i < 256; i++ {
		var r [32]byte
		_, _ = rand.Read(r[:])
		p.foreignSigs = append(p.foreignSigs, k.sign(floodByz, r[:]))
	}
	// Own validly signed messages: per view, equivocating votes and commit
	// votes for 12 random blocks, a timeout, and votes for the next 6
	// views (the far-future share).
	for v := first; v < first+ViewNumber(views); v++ {
		var list []*ConsensusMsg
		for j := 0; j < 12; j++ {
			var h types.Hash
			_, _ = rand.Read(h[:])
			list = append(list,
				&ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: h, Voter: floodByz, Signature: k.sign(floodByz, k.ref.voteSigningMessage(v, h))}},
				&ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: v, BlockHash: h, Voter: floodByz, Signature: k.sign(floodByz, k.ref.commitSigningMessage(v, h))}})
		}
		list = append(list, &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, Sender: floodByz, Signature: k.sign(floodByz, k.ref.timeoutSigningMessage(v))}})
		for d := ViewNumber(1); d <= 6; d++ {
			h := floodBlock(v + d)
			list = append(list, &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v + d, BlockHash: h, Voter: floodByz, Signature: k.sign(floodByz, k.ref.voteSigningMessage(v+d, h))}})
		}
		p.own[v] = list
	}
	return p
}

// floodCopy is flood message number seq for view v. Mix:
//   - 40%: forged signature: an honest member's Vote / CommitVote /
//     Proposal for view v naming a varied block, signed with a valid G2
//     point that is not that member's signature (full pairing cost);
//   - 30%: an honest message of view v with a valid signature, rewrapped
//     with an invalid carried certificate (a TC whose aggregate is a valid
//     point that does not verify), varied per copy;
//   - 30%: the Byzantine member's own validly signed messages:
//     equivocations at v and votes for future views.
func (p *byzPool) floodCopy(k *floodKeys, v ViewNumber, honest []floodMsg, seq uint64) *ConsensusMsg {
	sig := p.foreignSigs[seq%uint64(len(p.foreignSigs))]
	var h types.Hash
	h[0] = 0xf1
	binary.BigEndian.PutUint64(h[8:], seq)
	binary.BigEndian.PutUint64(h[16:], uint64(v))
	signer := ValidatorIndex(seq % floodByz)
	switch r := seq % 10; {
	case r < 4:
		switch seq % 3 {
		case 0:
			return &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: h, Voter: signer, Signature: sig}}
		case 1:
			return &ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: v, BlockHash: h, Voter: signer, Signature: sig}}
		default:
			return &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: v, BlockHash: h, Proposer: signer, Signature: sig,
				JustifyQC: QuorumCertificate{View: v - 1, BlockHash: floodBlock(v - 1), AggregateSignature: sig, Signers: make([]bool, floodN)}}}
		}
	case r < 7:
		if len(honest) == 0 {
			return nil
		}
		bad := &TimeoutCertificate{View: v - 1 - ViewNumber(seq%3), AggregateSignature: sig, Signers: append([]bool(nil), floodQuorumBitmap()...)}
		src := honest[seq%uint64(len(honest))].msg
		switch pl := src.Payload.(type) {
		case *Vote:
			c := *pl
			c.HighTC = bad
			return &ConsensusMsg{Type: MsgVote, Payload: &c}
		case *CommitVote:
			c := *pl
			c.HighTC = bad
			return &ConsensusMsg{Type: MsgCommitVote, Payload: &c}
		case *TimeoutMessage:
			c := *pl
			c.HighTC = bad
			return &ConsensusMsg{Type: MsgTimeout, Payload: &c}
		default:
			return nil
		}
	default:
		own := p.own[v]
		if len(own) == 0 {
			return nil
		}
		return own[seq%uint64(len(own))]
	}
}

func floodQuorumBitmap() []bool {
	bm := make([]bool, floodN)
	for _, i := range floodQuorum {
		bm[i] = true
	}
	return bm
}

func floodPct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	i := int(float64(len(d)-1) * p)
	return d[i]
}

// runFlood runs one configuration and returns its measurements.
func runFlood(t *testing.T, k *floodKeys, guard, flood bool, rate, views int, viewDur time.Duration, opt floodOpt) *floodRun {
	t.Helper()
	run := &floodRun{guard: guard, flood: flood, rate: rate, views: views, viewDur: viewDur, opt: opt}
	run.name = fmt.Sprintf("guard=%v flood=%v", guard, flood)
	if opt.relayOnly {
		run.name += fmt.Sprintf(" relay-only flood + flooder's own votes, own lane %v", !opt.ownLaneOff)
	}

	ps := make([]*p2p.Service, floodN)
	ids := make([]peer.ID, floodN)
	for i := range ps {
		ps[i] = floodNewP2P(t, guard)
		ids[i] = ps[i].Host().ID()
	}
	for _, s := range ps {
		s.SetConnectionAllowlist(ids, nil, nil)
		s.Start()
	}
	for i := range ps {
		for j := i + 1; j < floodN; j++ {
			alConnect(ps[i], ps[j])
		}
	}
	for i := range ps {
		for j := i + 1; j < floodN; j++ {
			alSettle(t, ps[i], ps[j], true)
		}
	}

	forkDigest := [4]byte{p1TestIdentity.GenesisHash[0], p1TestIdentity.GenesisHash[1], p1TestIdentity.GenesisHash[2], p1TestIdentity.GenesisHash[3]}
	enc := &encoder.SszNetworkEncoder{}
	topic := fmt.Sprintf(p2p.HotStuffConsensusTopicFormat, forkDigest) + enc.ProtocolSuffix()

	rec := newFloodRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	engines := make([]*ConsensusEngine, floodN)
	var handlerNs [floodN]atomic.Int64
	var sideStalls [floodN]atomic.Uint64
	var evidence [2][floodN]atomic.Uint64
	var voteEvidence [2][floodN][2]atomic.Uint64
	svcs := make([]*Service, floodN)
	topics := make([]*pubsub.Topic, floodN)
	for i := 0; i < floodN; i++ {
		th, err := ps[i].JoinTopic(topic)
		if err != nil {
			t.Fatal(err)
		}
		topics[i] = th
		if i == floodByz {
			// The Byzantine member subscribes (so it is in the mesh) and
			// runs no validator.
			sub, err := ps[i].SubscribeToTopic(topic, pubsub.WithBufferSize(consensusSubscriptionBuffer))
			if err != nil {
				t.Fatal(err)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					if _, err := sub.Next(ctx); err != nil {
						return
					}
				}
			}()
			continue
		}
		e, outCh := newTestEngine(t, k.setup, i)
		e.EnableH2V4(p1TestIdentity)
		e.SetProfile1(k.setup.vs)
		engines[i] = e
		sctx, scancel := context.WithCancel(ctx)
		s := &Service{engine: &HotStuff{chainConfig: vtfProfile1Config(), engine: e}, p2p: floodP2P{alP2P{ps[i]}}, ctx: sctx, cancel: scancel}
		svcs[i] = s
		// The member gate's "<index>=<peer id>" entries give the guard
		// each signer's peer id (own-copy preference).
		indexes := make(map[peer.ID]int, floodN)
		for j, id := range ids {
			indexes[id] = j
		}
		s.SetMemberGate(MemberGateConfig{Members: ids, Indexes: indexes})
		late, unregister := s.registerConsensusTopicValidator(topic, enc)
		if unregister == nil {
			t.Fatal("validator not registered")
		}
		t.Cleanup(unregister)
		if guard != (s.guard != nil) {
			t.Fatalf("member %d: guard %v, want %v", i, s.guard != nil, guard)
		}
		if opt.ownLaneOff {
			ps[i].SetConsensusSignerLane(nil, nil)
		}
		i := i
		// The non-leader side record runs on its own goroutine behind a
		// buffered channel: it takes e.mu (and BLS for unflagged copies),
		// which must not hold up the subscription loop's next arrival.
		side := make(chan floodSideItem, floodSideQueue)
		sideRecord := func(fs floodSideItem) {
			select {
			case side <- fs:
			default:
				sideStalls[i].Add(1) // counted, then waited for: no copy is lost
				side <- fs
			}
		}
		wg.Add(4)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case fs := <-side:
					floodSideRecord(e, fs.msg, fs.from, fs.verified)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case o := <-outCh:
					if o.Type == OutputEquivocationDetected && o.Validator == floodByz {
						for c, v := range run.eqView {
							if o.View != v {
								continue
							}
							switch o.EvidenceKind {
							case EvidenceKindVote:
								voteEvidence[c][i][0].Add(1)
							case EvidenceKindCommitVote:
								voteEvidence[c][i][1].Add(1)
							default:
								evidence[c][i].Add(1)
							}
						}
					}
				}
			}
		}()
		var guardLocal <-chan lateGossip // the guard's own hand-off queue
		if s.guard != nil {
			guardLocal = s.guard.local
		}
		go func() {
			defer wg.Done()
			for {
				var g lateGossip
				select {
				case <-ctx.Done():
					return
				case g = <-late:
				case g = <-guardLocal:
				}
				rec.noteEq(i, e, g.msg)
				rec.noteVictim(i, g.msg)
				rec.record(i, floodContentHash(t, g.msg), true)
				sideRecord(floodSideItem{msg: g.msg, from: string(g.from), verified: g.verified})
			}
		}()
		sub, err := ps[i].SubscribeToTopic(topic, pubsub.WithBufferSize(consensusSubscriptionBuffer))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			defer wg.Done()
			for {
				m, err := sub.Next(ctx)
				if err != nil {
					return
				}
				if m.ReceivedFrom == ps[i].Host().ID() {
					continue // own publish
				}
				dg, ok := m.ValidatorData.(*decodedGossip)
				if !ok || dg == nil {
					continue
				}
				// Handler model: the engine's serial gossip handler
				// verifies the signer's BLS signature of every delivered
				// message before using it (one pairing; carried
				// certificates hit its cache).
				t0 := time.Now()
				floodHandlerVerify(k, e, dg.msg)
				handlerNs[i].Add(int64(time.Since(t0)))
				rec.noteEq(i, e, dg.msg)
				rec.noteVictim(i, dg.msg)
				rec.record(i, floodContentHash(t, dg.msg), false)
				sideRecord(floodSideItem{msg: dg.msg, from: string(m.ReceivedFrom), verified: dg.verified})
			}
		}()
	}
	time.Sleep(3 * time.Second) // subscriptions propagate, the mesh grafts

	const first = ViewNumber(100)
	certs := map[ViewNumber]QuorumCertificate{}
	for v := first - 2; v < first+ViewNumber(views); v++ {
		certs[v] = k.voteQC(v)
	}
	floodStart := floodWarmViews
	floodEnd := views - floodTailViews
	eqJs := [2]int{floodStart + (floodEnd-floodStart)/2, floodEnd}
	eqJ := eqJs[0]
	for c, j := range eqJs {
		run.eqView[c] = first + ViewNumber(j)
	}
	const attackJ = 1
	run.attackView = first + attackJ
	rec.mu.Lock()
	rec.eqViews = run.eqView
	if flood {
		rec.attackView = run.attackView
	}
	rec.mu.Unlock()
	var attack [][]byte
	var victimOwn []byte
	if flood {
		v := run.attackView
		sig := k.sign(floodVictim, k.ref.timeoutSigningMessage(v))
		for _, high := range []ViewNumber{v, v + 1, v + 2} {
			w := vtfGossipTB(t, &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: certs[high], Sender: floodVictim, Signature: sig}})
			attack = append(attack, w)
		}
		victimOwn = attack[2]
	}
	// Certificate-only case: three forged copies per type, each a distinct
	// root, sent before the genuine ones (honest burst of certView).
	const certJ = attackJ + 1
	run.certView = first + certJ
	var certForged [][]byte
	if flood && !opt.relayOnly {
		v := run.certView
		b, d := floodBlock(v), floodBlock(v-1)
		zeroQC := certs[v]
		zeroQC.View = 0
		badQC := certs[v]
		badQC.AggregateSignature = k.sign(floodByz, []byte("forged"))
		zeroCQC := k.commitQC(v - 1)
		zeroCQC.View = 0
		for _, m := range []*ConsensusMsg{
			{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: b, QC: zeroQC}},
			{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: b, QC: k.commitQC(v)}}, // commit domain
			{Type: MsgPrepareQC, Payload: &PrepareQCMsg{View: v, BlockHash: b, QC: badQC}},
			{Type: MsgDecide, Payload: &Decide{View: v - 1, BlockHash: d, CommitQC: certs[v-1]}}, // vote domain
			{Type: MsgDecide, Payload: &Decide{View: v - 1, BlockHash: floodBlock(v - 5), CommitQC: k.commitQC(v - 1)}},
			{Type: MsgDecide, Payload: &Decide{View: v - 1, BlockHash: d, CommitQC: zeroCQC}},
			// Mismatched view (review B1(ii)): a genuine CommitQC of
			// another view inside a Decide of view v-1.
			{Type: MsgDecide, Payload: &Decide{View: v - 1, BlockHash: floodBlock(v - 2), CommitQC: k.commitQC(v - 2)}},
		} {
			certForged = append(certForged, vtfGossipTB(t, m))
		}
	}
	// Member 0 re-sends its eqView Timeout twice, each with a higher HighQC.
	var resend []floodMsg
	{
		v := run.eqView[0]
		sig := k.sign(0, k.ref.timeoutSigningMessage(v))
		for _, high := range []ViewNumber{v, v + 1} {
			m := &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: certs[high], Sender: 0, Signature: sig}}
			resend = append(resend, floodMsg{origin: 0, msg: m, wire: vtfGossipTB(t, m), hash: floodContentHash(t, m)})
		}
		// Expected only where it is sent (not in the own-lane case).
		rec.mu.Lock()
		for _, m := range resend {
			if !opt.relayOnly {
				rec.origin[m.hash] = 0
			}
		}
		rec.mu.Unlock()
	}
	var eqWires [2][][]byte
	for c := 0; flood && c < 2; c++ {
		v := run.eqView[c]
		for j := 0; j < 3; j++ {
			h := floodBlock(v)
			h[1] = 0xe0 + byte(j)
			eqWires[c] = append(eqWires[c],
				vtfGossipTB(t, &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{View: v, BlockHash: h, JustifyQC: certs[v-1], Proposer: floodByz,
					Signature: k.sign(floodByz, k.ref.proposalSigningMessage(v, h))}}),
				vtfGossipTB(t, &ConsensusMsg{Type: MsgVote, Payload: &Vote{View: v, BlockHash: h, Voter: floodByz,
					Signature: k.sign(floodByz, k.ref.voteSigningMessage(v, h))}}),
				vtfGossipTB(t, &ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: v, BlockHash: h, Voter: floodByz,
					Signature: k.sign(floodByz, k.ref.commitSigningMessage(v, h))}}))
		}
	}
	perView := make([][]floodMsg, views)
	for j := range perView {
		perView[j] = k.honestViewOpt(t, first+ViewNumber(j), certs, j == eqJs[0] || j == eqJs[1])
		rec.mu.Lock()
		for _, m := range perView[j] {
			rec.origin[m.hash] = m.origin
		}
		rec.mu.Unlock()
	}
	var pool *byzPool
	if flood {
		pool = newByzPool(k, views, first)
	}
	// The flooder's own honest messages per view (own-lane case).
	byzOwn := make([][]floodMsg, views)
	if opt.relayOnly {
		for j := range byzOwn {
			v := first + ViewNumber(j)
			b := floodBlock(v)
			for _, m := range []*ConsensusMsg{
				{Type: MsgVote, Payload: &Vote{View: v, BlockHash: b, Voter: floodByz, Signature: k.sign(floodByz, k.ref.voteSigningMessage(v, b))}},
				{Type: MsgCommitVote, Payload: &CommitVote{View: v, BlockHash: b, Voter: floodByz, Signature: k.sign(floodByz, k.ref.commitSigningMessage(v, b))}},
				{Type: MsgTimeout, Payload: &TimeoutMessage{View: v, HighQC: certs[v-1], Sender: floodByz, Signature: k.sign(floodByz, k.ref.timeoutSigningMessage(v))}},
			} {
				byzOwn[j] = append(byzOwn[j], floodMsg{origin: floodByz, msg: m, wire: vtfGossipTB(t, m), hash: floodContentHash(t, m)})
			}
			rec.mu.Lock()
			for _, m := range byzOwn[j] {
				rec.origin[m.hash] = floodByz
			}
			rec.mu.Unlock()
		}
	}

	var curHonest atomic.Pointer[[]floodMsg]
	var curView atomic.Uint64
	var floodOn atomic.Bool
	var sent atomic.Uint64
	floodDone := make(chan struct{})
	var floodWall time.Duration
	if flood {
		go func() {
			defer close(floodDone)
			const tick = 5 * time.Millisecond
			tk := time.NewTicker(tick)
			defer tk.Stop()
			var seq uint64
			var started time.Time
			for {
				select {
				case <-ctx.Done():
					return
				case <-tk.C:
				}
				if !floodOn.Load() {
					if !started.IsZero() {
						floodWall = time.Since(started)
						return
					}
					continue
				}
				if started.IsZero() {
					started = time.Now()
				}
				v := ViewNumber(curView.Load())
				var honest []floodMsg
				if hp := curHonest.Load(); hp != nil {
					honest = *hp
				}
				// Paced on elapsed time, so ticker jitter does not lower
				// the rate.
				due := uint64(time.Since(started).Seconds() * float64(rate))
				for sent.Load() < due {
					seq++
					if opt.relayOnly && seq%10 >= 7 {
						continue // no copies signed by the flooder itself
					}
					m := pool.floodCopy(k, v, honest, seq)
					if m == nil {
						continue
					}
					if err := topics[floodByz].Publish(ctx, vtfGossipTB(t, m)); err != nil {
						return
					}
					sent.Add(1)
				}
			}
		}()
	} else {
		close(floodDone)
	}

	start := time.Now()
	for j := 0; j < views; j++ {
		v := first + ViewNumber(j)
		viewStart := time.Now()
		for i := 0; i < floodByz; i++ {
			engines[i].viewHint.Store(uint64(v))
		}
		curView.Store(uint64(v))
		if flood {
			floodOn.Store(j >= floodStart && j < floodEnd)
		}
		if j == floodStart || j == floodEnd {
			for i := 0; i < floodByz; i++ {
				if svcs[i].guard != nil {
					st := svcs[i].guard.stats()
					if j == floodStart {
						run.guardAtStart[i] = st
					} else {
						run.guardAtEnd[i] = st
					}
				}
				if j == floodStart {
					run.handlerAtStart[i] = time.Duration(handlerNs[i].Load())
				} else {
					run.handlerAtEnd[i] = time.Duration(handlerNs[i].Load())
				}
			}
			if j == floodStart {
				run.windowStart = time.Now()
			} else {
				run.window = time.Since(run.windowStart)
			}
		}
		if j == certJ {
			run.certForgedN = len(certForged)
			for i := 0; i < floodByz; i++ {
				if g := svcs[i].guard; g != nil {
					run.certBadCert[i] = g.stats().BadCert
				}
			}
			for _, w := range certForged {
				if err := topics[floodByz].Publish(ctx, w); err != nil {
					t.Errorf("forged certificate-only publish: %v", err)
				}
			}
			time.Sleep(50 * time.Millisecond) // forged copies arrive first
		}
		// Each honest member publishes its own messages of the burst.
		var pw sync.WaitGroup
		for i := 0; i < floodByz; i++ {
			i := i
			pw.Add(1)
			go func() {
				defer pw.Done()
				for _, m := range perView[j] {
					if m.origin != i {
						continue
					}
					rec.mu.Lock()
					rec.pubAt[m.hash] = time.Now()
					rec.mu.Unlock()
					if err := topics[i].Publish(ctx, m.wire); err != nil {
						t.Errorf("member %d publish: %v", i, err)
					}
				}
			}()
		}
		pw.Wait()
		hv := perView[j]
		curHonest.Store(&hv)
		// Own-lane case: the flooder's own honest messages, mid-view, while
		// its relay lane is empty.
		if opt.relayOnly {
			time.Sleep(viewDur / 4)
			for _, m := range byzOwn[j] {
				rec.mu.Lock()
				rec.pubAt[m.hash] = time.Now()
				rec.mu.Unlock()
				if err := topics[floodByz].Publish(ctx, m.wire); err != nil {
					t.Errorf("flooder own publish: %v", err)
				}
			}
		}
		if flood && j == attackJ && !opt.relayOnly {
			// The victim's burst Timeout (HighQC v-1) is the first copy;
			// the flooder burns both re-forwards, then relays the
			// victim's highest copy before the victim sends it.
			for _, w := range attack {
				time.Sleep(30 * time.Millisecond)
				if err := topics[floodByz].Publish(ctx, w); err != nil {
					t.Errorf("attack publish: %v", err)
				}
			}
			time.Sleep(50 * time.Millisecond)
			if err := topics[floodVictim].Publish(ctx, victimOwn); err != nil {
				t.Logf("victim publish (a duplicate by now): %v", err)
			}
		}
		for c, ej := range eqJs {
			if j != ej || !flood || opt.relayOnly {
				continue
			}
			if c == 1 {
				// Quiet view: mid-view, after the flooder's budget refilled.
				time.Sleep(viewDur / 2)
			}
			// Equivocation: two distinct roots, then a third, per type.
			for n, w := range eqWires[c] {
				if n == 6 {
					time.Sleep(50 * time.Millisecond)
				}
				if err := topics[floodByz].Publish(ctx, w); err != nil {
					t.Errorf("flooder equivocation publish: %v", err)
				}
			}
		}
		if j == eqJ && !opt.relayOnly {
			// Member 0 re-sends its Timeout with a higher HighQC, twice.
			for _, m := range resend {
				time.Sleep(100 * time.Millisecond)
				rec.mu.Lock()
				rec.pubAt[m.hash] = time.Now()
				rec.mu.Unlock()
				if err := topics[0].Publish(ctx, m.wire); err != nil {
					t.Errorf("member 0 re-send: %v", err)
				}
			}
		}
		if j == certJ+1 {
			for i := 0; i < floodByz; i++ {
				if g := svcs[i].guard; g != nil {
					run.certRoots[i][0] = g.forwardedRoots(guardKey{typ: MsgPrepareQC, view: run.certView, signer: guardCertOnlySigner})
					run.certRoots[i][1] = g.forwardedRoots(guardKey{typ: MsgDecide, view: run.certView - 1, signer: guardCertOnlySigner})
					run.certBadCert[i] = g.stats().BadCert - run.certBadCert[i]
				}
			}
		}
		for c, ej := range eqJs {
			if j != ej+1 {
				continue
			}
			// The eqView keys, before they are pruned.
			for i := 0; i < floodByz; i++ {
				g := svcs[i].guard
				if g == nil {
					continue
				}
				for slot, typ := range []ConsensusMsgType{MsgProposal, MsgVote, MsgCommitVote} {
					run.eqForwarded[c][i][slot] = g.forwardedRoots(guardKey{typ: typ, view: run.eqView[c], signer: floodByz})
				}
				if c == 0 {
					run.resendReforwards[i] = g.reforwardsOf(guardKey{typ: MsgTimeout, view: run.eqView[0], signer: 0},
						string(k.ref.timeoutSigningMessage(run.eqView[0])))
				}
			}
		}
		if d := viewDur - time.Since(viewStart); d > 0 {
			time.Sleep(d)
		}
	}
	floodOn.Store(false)
	<-floodDone
	time.Sleep(2 * time.Second) // drain
	run.wall = time.Since(start)
	run.floodSent = sent.Load()
	run.floodWall = floodWall

	rec.mu.Lock()
	for i := 0; i < floodByz; i++ {
		for h, o := range rec.origin {
			if o == i {
				continue
			}
			if o == floodByz {
				run.ownExpected[i]++
				if _, ok := rec.got[i][h]; ok {
					run.ownDelivered[i]++
				}
				continue
			}
			run.expected[i]++
			if at, ok := rec.got[i][h]; ok {
				run.delivered[i]++
				run.lat = append(run.lat, at.Sub(rec.pubAt[h]))
			}
		}
		run.other[i] = rec.other[i]
		run.viaLocal[i] = rec.viaLocal[i]
		run.sideStalls[i] = sideStalls[i].Load()
		for _, m := range perView[certJ] {
			slot := -1
			switch m.msg.Type {
			case MsgPrepareQC:
				slot = 0
			case MsgDecide:
				slot = 1
			}
			if slot < 0 {
				continue
			}
			_, got := rec.got[i][m.hash]
			run.certDelivered[i][slot] = got || m.origin == i
		}
		run.victimHigh[i] = rec.victimHigh[i]
		for c := range rec.eqRoots {
			for slot := range rec.eqRoots[c][i] {
				run.eqDelivered[c][i][slot] = len(rec.eqRoots[c][i][slot])
			}
			run.eqEvidence[c][i] = evidence[c][i].Load()
			for r := range voteEvidence[c][i] {
				run.eqVoteEvidence[c][i][r] = voteEvidence[c][i][r].Load()
			}
			if engines[i] != nil {
				run.eqLeader[c][i] = engines[i].isLeader(engines[i].myIndex, run.eqView[c], k.setup.vs)
			}
		}
	}
	rec.mu.Unlock()
	sort.Slice(run.lat, func(a, b int) bool { return run.lat[a] < run.lat[b] })
	for i := 0; i < floodN; i++ {
		run.drops[i] = ps[i].GossipDropCounters()
		if g := ps[i].ConsensusGossipGuard(); g != nil {
			run.budget[i] = g.Stats()
		}
		if svcs[i] != nil && svcs[i].guard != nil {
			run.guardSt[i] = svcs[i].guard.stats()
		}
	}
	cancel()
	wg.Wait()
	return run
}

// floodHandlerVerify is the handler model's cost: the signer's BLS
// signature, verified as the engine does after delivery.
//
// A verified proposal is then handed to the engine's proposal evidence hook
// (observeProposal, as processProposal does), which emits
// OutputEquivocationDetected for a second proposal of a view. Votes and
// commit votes go to the engine's non-leader side record (floodSideRecord);
// the leader-path tracker (equivocationTracker, filled by its batch flush)
// does not run in these unstarted engines, so the view's leader is not
// asserted.
func floodHandlerVerify(k *floodKeys, e *ConsensusEngine, msg *ConsensusMsg) {
	_, signer, sig, signing := gossipGuardKey(e, msg)
	if signing == nil {
		return
	}
	pk, err := k.setup.vs.GetPublicKey(signer)
	if err != nil || !VerifyBLSSignature(sig, pk, signing) {
		return
	}
	if p, ok := msg.Payload.(*Proposal); ok {
		e.mu.Lock()
		e.observeProposal(p, pk, signing)
		e.mu.Unlock()
	}
}

// floodSideItem is one delivered copy queued for floodSideRecord.
type floodSideItem struct {
	msg      *ConsensusMsg
	from     string
	verified bool
}

// floodSideQueue is the side-record queue per member.
const floodSideQueue = 1 << 14

// floodSideRecord hands a delivered vote or commit vote to the engine's
// non-leader side record, as processVote / processCommitVote do on a member
// that does not lead the vote's view, with the guard's verified flag.
func floodSideRecord(e *ConsensusEngine, msg *ConsensusMsg, from string, verified bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch p := msg.Payload.(type) {
	case *Vote:
		if !e.isLeader(e.myIndex, p.View, e.validatorSet()) {
			e.noteSideVote(false, p.View, p.Voter, p.BlockHash, p.Signature, from, verified)
		}
	case *CommitVote:
		if !e.isLeader(e.myIndex, p.View, e.validatorSet()) {
			e.noteSideVote(true, p.View, p.Voter, p.BlockHash, p.Signature, from, verified)
		}
	}
}

// floodBLSCost measures one individual BLS verification and one burst of
// the guard's checks on a cold certificate cache.
func floodBLSCost(t *testing.T, k *floodKeys) (perSig time.Duration, burst time.Duration, burstMsgs int, perAgg time.Duration) {
	t.Helper()
	pk := k.setup.pubKeys[0]
	msg := k.ref.voteSigningMessage(7, floodBlock(7))
	sig := k.sign(0, msg)
	const n = 300
	t0 := time.Now()
	for i := 0; i < n; i++ {
		if !VerifyBLSSignature(sig, pk, msg) {
			t.Fatal("verify")
		}
	}
	perSig = time.Since(t0) / n
	qc := k.voteQC(7)
	qmsg := k.ref.voteSigningMessage(qc.View, qc.BlockHash)
	t1 := time.Now()
	for i := 0; i < n; i++ {
		if _, err := checkQCAggregate(&qc, k.setup.vs, qmsg, "QC"); err != nil {
			t.Fatal(err)
		}
	}
	perAgg = time.Since(t1) / n

	e, _ := newTestEngine(t, k.setup, 0)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(k.setup.vs)
	e.viewHint.Store(50)
	certs := map[ViewNumber]QuorumCertificate{48: k.voteQC(48), 49: k.voteQC(49), 50: k.voteQC(50)}
	msgs := k.honestView(t, 50, certs)
	g := newGossipGuard()
	t2 := time.Now()
	for _, m := range msgs {
		if v := g.verdict(e, m.msg, "relay"); v != guardForward {
			t.Fatalf("honest %v: verdict %v", m.msg.Type, v)
		}
	}
	return perSig, time.Since(t2), len(msgs), perAgg
}

// floodSlotLock is the perf box's slot lock (perf/RULES.md): while another
// client holds it, nobody else runs tests.
const floodSlotLock = "/data/n42-build/perf/SLOT.lock/info"

// floodCheckSlot fails the test when another client holds the perf slot,
// so a run inside someone else's slot can never look like a pass.
func floodCheckSlot(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile(floodSlotLock)
	if err != nil {
		return // no lock (or not this box)
	}
	var owner, cs string
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, "owner="); ok {
			owner = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(l, "case="); ok {
			cs = strings.TrimSpace(v)
		}
	}
	if owner != "gov5" {
		t.Fatalf("perf SLOT.lock held by %q (case: %s): no tests during another client's slot", owner, cs)
	}
}

func TestConsensusGossipFlood(t *testing.T) {
	floodCheckSlot(t)
	if os.Getenv("N42_GOSSIP_FLOOD") != "1" {
		t.Skip("set N42_GOSSIP_FLOOD=1: two-minute flood measurement on real libp2p")
	}
	rate := floodEnvInt("N42_GOSSIP_FLOOD_RATE", 3500)
	views := floodEnvInt("N42_GOSSIP_FLOOD_VIEWS", 20)
	viewDur := time.Duration(floodEnvInt("N42_GOSSIP_FLOOD_VIEW_MS", 1000)) * time.Millisecond

	setup := newTestSetup(t, floodN)
	ref, _ := newTestEngine(t, setup, 0)
	ref.EnableH2V4(p1TestIdentity)
	k := &floodKeys{setup: setup, ref: ref}

	perSig, burst, burstMsgs, perAgg := floodBLSCost(t, k)

	var runs []*floodRun
	for _, c := range []struct {
		guard, flood bool
		opt          floodOpt
	}{
		{false, false, floodOpt{}}, {false, true, floodOpt{}}, {true, false, floodOpt{}}, {true, true, floodOpt{}},
		{true, true, floodOpt{relayOnly: true}}, {true, true, floodOpt{relayOnly: true, ownLaneOff: true}},
	} {
		r := runFlood(t, k, c.guard, c.flood, rate, views, viewDur, c.opt)
		runs = append(runs, r)
		floodReport(t, r)
	}

	budget := p2p.DefaultConsensusGossipBudget
	window := p2p.DefaultConsensusGossipWindow
	perMsg := perSig + perAgg // worst admitted flood copy: one signature + one failed certificate
	t.Logf("COST: one BLS verify %v; one aggregate (cert) verify %v; honest burst of %d messages (+3 Byzantine-own = 3n+4) through the guard, cold cert cache: %v (%v/msg)",
		perSig, perAgg, burstMsgs, burst, burst/time.Duration(burstMsgs))
	t.Logf("BOUND: budget %d msgs per %v per peer -> one flooding peer costs a member at most %d x %v = %v of validate time per %v (%.1f%% of one core)",
		budget, window, budget, perMsg, time.Duration(budget)*perMsg, window, 100*float64(time.Duration(budget)*perMsg)/float64(window))
	t.Logf("BOUND: all 6 peers at full budget: %d msgs per %v <= validate queue 1024; %v of validate time per %v",
		6*budget, window, time.Duration(6*budget)*perMsg, window)

	// Nit N-f: the side record never held up delivery in any timed leg.
	for _, r := range runs {
		for i := 0; i < floodByz; i++ {
			if r.sideStalls[i] != 0 {
				t.Errorf("%s: member %d side-record queue full %d times: latency may be contaminated", r.name, i, r.sideStalls[i])
			}
		}
	}

	// Own-lane case: the flooder empties its relay lane relaying, and its
	// own honest votes still reach every honest member, on its own-signed
	// lane. (The contrast run, lane off, is reported, not asserted.)
	lane := runs[4]
	for i := 0; i < floodByz; i++ {
		if lane.ownExpected[i] == 0 || lane.ownDelivered[i] != lane.ownExpected[i] {
			t.Errorf("own lane: member %d got %d of the flooder's %d own messages", i, lane.ownDelivered[i], lane.ownExpected[i])
		}
		if lane.delivered[i] != lane.expected[i] {
			t.Errorf("own lane: member %d delivered %d of %d honest messages", i, lane.delivered[i], lane.expected[i])
		}
	}
	if lane.budget[0].Dropped == 0 {
		t.Errorf("own lane: the flooder's relay lane was never exhausted at member 0")
	}

	// Pass criteria, guard on under flood.
	on, base := runs[3], runs[2]
	for i := 0; i < floodByz; i++ {
		if on.delivered[i] != on.expected[i] {
			t.Errorf("guard on, flood: member %d delivered %d of %d honest messages", i, on.delivered[i], on.expected[i])
		}
	}
	if p99, b := floodPct(on.lat, 0.99), floodPct(base.lat, 0.99); p99 > b+100*time.Millisecond && p99 > 2*b {
		t.Errorf("guard on, flood: honest p99 %v vs no-flood %v", p99, b)
	}
	// Equivocation, quiet view (case 1): exactly two roots forwarded per
	// type, every honest member holds both (gossip or late path), and the
	// engine's proposal evidence hook fired. In the flood (case 0) the
	// flooder's own budget limits which of its copies enter at all: there
	// at most two roots are forwarded, and every root any honest member
	// forwarded is held by every honest member.
	for i := 0; i < floodByz; i++ {
		for slot, name := range []string{"proposal", "vote", "commit vote"} {
			if n := on.eqForwarded[1][i][slot]; n != 2 {
				t.Errorf("guard on: member %d forwarded %d %s roots of the flooder at quiet view %d, want 2", i, n, name, on.eqView[1])
			}
			if n := on.eqDelivered[1][i][slot]; n < 2 {
				t.Errorf("guard on: member %d holds %d %s roots of the flooder at quiet view %d, want >= 2", i, n, name, on.eqView[1])
			}
			if n := on.eqForwarded[0][i][slot]; n > 2 {
				t.Errorf("guard on: member %d forwarded %d %s roots at flood view %d, want <= 2", i, n, name, on.eqView[0])
			}
			maxFwd := 0
			for x := 0; x < floodByz; x++ {
				maxFwd = max(maxFwd, on.eqForwarded[0][x][slot])
			}
			if on.eqDelivered[0][i][slot] < maxFwd {
				t.Errorf("guard on: member %d holds %d %s roots at flood view %d, but a member forwarded %d", i, on.eqDelivered[0][i][slot], name, on.eqView[0], maxFwd)
			}
		}
		if on.eqEvidence[1][i] == 0 {
			t.Errorf("guard on: member %d engine recorded no proposal equivocation of the flooder", i)
		}
		// Amendment 1 point 2: every non-leader records the flooder's vote
		// and commit-vote equivocation from the guard-verified copies,
		// whatever the forged copies did to the side record's bound.
		if !on.eqLeader[1][i] {
			for r, name := range []string{"vote", "commit vote"} {
				if on.eqVoteEvidence[1][i][r] != 1 {
					t.Errorf("guard on: non-leader member %d engine recorded %d %s equivocations of the flooder at quiet view %d, want 1",
						i, on.eqVoteEvidence[1][i][r], name, on.eqView[1])
				}
			}
		}
		// Re-sent Timeout: delivered (counted with the honest messages
		// above) and within the bound of 2.
		if i != 0 && (on.resendReforwards[i] < 0 || on.resendReforwards[i] > guardMaxReforwards) {
			t.Errorf("guard on: member %d re-forwards of the re-sent Timeout %d, want 0..%d", i, on.resendReforwards[i], guardMaxReforwards)
		}
		// Re-wrap attack: the victim's highest HighQC reaches every other
		// honest member's engine although its forward bound was burnt.
		if i != floodVictim && on.victimHigh[i] != on.attackView+2 {
			t.Errorf("guard on: member %d engine got the victim's Timeout with HighQC %d, want %d", i, on.victimHigh[i], on.attackView+2)
		}
		// Amendment 2 point A: forged certificate-only copies sent first
		// take no root slot; the genuine PrepareQC and Decide are the one
		// root forwarded and reach every honest member.
		for slot, name := range []string{"PrepareQC", "Decide"} {
			if slot == 0 && on.certBadCert[i] < uint64(on.certForgedN) {
				// Nit N-g: the forged copies reached this member's guard
				// and failed there (else the case passes vacuously).
				t.Errorf("guard on: member %d BadCert rose by %d over view %d, want >= %d forged copies", i, on.certBadCert[i], on.certView, on.certForgedN)
			}
			if n := on.certRoots[i][slot]; n != 1 {
				t.Errorf("guard on: member %d forwarded %d %s roots at view %d after forged copies, want 1 (the genuine)", i, n, name, on.certView)
			}
			if !on.certDelivered[i][slot] {
				t.Errorf("guard on: member %d never got the genuine %s of view %d after forged copies", i, name, on.certView)
			}
		}
		// Ruling item 3: the late-path hand-off is behind the inspector,
		// so it never exceeds what the per-peer budget admitted.
		if on.guardSt[i].LocalHandoff > on.budget[i].Admitted {
			t.Errorf("guard on: member %d handed %d to the late path, budget admitted %d", i, on.guardSt[i].LocalHandoff, on.budget[i].Admitted)
		}
	}
}

func floodReport(t *testing.T, r *floodRun) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "\n=== %s (views %d x %v", r.name, r.views, r.viewDur)
	if r.flood {
		rate := 0.0
		if r.floodWall > 0 {
			rate = float64(r.floodSent) / r.floodWall.Seconds()
		}
		fmt.Fprintf(&b, ", flood views %d-%d, target %d/s, published %d in %v = %.0f/s", floodWarmViews, r.views-floodTailViews-1, r.rate, r.floodSent, r.floodWall.Round(time.Millisecond), rate)
	}
	fmt.Fprintf(&b, ")\n")
	totalD, totalE := 0, 0
	for i := 0; i < floodByz; i++ {
		totalD += r.delivered[i]
		totalE += r.expected[i]
	}
	fmt.Fprintf(&b, "honest delivered %d/%d (lost %d); latency p50 %v p99 %v max %v (n=%d)\n", totalD, totalE, totalE-totalD,
		floodPct(r.lat, 0.5).Round(10*time.Microsecond), floodPct(r.lat, 0.99).Round(10*time.Microsecond), floodPct(r.lat, 1).Round(10*time.Microsecond), len(r.lat))
	fmt.Fprintf(&b, "%-4s %9s %6s %8s | %8s %8s %8s %8s %8s %8s %8s %8s | %8s %8s %8s | %7s %7s %7s %7s %7s %7s %9s %6s\n",
		"node", "honest", "local", "floodDlv", "budgDrop", "valQFull", "thrott", "ignored", "reject", "dup", "undeliv", "dropRPC",
		"validTot", "valBusy", "hdlBusy", "fwd", "badSig", "badCert", "dupKey", "future", "handoff", "blsAvg", "valAvg")
	for i := 0; i < floodN; i++ {
		d := r.drops[i]
		g := r.guardSt[i]
		honest := "-"
		if i < floodByz {
			honest = fmt.Sprintf("%d/%d", r.delivered[i], r.expected[i])
		}
		busy := 0.0
		if r.window > 0 {
			busy = 100 * (r.guardAtEnd[i].ValidateTime - r.guardAtStart[i].ValidateTime).Seconds() / r.window.Seconds()
		}
		hbusy := 0.0
		if r.window > 0 {
			hbusy = 100 * (r.handlerAtEnd[i] - r.handlerAtStart[i]).Seconds() / r.window.Seconds()
		}
		var blsAvg, valAvg time.Duration
		if g.BLSVerified > 0 {
			blsAvg = g.BLSTime / time.Duration(g.BLSVerified)
		}
		if g.Validated > 0 {
			valAvg = g.ValidateTime / time.Duration(g.Validated)
		}
		fmt.Fprintf(&b, "%-4d %9s %6d %8d | %8d %8d %8d %8d %8d %8d %8d %8d | %8d %7.1f%% %7.1f%% | %7d %7d %7d %7d %7d %7d %9v %6v\n",
			i, honest, r.viaLocal[i], r.other[i], r.budget[i].Dropped, d.QueueFull, d.Throttled, d.Ignored, d.Rejected, d.Duplicate,
			d.Undeliverable, d.DroppedOutboundRPC, d.Validated, busy, hbusy, g.Forward, g.BadSig, g.BadCert, g.DupKey, g.FarFuture, g.LocalHandoff,
			blsAvg.Round(time.Microsecond), valAvg.Round(time.Microsecond))
	}
	if r.opt.relayOnly {
		fmt.Fprintf(&b, "flooder's own Vote/CommitVote/Timeout delivered per member:")
		for i := 0; i < floodByz; i++ {
			fmt.Fprintf(&b, " %d/%d", r.ownDelivered[i], r.ownExpected[i])
		}
		fmt.Fprintf(&b, "; inspector own lane admitted/overflow/dropped per member:")
		for i := 0; i < floodByz; i++ {
			fmt.Fprintf(&b, " %d/%d/%d", r.budget[i].OwnAdmitted, r.budget[i].OwnOverflow, r.budget[i].OwnDropped)
		}
		b.WriteString("\n")
	}
	if r.flood && !r.opt.relayOnly {
		for c, what := range []string{"in the flood", "quiet view after the flood, mid-view"} {
			fmt.Fprintf(&b, "equivocation at view %d, %s (flooder: 2 then a 3rd distinct proposal, vote, commit vote):\n", r.eqView[c], what)
			for i := 0; i < floodByz; i++ {
				role := "non-leader"
				if r.eqLeader[c][i] {
					role = "leader (vote tracker not run)"
				}
				fmt.Fprintf(&b, "  member %d: roots forwarded P/V/CV %v, roots held P/V/CV %v, engine evidence P %d V/CV %v, %s\n",
					i, r.eqForwarded[c][i], r.eqDelivered[c][i], r.eqEvidence[c][i], r.eqVoteEvidence[c][i], role)
			}
		}
		fmt.Fprintf(&b, "side-record queue stalls per member: %v\n", r.sideStalls[:floodByz])
		fmt.Fprintf(&b, "certificate-only (%d forged PrepareQC/Decide first, view %d): genuine roots forwarded per member %v, delivered %v, BadCert delta %v\n",
			r.certForgedN, r.certView, r.certRoots[:floodByz], r.certDelivered[:floodByz], r.certBadCert[:floodByz])
		fmt.Fprintf(&b, "re-sent Timeout (member 0, view %d, HighQC raised twice) re-forwards counted per member: %v\n", r.eqView[0], r.resendReforwards[:floodByz])
		fmt.Fprintf(&b, "re-wrap attack on member %d's Timeout at view %d (want HighQC %d at the engine): highest HighQC handed to each engine %v\n",
			floodVictim, r.attackView, r.attackView+2, r.victimHigh[:floodByz])
	}
	fmt.Fprintf(&b, "guard detail: ")
	for i := 0; i < floodByz; i++ {
		g := r.guardSt[i]
		fmt.Fprintf(&b, "[%d] 2nd-root %d extra-root %d reforward %d own-copy %d local-deliver %d handoff %d/admitted %d  ", i, g.SecondRoot, g.ExtraRoot, g.Reforward, g.OwnCopy, g.LocalDeliver, g.LocalHandoff, r.budget[i].Admitted)
	}
	b.WriteString("\n")
	t.Log(b.String())
}
