// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// --consensus.vote-floor, alone or with --consensus.first-start-head, left in the start
// command of a member with a record of its own.

package hotstuff

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
)

// The floor has no effect, with a warning, only if the record has passed it. One above
// what the record covers binds, also where the hash of the replayed head is ignored.
func TestLeftOverFloor(t *testing.T) {
	const view = 100
	for _, c := range []struct {
		floor, held uint64 // given now, and in the record
		binds       bool
	}{
		{0, 0, false}, {50, 0, false}, {view - 1, 0, false}, {view, 0, true}, {500, 0, true},
		{400, 400, false}, {399, 400, false}, {500, 400, true},
	} {
		for _, separate := range []bool{false, true} {
			for _, named := range []bool{false, true} {
				t.Run(fmt.Sprintf("floor=%d/held=%d/separate=%v/replay-head=%v", c.floor, c.held, separate, named), func(t *testing.T) {
					n := newOpNode(t, separate)
					defer n.stop()
					lock := p1CommitQC(t, n.setup, p1TestIdentity, view-2, types.Hash{0x32})
					saveState(t, n.db, &ConsensusState{View: view, LockedQC: lock, LastCommittedQC: lock,
						LastVotedView: view - 1, LastVotedHash: lock.BlockHash, VoteFloor: ViewNumber(c.held)})
					want := max(c.held, c.floor)
					for i := range 2 {
						var err error
						lines := testlog.Lines(t, "operatorFloor=", func() {
							if named {
								err = n.startFrom(&c.floor, types.Hash{9})
							} else {
								err = n.start(&c.floor)
							}
						})
						if err != nil {
							t.Fatal(err)
						}
						// The second start finds the floor in the record.
						// Start scripts look for the first words and for effectiveFloor.
						const words = `msg="hotstuff: operator vote floor: `
						fields := []string{fmt.Sprintf(" effectiveFloor=%d ", want), fmt.Sprintf(" highestSignedView=%d ", view-1), fmt.Sprintf(" lockedQCView=%d ", view-2)}
						says := append(fields, words+"it is not below the view of the record, and binds. "+oldCopyIsLost)
						if c.floor < view {
							says = []string{"--consensus.vote-floor has no effect: the record of this member has passed it"}
						} else if !c.binds || i > 0 {
							says = append(fields, fmt.Sprintf(words+"--consensus.vote-floor has no effect: the record holds this floor already; it still binds up to %d. Remove the flag. ", want)+oldCopyIsLost)
						}
						if len(lines) != 1 {
							t.Fatalf("start %d: %d lines", i+1, len(lines))
						}
						for _, s := range says {
							if !strings.Contains(lines[0]+" ", s) {
								t.Fatalf("start %d: no %q in %s", i+1, s, lines[0])
							}
						}
						if floor, pending := n.e.VoteFloor(); pending || floor != want {
							t.Fatalf("start %d: floor %d pending %v, want %d", i+1, floor, pending, want)
						}
						for _, v := range []ViewNumber{view, 499, 500, 501} {
							if refused := n.e.ProductionRefused(v) == "vote_floor"; refused != (v <= want) {
								t.Fatalf("start %d: view %d refused %v, floor %d", i+1, v, refused, want)
							}
						}
						if st := storedState(t, n.db); st.VoteFloor != want || st.VoteFloorPending {
							t.Fatalf("start %d: record %+v", i+1, st)
						}
					}
					n.mustStart(nil) // it binds without the flag too
					if floor, _ := n.e.VoteFloor(); floor != want {
						t.Fatalf("without the flag: floor %d, want %d", floor, want)
					}
				})
			}
		}
	}
}

// A member that abstains has followed the others into a view above its given floor. The
// floor is still in the command: it ends nothing, over any number of starts, and the
// abstention goes on until a commit above the floor is here with its block.
func TestLeftOverFloorOfAnAbstainingMember(t *testing.T) {
	const F = 24
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("separate=%v", separate), func(t *testing.T) {
			m := newFFMember(t, separate, 26)
			m.t, m.started = t, true
			given := func(s *Service) error { return s.SetOperatorVoteFloor(F) }
			m.flags = given
			if lines := testlog.Lines(t, "--consensus.vote-floor has no effect", m.start); len(lines) != 0 {
				t.Fatalf("the first start with the floor: %s", lines)
			}
			t.Cleanup(func() { m.stop(false) })
			silent := func(what string) {
				t.Helper()
				if err := timeoutNow(m.e); err != nil {
					t.Fatal(err)
				}
				view := m.e.CurrentView()
				_, err := m.e.signLockedForTest()
				st := storedState(t, m.db)
				if !m.abstains() || !errors.Is(err, errAbstaining) || m.e.ProductionRefused(view+100) == "" || !st.VoteFloorPending || st.showsSignature() {
					t.Fatalf("%s: abstains %v, signing %v, record %+v", what, m.abstains(), err, st)
				}
			}
			for i := 5; i <= 7; i++ {
				m.committed(i) // their blocks are not here
			}
			m.wait("a view above the floor", func() bool { return storedState(t, m.db).View > F+1 })
			silent("first start")
			for i, flags := range []func(*Service) error{given, given, nil, given} {
				m.stop(false)
				m.flags = flags
				lines := testlog.Lines(t, "--consensus.vote-floor has no effect", m.start)
				if (len(lines) == 1) != (flags != nil) {
					t.Fatalf("start %d: %d warnings", i+2, len(lines))
				}
				if view := m.e.CurrentView(); view <= F+1 {
					t.Fatalf("start %d: in view %d", i+2, view)
				}
				silent(fmt.Sprintf("start %d", i+2))
			}
			m.committed(8)
			silent("a commit without its block")
			for _, h := range m.chain[5:] {
				m.store(h)
				m.s.NotifyBlockImported(h.Hash(), types.Hash{})
			}
			m.wait("the end", func() bool { return !m.abstains() })
			if lock := m.e.LockedQC().View; lock != m.commits[8].View {
				t.Fatalf("lock of view %d, want %d", lock, m.commits[8].View)
			}
			m.stop(false)
			m.flags = given
			m.start()
			if m.abstains() {
				t.Fatal("abstains again after the end")
			}
		})
	}
}

