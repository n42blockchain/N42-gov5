// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM42 transport: vector V13 (n42-rs 740373601, on origin/main a982be977,
// crates/n42/h2-consensus/testdata/profile1/AM42/consensus_msg.json, copied
// byte-identical into testdata/am42_consensus_msg_v13.json), the per-peer
// rate limit, the gossip seen-set, and the sender flag.

package hotstuff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/params"
)

// v13SHA256 pins testdata/am42_consensus_msg_v13.json (n42-rs main
// e48ae738c).
const v13SHA256 = "c1cdf7757fa86be02b6127f4ac03049d1f2352b6832b6e65e0cc5708d8565d6b"

type v13Message struct {
	Envelope         string `json:"envelope"`
	FramedRequest    string `json:"framedRequest"`
	SigningPreimage  string `json:"signingPreimage"`
	Signature        string `json:"signature"`
	HighQC           string `json:"highQc"`
	Note             string `json:"note"`
	Sender           int64  `json:"sender"`
	Voter            int64  `json:"voter"`
	View             uint64 `json:"view"`
	Kind             int    `json:"kind"`
	SignatureVariant string `json:"signatureNote"`
}

type v13Step struct {
	AtMs int64 `json:"atMs"`
	// ChecksInFlight is how many signature checks are already
	// running when the step arrives.
	ChecksInFlight int    `json:"checksInFlight"`
	Message        string `json:"message"`
	Peer           string `json:"peer"`
	Result         byte   `json:"result"`
	// ReceiverReady and CommitteeKnown (default true) are the
	// receiver's not-ready inputs (n42-52 ruling 2026-12-09).
	ReceiverReady  *bool `json:"receiverReady"`
	CommitteeKnown *bool `json:"committeeKnown"`
}

type v13Case struct {
	Name  string    `json:"name"`
	Note  string    `json:"note"`
	Steps []v13Step `json:"steps"`
}

// v13File lists every key of the vector. loadV13 decodes with
// DisallowUnknownFields, so a key added to the file that is not declared (and
// then consumed by a test) fails the load instead of being skipped.
type v13File struct {
	ChainID         uint64                `json:"chainId"`
	GenesisHash     string                `json:"genesisHash"`
	BaseEffMs       int64                 `json:"baseEffMs"`
	WindowMs        int64                 `json:"windowMs"`
	VerifySlots     int                   `json:"verifySlots"`
	VerifySlotsNote string                `json:"verifySlotsNote"`
	CaseNotes       string                `json:"caseNotes"`
	FramingNote     string                `json:"framingNote"`
	Generator       string                `json:"generator"`
	Protocol        string                `json:"protocol"`
	SignatureDst    string                `json:"signatureDst"`
	Standard        string                `json:"standard"`
	Vector          string                `json:"vector"`
	ReceiverOrder   []string              `json:"receiverOrder"`
	Results         map[string]string     `json:"results"`
	Messages        map[string]v13Message `json:"messages"`
	Sender          struct {
		BLSPublicKey string `json:"blsPublicKey"`
		BLSSecretKey string `json:"blsSecretKey"`
		Index        int    `json:"index"`
		Note         string `json:"note"`
	} `json:"sender"`
	Cases []v13Case `json:"cases"`
}

func loadV13(t *testing.T) *v13File {
	t.Helper()
	raw, err := os.ReadFile("testdata/am42_consensus_msg_v13.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != v13SHA256 {
		t.Fatalf("V13 sha256 %x, want %s", sum, v13SHA256)
	}
	v := new(v13File)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("V13 has a key the harness does not consume: %v", err)
	}
	return v
}

// v13Service is validator 0 of a 4-member profile-1 set whose member 1 is
// V13's test key, on chain 94's identity, in the timeout's view, with an
// empty receiver whose window is V13's.
func v13Service(t *testing.T, v *v13File) (*Service, *ConsensusEngine, chan EngineOutput) {
	t.Helper()
	return v13ServiceAt(t, v, ViewNumber(v.Messages["timeout"].View))
}

// v13ServiceAt is v13Service with the engine advanced to view instead.
func v13ServiceAt(t *testing.T, v *v13File, view ViewNumber) (*Service, *ConsensusEngine, chan EngineOutput) {
	t.Helper()
	setup := newTestSetup(t, 4)
	pk, err := bls.PublicKeyFromBytes(unhex(t, v.Sender.BLSPublicKey))
	if err != nil {
		t.Fatal(err)
	}
	setup.validators[v.Sender.Index].PublicKey = pk
	setup.pubKeys[v.Sender.Index] = pk
	setup.vs = NewValidatorSet(setup.validators, setup.f)
	base, _ := newTestServiceWithDB(t, setup)
	s, e, out := e7aService(t, setup, base)
	s.passed = newPassedMessages()
	var g types.Hash
	copy(g[:], unhex(t, v.GenesisHash))
	identity := H2V4ChainIdentity{ChainID: v.ChainID, GenesisHash: g}
	e.EnableH2V4(identity)
	e.SetProfile1(setup.vs)
	s.h2V4Identity = &identity
	e7aAdvance(t, e, view)
	drainOutputs(out)
	window := time.Duration(v.WindowMs) * time.Millisecond
	s.consensusMsgLimit = newConsensusMsgLimiter(func() time.Duration { return window })
	s.consensusMsgVerifySlots = make(chan struct{}, consensusMsgVerifyInFlight)
	return s, e, out
}

