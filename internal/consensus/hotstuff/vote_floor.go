// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM43 vote floor. A validator that starts without its consensus journal
// casts no vote and makes no proposal in a view at or below its floor. The
// floor comes from the operator (--consensus.vote-floor) or, on profile 1,
// from V14-1 signed view reports (VAT(N0), view_report_service.go). Until one
// of them gives it, the node abstains -- it sends Timeouts, never votes or
// proposes, and it answers no view report either. On profile 1 it sends no
// Timeouts either, and a floor above 0 alone does not end the abstention: a
// commit above the floor does (abstain.go). The floor is journalled, so a
// restart keeps it.
//
// A brand-new chain therefore does not start by itself: its members have no
// record, abstain, and do not answer each other. The operators say that the
// keys never signed anything on this genesis, not even a Timeout, by starting
// every validator with --consensus.vote-floor 0. If the keys signed anything,
// empty datadirs for all members are not enough: they throw all locks away, and
// a floor does not replace a lock (docs/CHAIN94_OPERATOR_HANDOFF.md). On
// profile 1 a common floor above 0 starts no such chain, since nobody would make
// the commit above it.

package hotstuff

import (
	"encoding/binary"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// endJournalledAbstention makes the operator's floor that ends an abstention (0;
// any off profile 1) durable before anything is signed under it. Both stores are written without the
// record merge, which would keep the abstention while the floor is 0. After a
// crash between the two writes the member abstains again, or keeps the floor the
// operator gave (direct floor entry wrote it to the main store first). Both are
// safe. zero: floor 0 ends it on profile 1, which the same write records.
func (s *Service) endJournalledAbstention(floor ViewNumber, zero bool) error {
	for _, db := range []kv.RwDB{s.voteDB, s.db} {
		if db == nil {
			continue
		}
		if err := db.Update(s.ctx, func(tx kv.RwTx) error {
			st, err := LoadConsensusState(tx)
			if err != nil || st == nil {
				return err // a vote store not seeded yet gets the engine's snapshot
			}
			st.VoteFloor, st.VoteFloorPending = max(floor, st.VoteFloor), false
			st.VoteFloorZero = st.VoteFloorZero || zero
			return writeConsensusState(tx, st)
		}); err != nil {
			return fmt.Errorf("journal the end of the AM43 abstention (floor %d): %w", floor, err)
		}
	}
	return nil
}

// journalGivenFloor writes the operator's floor beside the abstention mark
// before this member acts under it. seedVoteStore copies it to a separate vote
// store. The merge keeps the bar of an earlier floor, so barred takes it out of
// that store here, before chaindata: after a stop in between chaindata still bars.
func (s *Service) journalGivenFloor(floor ViewNumber, barred bool) error {
	if barred && s.voteDB != nil {
		if err := s.voteDB.Update(s.ctx, func(tx kv.RwTx) error {
			st, err := LoadConsensusState(tx)
			if err != nil || st == nil {
				return err
			}
			st.VoteFloorBarred = false
			return writeConsensusState(tx, st)
		}); err != nil {
			return fmt.Errorf("journal the given vote floor %d: %w", floor, err)
		}
	}
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error {
		st, err := LoadConsensusState(tx)
		if err != nil {
			return err
		}
		if st == nil || !st.VoteFloorPending {
			return fmt.Errorf("no abstaining hotstuff state record")
		}
		if st.VoteFloorGiven && floor <= st.LeastVoteFloor {
			return nil
		}
		st.VoteFloorGiven, st.VoteFloorBarred = true, false
		st.LeastVoteFloor = max(st.LeastVoteFloor, floor)
		return writeConsensusState(tx, st)
	}); err != nil {
		return fmt.Errorf("journal the given vote floor %d: %w", floor, err)
	}
	return nil
}

// showsSignature reports whether the record shows anything that this member's
// key signed.
func (st *ConsensusState) showsSignature() bool { return st.highestSigned() != 0 }

// oldCopyIsLost is for the log.
const oldCopyIsLost = "Check that this data directory is this member's own latest one and that the key has signed nowhere else since. If not, stop this member: its record then counts as LOST. A start of all members from one common stopped state is not meant"

// highestSigned is the highest view in which the record shows a signature, 0 for none.
func (st *ConsensusState) highestSigned() ViewNumber {
	return max(st.LastVotedView, st.LastCommitVotedView, st.HighestTimeoutView, st.SealReservedView)
}

