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
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// Places shared by all senders that have no room, and roads that end without a
// check: the message stays listed. TestFloorCoversWhatHasArrived runs these too.
func init() {
	arrivedPlaces["late channel, full"] = func(r *arrivedRig, _, _, late *ConsensusMsg) {
		for len(r.late) < cap(r.late) {
			r.late <- lateGossip{}
		}
		r.validate(late, "b")
	}
	arrivedPlaces["request, no slot free"] = func(r *arrivedRig, near, _, _ *ConsensusMsg) {
		for range consensusMsgVerifyInFlight {
			r.n.s.consensusMsgVerifySlots <- struct{}{}
		}
		if a := r.request(near, "b"); a != consensusMsgRateLimited {
			r.t.Fatalf("answer %d", a)
		}
	}
	arrivedPlaces["request, its time is up"] = func(r *arrivedRig, near, _, _ *ConsensusMsg) {
		r.debt()
		if a := r.request(near, "b"); a != consensusMsgRateLimited {
			r.t.Fatalf("answer %d", a)
		}
	}
	arrivedPlaces["queue of the router, dropped there, many after it"] = func(r *arrivedRig, near, _, _ *ConsensusMsg) {
		if r.n.s.takeConsensusMessage("b", vtfGossip(r.t, near)) {
			r.t.Fatal("held")
		}
		for i := range uint32(2 * routedWindows * waitStrangers) {
			r.n.s.checkCost.strangerLine.noteRouted(heldMessage{from: "b", data: binary.BigEndian.AppendUint32(nil, i)}, waitStrangers)
		}
	}
	arrivedPlaces["checked, too old for the engine"] = func(r *arrivedRig, _, _, _ *ConsensusMsg) {
		r.validate(r.tooOld(), "b")
	}
	arrivedPlaces["direct stream, too old for the engine"] = func(r *arrivedRig, _, _, _ *ConsensusMsg) {
		r.n.s.directStreamMessage(r.e, vtfGossip(r.t, r.tooOld()), "b", time.Time{})
	}
}

func (r *arrivedRig) tooOld() *ConsensusMsg {
	m := r.timeout(1)
	if classifyGossipAge(m, r.e.CurrentView()) != gossipTooLate {
		r.t.Fatal("not too old")
	}
	return m
}

func (r *arrivedRig) request(msg *ConsensusMsg, from peer.ID) byte {
	r.t.Helper()
	envelope, err := EncodeH2V4Envelope(H2V4Envelope{Identity: p1TestIdentity, Message: msg})
	if err != nil {
		r.t.Fatal(err)
	}
	return r.n.s.handleConsensusMsg(envelope, from)
}

// configure gives the peers lines and lists of their own.
func (r *arrivedRig) configure(ids ...peer.ID) { r.n.s.SetConfiguredPeers(ids) }

// falseTimeout has a true signature and a TC that is false; each view another one.
func (r *arrivedRig) falseTimeout(view ViewNumber) *ConsensusMsg {
	m := r.timeout(view)
	m.Payload.(*TimeoutMessage).HighTC.HighQC.View += view
	return m
}

// A sender that fills its part of the list pushes out nothing but its own.
func TestListIsCountedPerSender(t *testing.T) {
	r := newArrivedRig(t)
	r.configure("p", "flooder")
	r.validate(r.timeout(repeatView+1), "p")
	for _, from := range []peer.ID{"flooder", "stranger"} {
		for i := range uint32(arrivedListed + 100) {
			r.n.s.arrived.add(arrival{from: from, data: binary.BigEndian.AppendUint32(nil, i)})
		}
		for range 2 * heldBytes / MaxConsensusWireMsg {
			r.n.s.arrived.add(arrival{from: from, data: make([]byte, MaxConsensusWireMsg)})
		}
	}
	bytes, count := map[peer.ID]int{}, map[peer.ID]int{}
	for _, m := range r.n.s.arrived.listed() {
		bytes[m.from] += len(m.data)
		count[m.from]++
	}
	if count["p"] != 1 || count["flooder"] > arrivedListed || bytes["flooder"] > heldBytes || bytes["stranger"] > heldBytes || count["stranger"] < 2 {
		t.Fatalf("listed %v, bytes %v", count, bytes)
	}
	r.commit(r.floor + 1)
	if floor := r.ends(); floor < arrivedTC+1 {
		t.Fatalf("floor %d", floor)
	}
}

