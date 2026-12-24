// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
)

// covers ends the abstention and checks that TC(199) counted.
func (r *arrivedRig) covers(what string) {
	r.t.Helper()
	r.commit(r.floor + 1)
	if floor, lock := r.ends(), r.e.LockedQC().View; floor < arrivedTC+1 || lock != arrivedQC {
		r.t.Errorf("%s: floor %d, lock %d, the certificate leads to %d with lock %d", what, floor, lock, arrivedTC+1, arrivedQC)
	}
}

// goesOn lets from send so much more that its line has no room for older copies.
func (r *arrivedRig) goesOn(from peer.ID) {
	l, limit, _ := r.n.s.checkCost.line(from)
	for i := range uint32(routedWindows * waitConfigured) {
		l.noteRouted(heldMessage{from: from, data: binary.BigEndian.AppendUint32(nil, i)}, limit)
	}
}

// gossip brings msg through the router, which has not seen it.
func (r *arrivedRig) gossip(msg *ConsensusMsg, from peer.ID) {
	r.t.Helper()
	r.repeat(msg, from)
	r.validate(msg, from)
}

// repeat brings msg to the router, which drops it as seen.
func (r *arrivedRig) repeat(msg *ConsensusMsg, from peer.ID) {
	r.t.Helper()
	if r.n.s.takeConsensusMessage(from, vtfGossip(r.t, msg)) {
		r.t.Fatal("held")
	}
}

// copies are three copies of member 1's Timeout, each with a higher certificate. An
// honest relay passes all of them on.
func (r *arrivedRig) copies() []*ConsensusMsg {
	good := r.timeout(repeatView + 500)
	gt := good.Payload.(*TimeoutMessage)
	gt.HighQC = p1VoteQC(r.t, r.setup, p1TestIdentity, arrivedQC, types.Hash{0x15})
	a, b := *gt, *gt
	a.HighTC, b.HighTC = nil, nil
	a.HighQC = GenesisQC()
	b.HighQC = p1VoteQC(r.t, r.setup, p1TestIdentity, repeatView, types.Hash{0x14})
	out := []*ConsensusMsg{{Type: MsgTimeout, Payload: &a}, {Type: MsgTimeout, Payload: &b}, good}
	relay := newPassedMessages()
	for i, m := range out {
		if !relay.note(nameOf(m), 0, true, time.Now()).forward {
			r.t.Fatalf("copy %d is not passed on", i)
		}
	}
	return out
}

// The bytes of a true request that a stranger sends as gossip are no gossip message.
// They decide nothing about the request.
func TestRequestBytesOnAnotherRoad(t *testing.T) {
	r := newArrivedRig(t)
	r.configure("p")
	m := r.timeout(repeatView + 1)
	envelope, err := EncodeH2V4Envelope(H2V4Envelope{Identity: p1TestIdentity, Message: m})
	if err != nil {
		t.Fatal(err)
	}
	r.n.s.takeConsensusMessage("stranger", envelope)
	r.n.s.arrived.falses.add(arrival{data: envelope}.name())
	r.n.s.checkCost.lies.add(arrival{data: envelope}.name())
	for range consensusMsgVerifyInFlight {
		r.n.s.consensusMsgVerifySlots <- struct{}{}
	}
	if a := r.request(m, "p"); a != consensusMsgRateLimited {
		t.Fatalf("answer %d", a)
	}
	r.covers("request")
}

