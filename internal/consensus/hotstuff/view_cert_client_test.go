// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// ---------------------------------------------------------------------------
// Fake clock and network
// ---------------------------------------------------------------------------

type vcTimer struct {
	at   time.Duration
	seq  int
	f    func()
	dead bool
}

// vcClock is a manual clock: timers fire, in order, only inside Advance.
type vcClock struct {
	mu     sync.Mutex
	now    time.Duration
	seq    int
	timers []*vcTimer
}

func (c *vcClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	t := &vcTimer{at: c.now + d, seq: c.seq, f: f}
	c.timers = append(c.timers, t)
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		was := !t.dead
		t.dead = true
		return was
	}
}

func (c *vcClock) Now() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock by d, firing every timer due on the way.
func (c *vcClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now + d
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *vcTimer
		for _, t := range c.timers {
			if !t.dead && t.at <= target && (next == nil || t.at < next.at || (t.at == next.at && t.seq < next.seq)) {
				next = t
			}
		}
		if next == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		next.dead = true
		c.now = next.at
		c.mu.Unlock()
		next.f()
	}
}

type vcRequest struct {
	pid  peer.ID
	view uint64
	at   time.Duration
	ctx  context.Context
}

// vcNet is an in-process ViewCertNetwork. respond answers a request (nil:
// RESOURCE_UNAVAILABLE); a cancelled context is a no-reply.
type vcNet struct {
	mu        sync.Mutex
	clock     *vcClock
	peers     []peer.ID
	reqs      []vcRequest
	penalized map[peer.ID]int
	respond   func(pid peer.ID, view uint64) ([]byte, error)
}

func newVCNet(clock *vcClock, peers ...peer.ID) *vcNet {
	return &vcNet{clock: clock, peers: peers, penalized: map[peer.ID]int{}}
}

func (n *vcNet) ServeViewCerts(func(uint64, peer.ID) ([]byte, bool)) {}

func (n *vcNet) ViewCertPeers() []peer.ID {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]peer.ID(nil), n.peers...)
}

func (n *vcNet) connect(p peer.ID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.peers = append(n.peers, p)
}

func (n *vcNet) RequestViewCert(ctx context.Context, pid peer.ID, view uint64, _ time.Duration) ([]byte, error) {
	n.mu.Lock()
	n.reqs = append(n.reqs, vcRequest{pid: pid, view: view, at: n.clock.Now(), ctx: ctx})
	respond := n.respond
	n.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if respond == nil {
		return nil, nil
	}
	return respond(pid, view)
}

func (n *vcNet) PenalizeViewCertPeer(pid peer.ID, _ error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.penalized[pid]++
}

func (n *vcNet) requests() []vcRequest {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]vcRequest(nil), n.reqs...)
}

// askTimes groups the request times per peer.
func (n *vcNet) askTimes() map[peer.ID][]time.Duration {
	out := map[peer.ID][]time.Duration{}
	for _, r := range n.requests() {
		out[r.pid] = append(out[r.pid], r.at)
	}
	return out
}

// vcClient is a started client of e on a fake clock; requests run inline.
func vcClient(t *testing.T, e *ConsensusEngine, peers ...peer.ID) (*ViewCertClient, *vcClock, *vcNet) {
	t.Helper()
	clock := &vcClock{}
	net := newVCNet(clock, peers...)
	c := NewViewCertClient(e, net)
	c.clock = clock
	c.spawn = func(f func()) { f() }
	if !c.Start() {
		t.Fatal("client did not start on a profile-1 member")
	}
	t.Cleanup(c.Stop)
	return c, clock, net
}

func secs(xs ...float64) []time.Duration {
	out := make([]time.Duration, len(xs))
	for i, x := range xs {
		out[i] = time.Duration(x * float64(time.Second))
	}
	return out
}

func sameTimes(a, b []time.Duration) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// R3(b) schedule
// ---------------------------------------------------------------------------

