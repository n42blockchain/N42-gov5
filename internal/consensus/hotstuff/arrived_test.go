// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// arrivedRig is member 3 without a vote record, with a collected floor. Its topic
// validator and channels are real; the test moves the messages.
type arrivedRig struct {
	t     *testing.T
	setup *testSetup
	n     *repeatNode
	e     *ConsensusEngine
	j     *dbVoteJournal
	late  chan lateGossip
	floor ViewNumber
}

const arrivedSelf = 3

func newArrivedRig(t *testing.T) *arrivedRig {
	t.Helper()
	setup := newTestSetup(t, 4)
	n := newRepeatNode(t, setup, arrivedSelf, "n")
	r := &arrivedRig{t: t, setup: setup, n: n, e: n.e, j: &dbVoteJournal{db: memdb.NewTestDB(t)}, late: make(chan lateGossip, 8)}
	r.e.SetVoteJournal(r.j)
	r.e.StartNoJournalAbstain()
	r.guard()
	t.Cleanup(func() { n.s.cancel(); n.s.wg.Wait() })
	floor, set, err := r.e.SetViewReportFloor(repeatView+1, 0)
	if err != nil || !set {
		t.Fatalf("floor %d set %v err %v", floor, set, err)
	}
	r.floor = floor
	return r
}

// guard wires the end of the abstention as Service.Start does.
func (r *arrivedRig) guard() {
	r.n.s.arrived = newArrivals(r.n.s.checkCost)
	r.n.s.guardAbstentionEnd(r.e)
}

// commit brings the CommitQC of view and its block.
func (r *arrivedRig) commit(view ViewNumber) {
	commitTo(r.t, r.setup, r.e, view, types.Hash{0xc0, byte(view), byte(view >> 8)}, types.Hash{0xc0, 1})
}

// ends waits for the end and returns the floor of the record that ended it.
func (r *arrivedRig) ends() ViewNumber {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if floor, pending := r.e.VoteFloor(); !pending {
			if st := r.j.load(r.t); st.VoteFloorPending || st.VoteFloor != floor {
				r.t.Fatalf("record: floor %d pending %v, engine %d", st.VoteFloor, st.VoteFloorPending, floor)
			}
			return floor
		}
	}
	r.t.Fatal("the abstention does not end")
	return 0
}

// listStops waits until the service has forgotten what the list held.
func (r *arrivedRig) listStops() {
	r.t.Helper()
	a := r.n.s.arrived
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		a.mu.Lock()
		n := len(a.on) // cleared last
		a.mu.Unlock()
		if n == 0 && !a.watching() {
			return
		}
	}
	r.t.Fatal("the list does not stop")
}

func (r *arrivedRig) staysSilent(what string) {
	r.t.Helper()
	time.Sleep(100 * time.Millisecond)
	if _, pending := r.e.VoteFloor(); !pending {
		r.t.Fatalf("%s: the abstention ended", what)
	}
}

const (
	arrivedQC = ViewNumber(150)
	arrivedTC = ViewNumber(199)
)

// timeout is member 1's Timeout of view with TC(199), whose HighQC is of 150.
func (r *arrivedRig) timeout(view ViewNumber) *ConsensusMsg {
	m := signedTimeout(r.e, r.setup, view, 1, 1)
	tc := p1TC(r.t, r.setup, arrivedTC, p1VoteQC(r.t, r.setup, p1TestIdentity, arrivedQC, types.Hash{0x15}))
	m.HighTC = &tc
	return &ConsensusMsg{Type: MsgTimeout, Payload: m}
}

func (r *arrivedRig) ownVote(typ ConsensusMsgType, view ViewNumber) *ConsensusMsg {
	h := types.Hash{0x77}
	switch typ {
	case MsgVote:
		return vtfVote(r.setup, r.e, view, arrivedSelf, h)
	case MsgProposal:
		justify := p1VoteQC(r.t, r.setup, p1TestIdentity, repeatView-1, types.Hash{0x76})
		return &ConsensusMsg{Type: MsgProposal, Payload: p1Proposal(r.setup, p1TestIdentity, view, h, justify, arrivedSelf)}
	}
	return &ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: view, BlockHash: h, Voter: arrivedSelf,
		Signature: r.setup.keys[arrivedSelf].Sign(r.e.commitSigningMessage(view, h)).Marshal()}}
}