// One configured peer floods with false messages on two roads and never stops. The
// member still ends its abstention, and the message of another peer counts.
func TestFloodingPeerDoesNotHoldTheEndUp(t *testing.T) {
	r := newArrivedRig(t)
	r.configure("p", "flooder")
	var wires [][]byte
	for i := range 600 {
		wires = append(wires, vtfGossip(t, r.falseTimeout(repeatView+ViewNumber(i%80)+1+ViewNumber(i/80)*1000)))
	}
	if r.n.s.takeConsensusMessage("p", vtfGossip(t, r.timeout(repeatView+1))) {
		t.Fatal("held")
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	for road := range 2 {
		go func() {
			defer func() { stopped <- struct{}{} }()
			for i := road; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if w := wires[i%len(wires)]; road == 0 {
					r.n.s.takeConsensusMessage("flooder", w)
				} else {
					r.n.s.arrived.pushedOut(heldMessage{from: "flooder", data: w}) // the router had no room
				}
			}
		}()
	}
	defer func() { close(stop); <-stopped; <-stopped }()
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	r.commit(r.floor + 1)
	if floor := r.ends(); floor < arrivedTC+1 {
		t.Errorf("floor %d", floor)
	}
	if took := time.Since(start); took > arrivedCheckTime {
		t.Errorf("the end took %v", took)
	}
}

// After the end nothing is kept of the router's messages, for any peer.
func TestCopiesAreForgottenAtTheEnd(t *testing.T) {
	r := newArrivedRig(t)
	r.configure("p")
	lines := []*checkLine{r.n.s.checkCost.strangerLine, r.n.s.checkCost.lines["p"]}
	give := func(size int) {
		for i, from := range []peer.ID{"b", "p"} {
			lines[i].mu.Lock()
			lines[i].window = time.Time{}
			lines[i].mu.Unlock()
			if r.n.s.takeConsensusMessage(from, make([]byte, size)) {
				t.Fatal("held")
			}
		}
	}
	for i := range 7 {
		give(MaxConsensusWireMsg - i)
	}
	give(MaxConsensusWireMsg + 1) // no message is that long
	for _, l := range lines {
		if len(l.routed) != 7 {
			t.Fatalf("%d kept, want 7", len(l.routed))
		}
	}
	r.n.s.arrived.add(arrival{data: []byte{1}}).done()
	r.commit(r.floor + 1)
	r.ends()
	r.listStops()
	for range 100 {
		give(1)
	}
	for _, l := range lines {
		if len(l.routed) != 0 || l.routedBytes != 0 {
			t.Errorf("%d messages, %d bytes kept", len(l.routed), l.routedBytes)
		}
	}
	if n := len(r.n.s.arrived.looked.have) + len(r.n.s.arrived.falses.have); n != 0 {
		t.Errorf("%d names kept", n)
	}
}

// The same false bytes, however often they came, are checked once, and not again at
// the next mark. A message with a true signature and one false certificate counts
// as false bytes too: the engine has the rest of it.
func TestFalseBytesAreCheckedOnce(t *testing.T) {
	for name, spoil := range map[string]func(*TimeoutMessage){
		"a false certificate beside": func(m *TimeoutMessage) { m.HighTC.HighQC.View += 40 },
		"a false signature":          func(m *TimeoutMessage) { m.View++ },
	} {
		cost := func(copies int) (first, second uint64) {
			r := newArrivedRig(t)
			bad := r.timeout(repeatView + 1)
			spoil(bad.Payload.(*TimeoutMessage))
			w := vtfGossip(t, bad)
			for range copies {
				r.n.s.checkCost.strangerLine.noteRouted(heldMessage{from: "b", data: w}, waitStrangers)
			}
			mark := func() uint64 {
				return pairingsOf(func() { r.n.s.takeInArrived(context.Background(), r.e, r.n.s.arrivedByNow()) })
			}
			return mark(), mark()
		}
		one, _ := cost(1)
		first, second := cost(routedWindows * waitStrangers)
		if one == 0 || first != one || second != 0 {
			t.Errorf("%s: %d checks for one copy, %d for many, %d at the second mark", name, one, first, second)
		}
	}
}