// Asks at 1 s, 3 s, 7 s, then every 8 s, strictly before the armed
// timeout; one request per peer per ask.
func TestViewCertClientSchedule(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	c, clock, net := vcClient(t, e, "m0", "m1", "m2")

	c.ownTimeout(5, timeoutCauseTimer, 60*time.Second)
	clock.Advance(999 * time.Millisecond)
	if n := len(net.requests()); n != 0 {
		t.Fatalf("%d requests before 1 s", n)
	}
	clock.Advance(120 * time.Second)
	want := secs(1, 3, 7, 15, 23, 31, 39, 47, 55)
	got := net.askTimes()
	if len(got) != 3 {
		t.Fatalf("asked %d peers, want 3", len(got))
	}
	for pid, ts := range got {
		if !sameTimes(ts, want) {
			t.Fatalf("%s asked at %v, want %v", pid, ts, want)
		}
	}
	for _, r := range net.requests() {
		if r.view != 5 {
			t.Fatalf("request for view %d", r.view)
		}
	}

	// The armed timeout bounds the schedule: armed 7 s asks at 1 s and 3 s
	// only (an ask at the armed timeout itself is not sent).
	e2, _ := vcAsker(t, setup, 5)
	c2, clock2, net2 := vcClient(t, e2, "m0")
	c2.ownTimeout(5, timeoutCauseTimer, 7*time.Second)
	clock2.Advance(time.Minute)
	if ts := net2.askTimes()["m0"]; !sameTimes(ts, secs(1, 3)) {
		t.Fatalf("armed 7 s: asked at %v, want 1 s, 3 s", ts)
	}
}

// A later own Timeout(v) (a re-broadcast) restarts the schedule from it.
func TestViewCertClientRestartOnRepeatTimeout(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	c, clock, net := vcClient(t, e, "m0")
	c.ownTimeout(5, timeoutCauseTimer, 10*time.Second)
	clock.Advance(5 * time.Second)                     // asks at 1, 3
	c.ownTimeout(5, timeoutCauseTimer, 10*time.Second) // at 5: asks at 6, 8, 12
	clock.Advance(time.Minute)
	if ts := net.askTimes()["m0"]; !sameTimes(ts, secs(1, 3, 6, 8, 12)) {
		t.Fatalf("asked at %v", ts)
	}
}

// Any view advance cancels the pending asks, the retries and the requests
// in flight.
func TestViewCertClientCancelledOnViewAdvance(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	c, clock, net := vcClient(t, e, "m0", "m1")
	c.ownTimeout(5, timeoutCauseTimer, 60*time.Second)
	clock.Advance(3500 * time.Millisecond) // asks at 1, 3
	inflight := net.requests()[len(net.requests())-1].ctx
	e7aAdvance(t, e, 6) // e.g. a gossiped TC
	if inflight.Err() == nil {
		t.Fatal("request in flight not cancelled by the view advance")
	}
	clock.Advance(2 * time.Minute)
	if n := len(net.requests()); n != 4 {
		t.Fatalf("%d requests, want 4 (asks at 1 s and 3 s only)", n)
	}
	// A Timeout of the view left is ignored.
	c.ownTimeout(5, timeoutCauseTimer, 60*time.Second)
	clock.Advance(time.Minute)
	if n := len(net.requests()); n != 4 {
		t.Fatalf("%d requests after a stale Timeout", n)
	}
}

// The view_cert reply itself advances the view; every pending ask stops
// and the peers after it in the same ask are not asked.
func TestViewCertClientReplyAdvanceCancels(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v ViewNumber = 5
	e, ch := vcAsker(t, setup, v)
	tc := p1TC(t, setup, v, GenesisQC())
	body := vcTCBody(t, tc)
	c, clock, net := vcClient(t, e, "m0", "m1", "m2")
	net.respond = func(pid peer.ID, _ uint64) ([]byte, error) {
		if pid == "m0" {
			return nil, nil // RESOURCE_UNAVAILABLE
		}
		return body, nil
	}
	c.ownTimeout(v, timeoutCauseTimer, 60*time.Second)
	clock.Advance(time.Minute)
	if got := e.CurrentView(); got != v+1 {
		t.Fatalf("view %d, want %d", got, v+1)
	}
	var sent []string
	for _, r := range net.requests() {
		sent = append(sent, string(r.pid))
	}
	if len(sent) != 2 || sent[0] != "m0" || sent[1] != "m1" {
		t.Fatalf("requests sent %v, want m0, m1 (m2's was cancelled)", sent)
	}
	if len(net.penalized) != 0 {
		t.Fatalf("penalised %v", net.penalized)
	}
	vcNoSigned(t, "reply", drainOutputs(ch))
}