func (r *arrivedRig) validate(msg *ConsensusMsg, from peer.ID) {
	r.n.s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, r.late)(context.Background(), from, vtfPubsubMsg(vtfGossip(r.t, msg), false))
}

// debt makes the strangers owe time, and another message have the turn.
func (r *arrivedRig) debt() {
	r.n.s.checkCost.failed("x", time.Minute, time.Now())
	r.n.s.checkCost.strangerLine.turn <- struct{}{}
}

// far leaves msg in a slot whose turn was just used.
func (r *arrivedRig) far(msg *ConsensusMsg, from peer.ID) {
	r.t.Helper()
	first := *msg.Payload.(*TimeoutMessage)
	first.View--
	r.n.s.far.take(&ConsensusMsg{Type: MsgTimeout, Payload: &first}, from, viaGossip, 4, time.Now(), time.Time{})
	r.validate(msg, from)
	if i, _ := messageSenderIndex(msg); r.n.s.far.slots[farKey{sender: i}].waiting == nil {
		r.t.Fatal("it does not wait")
	}
}

// inside waits until n messages of strangers are on their way.
func (r *arrivedRig) inside(n int64) {
	r.t.Helper()
	for end := time.Now().Add(10 * time.Second); r.n.s.checkCost.strangerLine.inside.Load() < n; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatal("the message does not wait")
		}
	}
}

// arrivedPlaces brings msg, a Timeout of a near view, to each place where a
// message waits outside the engine, and leaves it there.
var arrivedPlaces = map[string]func(r *arrivedRig, near, far, late *ConsensusMsg){
	"far slot": func(r *arrivedRig, _, far, _ *ConsensusMsg) { r.far(far, "b") },
	"line of a peer in debt": func(r *arrivedRig, near, _, _ *ConsensusMsg) {
		r.debt()
		if !r.n.s.takeConsensusMessage("b", vtfGossip(r.t, near)) {
			r.t.Fatal("not held")
		}
	},
	"queue of the router": func(r *arrivedRig, near, _, _ *ConsensusMsg) {
		if r.n.s.takeConsensusMessage("b", vtfGossip(r.t, near)) {
			r.t.Fatal("held")
		}
	},
	"checked, not read by the subscriber": func(r *arrivedRig, near, _, _ *ConsensusMsg) { r.validate(near, "b") },
	"late channel": func(r *arrivedRig, _, _, late *ConsensusMsg) {
		r.validate(late, "b")
		if len(r.late) != 1 {
			r.t.Fatal("not in the late channel")
		}
	},
	"direct stream": func(r *arrivedRig, near, _, _ *ConsensusMsg) {
		r.debt()
		r.n.s.wg.Add(1)
		go func() {
			defer r.n.s.wg.Done()
			r.n.s.directStreamMessage(r.e, vtfGossip(r.t, near), "b", time.Time{})
		}()
		r.inside(1)
	},
	"request": func(r *arrivedRig, near, _, _ *ConsensusMsg) {
		envelope, err := EncodeH2V4Envelope(H2V4Envelope{Identity: p1TestIdentity, Message: near})
		if err != nil {
			r.t.Fatal(err)
		}
		r.debt()
		r.n.s.wg.Add(1)
		go func() {
			defer r.n.s.wg.Done()
			r.n.s.handleConsensusMsg(envelope, "b")
		}()
		r.inside(1)
	},
}

// Wherever a certificate waits when the commit comes: the floor covers the view it
// leads to, its QC is the lock, and the commit ends the abstention all the same.
func TestFloorCoversWhatHasArrived(t *testing.T) {
	for name, wait := range arrivedPlaces {
		t.Run(name, func(t *testing.T) {
			r := newArrivedRig(t)
			wait(r, r.timeout(repeatView+1), r.timeout(repeatView+500), r.timeout(repeatView-1))
			r.commit(r.floor + 1)
			if floor := r.ends(); floor < arrivedTC+1 {
				t.Errorf("floor %d, the certificate leads to %d", floor, arrivedTC+1)
			}
			if lock := r.e.LockedQC(); lock.View != arrivedQC {
				t.Errorf("lock %d, want %d", lock.View, arrivedQC)
			}
			if r.e.ProductionRefused(arrivedTC+1) == "" {
				t.Error("a vote is allowed in the view that the certificate leads to")
			}
		})
	}
}