// The highest claim is checked first, so that a good one settles those below it.
func TestHighestClaimIsCheckedFirst(t *testing.T) {
	r := newArrivedRig(t)
	const n = 40
	for i := range n {
		m := signedTimeout(r.e, r.setup, repeatView+1, 1, 1)
		m.HighQC = p1VoteQC(t, r.setup, p1TestIdentity, 100+ViewNumber(i), types.Hash{0x31, byte(i)})
		r.n.s.arrived.add(arrival{from: "b", data: vtfGossip(t, &ConsensusMsg{Type: MsgTimeout, Payload: m})})
	}
	if got := pairingsOf(func() { r.n.s.takeInArrived(context.Background(), r.e, r.n.s.arrivedByNow()) }); got > n/2 {
		t.Errorf("%d checks for %d messages with ever higher certificates", got, n)
	}
}

// A Timeout that came by request teaches no address, at the mark and from a far
// slot as on its own road. One from a direct stream does.
func TestRequestTeachesNoAddress(t *testing.T) {
	for name, wait := range map[string]func(*arrivedRig){
		"waits for its check": func(r *arrivedRig) {
			for range consensusMsgVerifyInFlight {
				r.n.s.consensusMsgVerifySlots <- struct{}{}
			}
			r.request(r.timeout(repeatView+1), "relay")
		},
		"far slot": func(r *arrivedRig) {
			first := r.timeout(repeatView + 499)
			r.n.s.far.take(first, "relay", viaRequest, 4, time.Now(), time.Time{})
			r.request(r.timeout(repeatView+500), "relay")
			if out := r.n.s.arrived.listed(); len(out) != 1 || out[0].via != viaRequest {
				t.Fatalf("listed %+v", out)
			}
			if out := r.n.s.far.due(time.Now().Add(time.Hour)); len(out) != 1 || out[0].via != viaRequest {
				t.Fatalf("from the slot: %+v", out)
			}
		},
		"far slot, its turn has come": func(r *arrivedRig) {
			first := r.timeout(repeatView + 499)
			r.n.s.far.take(first, "relay", viaRequest, 4, time.Now().Add(-time.Hour), time.Time{})
			slot := r.n.s.far.slots[farKey{sender: 1}]
			slot.waiting, slot.from, slot.via = r.timeout(repeatView+500), "relay", viaRequest
			r.n.s.wg.Add(1)
			go r.n.s.lateGossipLoop(r.late)
			for end := time.Now().Add(10 * time.Second); r.e.CurrentView() < arrivedTC; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("not given to the engine")
				}
			}
		},
	} {
		r := newArrivedRig(t)
		r.n.s.rotor = NewRotor(3)
		wait(r)
		r.commit(r.floor + 1)
		r.ends()
		if id, ok := r.n.s.rotor.LookupPeer(r.setup.vs, 1); ok {
			t.Errorf("%s: learned %q", name, id)
		}
	}
	r := newArrivedRig(t)
	r.n.s.rotor = NewRotor(3)
	r.n.s.arrived.add(arrival{from: "author", via: viaDirect, data: vtfGossip(t, r.timeout(repeatView+1))})
	r.commit(r.floor + 1)
	r.ends()
	if id, _ := r.n.s.rotor.LookupPeer(r.setup.vs, 1); id != "author" {
		t.Errorf("learned %q from a direct stream", id)
	}
}

// Direct streams and requests are listed before they are decoded.
func TestBytesAreListedBeforeTheDecode(t *testing.T) {
	r := newArrivedRig(t)
	listed := -1
	look := func() { listed = len(r.n.s.arrived.listed()) }
	r.n.s.decodeProbe = func(string) { look() }
	r.request(r.timeout(repeatView+1), "b")
	if listed != 1 {
		t.Errorf("request: %d listed", listed)
	}
	r.n.s.decodeProbe = nil
	r.n.s.p2p = lookingP2P{r.n.s.p2p, look}
	listed = -1
	r.n.s.directStreamMessage(r.e, vtfGossip(t, r.timeout(repeatView+1)), "b", time.Time{})
	if listed != 1 {
		t.Errorf("direct stream: %d listed", listed)
	}
	if n := len(r.n.s.arrived.listed()); n != 0 {
		t.Errorf("%d listed at the end", n)
	}
}