// ofMember reports whether the record is that of a member that has started or ended its
// abstention: it shows a floor in force, floor 0, or a signature. A floor alone may still
// be one without a lock (floorWithoutLock).
func (st *ConsensusState) ofMember() bool {
	return !st.VoteFloorPending && (st.VoteFloor > 0 || st.VoteFloorZero || st.showsSignature())
}

// movedUnsigned reports whether the record left genesis and shows neither a
// signature of this member's key nor a floor or the end of an abstention, which
// a member's first start writes before the member moves. Such a record is one of
// a node that only followed, or of a replay that somebody went on with. It does
// not show what the key signed. A record that still reads like a replay's has a
// rule of its own (checkReplayRecord).
func (st *ConsensusState) movedUnsigned() bool {
	if st.VoteFloorPending || st.ofMember() || st.onlyReplayed() {
		return false
	}
	return st.leftGenesis()
}

// leftGenesis reports whether the record names a view or a certificate above genesis.
func (st *ConsensusState) leftGenesis() bool {
	return st.View > 1 || st.LockedQC.View|st.LastCommittedQC.View != 0 ||
		st.EntryTC != nil || st.EntryJC != nil || st.EntryQC != nil || st.UndecidedCommit != nil
}

// bareFloor reports whether the record has a floor in force and shows neither a
// signature nor that a lock came with the floor.
func (st *ConsensusState) bareFloor() bool {
	return !st.VoteFloorPending && st.VoteFloor > 0 && !st.VoteFloorLocked && !st.VoteFloorZero && !st.showsSignature()
}

// floorWithoutLock reports whether st has such a floor beside a head above genesis. An
// older version wrote it for a member without a record: the floor bars votes, but it
// does not bring back a lock. The member has to abstain as one that lost its record.
func floorWithoutLock(tx kv.Tx, st *ConsensusState) (bool, error) {
	if st == nil || !st.bareFloor() {
		return false, nil
	}
	if st.leftGenesis() {
		return true, nil
	}
	_, blocks, err := highestStoredHeaderView(tx)
	return blocks, err
}

// MovedUnsigned reports, for a tool that prints the record, whether the record alone
// makes a profile-1 member abstain at its next start.
func (st *ConsensusState) MovedUnsigned() bool {
	return st.movedUnsigned() || st.bareFloor() && st.leftGenesis()
}

// abstainUnsigned makes a profile-1 member with such a record abstain, as one
// that lost its record. The mark is in chaindata first, which decides at the next
// start. A floor in force is kept as the least value of a later one.
func (s *Service) abstainUnsigned(state *ConsensusState) error {
	log.Warn("hotstuff: this record shows no signature of this member's key; it does not show what the key signed. The member abstains as after a lost record, "+
		"until it holds a commit above a floor from --consensus.vote-floor",
		"floorInTheRecord", state.VoteFloor, "view", state.View, "lockedQCView", state.LockedQC.View, "committedQCView", state.LastCommittedQC.View)
	mark := func(st *ConsensusState) {
		st.LeastVoteFloor = max(st.LeastVoteFloor, st.VoteFloor)
		st.VoteFloor, st.VoteFloorPending = 0, true
	}
	mark(state)
	for _, db := range []kv.RwDB{s.db, s.voteDB} {
		if db == nil {
			continue
		}
		if err := db.Update(s.ctx, func(tx kv.RwTx) error {
			st, err := LoadConsensusState(tx)
			if err != nil {
				return err
			}
			if st == nil {
				if db == s.db {
					return fmt.Errorf("no hotstuff state record")
				}
				return nil // not seeded yet
			}
			mark(st)
			return writeConsensusState(tx, st)
		}); err != nil {
			return fmt.Errorf("journal the abstention: %w", err)
		}
	}
	return nil
}

// journalReportFloor writes a floor from view reports, which the vote journal
// already holds, to chaindata as well. JournalVote has done that already.
func (s *Service) journalReportFloor(floor ViewNumber) {
	if s.voteDB == nil {
		return
	}
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error {
		st, err := LoadConsensusState(tx)
		if err != nil || st == nil {
			return err
		}
		if st.VoteFloorPending && floor < st.LeastVoteFloor {
			return nil // the member waits again since (own_heard.go)
		}
		return RaiseJournalledVoteFloor(tx, floor)
	}); err != nil {
		log.Warn("hotstuff: the vote floor is not in chaindata yet; a restart now abstains again", "floor", floor, "err", err)
	}
}