// An own CommitVote that waits holds the end up until a commit above its view.
func TestOwnVoteThatHasArrived(t *testing.T) {
	const w = repeatView + 30
	r := newArrivedRig(t)
	r.debt()
	r.n.s.takeConsensusMessage("b", vtfGossip(t, r.ownVote(MsgCommitVote, w)))
	r.commit(r.floor + 1)
	r.staysSilent("a commit below the own vote")
	if st := r.j.load(t); st.LeastVoteFloor != w || !st.VoteFloorPending {
		t.Fatalf("record: least floor %d pending %v, want %d", st.LeastVoteFloor, st.VoteFloorPending, w)
	}
	r.commit(w)
	r.staysSilent("a commit in the view of the own vote")
	r.commit(w + 1)
	if floor := r.ends(); floor < w+1 {
		t.Fatalf("floor %d", floor)
	}
}

// Every road looks at an own message before its age or its distance drops it. It raises
// the view the commit must be above, however often it comes. Member 3 leads both views.
func TestOwnMessagesOnEveryRoad(t *testing.T) {
	roads := map[string]func(*arrivedRig, *ConsensusMsg){
		"engine": func(r *arrivedRig, m *ConsensusMsg) {
			_ = r.e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: *m})
		},
		"gossip": func(r *arrivedRig, m *ConsensusMsg) { r.validate(m, "b") },
		"direct stream": func(r *arrivedRig, m *ConsensusMsg) {
			r.n.s.directStreamMessage(r.e, vtfGossip(r.t, m), "b", time.Time{})
		},
	}
	request := func(r *arrivedRig, m *ConsensusMsg) {
		envelope, err := EncodeH2V4Envelope(H2V4Envelope{Identity: p1TestIdentity, Message: m})
		if err != nil {
			t.Fatal(err)
		}
		r.n.s.handleConsensusMsg(envelope, "b")
	}
	for name, send := range map[string]func(*arrivedRig, *ConsensusMsg){"engine": roads["engine"], "gossip": roads["gossip"],
		"direct stream": roads["direct stream"], "request": request} {
		for _, view := range []ViewNumber{repeatView + 43, repeatView + 5003} {
			for _, typ := range []ConsensusMsgType{MsgVote, MsgCommitVote, MsgProposal, MsgTimeout} {
				if name == "request" && typ != MsgTimeout {
					continue // carries Timeouts only
				}
				r := newArrivedRig(t)
				m := &ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(r.e, r.setup, view, arrivedSelf, arrivedSelf)}
				if typ != MsgTimeout {
					m = r.ownVote(typ, view)
				}
				for range 3 {
					send(r, m)
				}
				r.e.mu.Lock()
				shown := r.e.shownFloor
				r.e.mu.Unlock()
				if shown != view {
					t.Errorf("%s: %v of view %d: shown %d", name, typ, view, shown)
				}
				r.commit(r.floor + 1)
				r.staysSilent(name)
				r.commit(view + 1)
				if floor := r.ends(); floor < view {
					t.Errorf("%s: %v of view %d: floor %d", name, typ, view, floor)
				}
			}
		}
	}

	// Older than any message that still counts: a TC has moved the member on.
	for name, send := range roads {
		r := newArrivedRig(t)
		const w = 120
		if err := r.e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: *r.timeout(repeatView + 1)}); err != nil || r.e.CurrentView() < w+50 {
			t.Fatalf("view %d err %v", r.e.CurrentView(), err)
		}
		send(r, r.ownVote(MsgCommitVote, w))
		r.commit(r.floor + 1)
		r.staysSilent(name + ", old")
		r.commit(w + 1)
		r.ends()
	}
}

