// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// storeHeader writes a header at number that names view; tag tells siblings
// apart.
func storeHeader(t *testing.T, base *Service, number uint64, view ViewNumber, tag byte) {
	t.Helper()
	extra := make([]byte, extraMinLen)
	copy(extra, extraMagic[:])
	binary.LittleEndian.PutUint64(extra[extraMagicLen:], view)
	if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, &block.Header{Number: uint256.NewInt(number), Difficulty: uint256.NewInt(0),
			BaseFee: uint256.NewInt(0), Extra: extra, Root: types.Hash{tag}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func floorStartErr(t *testing.T, setup *testSetup, base *Service, floor uint64) (*ConsensusEngine, error) {
	t.Helper()
	s, e, _ := e7aService(t, setup, base)
	if err := s.SetOperatorVoteFloor(floor); err != nil {
		t.Fatal(err)
	}
	return e, s.recoverState()
}

// TestFloorBelowStoredBlocksRefused: the vote record is lost but the blocks
// are there (the same datadir a follower has when it becomes a validator with
// a new key). A floor at or below the highest stored view is refused and
// writes nothing; one above it starts.
func TestFloorBelowStoredBlocksRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, c := range []struct {
		floor   uint64
		refused bool
	}{{0, true}, {39, true}, {40, true}, {41, false}, {500, false}} {
		t.Run(fmt.Sprint(c.floor), func(t *testing.T) {
			base, _ := newTestServiceWithDB(t, setup)
			storeHeader(t, base, 0, 0, 0)
			storeHeader(t, base, 1, 7, 1)
			storeHeader(t, base, 30, 38, 2)
			storeHeader(t, base, 29, 40, 3) // a sibling below the top names the highest view
			e, err := floorStartErr(t, setup, base, c.floor)
			if !c.refused {
				if err != nil {
					t.Fatal(err)
				}
				if floor, pending := e.VoteFloor(); floor != c.floor || pending {
					t.Fatalf("floor %d pending %v, want %d", floor, pending, c.floor)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "blocks up to view 40") || !strings.Contains(err.Error(), "EVERY view this key may have signed") {
				t.Fatalf("floor %d with blocks up to view 40: %v", c.floor, err)
			}
			if st := am43Load(t, base); st != nil {
				t.Fatalf("a refused start wrote a record: %+v", st)
			}
		})
	}
}

// TestFloorZeroOnAnEmptyChain: only genesis is stored, so 0 is accepted.
func TestFloorZeroOnAnEmptyChain(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	storeHeader(t, base, 0, 0, 0)
	e, err := floorStartErr(t, setup, base, 0)
	if err != nil {
		t.Fatal(err)
	}
	if floor, pending := e.VoteFloor(); floor != 0 || pending {
		t.Fatalf("floor %d pending %v", floor, pending)
	}
}

// TestFloorZeroAfterAnAbstention: the member first starts without a floor, so
// its record holds an abstention and no votes. That is still a lost record.
func TestFloorZeroAfterAnAbstention(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	storeHeader(t, base, 30, 40, 1)
	am43Start(t, setup, base, -1)
	before := floorRaw(t, base.db)
	if _, err := floorStartErr(t, setup, base, 0); err == nil || !strings.Contains(err.Error(), "blocks up to view 40") {
		t.Fatalf("floor 0 after an abstention: %v", err)
	}
	if !bytes.Equal(floorRaw(t, base.db), before) {
		t.Fatal("a refused start changed the record")
	}
	if e, err := floorStartErr(t, setup, base, 41); err != nil {
		t.Fatal(err)
	} else if floor, pending := e.VoteFloor(); floor != 41 || pending {
		t.Fatalf("floor %d pending %v, want 41", floor, pending)
	}
}

// TestFloorWithARecordIgnoresStoredBlocks: with a vote record on disk nothing
// changes, whatever the blocks say.
func TestFloorWithARecordIgnoresStoredBlocks(t *testing.T) {
	setup := newTestSetup(t, 4)
	base, _ := newTestServiceWithDB(t, setup)
	restartSaveJournal(t, base, floorSeed(t, setup, 20, false))
	storeHeader(t, base, 30, 40, 1)
	before := floorRaw(t, base.db)
	e, err := floorStartErr(t, setup, base, 0)
	if err != nil {
		t.Fatal(err)
	}
	if floor, _ := e.VoteFloor(); floor != 20 || !bytes.Equal(floorRaw(t, base.db), before) {
		t.Fatalf("floor %d, want 20 and the record as it was", floor)
	}
}