// workOutFloor says how a floor above 0 for a lost record is worked out.
const workOutFloor = "To work out a floor for a lost record, first stop the old process for good and make sure that no copy of it runs. " +
	"Only then read at least 2f+1 OTHER members (5 of 7), of each the higher one of its present view and the view that its highest certificate enters. " +
	"N is the highest single value of all that were read. The floor is at or above the view after a timeout of N, N plus one leader tenure (8 views), " +
	"one above every view found for this key in any record, log or message, and every floor ever given to this key. " +
	"If fewer members can be read, give no floor: wait, or ask. See docs/CHAIN94_OPERATOR_HANDOFF.md, \"A floor for a lost record\""

// storedViewScanHeights bounds the search for the highest stored header view.
// Views rise along a chain and with time, so the highest one is at the top of
// the database or in a sibling a few heights below it.
const storedViewScanHeights = 1024

// highestStoredHeaderView returns the highest view named by a header in the
// chain database, and whether the database holds a header above genesis. It
// reads every header of the top storedViewScanHeights heights, canonical or
// not, and the head. A header without a readable view counts as view 0. It is a
// least view and no proof: a member can vote for a block before the block is on
// its disk, and the proposer sets the view.
func highestStoredHeaderView(tx kv.Tx) (view ViewNumber, blocks bool, err error) {
	c, err := tx.Cursor(modules.Headers)
	if err != nil {
		return 0, false, err
	}
	defer c.Close()
	note := func(hdr *block.Header) {
		blocks = true
		if v, err := ExtractViewFromExtra(hdr.Extra); err == nil {
			view = max(view, v)
		}
	}
	var top uint64
	k, _, err := c.Last()
	for ; err == nil && k != nil; k, _, err = c.Prev() {
		if len(k) != 8+types.HashLength {
			return 0, false, fmt.Errorf("header key of %d bytes", len(k))
		}
		number := binary.BigEndian.Uint64(k)
		if number == 0 {
			break
		}
		if top == 0 {
			top = number
		}
		if top-number >= storedViewScanHeights {
			break
		}
		hash := types.BytesToHash(k[8:])
		hdr := rawdb.ReadHeader(tx, hash, number)
		if hdr == nil {
			return 0, false, fmt.Errorf("header %d %x is not readable", number, hash[:4])
		}
		note(hdr)
	}
	if err != nil {
		return 0, false, err
	}
	head := rawdb.ReadCurrentHeader(tx)
	if head == nil && rawdb.ReadHeadHeaderHash(tx) != (types.Hash{}) {
		return 0, false, fmt.Errorf("the head header %x is not readable", rawdb.ReadHeadHeaderHash(tx))
	}
	if head != nil && head.Number != nil && !head.Number.IsZero() {
		note(head)
	}
	return view, blocks, nil
}

// storedHeaderView is highestStoredHeaderView of this node's chain database.
func (s *Service) storedHeaderView() (view ViewNumber, blocks bool, err error) {
	err = s.db.View(s.ctx, func(tx kv.Tx) error {
		var err error
		view, blocks, err = highestStoredHeaderView(tx)
		return err
	})
	return view, blocks, err
}

// checkFloorAboveStoredBlocks refuses an operator floor that the chain
// database contradicts. It is for a member without a complete vote record:
// none on disk, or one marked as abstaining. Votes in a marked record do not
// make it complete: an older binary kept the mark when it was given floor 0
// and then voted, and what the key signed before is still unknown. Blocks
// above genesis show that the chain has run, so the key may have signed up to
// their views at least. A datadir that was wiped completely holds no such
// evidence and passes.
func (s *Service) checkFloorAboveStoredBlocks(floor ViewNumber) error {
	view, blocks, err := s.storedHeaderView()
	if err != nil {
		return fmt.Errorf("check the operator vote floor against the stored blocks: %w (while a stored header cannot be read this member takes no floor; "+
			"it needs a new data directory)", err)
	}
	if !blocks || floor > view {
		return nil
	}
	if view == 0 {
		return fmt.Errorf("consensus.vote-floor 0 refused: this datadir has no complete vote record, but it holds blocks, and they carry no view; " +
			"give a floor above EVERY view this key may have signed (at least 1). " + workOutFloor)
	}
	return fmt.Errorf("consensus.vote-floor %d refused: this datadir has no complete vote record, but it holds blocks up to view %d; "+
		"give a floor above EVERY view this key may have signed (view %d is only the least that is known, the key may have signed later ones). %s",
		floor, view, view, workOutFloor)
}

