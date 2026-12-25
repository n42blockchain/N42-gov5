// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const rsHead = 5 // number and view of the replayed head

// rsHeader is block number of view view on parent.
func rsHeader(t *testing.T, number uint64, view ViewNumber, parent types.Hash, tag byte) *block.Header {
	t.Helper()
	extra, err := BuildHeaderExtra(view, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &block.Header{Number: uint256.NewInt(number), Difficulty: uint256.NewInt(1), ParentHash: parent, Root: types.Hash{tag}, Extra: extra}
}

// rsOutput writes the output of a replay with rsHead blocks and returns their
// hashes, genesis first.
func rsOutput(t *testing.T, setup *testSetup, db kv.RwDB) []types.Hash {
	t.Helper()
	hashes := []types.Hash{p1TestIdentity.GenesisHash}
	rsUpdate(t, db, func(tx kv.RwTx) error {
		for n := uint64(1); n <= rsHead; n++ {
			h := rsHeader(t, n, n, hashes[n-1], 0)
			rawdb.WriteHeader(tx, h)
			if err := rawdb.WriteCanonicalHash(tx, h.Hash(), n); err != nil {
				return err
			}
			hashes = append(hashes, h.Hash())
		}
		head := hashes[rsHead]
		rawdb.WriteHeadHeaderHash(tx, head)
		rawdb.WriteHeadBlockHash(tx, head)
		if err := rawdb.WriteQMDBApplied(tx, rsHead, head); err != nil {
			return err
		}
		marked, err := SaveReplayState(tx, rsHead, rhState(rsCommitQC(t, setup, rsHead, head)))
		if err == nil && !marked {
			err = errors.New("not marked")
		}
		return err
	})
	return hashes
}

// rsCommitQC is the replay's CommitQC: every validator signs.
func rsCommitQC(t *testing.T, setup *testSetup, view ViewNumber, hash types.Hash) QuorumCertificate {
	t.Helper()
	signers := make([]int, len(setup.keys))
	for i := range signers {
		signers[i] = i
	}
	return p1QC(t, setup.keys, setup.vs, view, hash, H2V4CommitSigningMessage(p1TestIdentity, view, hash, types.Hash{}), signers...)
}

func rsUpdate(t *testing.T, db kv.RwDB, f func(kv.RwTx) error) {
	t.Helper()
	if err := db.Update(context.Background(), f); err != nil {
		t.Fatal(err)
	}
}

// startFrom is start with the hash of the replayed head.
func (n *opNode) startFrom(floor *uint64, hash types.Hash) error {
	return n.startFromHead(floor, NamedHead{Number: rsHead, Hash: hash})
}

func (n *opNode) startFromHead(floor *uint64, head NamedHead) error {
	n.replayHead = &head
	defer func() { n.replayHead = nil }()
	return n.start(floor)
}

// rsTable is the whole consensus table of db, for "nothing was written".
func rsTable(t *testing.T, db kv.RwDB) (all []byte) {
	t.Helper()
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		c, err := tx.Cursor(modules.HotStuffState)
		if err != nil {
			return err
		}
		defer c.Close()
		k, v, err := c.First()
		for ; err == nil && k != nil; k, v, err = c.Next() {
			all = append(append(all, k...), v...)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return all
}

// Seven members start from the head of one replay with a floor and its hash:
// they sign no vote up to the floor, build on the head and commit. With the
// floor alone, or with nothing, none of them signs.
func TestReplayStartFleet(t *testing.T) {
	const n, F = 7, 24
	for _, named := range []bool{true, false} {
		for _, floor := range []*uint64{opFloor(F), nil} {
			if named && floor == nil {
				continue
			}
			t.Run(fmt.Sprintf("hash=%v/floor=%v", named, floor != nil), func(t *testing.T) {
				f := newFEFleet(t, n)
				f.commits, f.seen = make([][]types.Hash, n), nil
				var head types.Hash
				for i := range f.dbs {
					f.seen = append(f.seen, map[types.Hash]bool{})
					hashes := rsOutput(t, f.setup, f.dbs[i])
					head = hashes[rsHead]
					for k := 1; k <= rsHead; k++ {
						f.parent[hashes[k]], f.view[hashes[k]] = hashes[k-1], ViewNumber(k)
					}
					e, out, s := feMember(t, f.setup, i, f.dbs[i], floor, FloorEntryOff)
					if named {
						if err := s.SetFirstStartHead(NamedHead{Number: rsHead, Hash: head}); err != nil {
							t.Fatal(err)
						}
					}
					if err := s.recoverState(); err != nil {
						t.Fatal(err)
					}
					e.SetVoteJournal(s)
					f.engines[i], f.chans[i], f.svcs[i] = e, out, s
				}
				commit, _, ok := f.feWalk(feAll(n), 0, F+1, 40)
				if !named {
					for i := range f.signed {
						if ok || len(f.signed[i]) > 0 {
							t.Fatalf("member %d signed %v, commit %v", i, f.signed[i], ok)
						}
					}
					return
				}
				if !ok {
					t.Fatalf("no commit above %d; views:%s", F, feViews(f))
				}
				for i := range f.signed {
					for _, s := range f.signed[i] {
						if s.kind != "timeout" && s.kind != "newview" && s.view <= F {
							t.Fatalf("member %d signed %s in view %d", i, s.kind, s.view)
						}
					}
				}
				first := f.proposals[commit]
				if first == nil || first.JustifyQC.BlockHash != head || f.parent[first.BlockHash] != head {
					t.Fatalf("the first block is not on the replayed head: %+v", first)
				}
			})
		}
	}
}

// Every refusal leaves the directory as it was, and a plain start abstains
// afterwards.
func TestReplayStartRefusals(t *testing.T) {
	put := func(h *block.Header) func(*testing.T, *opNode, []types.Hash) {
		return func(t *testing.T, n *opNode, _ []types.Hash) {
			rsUpdate(t, n.db, func(tx kv.RwTx) error { rawdb.WriteHeader(tx, h); return nil })
		}
	}
	record := func(change func(*testing.T, *opNode, *ConsensusState)) func(*testing.T, *opNode, []types.Hash) {
		return func(t *testing.T, n *opNode, _ []types.Hash) {
			st := loadState(t, n.db)
			change(t, n, st)
			rsUpdate(t, n.db, func(tx kv.RwTx) error { return writeConsensusState(tx, st) })
		}
	}
	mark := func(change func(*testing.T, *ReplayHead)) func(*testing.T, *opNode, []types.Hash) {
		return func(t *testing.T, n *opNode, _ []types.Hash) {
			head := rhHead(t, n.db)
			change(t, head)
			rsUpdate(t, n.db, func(tx kv.RwTx) error {
				st := rhState(head.QC)
				if err := tx.Delete(modules.HotStuffState, hotstuffStateKey); err != nil {
					return err
				}
				if err := tx.Delete(modules.HotStuffState, replayHeadKey); err != nil {
					return err
				}
				_, err := SaveReplayState(tx, head.Number, st)
				return err
			})
		}
	}
	for _, c := range []struct {
		name   string
		change func(*testing.T, *opNode, []types.Hash)
		floor  *uint64
		hash   func([]types.Hash) types.Hash
		number uint64 // rsHead for 0
		want   string
	}{
		{name: "wrong hash", hash: func(h []types.Hash) types.Hash { return h[rsHead-1] }, want: "the head of the replay is block 5"},
		{name: "no floor", floor: nil, want: "it needs --consensus.vote-floor"},
		{name: "floor 0", floor: opFloor(0), want: "it needs --consensus.vote-floor"},
		{name: "floor below VAT(head)", floor: opFloor(7), want: "is below 8"},
		{name: "no mark", floor: opFloor(24), change: func(t *testing.T, n *opNode, _ []types.Hash) {
			rsUpdate(t, n.db, func(tx kv.RwTx) error { return tx.Delete(modules.HotStuffState, replayHeadKey) })
		}, want: "no mark of a replay (docs/REPLAY_V2_PROFILE1.md"},
		{name: "empty directory", floor: opFloor(24), change: func(t *testing.T, n *opNode, _ []types.Hash) {
			n.db = memdb.NewTestDB(t)
		}, want: "no mark of a replay"},
		{name: "block above the head", floor: opFloor(24), change: put(rsHeader(t, rsHead+1, 3, types.Hash{1}, 1)), want: "a block 6 is stored above the head 5"},
		{name: "sibling of a later view", floor: opFloor(24), change: put(rsHeader(t, rsHead, 7, types.Hash{1}, 1)), want: "a block of view 7 is stored"},
		{name: "head pointer elsewhere", floor: opFloor(24), change: func(t *testing.T, n *opNode, h []types.Hash) {
			rsUpdate(t, n.db, func(tx kv.RwTx) error { rawdb.WriteHeadBlockHash(tx, h[rsHead-1]); return nil })
		}, want: "is not the head of the chain"},
		{name: "not canonical", floor: opFloor(24), change: func(t *testing.T, n *opNode, h []types.Hash) {
			rsUpdate(t, n.db, func(tx kv.RwTx) error { return rawdb.WriteCanonicalHash(tx, types.Hash{9}, rsHead) })
		}, want: "is not the head of the chain"},
		{name: "state of another block", floor: opFloor(24), change: func(t *testing.T, n *opNode, h []types.Hash) {
			rsUpdate(t, n.db, func(tx kv.RwTx) error { return rawdb.WriteQMDBApplied(tx, rsHead-1, h[rsHead-1]) })
		}, want: "the state is that of block 4"},
		{name: "no applied block", floor: opFloor(24), change: func(t *testing.T, n *opNode, _ []types.Hash) {
			rsUpdate(t, n.db, func(tx kv.RwTx) error { return tx.Delete(modules.DatabaseInfo, []byte("qmdbAppliedHead")) })
		}, want: "does not say which block"},
		{name: "snapshot", floor: opFloor(24), change: func(t *testing.T, n *opNode, _ []types.Hash) {
			rsUpdate(t, n.db, func(tx kv.RwTx) error { return WriteCP1AnchorView(tx, 2) })
		}, want: "comes from a snapshot"},
		{name: "follower's commit above", floor: opFloor(24), change: func(t *testing.T, n *opNode, _ []types.Hash) {
			qc := p1CommitQC(t, n.setup, p1TestIdentity, 6, types.Hash{6})
			rsUpdate(t, n.db, func(tx kv.RwTx) error { return SaveFollowerCommitQC(tx, &qc) })
		}, want: "a follower's CommitQC of view 6"},
		{name: "vote", floor: opFloor(24), change: record(func(_ *testing.T, _ *opNode, st *ConsensusState) {
			st.LastVotedView, st.LastVotedHash = 3, types.Hash{3}
		}), want: "not the replay's any more"},
		{name: "later view", floor: opFloor(24), change: record(func(_ *testing.T, _ *opNode, st *ConsensusState) { st.View = 9 }), want: "not the replay's any more: view 9"},
		{name: "collected floor", floor: opFloor(48), change: record(func(_ *testing.T, _ *opNode, st *ConsensusState) { st.LeastVoteFloor = 32 }), want: "floor given or collected 32"},
		{name: "later certificate", floor: opFloor(24), change: record(func(t *testing.T, n *opNode, st *ConsensusState) {
			qc := p1VoteQC(t, n.setup, p1TestIdentity, 6, types.Hash{6})
			st.EntryQC = &qc
		}), want: "not the replay's any more"},
		{name: "other head in the mark", floor: opFloor(24), change: func(t *testing.T, n *opNode, h []types.Hash) {
			qc := p1CommitQC(t, n.setup, p1TestIdentity, rsHead-1, h[rsHead-1])
			saved := loadState(t, n.db)
			rsUpdate(t, n.db, func(tx kv.RwTx) error {
				if err := tx.Delete(modules.HotStuffState, hotstuffStateKey); err != nil {
					return err
				}
				if err := tx.Delete(modules.HotStuffState, replayHeadKey); err != nil {
					return err
				}
				if _, err := SaveReplayState(tx, rsHead-1, rhState(qc)); err != nil {
					return err
				}
				return writeConsensusState(tx, saved)
			})
		}, hash: func(h []types.Hash) types.Hash { return h[rsHead-1] }, number: rsHead - 1, want: "not the replay's any more"},
		{name: "PrepareQC in the mark", floor: opFloor(24), change: mark(func(t *testing.T, head *ReplayHead) {
			head.QC = p1VoteQC(t, newTestSetup(t, 4), p1TestIdentity, rsHead, head.QC.BlockHash)
		}), want: "does not verify"},
		{name: "view of the CommitQC", floor: opFloor(24), change: mark(func(t *testing.T, head *ReplayHead) {
			head.QC.View = 4
		}), want: "names view 5"},
		{name: "other number", floor: opFloor(24), number: rsHead + 1, want: "the head of the replay is block 5"},
	} {
		if c.floor == nil && c.name != "no floor" {
			c.floor = opFloor(24)
		}
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", c.name, separate), func(t *testing.T) {
				n := newOpNode(t, separate)
				hashes := rsOutput(t, n.setup, n.db)
				if c.change != nil {
					c.change(t, n, hashes)
				}
				hash := hashes[rsHead]
				if c.hash != nil {
					hash = c.hash(hashes)
				}
				before := rsTable(t, n.db)
				number := c.number
				if number == 0 {
					number = rsHead
				}
				err := n.startFromHead(c.floor, NamedHead{Number: number, Hash: hash})
				if !errors.Is(err, ErrReplayStart) || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "nil") {
					t.Fatalf("%v, want refused with %q", err, c.want)
				}
				if !bytes.Equal(before, rsTable(t, n.db)) {
					t.Fatal("the refused start wrote")
				}
				if separate {
					if _, err := os.Stat(n.path); !os.IsNotExist(err) {
						t.Fatalf("the refused start made a vote store: %v", err)
					}
				}
				n.mustStart(nil)
				if _, pending := n.e.VoteFloor(); !pending || n.signs() {
					t.Fatal("does not abstain after the refusal")
				}
				n.stop()
			})
		}
	}
}