// The vector's framing, signing preimage and kind/view offsets are gov5's.
func TestConsensusMsgV13Wire(t *testing.T) {
	v := loadV13(t)
	if v.VerifySlots != consensusMsgVerifyInFlight {
		t.Fatalf("V13 verifySlots %d, gov5 bounds %d", v.VerifySlots, consensusMsgVerifyInFlight)
	}
	if v.WindowMs*2 != v.BaseEffMs {
		t.Fatalf("window %d ms is not base_eff/2 (%d ms)", v.WindowMs, v.BaseEffMs)
	}
	for name, m := range v.Messages {
		env := unhex(t, m.Envelope)
		var buf bytes.Buffer
		if err := p2p.WriteConsensusMsgRequest(&buf, env, ConsensusMsgMaxEnvelope); err != nil {
			t.Fatal(err)
		}
		// The framed bytes need not match n42-rs's: it writes an uncompressed
		// snappy chunk (type 0x01), gov5 a compressed one (0x00); both are the
		// same stream to a reader. The varint and the stream header must match,
		// and each side's request must read back to the envelope.
		if got, want := buf.Bytes()[:12], unhex(t, m.FramedRequest)[:12]; !bytes.Equal(got[:2], want[:2]) || !bytes.Equal(got[2:12], want[2:12]) {
			t.Fatalf("%s: varint or stream header %x, want %x", name, got, want)
		}
		if mine, err := p2p.ReadConsensusMsgRequest(bytes.NewReader(buf.Bytes()), ConsensusMsgMaxEnvelope); err != nil || !bytes.Equal(mine, env) {
			t.Fatalf("%s: own request reads back %v", name, err)
		}
		back, err := p2p.ReadConsensusMsgRequest(bytes.NewReader(unhex(t, m.FramedRequest)), ConsensusMsgMaxEnvelope)
		if err != nil || !bytes.Equal(back, env) {
			t.Fatalf("%s: read back %v", name, err)
		}
		var g types.Hash
		copy(g[:], unhex(t, v.GenesisHash))
		id := H2V4ChainIdentity{ChainID: v.ChainID, GenesisHash: g}
		// The corrupted case signs view + 1's preimage on purpose.
		if got := H2V4TimeoutSigningMessage(id, ViewNumber(m.View)); name == "timeout" && !bytes.Equal(got, unhex(t, m.SigningPreimage)) {
			t.Fatalf("%s: signing preimage %x", name, got)
		}
		if int(env[h2V4HeaderSize]) != m.Kind {
			t.Fatalf("%s: kind byte %d", name, env[h2V4HeaderSize])
		}
		env2, err := DecodeH2V4Envelope(env, id)
		if strings.HasSuffix(name, "_truncated") {
			// The valid envelope minus its last 2 bytes does not decode.
			if err == nil {
				t.Fatalf("%s: a truncated envelope decoded", name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: decode %v", name, err)
		}
		if int(env2.Message.Type) != m.Kind {
			t.Fatalf("%s: decoded kind %d, want %d", name, env2.Message.Type, m.Kind)
		}
		if vote, isVote := env2.Message.Payload.(*Vote); isVote {
			if int64(vote.Voter) != m.Voter {
				t.Fatalf("%s: decoded voter %d, want %d", name, vote.Voter, m.Voter)
			}
			continue
		}
		to, isTimeout := env2.Message.Payload.(*TimeoutMessage)
		if !isTimeout {
			// A NewView names neither sender nor voter in this file.
			continue
		}
		if uint64(to.View) != m.View || int64(to.Sender) != m.Sender {
			t.Fatalf("%s: decoded view %d sender %d", name, to.View, to.Sender)
		}
	}
	// An over-bound length is refused before decompressing.
	var big bytes.Buffer
	if err := p2p.WriteConsensusMsgRequest(&big, make([]byte, ConsensusMsgMaxEnvelope+1), ConsensusMsgMaxEnvelope+1); err != nil {
		t.Fatal(err)
	}
	if _, err := p2p.ReadConsensusMsgRequest(&big, ConsensusMsgMaxEnvelope); err == nil {
		t.Fatal("an envelope over the bound was read")
	}
}

// Every V13 case, from an empty receiver: the answer byte at each step.
func TestConsensusMsgV13Cases(t *testing.T) {
	v := loadV13(t)
	// The receiver's check order, as the vector pins it. Each stage is
	// exercised by a case (rate limit, decode/AM36, committee lookup, verify
	// slot, BLS, delivered set); the list itself must not change unseen.
	wantOrder := []string{
		"rate limit by transport peer id",
		"decode and stateless AM36",
		"committee lookup for the Timeout's view",
		"signer index against that committee",
		"verify slot",
		"BLS verify",
		"delivered-set check and fill",
		"engine",
	}
	if !reflect.DeepEqual(v.ReceiverOrder, wantOrder) {
		t.Fatalf("receiverOrder %q, harness knows %q", v.ReceiverOrder, wantOrder)
	}
	usedMsgs := map[string]bool{}
	nCases, nSteps := 0, 0
	for _, c := range v.Cases {
		nCases++
		t.Run(c.Name, func(t *testing.T) {
			s, _, _ := v13Service(t, v)
			t0 := time.Unix(1_800_000_000, 0)
			for i, st := range c.Steps {
				m, ok := v.Messages[st.Message]
				if !ok {
					t.Fatalf("step %d: unknown message %q", i, st.Message)
				}
				usedMsgs[st.Message] = true
				nSteps++
				if _, ok := v.Results[strconv.Itoa(int(st.Result))]; !ok {
					t.Fatalf("step %d: result %d is not in the vector's results table", i, st.Result)
				}
				for len(s.consensusMsgVerifySlots) < st.ChecksInFlight {
					s.consensusMsgVerifySlots <- struct{}{}
				}
				for len(s.consensusMsgVerifySlots) > st.ChecksInFlight {
					<-s.consensusMsgVerifySlots
				}
				// Not ready: the service is stopped. Unknown committee: the
				// lookup says so (a profile-1 receiver always knows it; the
				// real epoch lookup is covered by
				// TestConsensusMsgUnknownCommitteeAnswersBusy).
				ctx := s.ctx
				if st.ReceiverReady != nil && !*st.ReceiverReady {
					stopped, cancel := context.WithCancel(context.Background())
					cancel()
					s.ctx = stopped
				}
				if st.CommitteeKnown != nil && !*st.CommitteeKnown {
					setConsensusMsgCommitteeKnown(t, func(*ConsensusEngine, ViewNumber) bool { return false })
				}
				got := s.handleConsensusMsgAt(unhex(t, m.Envelope), peer.ID(st.Peer), t0.Add(time.Duration(st.AtMs)*time.Millisecond))
				s.ctx = ctx
				restoreConsensusMsgHooks()
				if got != st.Result {
					t.Fatalf("step %d (%s at +%d ms from %s): answer %d, want %d", i, st.Message, st.AtMs, st.Peer, got, st.Result)
				}
			}
		})
	}
	for name := range v.Messages {
		if !usedMsgs[name] {
			t.Errorf("message %q is not used by any step", name)
		}
	}
	// 15 cases and 28 steps in the current vector; a larger file must update
	// this on purpose, after its new cases are consumed above.
	if nCases != 15 || nSteps != 28 {
		t.Errorf("executed %d cases, %d steps; vector pinned 15 and 28", nCases, nSteps)
	}
}

// Gossip parity: the same native bytes decode and pass AM36 on the gossip
// path, and the engine accepts the valid Timeout and drops the corrupted
// one. After rpc delivered a Timeout, the gossip path ignores its copy.
func TestConsensusMsgGossipParityAndSeen(t *testing.T) {
	v := loadV13(t)
	s, e, _ := v13Service(t, v)
	var g types.Hash
	copy(g[:], unhex(t, v.GenesisHash))
	id := H2V4ChainIdentity{ChainID: v.ChainID, GenesisHash: g}
	valid, _ := DecodeH2V4Envelope(unhex(t, v.Messages["timeout"].Envelope), id)
	bad, _ := DecodeH2V4Envelope(unhex(t, v.Messages["timeout_corrupted_signature"].Envelope), id)
	for _, env := range []*H2V4Envelope{valid, bad} {
		if err := checkConsensusMsgFields(env.Message, e.p1SetHint.Load()); err != nil {
			t.Fatalf("AM36 fields: %v", err)
		}
	}
	if !e.VerifyTimeoutSignature(valid.Message.Payload.(*TimeoutMessage)) {
		t.Fatal("engine refuses the valid Timeout's signature")
	}
	if e.VerifyTimeoutSignature(bad.Message.Payload.(*TimeoutMessage)) {
		t.Fatal("engine accepts the corrupted signature")
	}
	if !s.passed.empty() {
		t.Fatal("recorded before delivery")
	}
	if got := s.handleConsensusMsgAt(unhex(t, v.Messages["timeout"].Envelope), "A", time.Now()); got != consensusMsgTaken {
		t.Fatalf("answer %d", got)
	}
	if give, forward, err := s.judgeMessage(e, valid.Message, "B", true); give || !forward || err != nil {
		t.Fatalf("gossip copy after the rpc: give %v, forward %v, err %v; want it passed on only", give, forward, err)
	}
	// The same claim with a false signature brings nothing new: neither used
	// nor passed on, and no signature check is spent on it.
	if give, forward, _ := s.judgeMessage(e, bad.Message, "B", true); give || forward {
		t.Fatalf("a gossip copy with a false signature: give %v, forward %v; want neither", give, forward)
	}
}

// One peer sending at many views exhausts only its own budget; another
// peer is still answered, and a key expires after the window.
func TestConsensusMsgLimiterPerPeerBudget(t *testing.T) {
	l := newConsensusMsgLimiter(func() time.Duration { return 6 * time.Second })
	t0 := time.Unix(1_800_000_000, 0)
	for i := 0; i < consensusMsgPeerKeys; i++ {
		if !l.allow("junk", consensusMsgKey{kind: 5, view: uint64(1000 + i)}, t0) {
			t.Fatalf("key %d refused inside the budget", i)
		}
	}
	if l.allow("junk", consensusMsgKey{kind: 5, view: 99999}, t0) {
		t.Fatal("a 17th live key was allowed")
	}
	if !l.allow("honest", consensusMsgKey{kind: 5, view: 7}, t0) {
		t.Fatal("another peer lost its slot to the junk peer")
	}
	if l.allow("honest", consensusMsgKey{kind: 5, view: 7}, t0.Add(5*time.Second)) {
		t.Fatal("repeat inside the window allowed")
	}
	if !l.allow("honest", consensusMsgKey{kind: 5, view: 7}, t0.Add(6*time.Second)) {
		t.Fatal("repeat after the window refused")
	}
	if !l.allow("junk", consensusMsgKey{kind: 5, view: 99999}, t0.Add(6*time.Second)) {
		t.Fatal("the junk peer's budget did not free after the window")
	}
}

// fakeConsensusMsgNet records what the sender sends.
type fakeConsensusMsgNet struct {
	peers []peer.ID
	mu    sync.Mutex
	sent  map[peer.ID][]byte
	done  chan struct{}
}

func (f *fakeConsensusMsgNet) ServeConsensusMsgs(func([]byte, peer.ID) byte) {}
func (f *fakeConsensusMsgNet) ConsensusMsgPeers() []peer.ID                  { return f.peers }
func (f *fakeConsensusMsgNet) SendConsensusMsg(_ context.Context, pid peer.ID, env []byte, _ time.Duration) (byte, error) {
	f.mu.Lock()
	f.sent[pid] = env
	f.mu.Unlock()
	f.done <- struct{}{}
	return consensusMsgTaken, nil
}

// A re-broadcast is marked Direct (the first send is not) and goes to every
// peer as the H2-v4 envelope the receiver decodes.
func TestConsensusMsgSenderMarksRebroadcast(t *testing.T) {
	setup := newTestSetup(t, 4)
	v := e7aFollowerView(t, setup)
	e, out, _ := e7aEngine(t, setup, v)
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	first := drainOutputs(out)
	if err := timeoutNow(e); err != nil {
		t.Fatal(err)
	}
	repeat := drainOutputs(out)
	direct := func(outs []EngineOutput) (n, d int) {
		for _, o := range outs {
			if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
				n++
				if o.Direct {
					d++
				}
			}
		}
		return
	}
	if n, d := direct(first); n != 1 || d != 0 {
		t.Fatalf("first Timeout: %d sent, %d direct; want 1, 0", n, d)
	}
	if n, d := direct(repeat); n != 1 || d != 1 {
		t.Fatalf("re-broadcast: %d sent, %d direct; want 1, 1", n, d)
	}

	id := H2V4ChainIdentity{ChainID: 94, GenesisHash: types.Hash{0x94}}
	net := &fakeConsensusMsgNet{peers: []peer.ID{"p1", "p2", "p3"}, sent: map[peer.ID][]byte{}, done: make(chan struct{}, 3)}
	s := &Service{ctx: context.Background(), h2V4Identity: &id, consensusMsgNet: net}
	var msg *ConsensusMsg
	for _, o := range repeat {
		if o.Message != nil && o.Message.Type == MsgTimeout {
			msg = o.Message
		}
	}
	s.sendConsensusMsgDirect(msg)
	for range net.peers {
		select {
		case <-net.done:
		case <-time.After(5 * time.Second):
			t.Fatal("a peer got nothing")
		}
	}
	for _, pid := range net.peers {
		env, err := DecodeH2V4Envelope(net.sent[pid], id)
		if err != nil || env.Message.Type != MsgTimeout || env.ChangesHash != (types.Hash{}) {
			t.Fatalf("%s: %v %+v", pid, err, env)
		}
	}
}

// The global backstop is sized from the connection limit: every connected
// peer can hold its full budget and the backstop still has room; junk ids
// beyond it are refused without touching a connected member's slot.
func TestConsensusMsgLimiterBackstopFromPeerLimit(t *testing.T) {
	if got := consensusMsgRateCapFor(0, consensusMsgPeerKeys); got != consensusMsgRateCapDefault {
		t.Fatalf("no limit: cap %d", got)
	}
	const limit = 4
	l := newConsensusMsgLimiter(func() time.Duration { return 6 * time.Second })
	l.cap = consensusMsgRateCapFor(limit, consensusMsgPeerKeys)
	t0 := time.Unix(1_800_000_000, 0)
	// 2 * limit peers (the churn margin) fill their whole budgets.
	for p := 0; p < 2*limit; p++ {
		for i := 0; i < consensusMsgPeerKeys; i++ {
			if !l.allow(peer.ID(rune('a'+p)), consensusMsgKey{kind: 5, view: uint64(i)}, t0) {
				t.Fatalf("peer %d key %d refused below the backstop", p, i)
			}
		}
	}
	if l.allow("extra", consensusMsgKey{kind: 5, view: 1}, t0) {
		t.Fatal("a peer beyond the sized backstop was allowed")
	}
	if !l.allow("extra", consensusMsgKey{kind: 5, view: 1}, t0.Add(6*time.Second)) {
		t.Fatal("the backstop did not free after the window")
	}
}

// Fresh peer ids cycled faster than the window fill the backstop; with a
// connectedness view, departed peers' entries are evicted (oldest first)
// and a connected member within its budget is still answered.
func TestConsensusMsgLimiterEvictsDepartedNotConnected(t *testing.T) {
	const limit = 2
	l := newConsensusMsgLimiter(func() time.Duration { return 6 * time.Second })
	l.cap = consensusMsgRateCapFor(limit, consensusMsgPeerKeys) // 64
	live := map[peer.ID]bool{"member": true}
	l.connected = func(p peer.ID) bool { return live[p] }
	t0 := time.Unix(1_800_000_000, 0)
	// The member holds 15 live keys of its own.
	for i := 0; i < consensusMsgPeerKeys-1; i++ {
		if !l.allow("member", consensusMsgKey{kind: 5, view: uint64(i)}, t0) {
			t.Fatal("member refused")
		}
	}
	// Junk ids, each connected while it sends, then gone: fill the rest.
	for p := 0; l.total < l.cap; p++ {
		id := peer.ID("junk" + string(rune('A'+p)))
		live[id] = true
		for i := 0; i < consensusMsgPeerKeys && l.total < l.cap; i++ {
			l.allow(id, consensusMsgKey{kind: 5, view: uint64(i)}, t0.Add(time.Duration(p)*time.Millisecond))
		}
		live[id] = false
	}
	if !l.allow("member", consensusMsgKey{kind: 5, view: 999}, t0.Add(time.Second)) {
		t.Fatal("a connected member within its budget was refused at a full backstop")
	}
	if len(l.peers["member"]) != consensusMsgPeerKeys {
		t.Fatalf("member entries %d: a connected peer's entry was evicted", len(l.peers["member"]))
	}
	if _, ok := l.peers["junkA"]; ok {
		t.Fatal("the oldest departed peer kept its entries")
	}
	// Without a connectedness view a full backstop still refuses.
	l2 := newConsensusMsgLimiter(func() time.Duration { return 6 * time.Second })
	l2.cap = consensusMsgPeerKeys
	for i := 0; i < consensusMsgPeerKeys; i++ {
		l2.allow("x", consensusMsgKey{kind: 5, view: uint64(i)}, t0)
	}
	if l2.allow("y", consensusMsgKey{kind: 5, view: 1}, t0) {
		t.Fatal("no connectedness view: a full backstop admitted a new key")
	}
}

// A refused signature changes nothing in the engine: no output, same
// view, nothing in the seen set.
func TestConsensusMsgBadSignatureLeavesEngineUnchanged(t *testing.T) {
	v := loadV13(t)
	s, e, out := v13Service(t, v)
	view := e.CurrentView()
	e.mu.Lock()
	tc := e.timeoutCollector
	e.mu.Unlock()
	if got := s.handleConsensusMsgAt(unhex(t, v.Messages["timeout_corrupted_signature"].Envelope), "A", time.Now()); got != consensusMsgInvalid {
		t.Fatalf("answer %d", got)
	}
	if outs := drainOutputs(out); len(outs) != 0 {
		t.Fatalf("%d engine outputs after a refused signature", len(outs))
	}
	e.mu.Lock()
	sameTC := e.timeoutCollector == tc
	e.mu.Unlock()
	if e.CurrentView() != view || !sameTC || !s.passed.empty() {
		t.Fatal("a refused signature changed the engine or the seen set")
	}
}

// The window is read from the live pacemaker on every request.
func TestConsensusMsgWindowFromLivePacemaker(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	w := consensusMsgWindow(e)
	pm := e.Pacemaker()
	if got, want := w(), pm.TimeoutDuration(0)/2; got != want || got == 0 {
		t.Fatalf("window %v, want %v", got, want)
	}
	pm.SetFixedBase(false)
	before := w()
	for i := 0; i < 64; i++ {
		pm.ObserveCommitLatency(time.Minute)
	}
	if got, want := w(), pm.TimeoutDuration(0)/2; got != want {
		t.Fatalf("window %v after the base moved, want %v", got, want)
	}
	if w() == before {
		t.Logf("effective base did not move under observed latency (window %v); equality still holds", before)
	}
}

// AM42 amended (n42-52 review C2): on a line a - b - c, b already has a
// Timeout from the transport. a's gossip copy is still forwarded to c, and
// b does not hand it to its engine again.
func TestConsensusMsgGossipForwardedAfterRPCDelivery(t *testing.T) {
	setup := newTestSetup(t, 4)
	mn := mocknet.New()
	t.Cleanup(func() { _ = mn.Close() })
	var hosts [3]*hsTP2P
	for i := range hosts {
		h, err := mn.GenPeer()
		if err != nil {
			t.Fatal(err)
		}
		hosts[i] = newHsTP2P(t, h)
	}
	if err := mn.LinkAll(); err != nil {
		t.Fatal(err)
	}
	a, b, c := hosts[0], hosts[1], hosts[2]
	for _, pair := range [][2]*hsTP2P{{a, b}, {b, c}} {
		if _, err := mn.ConnectPeers(pair[0].h.ID(), pair[1].h.ID()); err != nil {
			t.Fatal(err)
		}
	}
	const gossipTopic = "/n42/hotstuff/gossip"
	s := hsTNewWiredService(t, setup, 0, vtfP2P{b}, gossipTopic, "/n42/hotstuff/rpc")
	s.engine.chainConfig = vtfProfile1Config()
	eng := s.engine.Engine()
	eng.SetProfile1(setup.vs)
	s.wg.Add(1)
	go s.subscribeMessages()
	t.Cleanup(func() { s.cancel(); s.wg.Wait() })

	fullTopic := gossipTopic + s.engineEncodingSuffix()
	csub, err := c.SubscribeToTopic(fullTopic)
	if err != nil {
		t.Fatal(err)
	}
	atopic, err := a.joinTopic(fullTopic)
	if err != nil {
		t.Fatal(err)
	}
	hsTWaitForTopicPeer(t, atopic)
	ctopic, _ := c.joinTopic(fullTopic)
	hsTWaitForTopicPeer(t, ctopic)
	time.Sleep(1500 * time.Millisecond) // b's mesh forms on its heartbeat

	to := signedTimeout(eng, setup, eng.CurrentView(), 2, 2)
	msg := &ConsensusMsg{Type: MsgTimeout, Payload: to}
	wire, err := EncodeConsensusMsg(msg)
	if err != nil {
		t.Fatal(err)
	}
	s.passed.note(nameOf(msg), 0, false, time.Now()) // the transport delivered it

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data := vtfSnappy(t, wire)
	if err := a.PublishToTopic(ctx, fullTopic, data); err != nil {
		t.Fatal(err)
	}
	got, err := csub.Next(ctx)
	if err != nil {
		t.Fatalf("c never got the Timeout: rpc delivery suppressed gossip forwarding (%v)", err)
	}
	if !bytes.Equal(got.Data, data) || got.ReceivedFrom != peer.ID(b.h.ID()) {
		t.Fatalf("c got %x from %s, want the Timeout from b", got.Data, got.ReceivedFrom)
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.consensusMsgGossipForwardOnly.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := s.consensusMsgGossipForwardOnly.Load(); n != 1 {
		t.Fatalf("forward-only copies %d, want 1 (b handed the copy to its engine again)", n)
	}
}

// With every verify slot taken, a request is answered 2 and its budget
// entry stays recorded; a freed slot lets the next key through.
func TestConsensusMsgVerifySlotsBound(t *testing.T) {
	v := loadV13(t)
	s, _, _ := v13Service(t, v)
	for i := 0; i < consensusMsgVerifyInFlight; i++ {
		s.consensusMsgVerifySlots <- struct{}{}
	}
	t0 := time.Unix(1_800_000_000, 0)
	env := unhex(t, v.Messages["timeout"].Envelope)
	if got := s.handleConsensusMsgAt(env, "A", t0); got != consensusMsgRateLimited {
		t.Fatalf("answer %d with no free slot, want 2", got)
	}
	for i := 0; i < consensusMsgVerifyInFlight; i++ {
		<-s.consensusMsgVerifySlots
	}
	if got := s.handleConsensusMsgAt(env, "A", t0.Add(time.Second)); got != consensusMsgRateLimited {
		t.Fatalf("answer %d: the refused request's budget entry was not kept", got)
	}
	if got := s.handleConsensusMsgAt(env, "B", t0.Add(time.Second)); got != consensusMsgTaken {
		t.Fatalf("answer %d from another peer with a free slot", got)
	}
}

// A Timeout the engine discards (beyond its future window) is answered 0
// but not entered into the seen set, so a later gossip copy still reaches
// the engine.
func TestConsensusMsgSeenOnlyWhenKept(t *testing.T) {
	v := loadV13(t)
	s, _, _ := v13ServiceAt(t, v, ViewNumber(v.Messages["timeout"].View)-FutureViewWindow-1)
	if got := s.handleConsensusMsgAt(unhex(t, v.Messages["timeout"].Envelope), "A", time.Now()); got != consensusMsgTaken {
		t.Fatalf("answer %d", got)
	}
	if !s.passed.empty() {
		t.Fatal("a Timeout beyond the future window entered the seen set")
	}
	// Inside the window the engine keeps it, and the seen set is filled.
	s2, _, _ := v13ServiceAt(t, v, ViewNumber(v.Messages["timeout"].View)-1)
	if got := s2.handleConsensusMsgAt(unhex(t, v.Messages["timeout"].Envelope), "A", time.Now()); got != consensusMsgTaken {
		t.Fatalf("answer %d", got)
	}
	if s2.passed.empty() {
		t.Fatal("a kept future Timeout did not enter the seen set")
	}
}

// Chain 94's Profile-1 timers (blockIntervalMs 8000, baseTimeoutMs 6000,
// maxTimeoutMs 30000) give base_eff 6000 ms under AM46 (12000 under AM45),
// so the transport window is 3 s; it does not drift with observed latency.
// V13 is not regenerated (AM46 item 3): its baseEffMs 12000 and windowMs
// 6000 are explicit inputs, and the window stays base_eff/2 of the live
// base_eff.
func TestConsensusMsgWindowChain94(t *testing.T) {
	cfg := &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{
		BlockIntervalMs: p1FloorIntervalMs, BaseTimeoutMs: p1FloorBaseMs, MaxTimeoutMs: p1FloorMaxMs,
	}}
	base, maxT := cfg.HotStuffTimeoutsMs()
	setup := newTestSetup(t, 4)
	em := NewEpochManager(setup.vs)
	em.SetFixedSet()
	e := NewConsensusEngineWithEpochManager(0, setup.keys[0], em, base, maxT, make(chan EngineOutput, 64))
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	w := consensusMsgWindow(e)
	if got := w(); got != 3*time.Second {
		t.Fatalf("chain-94 window %v, want 3s (base_eff %d ms)", got, base)
	}
	for i := 0; i < 64; i++ {
		e.Pacemaker().ObserveCommitLatency(time.Minute)
	}
	if got := w(); got != 3*time.Second {
		t.Fatalf("chain-94 window drifted to %v under observed latency", got)
	}
	if v := loadV13(t); time.Duration(v.WindowMs)*time.Millisecond != 2*w() || uint64(v.BaseEffMs) != 2*base {
		t.Fatalf("V13 windowMs %d / baseEffMs %d are no longer AM45's chain-94 inputs (live window %v, base_eff %d)",
			v.WindowMs, v.BaseEffMs, w(), base)
	}
}

// scriptedConsensusMsgNet answers each send from a per-peer error script.
type scriptedConsensusMsgNet struct {
	mu        sync.Mutex
	peers     []peer.ID
	err       map[peer.ID]error
	calls     map[peer.ID]int
	supported map[peer.ID]bool
}

func (f *scriptedConsensusMsgNet) ServeConsensusMsgs(func([]byte, peer.ID) byte) {}
func (f *scriptedConsensusMsgNet) ConsensusMsgPeers() []peer.ID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]peer.ID(nil), f.peers...)
}
func (f *scriptedConsensusMsgNet) ConsensusMsgSupported(pid peer.ID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.supported[pid]
}
func (f *scriptedConsensusMsgNet) SendConsensusMsg(_ context.Context, pid peer.ID, _ []byte, _ time.Duration) (byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[pid]++
	return consensusMsgTaken, f.err[pid]
}

