// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
)

// vcServed decodes what e serves for view: the kind and certificate view,
// or ok == false for RESOURCE_UNAVAILABLE.
func vcServed(t *testing.T, e *ConsensusEngine, view ViewNumber) (kind byte, certView ViewNumber, ok bool) {
	t.Helper()
	body, err := e.BuildViewCert(view)
	if err != nil {
		t.Fatalf("build view %d: %v", view, err)
	}
	if body == nil {
		return 0, 0, false
	}
	c, err := DecodeViewCert(body)
	if err != nil {
		t.Fatalf("own body refused: %v", err)
	}
	if c.Changes != (types.Hash{}) {
		t.Fatalf("changes_hash %x, want zero on profile 1", c.Changes)
	}
	qc, tc, err := c.Certificate()
	if err != nil {
		t.Fatalf("own certificate refused: %v", err)
	}
	if tc != nil {
		return c.Kind, tc.View, true
	}
	return c.Kind, qc.View, true
}

func vcHoldTC(e *ConsensusEngine, tc TimeoutCertificate) {
	e.mu.Lock()
	e.roundState.UpdateHighestTC(&tc)
	e.mu.Unlock()
}

func TestViewCertServerChoice(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := p1TestIdentity
	qc20 := p1VoteQC(t, setup, id, 20, types.Hash{0x20})

	// QC(20) enters 21: served for every view below 21, unavailable from 21.
	e := v14Responder(t, setup, 0, 21, qc20)
	if k, v, ok := vcServed(t, e, 20); !ok || k != ViewReportKindQCVote || v != 20 {
		t.Fatalf("view 20: kind %d view %d ok %v", k, v, ok)
	}
	if _, _, ok := vcServed(t, e, 21); ok {
		t.Fatal("served a QC entering 21 for a request for 21")
	}
	if _, _, ok := vcServed(t, e, 40); ok {
		t.Fatal("served a QC entering 21 for a request for 40")
	}

	// A higher TC wins: TC(25) enters 26.
	vcHoldTC(e, p1TC(t, setup, 25, qc20))
	if k, v, ok := vcServed(t, e, 21); !ok || k != ViewReportKindTC || v != 25 {
		t.Fatalf("TC: kind %d view %d ok %v", k, v, ok)
	}
	if _, _, ok := vcServed(t, e, 26); ok {
		t.Fatal("served TC(25) for a request for 26")
	}

	// Tie in enter(): QC(25) and TC(25) both enter 26 at tenure 1; the QC.
	tie := v14Responder(t, setup, 0, 26, p1VoteQC(t, setup, id, 25, types.Hash{0x25}))
	vcHoldTC(tie, p1TC(t, setup, 25, qc20))
	if k, v, ok := vcServed(t, tie, 25); !ok || k != ViewReportKindQCVote || v != 25 {
		t.Fatalf("tie: kind %d view %d ok %v", k, v, ok)
	}

	// A Commit-domain lock is served as kind 2.
	cm := v14Responder(t, setup, 0, 31, p1CommitQC(t, setup, id, 30, types.Hash{0x30}))
	if k, v, ok := vcServed(t, cm, 30); !ok || k != ViewReportKindQCCommit || v != 30 {
		t.Fatalf("commit: kind %d view %d ok %v", k, v, ok)
	}

	// Held but not valid: neither a lock nor a TC this node cannot verify.
	badQC := qc20
	badQC.BlockHash = types.Hash{0x99}
	bad := v14Responder(t, setup, 0, 21, badQC)
	badTC := p1TC(t, setup, 25, qc20)
	badTC.View = 27 // aggregate over 25
	vcHoldTC(bad, badTC)
	if _, _, ok := vcServed(t, bad, 5); ok {
		t.Fatal("served an unverifiable certificate")
	}

	// Not profile 1: nothing is served.
	legacy, _ := newTestEngine(t, setup, 0)
	if _, err := legacy.BuildViewCert(1); !errors.Is(err, ErrViewCertUnavailable) {
		t.Fatalf("legacy engine served: %v", err)
	}
}

// Under a leader tenure, TC(v) enters VAT(v) and so ranks above QC(v') for
// every v' in [v, VAT(v) - 1]; QC(VAT(v) - 1) ties and wins.
func TestViewCertServerTenureRanking(t *testing.T) {
	setup := newTestSetup(t, 4)
	id := p1TestIdentity
	qc8 := p1VoteQC(t, setup, id, 8, types.Hash{0x08})
	for _, tc := range []struct {
		lock     ViewNumber
		wantKind byte
	}{{10, ViewReportKindTC}, {14, ViewReportKindTC}, {15, ViewReportKindQCVote}} {
		e := v14Responder(t, setup, 0, 16, p1VoteQC(t, setup, id, tc.lock, types.Hash{byte(tc.lock)}))
		e.leaderTenure = 8
		e.SetRotateOnTimeout(true, 0)
		vcHoldTC(e, p1TC(t, setup, 10, qc8)) // VAT(10) = 16
		if got := e.EnterRule().Enter(ViewReportKindTC, 10); got != 16 {
			t.Fatalf("VAT(10) = %d", got)
		}
		if k, _, ok := vcServed(t, e, 12); !ok || k != tc.wantKind {
			t.Fatalf("lock %d: kind %d ok %v, want kind %d", tc.lock, k, ok, tc.wantKind)
		}
	}
}