// A stop after each write of the start: the output of the replay is as it was,
// or the member is one like any other. A plain start then abstains or goes on
// with floor and lock, and the same start again works either way.
func TestReplayStartStoppedBetweenWrites(t *testing.T) {
	const F = 24
	for _, separate := range []bool{false, true} {
		for _, plainBefore := range []bool{false, true} {
			for _, again := range []bool{false, true} {
				t.Run(fmt.Sprintf("separate=%v/plainBefore=%v/again=%v", separate, plainBefore, again), func(t *testing.T) {
					for stop := 0; ; stop++ {
						n := newOpNode(t, separate)
						head := rsOutput(t, n.setup, n.db)[rsHead]
						if plainBefore {
							n.mustStart(nil)
							if n.signs() {
								t.Fatal("signs without a floor")
							}
							n.stop()
						}
						n.left = stop
						err := n.startFrom(opFloor(F), head)
						if err != nil && !errors.Is(err, errStopped) {
							t.Fatalf("stop after %d writes: %v", stop, err)
						}
						done := err == nil
						n.stop()
						st, mark := loadState(t, n.db), rhHead(t, n.db)
						if (mark != nil) != st.VoteFloorPending || !st.VoteFloorPending && st.VoteFloor != F || st.LeastVoteFloor != 0 {
							t.Fatalf("stop after %d writes: pending %v floor %d mark %v", stop, st.VoteFloorPending, st.VoteFloor, mark != nil)
						}
						ended := !st.VoteFloorPending
						if done && !ended {
							t.Fatal("started without the end on disk")
						}
						n.left = -1
						if again {
							err = n.startFrom(opFloor(F), head)
						} else {
							err = n.start(nil)
						}
						if err != nil {
							t.Fatalf("stop after %d writes, next start: %v", stop, err)
						}
						floor, pending := n.e.VoteFloor()
						if want := ended || again; pending == want || want && floor != F || n.e.LockedQC().BlockHash != head || n.signs() != want {
							t.Fatalf("stop after %d writes, next start: floor %d pending %v, ended %v", stop, floor, pending, ended)
						}
						n.stop()
						if done {
							return
						}
					}
				})
			}
		}
	}
}

