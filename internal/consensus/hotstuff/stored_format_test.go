// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The committed-head marker and the vote state record with its lock, byte for byte
// as they are on the disks of running members. A change here needs a new format and
// a way to read this one.
func TestStoredFormatsStayReadable(t *testing.T) {
	ctx := context.Background()
	raw, err := os.ReadFile("testdata/vote_state_record_v2.hex")
	if err != nil {
		t.Fatal(err)
	}
	record, err := hex.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
	if err != nil {
		t.Fatal(err)
	}
	fill := func(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }
	qc := func(view ViewNumber, b byte) QuorumCertificate {
		return QuorumCertificate{View: view, BlockHash: types.BytesToHash(fill(b, 32)), AggregateSignature: fill(b+1, 96),
			Signers: []bool{true, true, true, false, true, true, false}}
	}
	entry := qc(0x0907, 0x71)
	want := &ConsensusState{View: 0x0908, ConsecutiveTimeouts: 3, LockedQC: qc(0x0906, 0x51), LastCommittedQC: qc(0x0905, 0x61),
		LastVotedView: 0x0907, LastVotedHash: types.BytesToHash(fill(0x41, 32)), LastCommitVotedView: 0x0906,
		LastCommitVotedHash: types.BytesToHash(fill(0x51, 32)), HighestTimeoutView: 0x0907, VoteFloor: 0x0102, EntryQC: &entry}
	marker := fill(0xAB, 32)

	db, again := memdb.NewTestDB(t), memdb.NewTestDB(t)
	if err := db.Update(ctx, func(tx kv.RwTx) error {
		if err := tx.Put("LastBlock", []byte("HotStuffCommittedHead"), marker); err != nil {
			return err
		}
		return tx.Put("HotStuffState", []byte("state"), record)
	}); err != nil {
		t.Fatal(err)
	}
	var st *ConsensusState
	if err := db.View(ctx, func(tx kv.Tx) (err error) {
		if h := rawdb.ReadHotStuffCommittedHead(tx); h != types.BytesToHash(marker) {
			t.Fatalf("marker %x", h)
		}
		st, err = LoadConsensusState(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if st.View != want.View || st.ConsecutiveTimeouts != 3 || st.LastVotedView != want.LastVotedView || st.LastVotedHash != want.LastVotedHash ||
		st.LastCommitVotedView != want.LastCommitVotedView || st.LastCommitVotedHash != want.LastCommitVotedHash ||
		st.HighestTimeoutView != want.HighestTimeoutView || st.VoteFloor != want.VoteFloor || st.VoteFloorPending {
		t.Fatalf("record %+v", st)
	}
	for name, p := range map[string][2]*QuorumCertificate{"lock": {&st.LockedQC, &want.LockedQC},
		"committed": {&st.LastCommittedQC, &want.LastCommittedQC}, "entry": {st.EntryQC, want.EntryQC}} {
		a, errA := EncodeQC(p[0])
		b, errB := EncodeQC(p[1])
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			t.Fatalf("%s certificate %+v, want %+v", name, p[0], p[1])
		}
	}
	// Written today, the same state gives the same bytes.
	if err := again.Update(ctx, func(tx kv.RwTx) error {
		if err := rawdb.WriteHotStuffCommittedHead(tx, types.BytesToHash(marker)); err != nil {
			return err
		}
		return SaveConsensusState(tx, want)
	}); err != nil {
		t.Fatal(err)
	}
	if err := again.View(ctx, func(tx kv.Tx) error {
		m, err := tx.GetOne("LastBlock", []byte("HotStuffCommittedHead"))
		if err != nil || !bytes.Equal(m, marker) {
			t.Fatalf("marker written as %x, err %v", m, err)
		}
		r, err := tx.GetOne("HotStuffState", []byte("state"))
		if err != nil || !bytes.Equal(r, record) {
			t.Fatalf("record written as\n%x\nwant\n%x", r, record)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// A vote state record that cannot be read refuses the start: its lock is unknown.
func TestDamagedVoteStateRefusesTheStart(t *testing.T) {
	raw, err := os.ReadFile("testdata/vote_state_record_v2.hex")
	if err != nil {
		t.Fatal(err)
	}
	record, _ := hex.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
	magic := bytes.Clone(record)
	magic[0] ^= 0xff
	lock := bytes.Clone(record)
	lock[len(consensusStateMagicV2)+8+4+8+32+8+32] ^= 0xff // the length of the lock
	for name, b := range map[string][]byte{"magic": magic, "length of the lock": lock, "cut in the lock": record[:150], "a few bytes": record[:7]} {
		t.Run(name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			base, _ := newTestServiceWithDB(t, setup)
			if err := base.db.Update(context.Background(), func(tx kv.RwTx) error {
				return tx.Put(modules.HotStuffState, hotstuffStateKey, b)
			}); err != nil {
				t.Fatal(err)
			}
			s, e, _ := e7aService(t, setup, base)
			e.EnableH2V4(p1TestIdentity)
			e.SetProfile1(setup.vs)
			if err := s.recoverState(); err == nil {
				t.Fatal("started on a record that cannot be read")
			}
		})
	}
}