func (f *scriptedConsensusMsgNet) set(pid peer.ID, err error) {
	f.mu.Lock()
	f.err[pid] = err
	f.mu.Unlock()
}

// testClock is a manual clock safe for the sender goroutines.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type backoffRig struct {
	t     *testing.T
	ended atomic.Int64
	s     *Service
	net   *scriptedConsensusMsgNet
	clock *testClock
	wg    sync.WaitGroup
}

func newBackoffRig(t *testing.T, peers ...peer.ID) *backoffRig {
	id := H2V4ChainIdentity{ChainID: 94, GenesisHash: types.Hash{0x94}}
	r := &backoffRig{
		t:     t,
		net:   &scriptedConsensusMsgNet{peers: peers, err: map[peer.ID]error{}, calls: map[peer.ID]int{}, supported: map[peer.ID]bool{}},
		clock: &testClock{t: time.Unix(1_800_000_000, 0)},
	}
	r.s = &Service{ctx: context.Background(), h2V4Identity: &id, consensusMsgNet: r.net}
	r.s.consensusMsgSend.now = r.clock.Now
	r.s.consensusMsgSend.done = func() {
		r.ended.Add(1)
		r.wg.Done()
	}
	return r
}

func (r *backoffRig) callsOf(pid peer.ID) int {
	r.net.mu.Lock()
	defer r.net.mu.Unlock()
	return r.net.calls[pid]
}