// Only the own key shows an own message.
func TestFalseOwnMessageShowsNothing(t *testing.T) {
	const w = repeatView + 30
	r := newArrivedRig(t)
	m := r.ownVote(MsgCommitVote, w)
	p := m.Payload.(*CommitVote)
	p.Signature = r.setup.keys[1].Sign(r.e.commitSigningMessage(w, p.BlockHash)).Marshal()
	left := r.n.s.checkCost.strangers.left
	r.validate(m, "b")
	if r.n.s.checkCost.strangers.left >= left {
		t.Error("the false signature cost its peer nothing")
	}
	_ = r.e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: *m})
	r.n.s.takeConsensusMessage("b", vtfGossip(t, m))
	r.commit(r.floor + 1)
	if floor := r.ends(); floor != r.floor+2 { // the view that the commit entered
		t.Fatalf("floor %d, want %d", floor, r.floor+2)
	}
}

// What another member claims shows nothing and holds nothing up.
func TestForeignTimeoutFarAhead(t *testing.T) {
	r := newArrivedRig(t)
	r.far(&ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(r.e, r.setup, 1_000_000_000, 1, 1)}, "b")
	_ = am38Deliver(t, r.e, signedTimeout(r.e, r.setup, 1_000_000_000, 1, 1))
	r.commit(r.floor + 1)
	if floor := r.ends(); floor != r.floor+2 {
		t.Fatalf("floor %d, want %d", floor, r.floor+2)
	}
}

// A peer in debt keeps its line full, with messages that are false and with ever
// higher true ones. What comes after the mark is not waited for.
func TestSenderThatNeverStops(t *testing.T) {
	r := newArrivedRig(t)
	r.debt()
	var wires [][]byte
	for i := range 40 {
		view := repeatView + ViewNumber(i)
		m := signedTimeout(r.e, r.setup, view+1, 1, 1)
		m.HighQC = p1VoteQC(t, r.setup, p1TestIdentity, 100+ViewNumber(i), types.Hash{0x31, byte(i)})
		bad := *m
		bad.HighQC.View += 1000
		wires = append(wires, vtfGossip(t, &ConsensusMsg{Type: MsgTimeout, Payload: m}), vtfGossip(t, &ConsensusMsg{Type: MsgTimeout, Payload: &bad}))
	}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				r.n.s.takeConsensusMessage("b", wires[i%len(wires)])
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	r.commit(r.floor + 1)
	r.ends()
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the end took %v", took)
	}
}

// Between the commit and the end nothing is signed, and the record says that the
// member abstains. An answer that the time was not enough changes nothing; the
// next event asks again.
func TestAbstentionEndsInTwoSteps(t *testing.T) {
	r := newArrivedRig(t)
	asked := 0
	r.e.setAbstentionGate(func() { asked++ })
	silent := func(what string, want int) {
		t.Helper()
		_, err := r.e.signLockedForTest()
		_, report := r.e.BuildViewReport(types.Hash{1})
		if _, pending := r.e.VoteFloor(); !pending || err == nil || report == nil || !r.j.load(t).VoteFloorPending || asked != want {
			t.Fatalf("%s: pending %v, sign %v, report %v, asked %d", what, pending, err, report, asked)
		}
	}
	r.commit(r.floor + 1)
	silent("asked", 1)
	_ = timeoutNow(r.e)
	silent("asked once only", 1)

	r.far(r.timeout(repeatView+500), "b")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := r.n.s.takeInArrived(ctx, r.e, r.n.s.arrivedByNow()); ok {
		t.Fatal("no time, and all is checked")
	}
	r.e.answerAbstentionGate(false, 0)
	silent("the time was not enough", 1)
	_ = timeoutNow(r.e)
	silent("the next event", 2)

	// A higher own vote came meanwhile: the commit is not enough any more.
	r.e.noteOwnSigned(r.ownVote(MsgCommitVote, repeatView+30))
	r.e.answerAbstentionGate(true, 0)
	silent("a commit below an own vote", 2)
	r.commit(repeatView + 31)
	silent("a commit above it", 3)
	r.e.answerAbstentionGate(true, 500)
	if floor := r.ends(); floor != 500 {
		t.Fatalf("floor %d, want the one shown", floor)
	}
}