// answersRig has the transports of view_cert and view_report. The peer's answers
// carry TC(199); before one is given out the engine is held.
func answersRig(t *testing.T) (r *arrivedRig, held chan struct{}) {
	r = newArrivedRig(t)
	held = make(chan struct{}, 1)
	hold := func() { r.e.mu.Lock(); held <- struct{}{} }
	body := vcTCBody(t, *r.timeout(repeatView + 1).Payload.(*TimeoutMessage).HighTC)
	other := v14Responder(t, r.setup, 2, 0, GenesisQC()) // not the signer of the Timeout
	signedUpTo(other, arrivedTC)                         // but of the TC
	if err := other.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: *r.timeout(repeatView + 1)}); err != nil || other.CurrentView() != arrivedTC+1 {
		t.Fatalf("view %d err %v", other.CurrentView(), err)
	}
	reports, certs := newV14Net("n"), newVCNet(&vcClock{}, "p1")
	reports.addEngine("p1", other)
	reports.tamper = func(round int, _ peer.ID, b []byte) ([]byte, bool) {
		if round > 1 {
			return nil, false
		}
		hold()
		return b, true
	}
	certs.respond = func(peer.ID, uint64) ([]byte, error) { hold(); return body, nil }
	r.n.s.p2p = answersP2P{repeatP2P: r.n.s.p2p.(repeatP2P), v14Net: reports, vcNet: certs}
	r.n.s.rotor = NewRotor(3)
	return r, held
}

type answersP2P struct {
	repeatP2P
	*v14Net
	*vcNet
}

// The answers to own requests are listed while they are handled, and taken off.
func TestAnswersAreListedWhileHandled(t *testing.T) {
	for name, ask := range map[string]func(*arrivedRig){
		"view report": func(r *arrivedRig) { r.e.dropFloor(true); r.n.s.floorFromReports = true; r.n.s.startViewReports() },
		"view_cert": func(r *arrivedRig) {
			r.n.s.startViewCerts()
			r.n.s.viewCertClient.request(r.n.s.ctx, "p1", repeatView)
		},
	} {
		r, held := answersRig(t)
		ask(r)
		<-held
		wait := func(want int) {
			t.Helper()
			for end := time.Now().Add(10 * time.Second); len(r.n.s.arrived.listed()) != want; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					r.t.Errorf("%s: %d listed, want %d", name, len(r.n.s.arrived.listed()), want)
					return
				}
			}
		}
		wait(1)
		r.e.mu.Unlock()
		wait(0)
		if v := r.e.CurrentView(); v != arrivedTC+1 {
			t.Errorf("%s: view %d", name, v)
		}
	}
}

// The mark takes in an answer that waits: its certificate moves this member as on
// the answer's own road.
func TestMarkTakesAnAnswer(t *testing.T) {
	for _, name := range []string{"view report", "view_cert"} {
		r, held := answersRig(t)
		go func() { <-held; r.e.mu.Unlock() }()
		var view ViewNumber
		listed := func(from peer.ID, take func()) func() {
			done := r.n.s.arrived.addAnswer(from, take)
			r.n.s.takeInArrived(context.Background(), r.e, r.n.s.arrivedByNow())
			view = r.e.CurrentView()
			return done
		}
		p2p := r.n.s.p2p.(answersP2P)
		if name == "view_cert" {
			c := NewViewCertClient(r.e, p2p.vcNet)
			c.spawn, c.listed = func(f func()) { f() }, listed
			c.request(context.Background(), "p1", repeatView)
		} else {
			cfg := ViewReportConfig{Listed: listed}
			cfg.defaults()
			runViewReportRound(context.Background(), r.e, p2p.v14Net, types.Hash{1}, cfg, func(viewReportRoundResult) {})
		}
		if view != arrivedTC+1 {
			t.Errorf("%s: view %d after the mark", name, view)
		}
	}
}