// A forged reply is penalised; a low one is not.
func TestViewCertClientPenalties(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v ViewNumber = 5
	e, _ := vcAsker(t, setup, v)
	forged := p1TC(t, setup, v, GenesisQC())
	forged.View = v + 1
	low := p1TC(t, setup, v-2, GenesisQC())
	c, clock, net := vcClient(t, e, "bad", "low")
	net.respond = func(pid peer.ID, _ uint64) ([]byte, error) {
		if pid == "bad" {
			return vcTCBody(t, forged), nil
		}
		return vcTCBody(t, low), nil
	}
	c.ownTimeout(v, timeoutCauseTimer, 2*time.Second)
	clock.Advance(time.Minute)
	if net.penalized["bad"] != 1 || net.penalized["low"] != 0 {
		t.Fatalf("penalties %v, want bad 1, low 0", net.penalized)
	}
	if got := e.CurrentView(); got != v {
		t.Fatalf("view moved to %d", got)
	}
}

// ---------------------------------------------------------------------------
// R3(a) at start
// ---------------------------------------------------------------------------

// After AM42 announced Timeout(start view), each peer is asked once as soon
// as its connection is up, until the view advances.
func TestViewCertClientStartAsksPerConnection(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	c, clock, net := vcClient(t, e, "m0")
	// Connected before AM42: nothing is asked yet.
	clock.Advance(500 * time.Millisecond)
	if n := len(net.requests()); n != 0 {
		t.Fatalf("%d requests before AM42", n)
	}
	c.ownTimeout(5, timeoutCauseCatchup, 60*time.Second) // AM42 at t = 0.5 s
	clock.Advance(0)
	if ts := net.askTimes()["m0"]; !sameTimes(ts, secs(0.5)) {
		t.Fatalf("m0 asked at %v, want at once", ts)
	}
	clock.Advance(200 * time.Millisecond)
	net.connect("m1") // up at 0.7 s, seen by the next poll (0.75 s)
	clock.Advance(400 * time.Millisecond)
	if ts := net.askTimes()["m1"]; !sameTimes(ts, secs(0.75)) {
		t.Fatalf("m1 asked at %v, want 0.75 s", ts)
	}
	// (b) runs alongside: 1 s after the AM42 Timeout (t = 1.5 s), both peers
	// once more, each held to ViewCertPeerSpacing after its (a) ask so the
	// server's 1/s limit cannot drop it: m0 at 1.55 s, m1 at 1.8 s.
	clock.Advance(1300 * time.Millisecond) // t = 2.4 s
	if ts := net.askTimes()["m0"]; !sameTimes(ts, secs(0.5, 1.55)) {
		t.Fatalf("m0 asked at %v", ts)
	}
	if ts := net.askTimes()["m1"]; !sameTimes(ts, secs(0.75, 1.8)) {
		t.Fatalf("m1 asked at %v", ts)
	}
	// After the view advanced, a new connection is not asked.
	e7aAdvance(t, e, 6)
	net.connect("m2")
	clock.Advance(time.Minute)
	if ts := net.askTimes()["m2"]; len(ts) != 0 {
		t.Fatalf("m2 asked at %v after the start view was left", ts)
	}
}