// Draft 5: any connected peer is answered, mapped or not; one reply per
// peer per second; a refusal by either limit gets no reply.
func TestViewCertServerAnyPeerAndRate(t *testing.T) {
	setup := newTestSetup(t, 4)
	e := v14Responder(t, setup, 0, 21, p1VoteQC(t, setup, p1TestIdentity, 20, types.Hash{0x20}))
	s := NewViewCertServer(e, time.Second)
	now := time.Unix(1000, 0)
	s.limiter.now = func() time.Time { return now }

	// An empty member map (a server that just started) still answers.
	if body, ok := s.Serve(5, "stranger"); !ok || body == nil {
		t.Fatal("an unmapped peer was not answered")
	}
	if body, ok := s.Serve(5, "m1"); !ok || body == nil {
		t.Fatal("first request not answered")
	}
	if _, ok := s.Serve(5, "m1"); ok {
		t.Fatal("second request within a second answered")
	}
	// A request answered RESOURCE_UNAVAILABLE counts against the limit too.
	if body, ok := s.Serve(30, "m2"); !ok || body != nil {
		t.Fatalf("unavailable answer: %v %v", body, ok)
	}
	if _, ok := s.Serve(5, "m2"); ok {
		t.Fatal("m2 answered twice within a second")
	}
	now = now.Add(999 * time.Millisecond)
	if _, ok := s.Serve(5, "m1"); ok {
		t.Fatal("m1 answered before a full second")
	}
	now = now.Add(time.Millisecond)
	if _, ok := s.Serve(5, "m1"); !ok {
		t.Fatal("m1 not answered after a second")
	}
	// Its limiter is its own: a view_report server does not share it.
	if _, ok := NewViewReportServer(e, time.Second, nil).Serve(types.Hash{1}, "m1"); !ok {
		t.Fatal("view_report limited by the view_cert limiter")
	}
}

// R2 global bound: at most G = 2(n-1)+8 replies per second in total (14 at
// n = 4); a refusal by the global limit does not use up the peer's slot.
func TestViewCertServerGlobalBound(t *testing.T) {
	if ViewCertGlobalRate(4) != 14 || ViewCertGlobalRate(7) != 20 {
		t.Fatalf("G(4) = %d, G(7) = %d, want 14, 20", ViewCertGlobalRate(4), ViewCertGlobalRate(7))
	}
	setup := newTestSetup(t, 4)
	e := v14Responder(t, setup, 0, 21, p1VoteQC(t, setup, p1TestIdentity, 20, types.Hash{0x20}))
	s := NewViewCertServer(e, time.Second)
	now := time.Unix(1000, 0)
	s.limiter.now = func() time.Time { return now }
	served := 0
	for i := 0; i < 40; i++ {
		if _, ok := s.Serve(5, peer.ID(fmt.Sprintf("p%02d", i))); ok {
			served++
		}
	}
	if served != 14 {
		t.Fatalf("served %d of 40 distinct peers in one second, want G = 14", served)
	}
	// p20 was refused by the global limit only: it is answered once the
	// window moves, without waiting for a per-peer second of its own.
	now = now.Add(time.Second)
	if _, ok := s.Serve(5, "p20"); !ok {
		t.Fatal("a globally refused peer is still blocked after the window")
	}
}

// The per-peer map is bounded by max(cap, 2G), at least R2's G + n; a full
// map never forces a refusal the limits would not make (entries older than
// the interval are pruned). Members (draft 6) use map entries but not G.
func TestViewCertServerBoundedMap(t *testing.T) {
	setup := newTestSetup(t, 4)
	e := v14Responder(t, setup, 0, 21, p1VoteQC(t, setup, p1TestIdentity, 20, types.Hash{0x20}))
	s := NewViewCertServer(e, time.Second)
	s.SetMemberMap(func(p peer.ID) bool { return strings.HasPrefix(string(p), "m") })
	s.limiter.cap = 4 // below 2G: the G + n floor decides
	bound := 2 * ViewCertGlobalRate(4)
	now := time.Unix(1000, 0)
	s.limiter.now = func() time.Time { return now }
	for round := 0; round < 10; round++ {
		for i := 0; i < 14+3; i++ {
			id := peer.ID(fmt.Sprintf("r%d-%d", round, i))
			if i >= 14 {
				id = peer.ID(fmt.Sprintf("m%d", i-14))
			}
			if _, ok := s.Serve(5, id); !ok {
				t.Fatalf("round %d peer %s refused with the map at %d", round, id, len(s.limiter.peers))
			}
			if n := len(s.limiter.peers); n > bound {
				t.Fatalf("map grew to %d over its bound %d", n, bound)
			}
		}
		now = now.Add(time.Second)
	}
}