// The same with a floor that is new to the record: no start with it, and the member goes
// on abstaining without it.
func TestNewFloorBelowTheViewOfAnAbstainingMember(t *testing.T) {
	for _, separate := range []bool{false, true} {
		n := newOpNode(t, separate)
		n.mustStart(nil)
		n.follow(39)
		view := n.e.CurrentView()
		if err := n.start(opFloor(17)); err == nil {
			t.Fatalf("floor 17 taken in view %d", view)
		}
		n.mustStart(nil)
		n.mustAbstain("after the refused start")
		n.stop()
	}
}

// The warning about an ignored --consensus.first-start-head names the highest view that the
// record shows a signature in, and the floor. It is there only if the flag was ignored.
func TestIgnoredReplayHeadIsNamedWithTheRecord(t *testing.T) {
	const text = "--consensus.first-start-head has no effect"
	const old = "Check that this data directory is this member's own latest one and that the key has signed nowhere else since. If not, stop this member: its record then counts as LOST. A start of all members from one common stopped state is not meant"
	hash := types.Hash{9}
	for name, sign := range map[string]func(*ConsensusState, ViewNumber){
		"vote": func(st *ConsensusState, v ViewNumber) { st.LastVotedView, st.LastVotedHash = v, types.Hash{3} },
		"commit vote": func(st *ConsensusState, v ViewNumber) {
			st.LastCommitVotedView, st.LastCommitVotedHash = v, types.Hash{3}
		},
		"timeout": func(st *ConsensusState, v ViewNumber) { st.HighestTimeoutView = v },
		"block":   func(st *ConsensusState, v ViewNumber) { st.SealReservedView, st.SealReservedHash = v, types.Hash{3} },
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				n := newOpNode(t, separate)
				defer n.stop()
				lock := p1CommitQC(t, n.setup, p1TestIdentity, 97, types.Hash{3})
				st := &ConsensusState{View: 100, LockedQC: lock, LastCommittedQC: lock,
					LastVotedView: 91, LastCommitVotedView: 90, HighestTimeoutView: 92, SealReservedView: 91}
				sign(st, 97)
				saveState(t, n.db, st)
				names := func(what string, floor *uint64, shown string) {
					t.Helper()
					var err error
					lines := testlog.Lines(t, text, func() { err = n.startFrom(floor, hash) })
					if err != nil || len(lines) != 1 {
						t.Fatalf("%s: %v, %d lines", what, err, len(lines))
					}
					for _, want := range []string{old, "highestSignedView=97 ", "voteFloor=" + shown + " "} {
						if !strings.Contains(lines[0]+" ", want) {
							t.Fatalf("%s: no %q in %s", what, want, lines[0])
						}
					}
				}
				names("first start", opFloor(500), "500")
				names("the same command again", opFloor(500), "500")
				names("without a floor", nil, "none")
				if separate { // the signature is in the vote store only
					n.stop()
					st = loadState(t, n.db)
					sign(st, 89)
					n.setRecord(st)
					names("chaindata behind", opFloor(500), "500")
				}
				if lines := testlog.Lines(t, text, func() { n.mustStart(opFloor(500)) }); len(lines) != 0 {
					t.Fatalf("without the flag: %s", lines)
				}
			})
		}
	}

	// Where the flag counts, and where it is refused, it isn't ignored.
	n := newOpNode(t, false)
	defer n.stop()
	head := rsOutput(t, n.setup, n.db)[rsHead]
	var err error
	if lines := testlog.Lines(t, text, func() { err = n.startFrom(opFloor(24), head) }); err != nil || len(lines) != 0 {
		t.Fatalf("a first start: %v, %s", err, lines)
	}
	n = newOpNode(t, false)
	defer n.stop()
	n.mustStart(opFloor(24))
	if lines := testlog.Lines(t, text, func() { err = n.startFrom(opFloor(24), head) }); !errors.Is(err, ErrReplayStart) || len(lines) != 0 {
		t.Fatalf("a member that abstains: %v, %s", err, lines)
	}
}