// A verified TC counts at once, with its own view and the one it enters, though its
// HighQC is old, a single report brings it and the engine cannot take it over.
func TestVerifiedTCCountsAtOnce(t *testing.T) {
	for name, bring := range map[string]func(r *arrivedRig){
		"view report": func(r *arrivedRig) {
			runViewReportRound(context.Background(), r.e, r.n.s.p2p.(answersP2P).v14Net, types.Hash{1}, defaultReportConfig(),
				func(viewReportRoundResult) { r.t.Error("one report completes a round") })
		},
		"view_cert": func(r *arrivedRig) {
			body, _ := r.n.s.p2p.(answersP2P).vcNet.respond("p1", 0)
			_, _ = r.e.AcceptViewCert(body, repeatView)
		},
		"direct stream": func(r *arrivedRig) {
			r.n.s.directStreamMessage(r.e, vtfGossip(r.t, r.timeout(repeatView+1)), "b", time.Time{})
		},
		"request": func(r *arrivedRig) { r.request(r.timeout(repeatView+1), "b") },
	} {
		r, held := answersRig(t)
		go func() { <-held; r.e.mu.Unlock() }()
		r.e.SetVoteJournal(journalFunc(func(*ConsensusState) error { return errors.New("disk full") }))
		bring(r)
		if v := r.e.CurrentView(); v != repeatView {
			t.Fatalf("%s: view %d, the entry was to fail", name, v)
		}
		r.e.SetVoteJournal(r.j)
		r.commit(r.floor + 1)
		if floor := r.ends(); floor != arrivedTC+1 {
			t.Errorf("%s: floor %d, want %d", name, floor, arrivedTC+1)
		}
	}
}

func defaultReportConfig() (cfg ViewReportConfig) { cfg.defaults(); return cfg }

// A round that has its quorum still takes the certificates of the later answers.
func TestReportsAfterTheQuorumCount(t *testing.T) {
	setup := newTestSetup(t, 7)
	e, _, _ := v14Requester(t, setup, 6)
	net := newV14Net("me")
	for i := range 5 {
		net.addEngine(string(rune('a'+i)), v14Responder(t, setup, i, 0, GenesisQC()))
	}
	lock := p1QC(t, setup.keys, setup.vs, 30, types.Hash{30}, e.voteSigningMessage(30, types.Hash{30}), 0, 1, 2, 3, 4)
	last := v14Responder(t, setup, 5, 31, lock)
	net.addEngine("last", last)
	var n0 ViewNumber
	runViewReportRound(context.Background(), e, net, types.Hash{1}, defaultReportConfig(), func(r viewReportRoundResult) {
		if n0 != 0 {
			t.Error("the round completes twice")
		}
		n0 = r.n0
	})
	if n0 != 1 || e.LockedQC().View != 30 {
		t.Fatalf("n0 %d, lock %d", n0, e.LockedQC().View)
	}
}

// When the view of an own vote cannot be written, the next own message or the next
// mark writes it.
func TestLeastFloorIsWrittenLater(t *testing.T) {
	const w = repeatView + 30
	for name, next := range map[string]func(*arrivedRig){
		"own message": func(r *arrivedRig) { r.e.noteOwnSigned(r.ownVote(MsgCommitVote, w)) },
		"mark":        func(r *arrivedRig) { r.e.answerAbstentionGate(false, 0) },
	} {
		r := newArrivedRig(t)
		writes := 0
		r.e.SetVoteJournal(journalFunc(func(st *ConsensusState) error {
			if writes++; writes == 1 {
				return errors.New("disk full")
			}
			return r.j.JournalVote(st)
		}))
		r.e.noteOwnSigned(r.ownVote(MsgCommitVote, w))
		if st := r.j.load(t); st.LeastVoteFloor >= w {
			t.Fatal("written")
		}
		next(r)
		if st := r.j.load(t); st.LeastVoteFloor != w || !st.VoteFloorPending {
			t.Errorf("%s: least floor %d", name, st.LeastVoteFloor)
		}
		next(r)
		if writes != 2 {
			t.Errorf("%s: %d writes, want 2", name, writes)
		}
	}
}

// lookingP2P calls look when an encoder is asked for, which is before a decode.
type lookingP2P struct {
	P2PPublisher
	look func()
}