// send runs one broadcast and waits until every send it started has ended
// and booked its outcome (the done hook runs after record).
func (r *backoffRig) send() {
	want := r.s.consensusMsgSend.admitPreview(r.net.ConsensusMsgPeers(), r.net.ConsensusMsgSupported)
	before := r.ended.Load()
	r.wg.Add(want)
	r.s.sendConsensusMsgDirect(&ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{}})
	settled := make(chan struct{})
	go func() { r.wg.Wait(); close(settled) }()
	select {
	case <-settled:
	case <-time.After(5 * time.Second):
		r.t.Fatalf("sends did not settle: expected %d, ended %d", want, r.ended.Load()-before)
	}
}

var errNA = fmt.Errorf("%w: na", ErrConsensusMsgUnsupported)

// An unsupported peer that never leaves the list is skipped, then probed
// after the mark expires (a second "na" re-marks it), and is sent to again
// at once when the peerstore reports the protocol; others are unaffected.
func TestConsensusMsgSenderUnsupportedExpiresAndSupportHook(t *testing.T) {
	r := newBackoffRig(t, "old", "new")
	r.net.set("old", errNA)
	for i := 0; i < 3; i++ {
		r.send()
	}
	if r.callsOf("old") != 1 || r.callsOf("new") != 3 {
		t.Fatalf("old %d new %d, want 1 and 3", r.callsOf("old"), r.callsOf("new"))
	}
	r.clock.Advance(consensusMsgBackoffMax + time.Second)
	r.send() // probe, "na" again: re-marked
	r.send()
	if r.callsOf("old") != 2 {
		t.Fatalf("old %d after expiry, want one probe (2)", r.callsOf("old"))
	}
	r.clock.Advance(consensusMsgBackoffMax + time.Second)
	r.net.set("old", nil) // upgraded
	r.send()
	r.send()
	if r.callsOf("old") != 4 {
		t.Fatalf("old %d, want it sent to again after the second expiry", r.callsOf("old"))
	}

	// The peerstore hook clears a fresh mark without waiting for expiry.
	r2 := newBackoffRig(t, "old")
	r2.net.set("old", errNA)
	r2.send()
	r2.send()
	r2.net.set("old", nil)
	r2.net.mu.Lock()
	r2.net.supported["old"] = true
	r2.net.mu.Unlock()
	r2.send()
	if r2.callsOf("old") != 2 {
		t.Fatalf("old %d, want 2: Supported must clear the mark", r2.callsOf("old"))
	}
}