// checkOnlyValidator refuses the start of the only validator of a profile-1 chain
// without a complete vote record: nobody else can make the commit that ends its
// abstention. Floor 0 on a data directory without a trace of the chain stays the first
// start; without a flag that start waits for it. fromSnapshot: the data directory was
// made from a bundle.
func (s *Service) checkOnlyValidator(ce *ConsensusEngine, state *ConsensusState, fromSnapshot bool) error {
	set := ce.profile1SetSafe()
	if set == nil || set.Len() != 1 || !ce.isMember() {
		return nil
	}
	refused := func(what string) error {
		return fmt.Errorf("%s refused: this member is the only validator of the chain and has no complete vote record. "+
			"It would wait for a commit that nobody else can make, and followers can hold commits that it made before. The chain has to begin anew with another genesis", what)
	}
	if op := s.operatorVoteFloor; op != nil {
		if *op > 0 {
			return refused(fmt.Sprintf("consensus.vote-floor %d", *op))
		}
		return nil // checked against every trace like that of any member
	}
	ce.mu.Lock()
	heard := ce.ownHeard != nil && !ce.ownHeard.Early
	ce.mu.Unlock()
	if heard {
		return nil // it had a record; it stays silent and says why
	}
	_, blocks, err := s.storedHeaderView()
	if err != nil {
		return fmt.Errorf("look for stored blocks beside a lost vote record: %w", err)
	}
	if blocks || fromSnapshot || state.leftGenesis() {
		return refused("start")
	}
	log.Warn("hotstuff: "+onlyValidatorWaits, "flag", "--consensus.vote-floor 0")
	return nil
}

const onlyValidatorWaits = "the only validator of this chain has no vote record and waits: it signs from the start with --consensus.vote-floor 0, " +
	"which says that its key never signed anything on this genesis. Remove the flag afterwards"

// noteCertWhileAbstaining keeps qc, which the caller verified, as the entry QC
// and writes it to the record while this member abstains. A floor that comes
// later must cover the view that qc leads to: this key may have signed there
// before its record was lost. The certificate can be of the own view (the lock
// is raised in place), or be carried by a message for a later view that waits
// in the buffer; without this the record would name neither, since the lock
// written there is the durable one (AM35). A certificate that leads to no view
// above the own one is not kept: the recorded view covers it. It moves no view. A failed write is
// logged only: the certificate is then forgotten at a restart (a known limit of
// rule 5e). Caller must hold e.mu.
func (e *ConsensusEngine) noteCertWhileAbstaining(qc *QuorumCertificate) {
	if !e.floorPending || !e.profile1() || qc == nil || qc.View < e.roundState.CurrentView() || qc.View == 0 || (e.entryQC != nil && qc.View <= e.entryQC.View) {
		return
	}
	e.keepEntryQCLocked(qc)
	if e.voteJournal == nil || !e.isMember() {
		return
	}
	if err := e.writeRecord(e.snapshotState()); err != nil {
		log.Error("hotstuff: could not journal a certificate that came while abstaining; a floor given after a restart must be above the view it leads to",
			"qcView", qc.View, "view", e.roundState.CurrentView(), "err", err)
	}
}

// noteBufferedCertsWhileAbstaining is noteCertWhileAbstaining for the QCs of a
// message that waits for a later view. Caller must hold e.mu.
func (e *ConsensusEngine) noteBufferedCertsWhileAbstaining(msg *ConsensusMsg) {
	if !e.floorPending {
		return
	}
	note := func(qc *QuorumCertificate, carrier ConsensusMsgType) {
		if qc != nil && qc.View > 0 && e.verifyJumpQC(qc, carrier) == nil {
			e.noteCertWhileAbstaining(qc)
		}
	}
	switch p := msg.Payload.(type) {
	case *Proposal:
		note(&p.JustifyQC, MsgProposal)
		note(p.PrepareQC, MsgPrepareQC)
	case *PrepareQCMsg:
		note(&p.QC, MsgPrepareQC)
	}
}