func (p lookingP2P) Encoding() encoder.NetworkEncoding { p.look(); return p.P2PPublisher.Encoding() }

// A signer's third block hash for one view and type is not looked at any more, but
// an own message always is, on every road and at the mark. The third one alone
// raises the least floor as well as the first.
func TestThirdOwnMessageCounts(t *testing.T) {
	const w = repeatView + 30
	for name, send := range map[string]func(*arrivedRig, *ConsensusMsg){
		"engine": func(r *arrivedRig, m *ConsensusMsg) {
			_ = r.e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: *m})
		},
		"gossip": func(r *arrivedRig, m *ConsensusMsg) { r.validate(m, "b") },
		"held": func(r *arrivedRig, m *ConsensusMsg) {
			p := r.n.s.p2p
			r.n.s.p2p = nil // it is not passed on
			r.n.s.judgeHeld(heldMessage{from: "b", data: vtfGossip(r.t, m)}, "topic", &encoder.SszNetworkEncoder{})
			r.n.s.p2p = p
		},
		"direct stream": func(r *arrivedRig, m *ConsensusMsg) {
			r.n.s.directStreamMessage(r.e, vtfGossip(r.t, m), "b", time.Time{})
		},
		"mark": func(r *arrivedRig, m *ConsensusMsg) {
			r.n.s.takeInArrived(context.Background(), r.e, []arrival{{from: "b", data: vtfGossip(r.t, m)}})
		},
	} {
		r := newArrivedRig(t)
		for i := range byte(3) {
			h := types.Hash{0x70 + i}
			// Nothing of the ones before counts, but the record of passed messages knows them.
			r.e.mu.Lock()
			r.e.shownFloor, r.e.leastFloor, r.e.ownHeard = 0, 0, nil
			r.e.mu.Unlock()
			vote := vtfVote(r.setup, r.e, w, arrivedSelf, h)
			if known := r.n.s.passed.known(nameOf(vote), 0, time.Now()); known != (i == 2) {
				t.Fatalf("%s: vote %d is known: %v", name, i+1, known)
			}
			send(r, vote)
			r.n.s.passed.note(nameOf(vote), 0, false, time.Now())
			r.e.mu.Lock()
			shown, least := r.e.shownFloor, r.e.leastFloor
			r.e.mu.Unlock()
			if shown != w || least != w {
				t.Errorf("%s: vote %d: shown %d, least floor %d, want %d", name, i+1, shown, least, w)
			}
		}
		r.commit(r.floor + 1)
		r.staysSilent(name)
		r.commit(w + 1)
		r.ends()
	}
}

// Requests refused because the entries of all peers together are too many are not
// the sender's doing: the message stays listed.
func TestRequestRefusedForTheOthersStaysListed(t *testing.T) {
	r := newArrivedRig(t)
	r.n.s.consensusMsgLimit.cap = 0
	if a := r.request(r.timeout(repeatView+1), "b"); a != consensusMsgRateLimited {
		t.Fatalf("answer %d", a)
	}
	r.commit(r.floor + 1)
	if floor := r.ends(); floor < arrivedTC+1 {
		t.Fatalf("floor %d", floor)
	}
}

// A copy that the line pushes out is not listed when the message was judged and given
// to the engine.
func TestCopyOfAJudgedMessageIsNotListed(t *testing.T) {
	r := newArrivedRig(t)
	passed, waits := repeatTimeout(r.e, r.setup, 1), repeatTimeout(r.e, r.setup, 2)
	r.n.s.directStreamMessage(r.e, vtfGossip(t, passed), "b", time.Time{})
	before := len(r.n.s.arrived.listed())
	r.n.s.arrived.pushedOut(heldMessage{from: "b", data: vtfGossip(t, passed)})
	if n := len(r.n.s.arrived.listed()); n != before {
		t.Errorf("%d listed, want %d", n, before)
	}
	r.n.s.arrived.pushedOut(heldMessage{from: "b", data: vtfGossip(t, waits)})
	if n := len(r.n.s.arrived.listed()); n != before+1 {
		t.Errorf("%d listed, want %d", n, before+1)
	}
}