// A far slot keeps the message with the highest view, which is only claimed. What
// it drops or replaces stays in the list of its peer.
func TestFarSlotDropsNothingUnchecked(t *testing.T) {
	r := newArrivedRig(t)
	r.configure("p")
	for _, m := range r.copies() {
		r.gossip(m, "p")
	}
	r.goesOn("p")
	r.covers("three copies by gossip")

	r = newArrivedRig(t)
	r.configure("p")
	for _, m := range r.copies() {
		r.n.s.directStreamMessage(r.e, vtfGossip(t, m), "p", time.Time{})
	}
	r.covers("three copies by a direct stream")

	r = newArrivedRig(t)
	r.configure("p")
	for _, v := range []ViewNumber{repeatView + 501, repeatView + 502} {
		r.request(&ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(r.e, r.setup, v, 1, 1)}, "p")
	}
	if a := r.request(r.timeout(repeatView+500), "p"); a != consensusMsgRateLimited {
		t.Fatalf("answer %d", a)
	}
	r.covers("request, the slot is taken")

	r = newArrivedRig(t)
	r.configure("p")
	r.gossip(&ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(r.e, r.setup, repeatView+400, 1, 1)}, "p")
	r.gossip(r.timeout(repeatView+500), "p")
	r.gossip(&ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(r.e, r.setup, repeatView+600, 1, 1)}, "p")
	r.goesOn("p")
	r.covers("replaced in the slot")

	// A line that hands on what it held: the same slot.
	r = newArrivedRig(t)
	r.configure("p")
	for _, m := range r.copies() {
		l := r.n.s.checkCost.lines["p"]
		l.hold(heldMessage{from: "p", data: vtfGossip(t, m)}, waitConfigured)
		h, _ := l.newest()
		if r.n.s.judgeHeld(h.heldMessage, "topic", r.n.s.p2p.Encoding()) {
			h.on.done()
		} else {
			h.on.stays()
		}
	}
	r.covers("three held copies")

	// The slot serves every kind of message of one signer.
	r = newArrivedRig(t)
	r.configure("p")
	for i, m := range []*ConsensusMsg{vtfVote(r.setup, r.e, repeatView+400, 1, types.Hash{1}),
		vtfVote(r.setup, r.e, repeatView+401, 1, types.Hash{2}), r.timeout(repeatView + 300)} {
		if passed := r.n.s.directStreamMessage(r.e, vtfGossip(t, m), "p", time.Time{}); passed != (i == 0) {
			t.Fatalf("message %d: passed %v, only the first is checked at once", i, passed)
		}
	}
	r.covers("a Vote of a higher view waits")
}

// Requests refused for the peer's own budget stay in its list as well: an honest
// relay asks again for the same signer and view with a higher certificate.
func TestRefusedRequestStaysListed(t *testing.T) {
	r := newArrivedRig(t)
	r.configure("p")
	const view = repeatView + 1
	r.request(&ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(r.e, r.setup, view, 1, 1)}, "p")
	if a := r.request(r.timeout(view), "p"); a != consensusMsgRateLimited {
		t.Fatalf("answer %d", a)
	}
	r.covers("second copy by request")
}

// Peer x brings the bytes of p's message first and has them dropped, each time in a
// place of x. The router drops p's copy as seen. It counts all the same.
func TestAnotherPeerDecidesNothing(t *testing.T) {
	flood := func(r *arrivedRig) { // x loses what it has in the list, by its own number
		for i := range uint32(arrivedListed + 1) {
			r.n.s.arrived.add(arrival{from: "x", data: binary.BigEndian.AppendUint32(nil, i)})
		}
	}
	for name, first := range map[string]func(*arrivedRig) *ConsensusMsg{
		"far slot of x": func(r *arrivedRig) *ConsensusMsg {
			m := r.timeout(repeatView + 500)
			for _, v := range []ViewNumber{repeatView + 800, repeatView + 900} { // the second has a false signature
				r.n.s.far.take(&ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(r.e, r.setup, v, 1, 2)}, "x", viaGossip, 4, time.Now(), time.Time{})
			}
			r.validate(m, "x")
			return m
		},
		"late channel": func(r *arrivedRig) *ConsensusMsg {
			m := r.timeout(repeatView - 1)
			for len(r.late) < cap(r.late) {
				r.late <- lateGossip{}
			}
			r.validate(m, "x")
			return m
		},
		"subscription": func(r *arrivedRig) *ConsensusMsg {
			m := r.timeout(repeatView + 1)
			r.validate(m, "x")
			return m
		},
		"direct stream": func(r *arrivedRig) *ConsensusMsg {
			m := r.timeout(repeatView + 1)
			r.n.s.checkCost.lines["x"].inside.Add(waitConfigured)
			r.n.s.directStreamMessage(r.e, vtfGossip(t, m), "x", time.Time{})
			return m
		},
	} {
		r := newArrivedRig(t)
		r.configure("p", "x")
		m := first(r)
		flood(r)
		r.repeat(m, "p")
		r.goesOn("p")
		r.covers(name)
	}
}