// (a) applies only to an AM42 Timeout and only in the start view.
func TestViewCertClientStartOnlyAM42InStartView(t *testing.T) {
	setup := newTestSetup(t, 4)
	// A timer Timeout in the start view: (b) only, no per-connection asks.
	e, _ := vcAsker(t, setup, 5)
	c, clock, net := vcClient(t, e, "m0")
	c.ownTimeout(5, timeoutCauseTimer, 60*time.Second)
	clock.Advance(500 * time.Millisecond)
	net.connect("m1")
	clock.Advance(400 * time.Millisecond)
	if n := len(net.requests()); n != 0 {
		t.Fatalf("%d requests before 1 s without AM42", n)
	}
	// AM42 in a later view than the start view: (b) only.
	e2, _ := vcAsker(t, setup, 5)
	c2, clock2, net2 := vcClient(t, e2, "m0")
	e7aAdvance(t, e2, 7)
	c2.ownTimeout(7, timeoutCauseAnnounce, 60*time.Second)
	clock2.Advance(900 * time.Millisecond)
	if n := len(net2.requests()); n != 0 {
		t.Fatalf("%d requests: (a) ran outside the start view", n)
	}
	clock2.Advance(100 * time.Millisecond)
	if ts := net2.askTimes()["m0"]; !sameTimes(ts, secs(1)) {
		t.Fatalf("(b) in view 7 asked at %v", ts)
	}
}

// ---------------------------------------------------------------------------
// Engine hooks
// ---------------------------------------------------------------------------

type vcObserved struct {
	mu       sync.Mutex
	timeouts []string
	views    []ViewNumber
	armed    []time.Duration
}

func (o *vcObserved) ownTimeout(view ViewNumber, cause string, armed time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.timeouts = append(o.timeouts, cause)
	o.armed = append(o.armed, armed)
}

func (o *vcObserved) viewEntered(view ViewNumber) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.views = append(o.views, view)
}

// Every own Timeout reaches the client with its cause and the armed
// timeout: the local timer, the AM33(b) f+1 join and AM42; every view entry
// too.
func TestViewCertEngineHooks(t *testing.T) {
	setup := newTestSetup(t, 4)
	// AM33(b): f+1 = 2 Timeouts from the others make validator 3 time out.
	e, _ := am33bEngine(t, setup, 3, 6, true)
	obs := &vcObserved{}
	e.setViewCertObserver(obs)
	for _, s := range []int{0, 1} {
		if err := am38Deliver(t, e, am38Timeout(setup, e, 6, s, GenesisQC())); err != nil {
			t.Fatal(err)
		}
	}
	// n = 4: the join completed TC(6) with the two others, view 7.
	if v := e.CurrentView(); v != 7 {
		t.Fatalf("view %d after the f+1 join, want 7", v)
	}
	// Local timer in view 7.
	e.mu.Lock()
	err := e.sendTimeout(7, timeoutCauseTimer)
	e.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// AM42.
	e7aAdvance(t, e, 9)
	if err := e.OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.timeouts) != 3 || obs.timeouts[0] != "fplus1" || obs.timeouts[1] != timeoutCauseTimer || obs.timeouts[2] != timeoutCauseCatchup {
		t.Fatalf("own Timeouts seen %v", obs.timeouts)
	}
	for _, a := range obs.armed {
		if a <= 0 {
			t.Fatalf("armed timeouts %v", obs.armed)
		}
	}
	if len(obs.views) == 0 || obs.views[len(obs.views)-1] != 9 {
		t.Fatalf("views entered %v", obs.views)
	}
}

// Not profile 1: no client.
func TestViewCertClientNotOnOtherChains(t *testing.T) {
	setup := newTestSetup(t, 4)
	legacy, _ := newTestEngine(t, setup, 0)
	if NewViewCertClient(legacy, newVCNet(&vcClock{})).Start() {
		t.Fatal("client started on a legacy engine")
	}
}

// The real clock path: a started client asks over goroutines and Stop waits.
func TestViewCertClientRealClockStop(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	net := newVCNet(&vcClock{}, "m0")
	var mu sync.Mutex
	got := 0
	net.respond = func(peer.ID, uint64) ([]byte, error) {
		mu.Lock()
		got++
		mu.Unlock()
		return nil, errors.New("no reply")
	}
	c := NewViewCertClient(e, net)
	if !c.Start() {
		t.Fatal("not started")
	}
	c.ownTimeout(5, timeoutCauseCatchup, time.Minute)
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := got
		mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no request on the real clock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.Stop()
	ps := net.requests()
	sort.Slice(ps, func(i, j int) bool { return ps[i].at < ps[j].at })
	if ps[0].ctx.Err() == nil {
		t.Fatal("Stop left a request context live")
	}
}

