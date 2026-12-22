// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The follower's CommitQC record round-trips, only moves forward, and is not
// the consensus record: a datadir that holds only it still has no vote
// journal (AM43), so a later keyed start abstains until it has a floor.
func TestFollowerCommitQCRecord(t *testing.T) {
	_, tx := memdb.NewTestTx(t)
	if qc, err := LoadFollowerCommitQC(tx); err != nil || qc != nil {
		t.Fatalf("empty store: %v %v", qc, err)
	}
	qc5 := &QuorumCertificate{View: 5, BlockHash: repeatedHash(0x05), AggregateSignature: make([]byte, 96), Signers: []bool{true, true, true, false}}
	if err := SaveFollowerCommitQC(tx, qc5); err != nil {
		t.Fatal(err)
	}
	older := &QuorumCertificate{View: 3, BlockHash: repeatedHash(0x03), AggregateSignature: make([]byte, 96), Signers: []bool{true, true, true, false}}
	if err := SaveFollowerCommitQC(tx, older); err != nil {
		t.Fatal(err)
	}
	got, err := LoadFollowerCommitQC(tx)
	if err != nil || got == nil || got.View != 5 || got.BlockHash != qc5.BlockHash {
		t.Fatalf("after an older save: %+v %v, want view 5", got, err)
	}
	qc7 := &QuorumCertificate{View: 7, BlockHash: repeatedHash(0x07), AggregateSignature: make([]byte, 96), Signers: []bool{false, true, true, true}}
	if err := SaveFollowerCommitQC(tx, qc7); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadFollowerCommitQC(tx); got == nil || got.View != 7 || got.BlockHash != qc7.BlockHash {
		t.Fatalf("after a newer save: %+v, want view 7", got)
	}
	if st, err := LoadConsensusState(tx); err != nil || st != nil {
		t.Fatalf("the follower record reads as a consensus record (journal): %+v %v", st, err)
	}
}

// followerChainWithTx commits like followerChain and runs the commit hook in
// a real transaction.
type followerChainWithTx struct {
	followerChain
	db kv.RwDB
}

func (c *followerChainWithTx) CommitToCanonicalWith(hash types.Hash, inTx func(kv.RwTx) error) error {
	if err := c.CommitToCanonical(hash); err != nil {
		return err
	}
	if inTx == nil {
		return nil
	}
	return c.db.Update(context.Background(), inTx)
}

// A follower records the verified CommitQC of each block it commits, including
// one committed on retry, so it can serve commit_qc/1 for its tip.
func TestDecideFollowerRecordsCommitQC(t *testing.T) {
	setup := newTestSetup(t, 4)
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	chain := &followerChainWithTx{followerChain: followerChain{missing: map[types.Hash]bool{}}, db: memdb.NewTestDB(t)}
	f, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain, noopFollowerP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	load := func() *QuorumCertificate {
		var qc *QuorumCertificate
		if err := chain.db.View(context.Background(), func(tx kv.Tx) error {
			var e error
			qc, e = LoadFollowerCommitQC(tx)
			return e
		}); err != nil {
			t.Fatal(err)
		}
		return qc
	}
	b1, b2 := repeatedHash(0x01), repeatedHash(0x02)
	if err := f.HandleMessage(followerDecideGossip(t, setup, identity, 2, b1, []int{0, 1, 2})); err != nil {
		t.Fatal(err)
	}
	if qc := load(); qc == nil || qc.View != 2 || qc.BlockHash != b1 || qc.SignerCount() != 3 {
		t.Fatalf("recorded %+v, want the view-2 CommitQC of b1", qc)
	}
	chain.mu.Lock()
	chain.missing[b2] = true
	chain.mu.Unlock()
	if err := f.HandleMessage(followerDecideGossip(t, setup, identity, 3, b2, []int{1, 2, 3})); err != nil {
		t.Fatal(err)
	}
	if qc := load(); qc == nil || qc.View != 2 {
		t.Fatalf("recorded %+v before b2 was committed, want still view 2", qc)
	}
	chain.mu.Lock()
	delete(chain.missing, b2)
	chain.mu.Unlock()
	f.retryPending()
	if qc := load(); qc == nil || qc.View != 3 || qc.BlockHash != b2 {
		t.Fatalf("recorded %+v after the retry, want the view-3 CommitQC of b2", qc)
	}
}

