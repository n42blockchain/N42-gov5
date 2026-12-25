// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// A member without a vote record takes a floor from view reports only in a start
// that allows it (Service.AllowFloorFromReports).

package hotstuff

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
)

// reports asks the first asked of the three others, whose reports give floor 24, the way
// Service.Start does.
func (n *opNode) reports(asked int, allowed bool) *reportNet {
	n.t.Helper()
	net := &reportNet{v14ServiceNet: v14ServiceNet{v14Net: newV14Net("p1")}}
	qc := p1VoteQC(n.t, n.setup, p1TestIdentity, 20, types.Hash{0x20})
	for _, i := range []int{0, 2, 3}[:asked] {
		net.addEngine(fmt.Sprintf("p%d", i), v14Responder(n.t, n.setup, i, 21, qc))
	}
	n.s.p2p, n.s.rotor = net, NewRotor(3)
	if allowed {
		n.s.AllowFloorFromReports()
	}
	n.s.startViewReports()
	return net
}

func (n *reportNet) asked() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.rounds
}

func (n *opNode) eventually(what string, ok func() bool) {
	n.t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			n.t.Fatal(what)
		}
	}
}

func (n *opNode) stopAll() {
	if n.s != nil {
		n.s.cancel()
		n.s.wg.Wait()
	}
	n.stop()
}

// The file of a separate vote store without content is no lost record either: the start
// is refused, and chaindata stays as it was.
func TestVoteStoreFileWithoutContentRefusesTheStart(t *testing.T) {
	for _, size := range []int{0, 32} {
		n := newOpNode(t, true)
		n.mustStart(opFloor(0))
		n.stop()
		before := rsTable(t, n.db)
		if err := os.WriteFile(filepath.Join(n.path, "mdbx.dat"), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := n.start(nil); err == nil || !strings.Contains(err.Error(), "independent vote store") {
			t.Errorf("%d bytes: %v, want refused", size, err)
		}
		if !reflect.DeepEqual(before, rsTable(t, n.db)) {
			t.Errorf("%d bytes: chaindata changed", size)
		}
		n.stop()
	}
}

// A member that waits without a floor says at each timeout what it needs.
func TestMemberWithoutAFloorSaysWhatItNeeds(t *testing.T) {
	for _, c := range []struct {
		name    string
		allowed bool
		before  func(n *opNode)
		want    string
	}{
		{"no flag", false, func(*opNode) {}, "it needs one from its operator (--consensus.vote-floor)"},
		{"the flag", true, func(*opNode) {}, "waiting for view reports of a quorum"},
		{"a loss above an own message", false, func(n *opNode) {
			n.hears(MsgVote, 90, types.Hash{0x90})
			n.e.dropFloor(true)
		}, "no operator floor ends that wait, this member needs a new data directory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newOpNode(t, false)
			if c.name == "a loss above an own message" {
				n = ownRecordNode(t, false)
			}
			defer func() { n.stopAll() }()
			if c.name != "a loss above an own message" {
				n.mustStart(nil)
			}
			c.before(n)
			net := n.reports(3, false)
			if c.allowed {
				net = n.reports(0, true)
				n.eventually("no round", func() bool { return net.asked() > 0 })
			} else if time.Sleep(50 * time.Millisecond); net.asked() != 0 || net.serve == nil {
				t.Fatalf("asked %d times, answers requests %v", net.asked(), net.serve != nil)
			}
			lines := testlog.Lines(t, c.want, func() {
				for range 2 {
					if err := timeoutNow(n.e); err != nil {
						t.Fatal(err)
					}
				}
			})
			if len(lines) != 2 {
				t.Fatalf("%d lines, want 2", len(lines))
			}
		})
	}
}

// Each start with the flag says so once, and a start without it says nothing.
func TestAllowFloorFromReportsWarns(t *testing.T) {
	if got := testlog.Lines(t, "--consensus.floor-from-reports", func() { (&Service{}).AllowFloorFromReports() }); len(got) != 1 {
		t.Fatalf("%d lines, want 1", len(got))
	}
}