type vcServiceNet struct {
	P2PPublisher
	*vcNet
	served func(uint64, peer.ID) ([]byte, bool)
}

func (n *vcServiceNet) ServeViewCerts(h func(uint64, peer.ID) ([]byte, bool)) { n.served = h }

// The service installs the server and the client on a profile-1 member and
// stops the client with the service.
func TestViewCertServiceWiring(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	s, e, _ := e7aService(t, setup, base)
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	net := &vcServiceNet{vcNet: newVCNet(&vcClock{}, "m1")}
	s.p2p = net
	s.rotor = NewRotor(0)
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.startViewCerts()
	if net.served == nil {
		t.Fatal("server not installed")
	}
	// Draft 5: an empty rotor (a node that just started) still answers.
	if _, ok := net.served(0, "stranger"); !ok {
		t.Fatal("server refused a peer it cannot map yet")
	}
	e.mu.Lock()
	installed := e.viewCertObs != nil
	e.mu.Unlock()
	if !installed {
		t.Fatal("client not hooked into the engine")
	}
	s.cancel()
	s.wg.Wait()
	e.mu.Lock()
	installed = e.viewCertObs != nil
	e.mu.Unlock()
	if installed {
		t.Fatal("client still hooked after the service stopped")
	}
}

// A long stay in the start view keeps the pending-timer set bounded: the
// (a) poll and the (b) asks drop out of it when they fire.
func TestViewCertClientTimersPrunedInStartView(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	c, clock, _ := vcClient(t, e, "m0")
	c.ownTimeout(5, timeoutCauseCatchup, 60*time.Second)
	for i := 0; i < 240; i++ { // 60 s of 250 ms polls
		clock.Advance(250 * time.Millisecond)
	}
	c.mu.Lock()
	n := len(c.timers)
	c.mu.Unlock()
	if n > 2 {
		t.Fatalf("%d timers pending after 60 s in the start view, want at most the next poll and ask", n)
	}
}

// After Stop no request is started: the stopped flag and wg.Add share c.mu.
func TestViewCertClientNoRequestAfterStop(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	c, _, net := vcClient(t, e, "m0")
	ctx := c.ctx
	c.Stop()
	spawned := false
	c.spawn = func(f func()) { spawned = true; f() }
	c.request(context.WithoutCancel(ctx), "m0", 5) // a context that outlived Stop's cancel
	if spawned || len(net.requests()) != 0 {
		t.Fatalf("request after Stop: spawned %v, %d requests", spawned, len(net.requests()))
	}
	c.wg.Wait() // returns: no Add after Stop
}

// Two asks to one peer are never closer than ViewCertPeerSpacing: a too-early
// one is delayed, not skipped, and a view advance drops the delayed one.
func TestViewCertClientPeerSpacing(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	c, clock, net := vcClient(t, e, "m0")
	ctx := c.ctx
	c.request(ctx, "m0", 5)
	clock.Advance(300 * time.Millisecond)
	c.request(ctx, "m0", 5) // too early: held to 1.05 s
	c.request(ctx, "m0", 5) // behind it: 2.1 s
	clock.Advance(3 * time.Second)
	if ts := net.askTimes()["m0"]; !sameTimes(ts, secs(0, 1.05, 2.1)) {
		t.Fatalf("m0 asked at %v, want 0, 1.05, 2.1 s", ts)
	}
	c.request(ctx, "m0", 5) // t = 3.3 s, 1.2 s after the last: at once
	c.request(ctx, "m0", 5) // held to 4.35 s, then the view advances
	e7aAdvance(t, e, 6)
	clock.Advance(3 * time.Second)
	if ts := net.askTimes()["m0"]; !sameTimes(ts, secs(0, 1.05, 2.1, 3.3)) {
		t.Fatalf("m0 asked at %v after the view advanced, want the held ask dropped", ts)
	}
}