// E < S: view reports are withheld, view certificates are still served.
func TestViewCertServedWhileReportsWithheld(t *testing.T) {
	setup := newTestSetup(t, 4)
	e := v14Responder(t, setup, 0, 21, p1VoteQC(t, setup, p1TestIdentity, 20, types.Hash{0x20}))
	e.WithholdViewReportsBelow(100)
	if _, err := e.BuildViewReport(types.Hash{1}); !errors.Is(err, ErrViewReportWithheld) {
		t.Fatalf("report not withheld: %v", err)
	}
	if k, v, ok := vcServed(t, e, 10); !ok || k != ViewReportKindQCVote || v != 20 {
		t.Fatalf("withheld: kind %d view %d ok %v", k, v, ok)
	}
	if !e.ViewReportsWithheld() {
		t.Fatal("serving a view cert ended the withholding")
	}
}

// Every served reply is logged at debug with the peer, the asked view, the
// kind and the certificate view (the mixed-round evidence of a serve).
func TestViewCertServerLogsServes(t *testing.T) {
	setup := newTestSetup(t, 4)
	e := v14Responder(t, setup, 0, 21, p1VoteQC(t, setup, p1TestIdentity, 20, types.Hash{0x20}))
	s := NewViewCertServer(e, time.Second)
	var lines []string
	s.logf = func(msg string, ctx ...interface{}) {
		lines = append(lines, fmt.Sprint(append([]interface{}{msg}, ctx...)...))
	}
	if body, ok := s.Serve(5, "p1"); !ok || body == nil {
		t.Fatal("not served")
	}
	if body, ok := s.Serve(30, "p2"); !ok || body != nil {
		t.Fatal("not answered unavailable")
	}
	if len(lines) != 2 {
		t.Fatalf("%d serve lines, want 2: %q", len(lines), lines)
	}
	for i, want := range [][]string{{"view_cert served", "peer", peer.ID("p1").String(), "view", "5", "kind", "1", "certView", "20"},
		{"view_cert served", "peer", peer.ID("p2").String(), "view", "30", "kind", "unavailable"}} {
		for _, w := range want {
			if !strings.Contains(lines[i], w) {
				t.Fatalf("serve line %d lacks %q: %q", i, w, lines[i])
			}
		}
	}
}

// Draft 6: strangers that use up G never starve a member. A peer mapped to
// a member is limited only per peer, and its replies do not count toward G.
func TestViewCertServerMembersBypassGlobal(t *testing.T) {
	setup := newTestSetup(t, 4)
	e := v14Responder(t, setup, 0, 21, p1VoteQC(t, setup, p1TestIdentity, 20, types.Hash{0x20}))
	s := NewViewCertServer(e, time.Second)
	members := map[peer.ID]bool{"m1": true, "m2": true, "m3": true}
	s.SetMemberMap(func(p peer.ID) bool { return members[p] })
	now := time.Unix(1000, 0)
	s.limiter.now = func() time.Time { return now }
	for sec := 0; sec < 3; sec++ {
		served := 0
		for i := 0; i < 40; i++ {
			if _, ok := s.Serve(5, peer.ID(fmt.Sprintf("s%02d", i))); ok {
				served++
			}
		}
		if served != 14 {
			t.Fatalf("second %d: served %d strangers, want G = 14", sec, served)
		}
		for m := range members {
			if _, ok := s.Serve(5, m); !ok {
				t.Fatalf("second %d: member %s refused with G used up by strangers", sec, m)
			}
			if _, ok := s.Serve(5, m); ok {
				t.Fatalf("second %d: member %s served twice within the per-peer interval", sec, m)
			}
		}
		now = now.Add(time.Second)
	}
	// Member replies do not consume G: with members served first, G strangers
	// are still answered in the same second.
	for m := range members {
		if _, ok := s.Serve(5, m); !ok {
			t.Fatalf("member %s refused", m)
		}
	}
	served := 0
	for i := 0; i < 40; i++ {
		if _, ok := s.Serve(5, peer.ID(fmt.Sprintf("t%02d", i))); ok {
			served++
		}
	}
	if served != 14 {
		t.Fatalf("served %d strangers after members, want G = 14", served)
	}
}