// Every started profile-1 node has the gate; it is there before a message can come.
func TestStartGuardsTheAbstentionEnd(t *testing.T) {
	setup := newTestSetup(t, 4)
	h := p1StartHotStuff(t, setup, false)
	s, err := p1StartServiceVS(t, h, memdb.NewTestDB(t), filepath.Join(t.TempDir(), "votes"), false)
	if err != nil {
		t.Fatal(err)
	}
	e := h.Engine()
	if _, pending := e.VoteFloor(); !pending || !s.arrived.watching() || s.arrived.self != e.MyIndex() {
		t.Fatalf("pending %v, watching %v, self %d", pending, s.arrived.watching(), s.arrived.self)
	}
	e.mu.Lock()
	gate := e.endGate != nil
	e.mu.Unlock()
	if !gate || s.checkCost.strangerLine.arrived != s.arrived {
		t.Fatal("the end does not wait for what has arrived")
	}
	s.SetConfiguredPeers([]peer.ID{"p"})
	if s.checkCost.lines["p"].arrived != s.arrived {
		t.Fatal("configured peers have lines of their own that are not looked at")
	}
}

// The time ends in the middle of the work: the list is not checked.
func TestTimeForWhatHasArrivedIsBounded(t *testing.T) {
	r := newArrivedRig(t)
	bad := r.timeout(repeatView + 1)
	bad.Payload.(*TimeoutMessage).HighTC.View++
	var list []arrival
	for i := range ViewNumber(1000) {
		bad.Payload.(*TimeoutMessage).HighTC.HighQC.View = 1000 + i
		list = append(list, arrival{from: "b", data: vtfGossip(t, bad)})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if shown, ok := r.n.s.takeInArrived(ctx, r.e, list); ok || shown != 0 {
		t.Fatalf("shown %d ok %v", shown, ok)
	}
}

// The list and the messages kept for the router have an end.
func TestArrivedListIsBounded(t *testing.T) {
	r := newArrivedRig(t)
	for range arrivedListed + 10 {
		r.n.s.arrived.add(arrival{from: "b", data: []byte{1}})
	}
	if n := len(r.n.s.arrived.listed()); n != arrivedListed {
		t.Errorf("%d listed", n)
	}
	l := newCheckLine()
	l.arrived = r.n.s.arrived
	for i := range 100 {
		l.noteRouted(heldMessage{data: []byte{byte(i)}}, 5)
	}
	if n := len(l.routed); n != 5*routedWindows || l.routed[n-1].data[0] != 99 || l.routedBytes != n {
		t.Errorf("%d kept, %d bytes", n, l.routedBytes)
	}
	for range 200 {
		l.noteRouted(heldMessage{data: make([]byte, MaxConsensusWireMsg)}, 1000)
	}
	if n := len(l.routed); l.routedBytes > heldBytes || l.routedBytes < heldBytes/2 || n < 2 {
		t.Errorf("%d bytes kept", l.routedBytes)
	}
}

// A message is in the list before its line lets go of it.
func TestHandOverIsListed(t *testing.T) {
	r := newArrivedRig(t)
	s := r.n.s
	s.checkCost.strangerLine.hold(heldMessage{from: "b", data: []byte{1}}, 5)
	m, _ := s.checkCost.strangerLine.newest()
	if n := len(s.arrived.listed()); n != 1 {
		t.Fatalf("%d listed, want the one from the line", n)
	}
	m.on.done()
	r.far(r.timeout(repeatView+500), "b")
	out := s.far.due(time.Now().Add(time.Hour))
	if n := len(s.arrived.listed()); len(out) != 1 || n != 1 {
		t.Fatalf("%d given, %d listed, want the one that waited in the slot", len(out), n)
	}
}

// A false message in a line costs its peer the check once, at the first mark.
func TestFalseHeldMessagePaysOnce(t *testing.T) {
	r := newArrivedRig(t)
	bad := r.timeout(repeatView + 1)
	bad.Payload.(*TimeoutMessage).HighQC.View += 1000
	r.n.s.checkCost.strangerLine.turn <- struct{}{} // nobody else takes it
	r.n.s.checkCost.strangerLine.hold(heldMessage{from: "b", data: vtfGossip(t, bad)}, 5)
	before := metricCheckCharges.Get()
	for range 2 {
		if shown, ok := r.n.s.takeInArrived(context.Background(), r.e, r.n.s.arrivedByNow()); shown != 0 || !ok {
			t.Fatalf("shown %d ok %v", shown, ok)
		}
	}
	if got := metricCheckCharges.Get() - before; got != 1 {
		t.Fatalf("%v charges, want 1", got)
	}
}

// The list keeps nothing that has reached the engine, and nothing after the end.
func TestArrivedListIsEmptied(t *testing.T) {
	r := newArrivedRig(t)
	r.n.s.directStreamMessage(r.e, vtfGossip(t, repeatTimeout(r.e, r.setup, 1)), "b", time.Time{})
	r.validate(repeatTimeout(r.e, r.setup, 1), "c") // known already
	if n := len(r.n.s.arrived.listed()); n != 0 {
		t.Fatalf("%d messages listed", n)
	}
	r.validate(repeatTimeout(r.e, r.setup, 2), "b")
	if n := len(r.n.s.arrived.listed()); n != 1 {
		t.Fatalf("%d messages listed, want the one on its way", n)
	}
	r.commit(r.floor + 1)
	r.ends()
	r.listStops()
	r.validate(repeatTimeout(r.e, r.setup, 0), "b")
	if n := len(r.n.s.arrived.listed()); n != 0 || r.n.s.arrived.watching() {
		t.Fatalf("%d messages listed after the end", n)
	}
}

// A later commit comes between the question and the answer. The end uses the highest one
// whose block is on the own chain when the answer comes.
func TestAbstentionEndsByALaterCommit(t *testing.T) {
	for _, placed := range []bool{true, false} {
		r := newArrivedRig(t)
		asked := 0
		r.e.setAbstentionGate(func() { asked++ })
		first, later := r.floor+1, r.floor+5
		r.commit(first)
		if _, pending := r.e.VoteFloor(); !pending || asked != 1 {
			t.Fatalf("pending %v, asked %d", pending, asked)
		}
		qc := p1CommitQC(t, r.setup, p1TestIdentity, later, types.Hash{0xc0, byte(later), byte(later >> 8)})
		if placed {
			r.commit(later)
		} else if err := p1Deliver(r.e, MsgDecide, &Decide{View: later, BlockHash: qc.BlockHash, CommitQC: qc}); err != nil {
			t.Fatal(err)
		}
		if _, pending := r.e.VoteFloor(); !pending || asked != 1 {
			t.Fatalf("after the later commit: pending %v, asked %d", pending, asked)
		}
		r.e.answerAbstentionGate(true, 0)
		want := first
		if placed {
			want = later
		}
		if floor := r.ends(); floor < later {
			t.Fatalf("placed %v: floor %d, want the present view at least", placed, floor)
		}
		if st := r.j.load(t); st.LockedQC.View != want || !st.VoteFloorLocked {
			t.Fatalf("placed %v: the record is locked on view %d, want %d", placed, st.LockedQC.View, want)
		}
	}
}

// Between the question and the answer an own vote from before shows up, above the commit
// that the question was asked for. A later commit is above both and ends the abstention.
func TestAbstentionEndsByALaterCommitOnly(t *testing.T) {
	r := newArrivedRig(t)
	r.e.setAbstentionGate(func() {})
	first := r.floor + 1
	r.commit(first)
	r.e.noteOwnSigned(r.ownVote(MsgVote, first+2))
	r.e.answerAbstentionGate(true, 0)
	if _, pending := r.e.VoteFloor(); !pending {
		t.Fatal("ended by a commit below an own vote")
	}
	r.commit(first)
	r.commit(first + 4)
	r.e.answerAbstentionGate(true, 0)
	if floor := r.ends(); floor < first+4 || r.j.load(t).LockedQC.View != first+4 {
		t.Fatalf("floor %d, lock of view %d", floor, r.j.load(t).LockedQC.View)
	}
}