// R3 (draft 5): every mapped member is asked, plus at most n unmapped
// connected peers per ask step, rotating across steps; an empty member map
// still asks.
func TestViewCertClientAsksUnmappedPeersRotating(t *testing.T) {
	setup := newTestSetup(t, 4) // n = 4
	e, _ := vcAsker(t, setup, 5)
	peers := []peer.ID{"m1", "u1", "u2", "u3", "u4", "u5", "u6"}
	c, clock, net := vcClient(t, e, peers...)
	c.SetMemberMap(func(p peer.ID) bool { return p == "m1" })
	c.ownTimeout(5, timeoutCauseTimer, 60*time.Second)
	clock.Advance(time.Second) // (b) ask 1
	asked := map[peer.ID]int{}
	for _, r := range net.requests() {
		asked[r.pid]++
	}
	if asked["m1"] != 1 || len(asked) != 5 {
		t.Fatalf("ask 1: %v, want m1 and 4 unmapped peers", asked)
	}
	clock.Advance(2 * time.Second) // (b) ask 2 at 3 s
	asked = map[peer.ID]int{}
	for _, r := range net.requests() {
		asked[r.pid]++
	}
	for _, u := range []peer.ID{"u1", "u2", "u3", "u4", "u5", "u6"} {
		if asked[u] == 0 {
			t.Fatalf("after two asks %s was never asked: %v", u, asked)
		}
	}
	if asked["m1"] != 2 {
		t.Fatalf("m1 asked %d times in two asks, want 2", asked["m1"])
	}

	// No member mapped at all (just restarted): the peers are still asked.
	e2, _ := vcAsker(t, setup, 5)
	c2, clock2, net2 := vcClient(t, e2, "a", "b")
	c2.SetMemberMap(func(peer.ID) bool { return false })
	c2.ownTimeout(5, timeoutCauseTimer, 60*time.Second)
	clock2.Advance(time.Second)
	if n := len(net2.requests()); n != 2 {
		t.Fatalf("empty member map: %d requests, want 2", n)
	}
}

// Draft 7: on a start that sends no AM42 announce (journal-less or CP1),
// R3(a) arms when the start view is set: each connected peer is asked at
// once, a later connection at the next poll, and a view advance cancels it.
func TestViewCertClientArmStartWithoutAnnounce(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := vcAsker(t, setup, 5)
	c, clock, net := vcClient(t, e, "m0")
	c.ArmStart()
	clock.Advance(0)
	if ts := net.askTimes()["m0"]; !sameTimes(ts, secs(0)) {
		t.Fatalf("m0 asked at %v, want at once with no Timeout sent", ts)
	}
	clock.Advance(200 * time.Millisecond)
	net.connect("m1")
	clock.Advance(100 * time.Millisecond)
	if ts := net.askTimes()["m1"]; !sameTimes(ts, secs(0.25)) {
		t.Fatalf("m1 asked at %v, want at the next poll (0.25 s)", ts)
	}
	c.ArmStart() // idempotent: no second round of asks
	clock.Advance(0)
	if ts := net.askTimes()["m0"]; !sameTimes(ts, secs(0)) {
		t.Fatalf("a second ArmStart asked m0 again: %v", ts)
	}
	e7aAdvance(t, e, 6)
	net.connect("m2")
	clock.Advance(time.Minute)
	if ts := net.askTimes()["m2"]; len(ts) != 0 {
		t.Fatalf("m2 asked at %v after the start view was left", ts)
	}

	// Armed after the start view was already left: nothing.
	e2, _ := vcAsker(t, setup, 5)
	c2, clock2, net2 := vcClient(t, e2, "m0")
	e7aAdvance(t, e2, 6)
	c2.ArmStart()
	clock2.Advance(time.Minute)
	if n := len(net2.requests()); n != 0 {
		t.Fatalf("%d requests from ArmStart outside the start view", n)
	}
}
