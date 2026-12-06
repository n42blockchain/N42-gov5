// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// vcEngineNet serves view_cert requests from in-process engines (members).
type vcEngineNet struct {
	*vcNet
	servers map[peer.ID]*ViewCertServer
}

func (n *vcEngineNet) RequestViewCert(ctx context.Context, pid peer.ID, view uint64, d time.Duration) ([]byte, error) {
	n.respond = func(pid peer.ID, view uint64) ([]byte, error) {
		body, ok := n.servers[pid].Serve(view, "m3")
		if !ok {
			return nil, context.DeadlineExceeded // no reply
		}
		return body, nil
	}
	return n.vcNet.RequestViewCert(ctx, pid, view, d)
}

// vcBroadcasts returns the messages an engine broadcast.
func vcBroadcasts(ch chan EngineOutput) []ConsensusMsg {
	var out []ConsensusMsg
	for _, o := range drainOutputs(ch) {
		if o.Type == OutputBroadcast && o.Message != nil {
			out = append(out, *o.Message)
		}
	}
	return out
}

// mxb3 case N at engine level, n = 4: member 0 timed out in v while member
// 3 was down; 3 restarts in v and announces Timeout(v) (AM42), which makes
// 1 and 2 join at f + 1 (AM33(b)) and completes TC(v) on 0, 1 and 2. They move to v + 1 and send nothing more
// in v; nothing they send reaches 3. Through view_cert, 3 leaves v at its
// 1 s ask: (a) at start found nothing yet (RESOURCE_UNAVAILABLE).
func TestViewCertMxb3CaseN(t *testing.T) {
	setup := newTestSetup(t, 4)
	const v ViewNumber = 200
	var (
		engines [4]*ConsensusEngine
		chans   [4]chan EngineOutput
	)
	for i := range engines {
		if i < 3 {
			engines[i], chans[i] = newP1Engine(t, setup, i)
		} else {
			// The restarted member runs the production base timeout (60 s),
			// which bounds its asks; the test engines' 1 s would leave none.
			chans[i] = make(chan EngineOutput, 256)
			engines[i] = NewConsensusEngine(3, setup.keys[3], setup.vs, 60000, 600000, chans[i])
			engines[i].EnableH2V4(p1TestIdentity)
			engines[i].SetProfile1(setup.vs)
		}
		e7aAdvance(t, engines[i], v)
		drainOutputs(chans[i])
	}
	deliver := func(to int, msgs []ConsensusMsg) {
		for _, m := range msgs {
			if err := engines[to].ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: m}); err != nil {
				t.Logf("node %d: %v", to, err)
			}
		}
	}
	// pump routes the broadcasts among 0, 1 and 2 until quiet; none reach 3.
	pump := func() {
		for moved := true; moved; {
			moved = false
			for from := 0; from < 3; from++ {
				msgs := vcBroadcasts(chans[from])
				moved = moved || len(msgs) > 0
				for to := 0; to < 3; to++ {
					if to != from {
						deliver(to, msgs)
					}
				}
			}
		}
	}
	// 0 times out in v; its Timeout reaches 1 and 2 (one short of f + 1).
	engines[0].mu.Lock()
	err := engines[0].sendTimeout(v, timeoutCauseTimer)
	engines[0].mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	pump()
	for i := 0; i < 3; i++ {
		if got := engines[i].CurrentView(); got != v {
			t.Fatalf("node %d left v before 3's Timeout (view %d)", i, got)
		}
	}

	// 3 restarts in v with its view_cert client; AM42 announces Timeout(v).
	clock := &vcClock{}
	net := &vcEngineNet{vcNet: newVCNet(clock, "m0", "m1", "m2"), servers: map[peer.ID]*ViewCertServer{}}
	for i := 0; i < 3; i++ {
		srv := NewViewCertServer(engines[i], time.Second, func(peer.ID) bool { return true })
		srv.limiter.now = func() time.Time { return time.Unix(1000, 0).Add(clock.Now()) } // 1/s on the fake clock
		net.servers[peer.ID([]byte{'m', byte('0' + i)})] = srv
	}
	c := NewViewCertClient(engines[3], net)
	c.clock = clock
	c.spawn = func(f func()) { f() }
	if !c.Start() {
		t.Fatal("client not started")
	}
	defer c.Stop()
	if err := engines[3].OnCaughtUp(); err != nil {
		t.Fatal(err)
	}
	// (a): asked at once, before the TC exists: nothing enters above v.
	clock.Advance(0)
	if n := len(net.requests()); n != 3 {
		t.Fatalf("(a) sent %d requests, want 3", n)
	}
	if got := engines[3].CurrentView(); got != v {
		t.Fatalf("3 left v on (a): %d", got)
	}
	// 3's Timeout reaches 0, 1, 2: TC(v) forms there; they move on.
	tm := vcBroadcasts(chans[3])
	if len(tm) != 1 || tm[0].Type != MsgTimeout {
		t.Fatalf("3 announced %v", tm)
	}
	for to := 0; to < 3; to++ {
		deliver(to, tm)
	}
	pump() // the joins and TC(v); nothing reaches 3 (gossip dropped it)
	for to := 0; to < 3; to++ {
		if got := engines[to].CurrentView(); got != v+1 {
			t.Fatalf("node %d at view %d after 3's Timeout, want %d", to, got, v+1)
		}
	}
	// (b) at 1 s, held to ViewCertPeerSpacing after the (a) ask to the same
	// peers so the server's 1/s limit does not drop it: TC(v); 3 leaves v.
	clock.Advance(ViewCertPeerSpacing - time.Millisecond)
	if got := engines[3].CurrentView(); got != v {
		t.Fatalf("3 left v before the spaced ask: %d", got)
	}
	clock.Advance(time.Millisecond)
	if got := engines[3].CurrentView(); got != v+1 {
		t.Fatalf("3 at view %d after the spaced (b) ask, want %d", got, v+1)
	}
	engines[3].mu.Lock()
	high := engines[3].roundState.HighestTC()
	engines[3].mu.Unlock()
	if high == nil || high.View != v {
		t.Fatalf("3 holds highest TC %v, want TC(%d)", high, v)
	}
	if len(net.penalized) != 0 {
		t.Fatalf("penalised %v", net.penalized)
	}
	// Nothing more is asked once 3 left v.
	n := len(net.requests())
	clock.Advance(time.Minute)
	if got := len(net.requests()); got != n {
		t.Fatalf("%d requests after leaving v", got-n)
	}
}