// An unreadable record does not wedge the follower: the next verified QC
// overwrites it, and the record advances again from there.
func TestFollowerCommitQCOverwritesUnreadableRecord(t *testing.T) {
	_, tx := memdb.NewTestTx(t)
	if err := tx.Put(modules.HotStuffState, followerCommitQCKey, []byte{0xFF, 0x01}); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFollowerCommitQC(tx); err == nil {
		t.Fatal("test premise: the corrupt record decodes")
	}
	qc := &QuorumCertificate{View: 4, BlockHash: repeatedHash(0x04), AggregateSignature: make([]byte, 96), Signers: []bool{true, true, true, false}}
	if err := SaveFollowerCommitQC(tx, qc); err != nil {
		t.Fatalf("save over a corrupt record: %v", err)
	}
	if got, err := LoadFollowerCommitQC(tx); err != nil || got == nil || got.View != 4 {
		t.Fatalf("after overwrite: %+v %v", got, err)
	}
	if err := SaveFollowerCommitQC(tx, &QuorumCertificate{View: 6, BlockHash: repeatedHash(0x06), AggregateSignature: make([]byte, 96), Signers: []bool{true, true, true, false}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadFollowerCommitQC(tx); got == nil || got.View != 6 {
		t.Fatalf("record did not advance after the overwrite: %+v", got)
	}
}

// dupCommitChain behaves like the chain's duplicate-commit path: the block
// is already canonical, so the commit succeeds without running its hook.
type dupCommitChain struct {
	followerChain
	db kv.RwDB
}

func (c *dupCommitChain) CommitToCanonicalWith(hash types.Hash, _ func(kv.RwTx) error) error {
	return c.CommitToCanonical(hash)
}
func (c *dupCommitChain) DB() kv.RwDB { return c.db }

// A Decide for a block an embedded-QC catch-up already made canonical still
// records its CommitQC, so the served tip QC keeps up with the head; a block
// that is not canonical at its height gets no record.
func TestDecideFollowerRecordsQCOfAlreadyCanonicalBlock(t *testing.T) {
	setup := newTestSetup(t, 4)
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	chain := &dupCommitChain{followerChain: followerChain{missing: map[types.Hash]bool{}}, db: memdb.NewTestDB(t)}
	f, err := NewDecideFollower(newFollowerTestEngine(t, setup), chain, noopFollowerP2P{}, identity)
	if err != nil {
		t.Fatal(err)
	}
	canon, side := repeatedHash(0x21), repeatedHash(0x22)
	if err := chain.db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := rawdb.WriteHeaderNumber(tx, canon, 7); err != nil {
			return err
		}
		if err := rawdb.WriteHeaderNumber(tx, side, 7); err != nil {
			return err
		}
		return rawdb.WriteCanonicalHash(tx, canon, 7)
	}); err != nil {
		t.Fatal(err)
	}
	load := func() *QuorumCertificate {
		var qc *QuorumCertificate
		_ = chain.db.View(context.Background(), func(tx kv.Tx) error {
			qc, _ = LoadFollowerCommitQC(tx)
			return nil
		})
		return qc
	}
	if err := f.HandleMessage(followerDecideGossip(t, setup, identity, 9, side, []int{0, 1, 2})); err != nil {
		t.Fatal(err)
	}
	if qc := load(); qc != nil {
		t.Fatalf("recorded %+v for a block that is not canonical", qc)
	}
	if err := f.HandleMessage(followerDecideGossip(t, setup, identity, 8, canon, []int{0, 1, 2})); err != nil {
		t.Fatal(err)
	}
	if qc := load(); qc == nil || qc.View != 8 || qc.BlockHash != canon {
		t.Fatalf("recorded %+v, want the view-8 CommitQC of the canonical block", qc)
	}
}