// A peer that leaves the list and returns starts fresh.
func TestConsensusMsgSenderUnsupportedClearedOnReconnect(t *testing.T) {
	r := newBackoffRig(t, "old", "new")
	r.net.set("old", errNA)
	r.send()
	r.send()
	r.net.mu.Lock()
	r.net.peers = []peer.ID{"new"}
	r.net.mu.Unlock()
	r.send()
	r.net.mu.Lock()
	r.net.peers = []peer.ID{"old", "new"}
	r.net.mu.Unlock()
	r.net.set("old", nil)
	r.send()
	if r.callsOf("old") != 2 {
		t.Fatalf("old %d, want retried after reconnect", r.callsOf("old"))
	}
}

// Three unanswered sends back a peer off; after the period it is probed
// once, a failed probe doubles the period, an answer resets everything.
func TestConsensusMsgSenderBackoffAndReset(t *testing.T) {
	r := newBackoffRig(t, "slow", "ok")
	r.net.set("slow", errors.New("timeout"))
	for i := 0; i < consensusMsgFailLimit+1; i++ {
		r.send()
	}
	if r.callsOf("slow") != 3 || r.callsOf("ok") != 4 {
		t.Fatalf("slow %d ok %d, want 3 and 4", r.callsOf("slow"), r.callsOf("ok"))
	}
	r.clock.Advance(consensusMsgBackoffBase + time.Second)
	r.send() // probe fails: back-off doubles
	if r.callsOf("slow") != 4 {
		t.Fatalf("no probe after the back-off: %d", r.callsOf("slow"))
	}
	r.clock.Advance(consensusMsgBackoffBase + time.Second)
	r.send()
	if r.callsOf("slow") != 4 {
		t.Fatalf("doubled back-off not applied: %d", r.callsOf("slow"))
	}
	r.clock.Advance(consensusMsgBackoffBase)
	r.net.set("slow", nil)
	r.send() // probe answered
	r.send()
	if r.callsOf("slow") != 6 {
		t.Fatalf("answered peer not sent to every time: %d", r.callsOf("slow"))
	}
	// Two failures then an answer leave the counter at zero.
	r.net.set("slow", errors.New("reset"))
	r.send()
	r.send()
	r.net.set("slow", nil)
	r.send()
	r.net.set("slow", errors.New("reset"))
	r.send()
	r.send()
	r.send()
	r.send() // backed off
	if r.callsOf("slow") != 12 {
		t.Fatalf("slow %d, want 12: third failure after a reset must back off", r.callsOf("slow"))
	}
}

