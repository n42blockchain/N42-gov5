// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"os"
	"strings"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// Separate vote journal.
//
// Every vote (and the leader's Proposal, which is a vote commitment) is made
// durable by JournalVote before it is released, under the engine mutex. In
// the chain database that is a write transaction, and MDBX has one writer:
// the journal queued behind whatever block write held it. On the S99 fleet
// at 163k-tx blocks the lag writer holds it 90-107 ms per block, and a
// follower's prepare vote went out a median 20-31 ms (p90 87-126 ms) after
// the Proposal reached it, against ~4 ms at 22.5k-tx blocks; the leader's
// own Proposal waited behind a 221 ms write in the worst views.
//
// With the journal in a small store of its own (<datadir>/hotstuff-journal)
// the vote never waits for a block write. The chain database's record stays
// what it was (written at every commit and every persistInterval views); the
// journal holds the same record, kept at least as far forward. At start the
// journal is folded into the chain record with the monotonic rules of
// SaveConsensusState before anything reads that record, so every restart
// check (the restart plan, the lock guard, the vote floor) sees the votes of
// both stores.
//
// The journal is an extension of the chain database's record, never a
// replacement: when the chain database holds no record (a fresh datadir, or
// one cleared by cmd/hotstuff-reset) the journal is discarded and the node
// starts under the no-journal rule (AM43: it abstains until a vote floor is
// known). Start writes the chain record before any vote, so a journalled vote
// always has one to extend.
//
// Perf-only. The store is sticky: once a datadir has one, the node keeps
// journalling there (internal/node), so removing the switch does not lose the
// votes recorded in it. Never used on profile 1. The independent vote store
// (vote_store.go), when open, takes the votes instead.

// SeparateVoteJournalEnabled reports whether votes are journalled in their
// own store: N42_VOTE_JOURNAL_SEPARATE=1, off by default.
func SeparateVoteJournalEnabled() bool {
	return parseHSOptIn(os.Getenv("N42_VOTE_JOURNAL_SEPARATE"))
}

func parseHSOptIn(v string) bool {
	switch strings.TrimSpace(v) {
	case "1", "true", "TRUE", "on", "ON", "yes":
		return true
	}
	return false
}

// VoteJournalTables is the table set of the separate journal store.
func VoteJournalTables(kv.TableCfg) kv.TableCfg {
	return kv.TableCfg{modules.HotStuffState: {}}
}

// SetVoteJournalDB routes JournalVote to db. Must be called before Start.
// Ignored on profile 1.
func (s *Service) SetVoteJournalDB(db kv.RwDB) {
	if s.perfHookRefused("separate vote journal") {
		return
	}
	s.journalDB = db
}

// mergeVoteJournal folds the separate journal's record into the chain
// database's record. With no chain record the journal is stale by definition
// (fresh or reset datadir) and is cleared.
func (s *Service) mergeVoteJournal() error {
	if s.journalDB == nil {
		return nil
	}
	var chain, journal *ConsensusState
	load := func(dst **ConsensusState) func(kv.Tx) error {
		return func(tx kv.Tx) (err error) { *dst, err = LoadConsensusState(tx); return err }
	}
	if err := s.db.View(s.ctx, load(&chain)); err != nil {
		return err
	}
	if chain == nil {
		return s.journalDB.Update(s.ctx, func(tx kv.RwTx) error {
			if v, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey); err != nil || v == nil {
				return err
			}
			log.Warn("hotstuff: discarding the vote journal, the chain database holds no consensus state (fresh or reset datadir)")
			return tx.Delete(modules.HotStuffState, hotstuffStateKey)
		})
	}
	if err := s.journalDB.View(s.ctx, load(&journal)); err != nil {
		return fmt.Errorf("read the vote journal: %w", err)
	}
	if journal == nil {
		return nil
	}
	var check committedQCCheck
	if ce := s.engine.Engine(); ce != nil {
		check = ce.committedQCMergeCheck
	}
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error { return saveConsensusStateChecked(tx, journal, check) }); err != nil {
		return fmt.Errorf("merge the vote journal: %w", err)
	}
	log.Info("hotstuff: merged the vote journal into the persisted state",
		"chainVoted", chain.LastVotedView, "journalVoted", journal.LastVotedView,
		"chainCommitVoted", chain.LastCommitVotedView, "journalCommitVoted", journal.LastCommitVotedView)
	return nil
}

// anchorVoteJournal runs once recovery is done, before any vote: it writes the
// engine's state to the chain database, so every journalled vote extends a
// chain record (mergeVoteJournal discards a journal without one), and then
// restarts the journal from that state. The old journal record was folded
// into the chain record first; replacing it drops what recovery rejected (an
// entry certificate that does not verify, a replaced lock).
func (s *Service) anchorVoteJournal() error {
	if s.journalDB == nil || s.db == nil {
		return nil
	}
	ce := s.engine.Engine()
	if ce == nil {
		return nil
	}
	st := ce.SnapshotState()
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
		return err
	}
	return s.journalDB.Update(s.ctx, func(tx kv.RwTx) error {
		if err := tx.Delete(modules.HotStuffState, hotstuffStateKey); err != nil {
			return err
		}
		return SaveConsensusState(tx, st)
	})
}
