// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The reader of testdata/v14_start_commands_1.json, the cross-client vector file
// "n42-v14-start-commands-1".

package hotstuff

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const startCommandsSHA256 = "bc3b56eca1814ed74776dc93b8015b85711002f8023bc5a06e40d4167c7e64bb"

// startCases decodes the cases of a vector of the first file on start commands.
func startCases(t *testing.T, vector string, cases any) {
	t.Helper()
	startCasesOf(t, "1", startCommandsSHA256, 4, vector, cases)
}

func startCasesOf(t *testing.T, version, sha string, vectors int, vector string, cases any) {
	t.Helper()
	var file struct {
		Schema  string `json:"schema"`
		Vectors []struct {
			Name  string          `json:"name"`
			Cases json.RawMessage `json:"cases"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(readPinned(t, "testdata/v14_start_commands_"+version+".json", sha), &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-v14-start-commands-"+version || len(file.Vectors) != vectors {
		t.Fatalf("schema %q, %d vectors", file.Schema, len(file.Vectors))
	}
	for _, v := range file.Vectors {
		if v.Name == vector {
			if err := json.Unmarshal(v.Cases, cases); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no vector %q", vector)
}

// offered offers member i block name of view on parent and returns its votes of the
// first round.
func (n *lostNet) offered(i int, name, parent string, view ViewNumber, justify QuorumCertificate) int {
	n.t.Helper()
	e, h, p := n.engines[i], n.blocks[name], n.blocks[parent]
	drainOutputs(n.outs[i])
	_ = p1Deliver(e, MsgProposal, p1Proposal(n.setup, p1TestIdentity, view, h, justify, int(e.LeaderForView(view, n.setup.vs)))) // may be refused
	e.noteProfile1HeaderView(h, view)
	if parent == "P" {
		p1Event(n.t, e, EventBlockImported, p, types.Hash{})
	}
	p1Executed(n.t, e, h, p)
	p1Event(n.t, e, EventBlockChecked, h, p)
	return p1Votes(n.outs[i], MsgVote)
}

// sends runs f and reports whether member i sent a Timeout or a NewView of view.
func (n *lostNet) sends(i int, view ViewNumber, f func()) (timeout, newView bool) {
	n.t.Helper()
	drainOutputs(n.outs[i])
	f()
	for _, o := range drainOutputs(n.outs[i]) {
		if o.Message == nil {
			continue
		}
		switch m := o.Message.Payload.(type) {
		case *TimeoutMessage:
			timeout = timeout || m.View == view
		case *NewViewMsg:
			newView = newView || m.View == view
		}
	}
	return timeout, newView
}

func (n *lostNet) timerEnds(i int) {
	n.t.Helper()
	if err := timeoutNow(n.engines[i]); err != nil {
		n.t.Fatal(err)
	}
}

// othersTimeOut gives member i the Timeouts of view of the three others, which make a TC.
func (n *lostNet) othersTimeOut(i int, view, next ViewNumber) {
	n.t.Helper()
	for j := range n.setup.keys {
		if j != i {
			_ = p1Deliver(n.engines[i], MsgTimeout, signedTimeout(n.engines[i], n.setup, view, j, j)) // late after the TC
		}
	}
	if got := n.engines[i].CurrentView(); got != next {
		n.t.Fatalf("in view %d after the Timeouts of view %d, want %d", got, view, next)
	}
}

func (n *lostNet) enters(i int, tc, view ViewNumber) {
	n.t.Helper()
	n.receive(i, "TC", tc)
	if got := n.engines[i].CurrentView(); got != view {
		n.t.Fatalf("TC(%d): in view %d, want %d", tc, got, view)
	}
}

func TestStartCommandsLeftOverFloor(t *testing.T) {
	var cases []leftOverFloor
	startCases(t, "a_floor_left_in_the_command", &cases)
	if len(cases) != 3 {
		t.Fatalf("%d cases", len(cases))
	}
	for _, c := range cases {
		for starts := 1; starts <= 2; starts++ {
			t.Run(fmt.Sprintf("%d/starts=%d", c.Floor, starts), func(t *testing.T) { c.play(t, starts, nil, false) })
		}
	}
}

// play starts member 1 again on its complete record of view 16, starts times with the
// same command, and compares what it signs afterwards. head is the block that a first
// start flag names, nil for no flag; flagLeftOut is what the file says of it.
func (c leftOverFloor) play(t *testing.T, starts int, head *types.Hash, flagLeftOut bool) {
	n, db, zero := newLostNet(t), memdb.NewTestDB(t), uint64(0)
	n.blocks["C"], n.blocks["F"] = types.Hash{0x43, 24}, types.Hash{0x46, 48}
	if err := n.start(1, db, &zero); err != nil {
		t.Fatal(err)
	}
	n.enters(1, 9, 16)
	if n.offered(1, "A", "P", 16, n.qc8) != 1 {
		t.Fatal("no vote for A")
	}
	for k := range starts {
		var floorLeftOut, headLeftOut bool
		for _, line := range testlog.Lines(t, "has no effect", func() {
			if err := n.startFrom(1, db, &c.Floor, head); err != nil {
				t.Fatal(err) // allowed where may_be_refused is true; gov5 does not refuse
			}
		}) {
			floorLeftOut = floorLeftOut || strings.Contains(line, "--consensus.vote-floor has no effect")
			headLeftOut = headLeftOut || strings.Contains(line, "--consensus.first-start-head has no effect")
		}
		// The first start puts a floor that binds into the record.
		if want := c.LeftOut || k > 0; floorLeftOut != want {
			t.Fatalf("start %d: floor left out %v, want %v", k+1, floorLeftOut, want)
		}
		if headLeftOut != flagLeftOut {
			t.Fatalf("start %d: first start flag left out %v, want %v", k+1, headLeftOut, flagLeftOut)
		}
	}
	n.enters(1, 16, 24)
	if got := n.offered(1, "C", "P", 24, n.qc8); got != c.In24 {
		t.Fatalf("%d votes in view 24, want %d", got, c.In24)
	}
	if got, _ := n.sends(1, 24, func() { n.timerEnds(1) }); got != c.Timeout24 {
		t.Fatalf("Timeout(24) %v, want %v", got, c.Timeout24)
	}
	n.enters(1, 40, 48)
	if got := n.offered(1, "F", "P", 48, n.qc8); got != c.In48 {
		t.Fatalf("%d votes in view 48, want %d", got, c.In48)
	}
}

// gov5 has no handover. The cases are checked against the rule only.
func TestStartCommandsLeftOverHandover(t *testing.T) {
	var cases []leftOverHandover
	startCases(t, "a_handover_left_in_the_command", &cases)
	if len(cases) != 6 {
		t.Fatalf("%d cases", len(cases))
	}
	for _, c := range cases {
		covered := c.SameKey && c.SameChain && (c.RecordView > c.Floor || c.RecordFloor >= c.Floor)
		if c.Starts != covered || c.LeftOut != covered {
			t.Errorf("%+v: covered %v", c, covered)
		}
	}
}

// replayedHead makes db the output of a replay, with a block of view 8 as its head.
func replayedHead(t *testing.T, setup *testSetup, db kv.RwDB) types.Hash {
	t.Helper()
	h := rsHeader(t, 1, 8, p1TestIdentity.GenesisHash, 0)
	head := h.Hash()
	rsUpdate(t, db, func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, h)
		if err := rawdb.WriteCanonicalHash(tx, head, 1); err != nil {
			return err
		}
		rawdb.WriteHeadHeaderHash(tx, head)
		rawdb.WriteHeadBlockHash(tx, head)
		if err := rawdb.WriteQMDBApplied(tx, 1, head); err != nil {
			return err
		}
		_, err := SaveReplayState(tx, 1, rhState(rsCommitQC(t, setup, 8, head)))
		return err
	})
	return head
}

func TestStartCommandsTimeoutsBelowTheFloor(t *testing.T) {
	var cases []belowTheFloor
	startCases(t, "timeouts_below_the_floor", &cases)
	if len(cases) != 3 {
		t.Fatalf("%d cases", len(cases))
	}
	for _, c := range cases {
		t.Run(c.Start, func(t *testing.T) {
			n, db := newLostNet(t), memdb.NewTestDB(t)
			head := replayedHead(t, n.setup, db)
			n.blocks["P"], n.qc8 = head, p1VoteQC(t, n.setup, p1TestIdentity, 8, head)
			floor, named := &c.Floor, &head
			switch c.Start {
			case startFirst:
			case startFloor:
				named = nil
			case startWithNone:
				floor, named = nil, nil
			default:
				t.Fatal("unknown start")
			}
			if err := n.startFrom(3, db, floor, named); err != nil {
				t.Fatal(err)
			}
			if _, abstains := n.engines[3].VoteFloor(); abstains != c.Abstains {
				t.Fatalf("abstains %v, want %v", abstains, c.Abstains)
			}
			n.enters(3, 9, 16)
			if got := n.offered(3, "A", "P", 16, n.qc8); got != c.In16 {
				t.Fatalf("%d votes in view 16, want %d", got, c.In16)
			}
			if got, _ := n.sends(3, 16, func() { n.timerEnds(3) }); got != c.Timeout16 {
				t.Fatalf("Timeout(16) %v, want %v", got, c.Timeout16)
			}
			if _, got := n.sends(3, 24, func() { n.othersTimeOut(3, 16, 24) }); got != c.NewView24 {
				t.Fatalf("NewView(24) %v, want %v", got, c.NewView24)
			}
		})
	}
}

func TestStartCommandsWaitForTheBlock(t *testing.T) {
	var cases []waitsForTheBlock
	startCases(t, "nothing_before_the_block_of_the_lock", &cases)
	if len(cases) != 2 || cases[0].BlockHere || !cases[1].BlockHere {
		t.Fatalf("cases %+v", cases)
	}
	n, floor := newLostNet(t), uint64(17)
	n.blocks["L"], n.blocks["D"] = types.Hash{0x4c, 32}, types.Hash{0x44, 33}
	if err := n.start(1, n.dbs[1], &floor); err != nil {
		t.Fatal(err)
	}
	check := func(c waitsForTheBlock, votes int, timeout, newView bool) {
		t.Helper()
		_, abstains := n.engines[1].VoteFloor()
		if got := (waitsForTheBlock{c.BlockHere, abstains, votes, timeout, newView}); got != c {
			t.Fatalf("%+v, want %+v", got, c)
		}
	}
	n.receive(1, "CommitQC L", 32)
	drainOutputs(n.outs[1])
	qc32 := p1VoteQC(t, n.setup, p1TestIdentity, 32, n.blocks["L"])
	_ = p1Deliver(n.engines[1], MsgProposal, p1Proposal(n.setup, p1TestIdentity, 33, n.blocks["D"], qc32, 0))
	votes := p1Votes(n.outs[1], MsgVote)
	timeout, _ := n.sends(1, 33, func() { n.timerEnds(1) })
	_, newView := n.sends(1, 40, func() { n.othersTimeOut(1, 33, 40) })
	check(cases[0], votes, timeout, newView)

	p1Event(t, n.engines[1], EventBlockImported, n.blocks["P"], types.Hash{})
	p1Executed(t, n.engines[1], n.blocks["L"], n.blocks["P"])
	votes = p1Votes(n.outs[1], MsgVote)
	timeout, newView = n.sends(1, 40, func() { n.timerEnds(1) })
	check(cases[1], votes, timeout, newView)
	if lock := n.engines[1].LockedQC().View; lock != 32 {
		t.Fatalf("lock of view %d, want 32", lock)
	}
}