// A third block hash of one signer is not looked at, but the certificate that rides
// along may be new. It counts at the mark.
func TestCertificateOfAThirdHash(t *testing.T) {
	r := newArrivedRig(t)
	r.configure("p", "x")
	for i := range byte(3) {
		v := vtfVote(r.setup, r.e, repeatView+1, 1, types.Hash{0x70 + i})
		if i == 2 {
			v.Payload.(*Vote).HighTC = r.timeout(repeatView + 1).Payload.(*TimeoutMessage).HighTC
			if !r.n.s.passed.known(nameOf(v), 0, time.Now()) {
				t.Fatal("it is looked at")
			}
			r.gossip(v, "p")
			r.goesOn("p")
			break
		}
		r.gossip(v, "x")
	}
	r.covers("third hash")
}

// Bytes that were judged are not listed when their copy is pushed out, whoever
// brings them. What the mark finds false leaves the list.
func TestListKeepsNothingJudged(t *testing.T) {
	r := newArrivedRig(t)
	r.configure("p", "x")
	old := &ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(r.e, r.setup, 1, 1, 1)}
	r.validate(old, "x")
	r.n.s.arrived.pushedOut(heldMessage{from: "p", data: vtfGossip(t, old)})
	if n := len(r.n.s.arrived.listed()); n != 0 {
		t.Errorf("%d listed", n)
	}
	w := vtfGossip(t, r.falseTimeout(repeatView+1))
	for _, data := range [][]byte{{1}, w, w} {
		r.n.s.arrived.add(arrival{from: "x", data: data})
	}
	for range 2 { // the second copy goes with the second mark
		r.n.s.takeInArrived(context.Background(), r.e, r.n.s.arrivedByNow())
	}
	if n := len(r.n.s.arrived.listed()); n != 0 {
		t.Errorf("%d still listed", n)
	}
}

// This member's own Timeout by request: it counts when its slot is taken, and with a
// certificate that is false.
func TestOwnTimeoutByRequest(t *testing.T) {
	const w = repeatView + 300
	r := newArrivedRig(t)
	r.configure("p")
	own := func(view ViewNumber) *TimeoutMessage {
		return signedTimeout(r.e, r.setup, view, arrivedSelf, arrivedSelf)
	}
	for _, v := range []ViewNumber{w + 100, w + 101} { // in the slot only
		r.n.s.far.take(&ConsensusMsg{Type: MsgTimeout, Payload: own(v)}, "p", viaRequest, 4, time.Now(), time.Time{})
	}
	if a := r.request(&ConsensusMsg{Type: MsgTimeout, Payload: own(w)}, "p"); a != consensusMsgRateLimited {
		t.Fatalf("answer %d", a)
	}
	r.commit(r.floor + 1)
	if floor := r.ends(); floor != w {
		t.Errorf("slot taken: floor %d, want %d", floor, w)
	}

	r = newArrivedRig(t)
	m := own(repeatView + 40)
	m.HighQC = p1VoteQC(t, r.setup, p1TestIdentity, 10, types.Hash{0x16})
	m.HighQC.View++
	if a := r.request(&ConsensusMsg{Type: MsgTimeout, Payload: m}, "p"); a != consensusMsgInvalid {
		t.Fatalf("answer %d", a)
	}
	r.commit(r.floor + 1)
	if floor := r.ends(); floor != repeatView+40 {
		t.Errorf("false certificate: floor %d, want %d", floor, repeatView+40)
	}
}

// A QC from view_cert counts when it was verified, also if the engine cannot enter.
func TestVerifiedQCFromViewCertCounts(t *testing.T) {
	r := newArrivedRig(t)
	r.e.SetVoteJournal(journalFunc(func(*ConsensusState) error { return errors.New("disk full") }))
	qc := p1VoteQC(t, r.setup, p1TestIdentity, arrivedQC, types.Hash{0x15})
	_, _ = r.e.AcceptViewCert(vcQCBody(t, ViewReportKindQCVote, qc), repeatView)
	r.e.mu.Lock()
	shown := r.e.shownFloor
	r.e.mu.Unlock()
	if v := r.e.CurrentView(); v != repeatView || shown != arrivedQC+1 {
		t.Fatalf("view %d, shown %d", v, shown)
	}
}

// A message too old for the engine that is checked for its certificate is not passed
// on.
func TestTooOldMessageIsNotPassedOn(t *testing.T) {
	r := newArrivedRig(t)
	if _, forward, err := r.n.s.judgeAged(r.e, r.tooOld(), "b"); forward || err != nil {
		t.Fatalf("forward %v err %v", forward, err)
	}
}