// Service.Start refuses before it opens a vote store.
func TestReplayStartRefusedByStart(t *testing.T) {
	setup, db := newTestSetup(t, 4), memdb.NewTestDB(t)
	rsOutput(t, setup, db)
	_, _, s := feMember(t, setup, 1, db, opFloor(24), FloorEntryOff)
	if err := s.SetFirstStartHead(NamedHead{Number: 1, Hash: types.Hash{1}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "votes")
	if err := s.ConfigureVoteStore(path, types.Hash{42}, true); err != nil {
		t.Fatal(err)
	}
	before := rsTable(t, db)
	if err := s.Start(); !errors.Is(err, ErrReplayStart) {
		t.Fatalf("%v, want refused", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) || !bytes.Equal(before, rsTable(t, db)) {
		t.Fatalf("the refused start wrote (%v)", err)
	}
	head := rhHead(t, db).QC.BlockHash
	_, _, s = feMember(t, setup, 1, db, opFloor(1008), FloorEntryDirect)
	if err := s.SetFirstStartHead(NamedHead{Number: rsHead, Hash: head}); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); !errors.Is(err, ErrReplayStart) || !strings.Contains(err.Error(), "floor-entry direct") {
		t.Fatalf("%v, want refused", err)
	}
}

// Once started, the member is one like any other: the same flags only raise the
// floor, and other flags do not start it again from the replay.
func TestReplayStartWorksOnce(t *testing.T) {
	n := newOpNode(t, false)
	head := rsOutput(t, n.setup, n.db)[rsHead]
	for _, c := range []struct {
		floor uint64
		hash  types.Hash
		want  ViewNumber
	}{{24, head, 24}, {40, head, 40}, {30, types.Hash{0x99}, 40}} {
		if err := n.startFrom(opFloor(c.floor), c.hash); err != nil {
			t.Fatal(err)
		}
		if floor, pending := n.e.VoteFloor(); floor != c.want || pending || rhHead(t, n.db) != nil {
			t.Fatalf("floor %d pending %v, want %d", floor, pending, c.want)
		}
		if n.e.ch.aboveMarker != head {
			t.Fatalf("the vote rule holds votes against %x, want the head", n.e.ch.aboveMarker)
		}
	}
	n.stop()
}

// A floor alone burns the way: the member waits for a commit, and the hash is
// refused afterwards.
func TestReplayStartAfterAFloorAlone(t *testing.T) {
	n := newOpNode(t, false)
	head := rsOutput(t, n.setup, n.db)[rsHead]
	n.mustStart(opFloor(24))
	if _, pending := n.e.VoteFloor(); !pending || n.signs() {
		t.Fatal("a floor alone ended the abstention")
	}
	if err := n.startFrom(opFloor(24), head); !errors.Is(err, ErrReplayStart) || !strings.Contains(err.Error(), "floor given or collected 24") {
		t.Fatalf("%v, want refused", err)
	}
	n.stop()
}

// A record without the mark that reads like a replay's is refused at every
// start; one that shows a signature or a floor is a member's. The votes can be
// in the separate vote store only.
func TestUnmarkedReplayRecordIsRefused(t *testing.T) {
	unmarked := func(t *testing.T, separate bool, change func(*ConsensusState)) *opNode {
		n := newOpNode(t, separate)
		rsOutput(t, n.setup, n.db)
		st := loadState(t, n.db)
		st.VoteFloorPending = false
		change(st)
		rsUpdate(t, n.db, func(tx kv.RwTx) error {
			if err := tx.Delete(modules.HotStuffState, replayHeadKey); err != nil {
				return err
			}
			return writeConsensusState(tx, st)
		})
		return n
	}
	for _, floor := range []*uint64{nil, opFloor(0), opFloor(24)} {
		n := unmarked(t, false, func(*ConsensusState) {})
		before := rsTable(t, n.db)
		if err := n.start(floor); !errors.Is(err, ErrUnmarkedReplay) || !strings.Contains(err.Error(), "docs/REPLAY_V2_PROFILE1.md") {
			t.Fatalf("%v, want ErrUnmarkedReplay", err)
		}
		if !bytes.Equal(before, rsTable(t, n.db)) {
			t.Fatal("the refused start wrote")
		}
	}
	for name, change := range map[string]func(*ConsensusState){
		"floor":   func(st *ConsensusState) { st.VoteFloor = 3 },
		"vote":    func(st *ConsensusState) { st.LastVotedView, st.LastVotedHash = rsHead, st.LockedQC.BlockHash },
		"timeout": func(st *ConsensusState) { st.HighestTimeoutView = 2 },
	} {
		n := unmarked(t, false, change)
		if err := n.start(nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		n.stop()
	}
	// A new chain: the lock is the genesis QC.
	n := newOpNode(t, false)
	saveState(t, n.db, &ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
	n.mustStart(nil)
	n.stop()

	// Chaindata lags behind the vote store.
	n = unmarked(t, true, func(st *ConsensusState) { st.HighestTimeoutView = 2 })
	n.mustStart(nil)
	n.stop()
	st := loadState(t, n.db)
	st.HighestTimeoutView = 0
	rsUpdate(t, n.db, func(tx kv.RwTx) error { return writeConsensusState(tx, st) })
	n.mustStart(nil)
	n.stop()
}

// The way out that the refusal names, for a member that only followed: a new data
// directory with a floor above every view its key may have signed. No floor helps on
// the old one.
func TestWayOutOfTheUnmarkedRecord(t *testing.T) {
	const F = 24
	for _, separate := range []bool{false, true} {
		old := newOpNode(t, separate)
		rsOutput(t, old.setup, old.db)
		rsUpdate(t, old.db, func(tx kv.RwTx) error { return tx.Delete(modules.HotStuffState, replayHeadKey) })
		st := loadState(t, old.db)
		st.VoteFloorPending = false
		old.setRecord(st)
		err := old.start(opFloor(F))
		if !errors.Is(err, ErrUnmarkedReplay) || !strings.Contains(err.Error(), "start on a new data directory with a vote floor above every view") {
			t.Fatalf("%v, want ErrUnmarkedReplay with the way out", err)
		}
		old.stop()

		n := newOpNode(t, separate)
		n.setup = old.setup
		n.mustStart(opFloor(F))
		n.mustAbstain("on the new data directory")
		n.follow(F - 2)
		n.comesBack(F)
	}
}

func TestReplayStartOffProfile1(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	rsOutput(t, setup, base.db)
	s, _, _ := e7aService(t, setup, base)
	if err := s.SetFirstStartHead(NamedHead{Number: 1, Hash: types.Hash{}}); err == nil {
		t.Fatal("a zero hash was taken")
	}
	if err := s.SetFirstStartHead(NamedHead{Number: 1, Hash: types.Hash{1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.recoverState(); !errors.Is(err, ErrReplayStart) {
		t.Fatalf("%v, want refused", err)
	}
	// Without the flag nothing is checked there.
	st := loadState(t, base.db)
	st.VoteFloorPending = false
	rsUpdate(t, base.db, func(tx kv.RwTx) error { return writeConsensusState(tx, st) })
	s, _, _ = e7aService(t, setup, base)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
}

// The start command is left as it was. On the record of a member the hash is ignored
// with a warning; after the record is gone it is refused, and nothing is written.
func TestReplayStartWithTheSameCommand(t *testing.T) {
	for _, separate := range []bool{false, true} {
		for _, signs := range []bool{false, true} {
			t.Run(fmt.Sprintf("separate=%v/signs=%v", separate, signs), func(t *testing.T) {
				n := newOpNode(t, separate)
				head := rsOutput(t, n.setup, n.db)[rsHead]
				for i, warnings := range []int{0, 1, 1} {
					var err error
					lines := testlog.Lines(t, "--consensus.first-start-head has no effect", func() { err = n.startFrom(opFloor(24), head) })
					if err != nil || len(lines) != warnings {
						t.Fatalf("start %d: %v, %d warnings, want %d", i+1, err, len(lines), warnings)
					}
					if floor, pending := n.e.VoteFloor(); floor != 24 || pending {
						t.Fatalf("start %d: floor %d, abstains %v", i+1, floor, pending)
					}
					if signs && !n.signs() {
						t.Fatalf("start %d: it does not sign", i+1)
					}
				}
				n.stop()
				rsUpdate(t, n.db, func(tx kv.RwTx) error { return tx.Delete(modules.HotStuffState, hotstuffStateKey) })
				before := rsTable(t, n.db)
				for range 2 {
					if err := n.startFrom(opFloor(24), head); !errors.Is(err, ErrReplayStart) || !strings.Contains(err.Error(), "no mark of a replay") {
						t.Fatalf("without the record: %v, want refused", err)
					}
				}
				if !bytes.Equal(before, rsTable(t, n.db)) {
					t.Fatal("the refused start wrote")
				}
			})
		}
	}
}

// Every other record is refused with the hash: it abstains, or shows neither a floor nor
// a signature.
func TestReplayStartOnAnotherRecord(t *testing.T) {
	genesis := ConsensusState{View: 1, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}
	for name, change := range map[string]func(*ConsensusState){
		"at genesis":           func(*ConsensusState) {},
		"a later view":         func(st *ConsensusState) { st.View = 9 },
		"abstains":             func(st *ConsensusState) { st.VoteFloorPending = true },
		"abstains with a vote": func(st *ConsensusState) { st.VoteFloorPending, st.HighestTimeoutView = true, 3 },
	} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", name, separate), func(t *testing.T) {
				n, st := newOpNode(t, separate), genesis
				change(&st)
				saveState(t, n.db, &st)
				before := rsTable(t, n.db)
				if err := n.startFrom(opFloor(24), types.Hash{9}); !errors.Is(err, ErrReplayStart) {
					t.Fatalf("%v, want refused", err)
				}
				if !bytes.Equal(before, rsTable(t, n.db)) {
					t.Fatal("the refused start wrote")
				}
				n.stop()
			})
		}
	}
}