// StartNoJournalAbstain puts the engine in the AM43 "no journal, no operator
// floor" state: no Round-1 vote, no CommitVote and no proposal until the node
// is restarted with --consensus.vote-floor. On profile 1 nothing else is
// signed either, and only a commit above a floor ends it (abstain.go).
// Must only be called before the engine starts processing events.
func (e *ConsensusEngine) StartNoJournalAbstain() {
	if !e.startAbstaining() {
		return
	}
	log.Warn("journal missing, no floor source, abstaining",
		"detail", "on profile 1 nothing is signed, not even a Timeout, until a commit above a floor is held here; the floor comes from a restart with --consensus.vote-floor <view> (AM43), or from 2f+1 other members' signed view reports (V14-1) if this start has --consensus.floor-from-reports; on other chains Timeouts only, until that restart",
		"newChain", "a brand-new chain does not start by itself: start every validator ONCE with --consensus.vote-floor 0 and remove the flag afterwards; never give 0 to a key that signed anything on this genesis, not even a Timeout; then never start all members with empty datadirs, whatever the floor: see docs/CHAIN94_OPERATOR_HANDOFF.md")
}

// startAbstaining puts the engine in the abstention unless it has a floor
// already (journal), and reports whether it abstains.
func (e *ConsensusEngine) startAbstaining() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.voteFloor > 0 {
		return false
	}
	e.floorPending = true
	return true
}

// RestoreVoteFloor reinstates a journalled floor (AM43): an established
// floor, or an abstention still in force at the crash. Never lowers the
// current floor. Must only be called before the engine starts processing
// events.
func (e *ConsensusEngine) RestoreVoteFloor(floor ViewNumber, pending bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if floor > e.voteFloor {
		e.voteFloor = floor
	}
	e.journalFloor = max(e.journalFloor, floor)
	if e.voteFloor > 0 {
		e.floorPending = false
		return
	}
	if pending {
		e.floorPending = true
	}
}

// SetOperatorVoteFloor applies the operator floor (AM43 rule 7): this key
// signed nothing above floor (zero: it never signed). It sets the floor
// directly, ends an abstention, and never lowers a floor already held (from
// a journal). A floor above zero does not end an abstention on profile 1: it is
// kept as a given one, and a commit above it is waited for (abstain.go). Must
// only be called before the engine starts processing events.
func (e *ConsensusEngine) SetOperatorVoteFloor(floor ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.silentLocked() && floor > 0 {
		// After an own message the service lets only a floor by that is given already.
		e.floorGiven, e.floorBarred = true, false
		e.leastFloor = max(e.leastFloor, floor)
		e.operatorFloor = max(e.operatorFloor, floor)
		return
	}
	e.voteFloor = max(e.voteFloor, floor)
	if e.floorPending {
		// Never below a floor that this member collected before.
		e.voteFloor = max(e.voteFloor, e.collectedFloor, e.leastFloor)
	}
	if floor > e.operatorFloor {
		e.operatorFloor = floor
	}
	e.floorPending = false
}

// VoteFloor returns the AM43 floor and whether the node is abstaining
// (journal missing, no operator floor).
func (e *ConsensusEngine) VoteFloor() (ViewNumber, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.voteFloor, e.floorPending
}

// ProductionRefused reports why this member may not build, seal or push a
// block for view, or "" when it may. On profile 1 a block for view is the
// leader's Round-1 commitment in view (the proposal is signed over the vote
// message), so a member that may not vote in view -- AM43 abstention, a view
// at or below the vote floor, or E7a (its own Timeout(view) already sent) --
// must not produce it either, nor may a member whose entry into view could
// not be journalled (AM38 item 9; a restart could restore below view and
// propose a second block in it): a sealed block that is pushed but never
// proposed is still a valid block of view's leader, and peers would import
// it and could propose it. Always "" on other chains.
func (e *ConsensusEngine) ProductionRefused(view ViewNumber) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.productionRefusedLocked(view)
}

// ProductionRefusedForBlock is ProductionRefused for a known block: the
// sealed block blockHash whose header names view. It differs only in the
// Round-1 commitment check below: the block this member already committed
// to in view (its journalled proposal, restored after a restart) is still
// allowed -- a re-push or a re-proposal of the same block -- and any other
// block for view is refused.
func (e *ConsensusEngine) ProductionRefusedForBlock(view ViewNumber, blockHash types.Hash) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.productionRefusedBlockLocked(view, blockHash)
}

// productionRefusedLocked is ProductionRefused with e.mu held: the block is
// not known yet (trigger, speculative build, retry), so any Round-1
// commitment this member holds in view refuses it.
func (e *ConsensusEngine) productionRefusedLocked(view ViewNumber) string {
	return e.productionRefusedBlockLocked(view, types.Hash{})
}