// Overlapping sends: only the probe's own outcome clears probing or doubles
// the back-off; a stale failure only counts; a second admit while a probe is
// in flight hands out nothing.
func TestConsensusMsgSendStateProbeOwnership(t *testing.T) {
	clock := &testClock{t: time.Unix(1_800_000_000, 0)}
	st := &consensusMsgSendState{now: clock.Now}
	list := []peer.ID{"p"}
	var stale []consensusMsgTarget
	for i := 0; i < consensusMsgFailLimit; i++ {
		ts, _ := st.admit(list, nil)
		stale = append(stale, ts...) // overlapping sends, all in flight
	}
	if len(stale) != consensusMsgFailLimit {
		t.Fatalf("%d sends admitted before any failure", len(stale))
	}
	for _, ts := range stale {
		st.record(ts, errors.New("timeout"))
	}
	if ts, sk := st.admit(list, nil); len(ts) != 0 || sk.backoff != 1 {
		t.Fatalf("backed-off peer admitted: %v %+v", ts, sk)
	}
	clock.Advance(consensusMsgBackoffBase + time.Second)
	probe, _ := st.admit(list, nil)
	if len(probe) != 1 || !probe[0].probe {
		t.Fatalf("no probe after the back-off: %+v", probe)
	}
	if ts, sk := st.admit(list, nil); len(ts) != 0 || sk.probing != 1 {
		t.Fatalf("a second probe was handed out: %v %+v", ts, sk)
	}
	// A stale failure (not the probe) must not clear probing or double.
	st.record(stale[0], errors.New("late"))
	if ts, sk := st.admit(list, nil); len(ts) != 0 || sk.probing != 1 {
		t.Fatalf("stale outcome cleared probing: %v %+v", ts, sk)
	}
	if st.peers["p"].backoff != consensusMsgBackoffBase {
		t.Fatalf("stale outcome doubled the back-off: %v", st.peers["p"].backoff)
	}
	st.record(probe[0], errors.New("timeout")) // the probe fails: doubles
	if st.peers["p"].backoff != 2*consensusMsgBackoffBase || st.peers["p"].probing {
		t.Fatalf("probe outcome: %+v", st.peers["p"])
	}
	// A stale success resets the entry.
	st.record(stale[1], nil)
	if ts, _ := st.admit(list, nil); len(ts) != 1 || ts[0].probe {
		t.Fatalf("answer did not reset: %v", ts)
	}
}