// productionRefusedBlockLocked is ProductionRefusedForBlock with e.mu held.
// A zero blockHash means "block not known yet".
//
// already_voted_view: on profile 1 the leader's block for view is its
// Round-1 commitment in view, so a member holding a Round-1 vote in view
// (its own proposal, or one restored from the journal by
// RestoreVoteCommitments) must not produce a different block for it: a
// restart that restores into a view this node already proposed in would
// otherwise rebuild, seal, push and propose a second block for the view.
// In the ordinary flow no production stage runs for view after the vote:
// trigger and seal precede the proposal (the self-vote), the push gate
// runs before NotifyBlockSealed, retryLeaderBuild needs
// PhaseWaitingForProposal and the speculative build is for view+1. The
// same block is still allowed so a re-push of it is not refused.
func (e *ConsensusEngine) productionRefusedBlockLocked(view ViewNumber, blockHash types.Hash) string {
	if !e.profile1() {
		return ""
	}
	e.takeOwnCertLocked()
	switch {
	case view != 0 && view == e.entryJournalFailedView:
		return "view_journal_failed"
	case e.roundState.TimedOutInView(view):
		return "timed_out_view"
	case e.floorPending:
		return "no_journal_abstain"
	case view <= e.voteFloor:
		return "vote_floor"
	case e.executionWithholdsLocked():
		return executionWithholds
	}
	if voted, ok := e.roundState.VotedHashInView(view); ok && (blockHash == (types.Hash{}) || blockHash != voted) {
		return "already_voted_view"
	}
	// sealed_view_reserved: a block for view (or a later view) already left
	// this node (the push gate journalled it, reserveSealedBlock), possibly
	// before a crash that lost the proposal. Only that same block may still
	// be pushed or proposed for view.
	if r := e.sealReservedView; r != 0 && (view < r || view == r && blockHash != e.sealReservedHash) {
		return "sealed_view_reserved"
	}
	return ""
}

// ReserveSealedBlock is the push gate's engine step on profile 1: it judges
// the sealed block blockHash for view (productionRefusedBlockLocked) and,
// when allowed, durably reserves (view, blockHash) in the consensus journal
// BEFORE the block is written or pushed, so a restart never seals a second
// block for view even if it crashed before proposing. It returns the refusal
// reason, or "" when the block may leave the node. Re-reserving the same
// block writes nothing. Always "" on other chains.
//
// The caller reserves the one block it is about to release, after every
// choice between candidates: a reservation is never moved to another block,
// neither here nor by the journal merge. It stays when the push then fails,
// since the block may have reached some peers.
func (e *ConsensusEngine) ReserveSealedBlock(view ViewNumber, blockHash types.Hash) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.eventsStarted = true
	if !e.profile1() {
		return ""
	}
	if reason := e.productionRefusedBlockLocked(view, blockHash); reason != "" {
		return reason
	}
	if view == e.sealReservedView && blockHash == e.sealReservedHash && e.unwritten.qc == nil {
		return ""
	}
	// The view is reserved for a block that can be proposed: onBlockReady proposes
	// none for the present view whose parent is not the lock's block.
	if parent, ok := e.profile1OwnParent(blockHash); ok && view == e.roundState.CurrentView() {
		if lock := e.roundState.LockedQC().BlockHash; lock != (types.Hash{}) && parent != lock {
			return "parent_not_locked"
		}
	}
	if e.voteJournal != nil && e.isMember() {
		st := e.snapshotState()
		st.SealReservedView, st.SealReservedHash = view, blockHash
		if err := e.writeRecord(st); err != nil {
			log.Error("hotstuff: not releasing a sealed block, could not journal its view reservation",
				"view", view, "block", blockHash.Hex()[:12], "err", err)
			return "seal_reservation_failed"
		}
	}
	e.sealReservedView, e.sealReservedHash = view, blockHash
	e.logOwnSignature("seal", view, blockHash)
	return ""
}

// RestoreSealReservation reinstates the journalled seal reservation after a
// restart. Never lowers it. Must only be called before the engine starts
// processing events.
func (e *ConsensusEngine) RestoreSealReservation(view ViewNumber, blockHash types.Hash) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if view > e.sealReservedView {
		e.sealReservedView, e.sealReservedHash = view, blockHash
	}
	if view > e.restoredReservedView {
		e.restoredReservedView, e.restoredReservedHash = view, blockHash
	}
}

// noteProductionRefused logs and counts one refused production step for view
// (stage: trigger, speculative, seal or push).
func noteProductionRefused(view ViewNumber, reason, stage string) {
	metricProductionRefused(reason, stage).Inc()
	log.Warn("hotstuff: not producing a block for a view this member may not vote in (profile 1)",
		"view", view, "reason", reason, "stage", stage)
}