// An outcome that lands after its peer was pruned does not recreate state.
func TestConsensusMsgSendStateLateOutcomeAfterPrune(t *testing.T) {
	st := &consensusMsgSendState{}
	ts, _ := st.admit([]peer.ID{"p"}, nil)
	st.admit(nil, nil) // p left the list
	st.record(ts[0], errNA)
	if len(st.peers) != 0 {
		t.Fatalf("late outcome recreated an entry: %v", st.peers)
	}
	ts, _ = st.admit([]peer.ID{"p"}, nil) // p returns
	if len(ts) != 1 {
		t.Fatal("returning peer skipped")
	}
}

// A failure while the service is shutting down is not booked on the peer.
func TestConsensusMsgSenderNoRecordOnShutdown(t *testing.T) {
	r := newBackoffRig(t, "p")
	ctx, cancel := context.WithCancel(context.Background())
	r.s.ctx = ctx
	cancel()
	r.net.set("p", errNA)
	for i := 0; i < 3; i++ {
		r.send()
	}
	if r.callsOf("p") != 3 {
		t.Fatalf("p %d calls, want 3: a shutdown failure was booked", r.callsOf("p"))
	}
}

// admitPreview counts the sends the next admit would make, without changing
// state.
func (st *consensusMsgSendState) admitPreview(listed []peer.ID, supported func(peer.ID) bool) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.clock()
	n := 0
	for _, pid := range listed {
		if ps := st.peers[pid]; ps != nil {
			if ps.unsupported && supported(pid) {
				n++
				continue
			}
			if ps.probing || (ps.unsupported || ps.fails >= consensusMsgFailLimit) && now.Before(ps.until) {
				continue
			}
		}
		n++
	}
	return n
}
