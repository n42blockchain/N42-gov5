// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The start of a chain from the head of a replay (profile 1). All its members
// start there together, so nobody else could make the commit that ends an
// abstention. With a floor above 0 and --consensus.first-start-head naming the
// replayed head, a member ends its abstention at the start instead, locked on
// the CommitQC of that head. By naming the hash the operator states:
//
//	a. every member of the chain starts from this head, or from a state derived
//	   from the run that starts here, or some members go on in their old
//	   directories under the conditions of docs/CHAIN94_OPERATOR_HANDOFF.md,
//	   section 2;
//	b. whatever any key signed above this head before is void: no directory
//	   that holds it is ever started again, and none of its blocks was final;
//	c. the floor is above every view in which any of the keys signed anything,
//	   in any run.
//
// The program cannot check these three. It checks that the database is the
// replay's own and that nothing in it is above the head (CheckReplayStart).

package hotstuff

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

var (
	// ErrReplayStart: --consensus.first-start-head does not fit this start.
	ErrReplayStart = errors.New("consensus.first-start-head refused")
	// ErrHaltedStart: a halted member is started with floor 0 or from a replayed head.
	ErrHaltedStart = errors.New("start refused while the safety halt file is there")
	// ErrUnmarkedReplay: the record reads like that of a replay which did not
	// say so.
	ErrUnmarkedReplay = errors.New("start refused (docs/REPLAY_V2_PROFILE1.md, \"The replay's consensus record is not a vote journal\")")
)

// NamedHead is a block as an operator names it.
type NamedHead struct {
	Number uint64
	Hash   types.Hash
}

// SetFirstStartHead sets the replayed head that this start is from
// (--consensus.first-start-head). Call before Start, only when the operator set
// the knob.
func (s *Service) SetFirstStartHead(head NamedHead) error {
	if head.Hash == (types.Hash{}) {
		return fmt.Errorf("%w: the hash is zero", ErrReplayStart)
	}
	s.firstStartHead = &head
	return nil
}

// haltedStart refuses a start that would end the abstention of a halted member without
// a commit above the floor, which flag asks for.
func (s *Service) haltedStart(flag string) error {
	return fmt.Errorf("%w: not with %s. Keep %s and the datadir as they are, start nothing else with this node's key, and report it. "+
		"Without the flag the member starts halted. The file is moved away only on the written word of the chain's owner",
		ErrHaltedStart, flag, SafetyHaltFilePath(s.engine.DataDir()))
}

// checkReplayRecord decides whether this start is from a replayed head
// (s.replayStart). It writes nothing. Start calls it before the vote store is
// opened, so a refused start changes nothing, and again on the merged record.
func (s *Service) checkReplayRecord(merged bool) error {
	s.replayStart = false
	ce := s.consensusEngine()
	if ce == nil || s.db == nil || ce.profile1SetSafe() == nil {
		if s.firstStartHead != nil {
			return fmt.Errorf("%w: only a validator of a profile-1 chain starts from a replayed head", ErrReplayStart)
		}
		return nil
	}
	return s.db.View(s.ctx, func(tx kv.Tx) error {
		st, err := LoadConsensusState(tx)
		if err != nil {
			return err
		}
		if head, err := LoadReplayHead(tx); err != nil {
			return err
		} else if head != nil && st != nil && st.VoteFloorZero {
			return fmt.Errorf("%w: the consensus record says that floor 0 started this member, and the data directory has the mark of a replay (head %d). "+
				"No program writes both; start on a new data directory with a vote floor", ErrReplayStart, head.Number)
		}
		// Before the merge the votes may be in the separate vote store only.
		if merged && st != nil && !st.VoteFloorPending && ce.isMember() && st.onlyReplayed() {
			return fmt.Errorf("%w: the consensus record is locked on and committed at view %d and shows no vote, Timeout or floor of this key. "+
				"It does not say what the key signed. If it is the output of a replay that left no mark, make the output again with a replay of this version. "+
				"If it is the record of a member that an older version started and that has only followed the chain since, start on a new data directory "+
				"with a vote floor above every view this key may have signed; the member then signs after a commit above it. %s",
				ErrUnmarkedReplay, st.LockedQC.View, workOutFloor)
		}
		if s.firstStartHead == nil {
			if st == nil && s.safetyHalted.Load() && s.operatorVoteFloor != nil && *s.operatorVoteFloor == 0 {
				return s.haltedStart("--consensus.vote-floor 0")
			}
			return nil
		}
		lost := false
		if merged {
			if lost, err = floorWithoutLock(tx, st); err != nil {
				return err
			}
		}
		if st != nil && !st.VoteFloorPending && (!merged || st.ofMember() && !lost) {
			if merged {
				floor := "none"
				if s.operatorVoteFloor != nil {
					floor = fmt.Sprint(*s.operatorVoteFloor)
				}
				log.Warn("hotstuff: --consensus.first-start-head has no effect: this member has a vote record already. Remove the flag. "+oldCopyIsLost,
					"highestSignedView", st.highestSigned(), "voteFloor", floor)
			}
			return nil
		}
		if s.operatorVoteFloor == nil || *s.operatorVoteFloor == 0 {
			return fmt.Errorf("%w: it needs --consensus.vote-floor above EVERY view in which any key of this chain signed anything, in any run", ErrReplayStart)
		}
		if s.floorEntryMode == FloorEntryDirect {
			return fmt.Errorf("%w: not together with --consensus.floor-entry direct", ErrReplayStart)
		}
		if err := CheckReplayStart(tx, *s.firstStartHead, *s.operatorVoteFloor, ce.EnterRule(), ce.checkCommitQC); err != nil {
			return err
		}
		if s.safetyHalted.Load() {
			return s.haltedStart("--consensus.first-start-head")
		}
		s.replayStart = true
		return nil
	})
}

// checkCommitQC verifies qc as a CommitQC of the set of its view.
func (e *ConsensusEngine) checkCommitQC(qc *QuorumCertificate) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	vs, exact := e.exactSetForViewLocked(qc.View)
	if !exact {
		return fmt.Errorf("the validator set of view %d is not known", qc.View)
	}
	return e.verifyRestoreCommittedQCLocked(qc, vs)
}

// CheckReplayStart reports why a member cannot start from the replayed head
// named with floor: the database must be the output of a replay with that head,
// unused, with nothing above the head. verify checks a CommitQC.
func CheckReplayStart(tx kv.Tx, named NamedHead, floor ViewNumber, rule EnterRule, verify func(*QuorumCertificate) error) error {
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrReplayStart, fmt.Sprintf(format, args...))
	}
	head, err := LoadReplayHead(tx)
	if err != nil {
		return err
	}
	st, err := LoadConsensusState(tx)
	if err != nil {
		return err
	}
	if head == nil || st == nil {
		return refuse("this data directory has no mark of a replay (docs/REPLAY_V2_PROFILE1.md, \"Live continuation\"); a replay of this version writes one, an output without it has to be made again")
	}
	view := head.QC.View
	if head.Number != named.Number || head.QC.BlockHash != named.Hash {
		return refuse("the head of the replay is block %d %x, not block %d %x", head.Number, head.QC.BlockHash, named.Number, named.Hash)
	}
	if !head.Unused(st) {
		return refuse("the record is not the replay's any more: view %d, lock %d, committed %d, floor given or collected %d; a member that has a floor or saw a later view does not start this way",
			st.View, st.LockedQC.View, st.LastCommittedQC.View, max(st.VoteFloor, st.LeastVoteFloor))
	}
	if least := rule.VAT(view); floor < least {
		return refuse("the vote floor %d is below %d, which a Timeout in the view of the head (%d) leads to", floor, least, view)
	}
	if err := checkHeadIsTop(tx, head); err != nil {
		return refuse("%v", err)
	}
	if err := verify(&head.QC); err != nil {
		return refuse("the CommitQC of the head does not verify: %v", err)
	}
	return nil
}

// checkHeadIsTop checks that the replayed head is the applied canonical head
// and that no stored block, certificate or snapshot anchor is above it.
func checkHeadIsTop(tx kv.Tx, head *ReplayHead) error {
	hash, view := head.QC.BlockHash, head.QC.View
	hdr := rawdb.ReadHeader(tx, hash, head.Number)
	if hdr == nil {
		return fmt.Errorf("block %d %x is not stored here", head.Number, hash)
	}
	if v, err := ExtractViewFromExtra(hdr.Extra); err != nil {
		return fmt.Errorf("the header of block %d names no view: %w", head.Number, err)
	} else if v != view {
		return fmt.Errorf("the header of block %d names view %d, its CommitQC view %d", head.Number, v, view)
	}
	canonical, err := rawdb.ReadCanonicalHash(tx, head.Number)
	if err != nil {
		return err
	}
	if canonical != hash || rawdb.ReadHeadHeaderHash(tx) != hash || rawdb.ReadHeadBlockHash(tx) != hash {
		return fmt.Errorf("block %d %x is not the head of the chain in this data directory", head.Number, hash)
	}
	number, applied, ok, err := rawdb.ReadQMDBApplied(tx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the data directory does not say which block its state is of")
	}
	if number != head.Number || types.Hash(applied) != hash {
		return fmt.Errorf("the state is that of block %d %x, not of the head %d", number, applied, head.Number)
	}
	c, err := tx.Cursor(modules.Headers)
	if err != nil {
		return err
	}
	defer c.Close()
	k, _, err := c.Last()
	if err != nil {
		return err
	}
	if len(k) >= 8 && binary.BigEndian.Uint64(k) > head.Number {
		return fmt.Errorf("a block %d is stored above the head %d", binary.BigEndian.Uint64(k), head.Number)
	}
	top, _, err := highestStoredHeaderView(tx)
	if err != nil {
		return err
	}
	if top > view {
		return fmt.Errorf("a block of view %d is stored, the head is of view %d", top, view)
	}
	qc, err := LoadFollowerCommitQC(tx)
	if err != nil {
		return fmt.Errorf("read the follower's CommitQC: %w", err)
	}
	if qc != nil && qc.View > view {
		return fmt.Errorf("a follower's CommitQC of view %d is stored, the head is of view %d", qc.View, view)
	}
	q, snapshot, err := ReadCP1AnchorView(tx)
	if err != nil {
		return err
	}
	if snapshot {
		return fmt.Errorf("the data directory comes from a snapshot (anchor view %d), not from a replay", q)
	}
	return nil
}

// startFromReplayHead ends the abstention at the start. The lock and its block
// are the replay's and on disk already, so the end is one write: the floor in
// force, said to have come with its lock, and the replay's mark gone. A stop before it leaves the replay's output
// as it was, a stop after it a member like any other.
func (s *Service) startFromReplayHead(ce *ConsensusEngine, state *ConsensusState, floor ViewNumber) error {
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error {
		st, err := LoadConsensusState(tx)
		if err != nil {
			return err
		}
		if st == nil || !st.VoteFloorPending || !st.onlyReplayed() {
			return fmt.Errorf("the record is not the replay's any more")
		}
		st.VoteFloor, st.VoteFloorPending, st.VoteFloorLocked = floor, false, true
		if err := writeConsensusState(tx, st); err != nil {
			return err
		}
		return tx.Delete(modules.HotStuffState, replayHeadKey)
	}); err != nil {
		return fmt.Errorf("journal the start from the replayed head: %w", err)
	}
	state.VoteFloor, state.VoteFloorPending, state.VoteFloorLocked = floor, false, true
	ce.endAbstentionAtStart(floor)
	log.Warn("hotstuff: start from the head of a replay (docs/REPLAY_V2_PROFILE1.md, \"Live continuation\"). The operator states: every member of the chain starts from this head or from a state derived from this run, or the conditions for members that go on hold (docs/CHAIN94_OPERATOR_HANDOFF.md, section 2); "+
		"whatever any key signed above it before is void, and no directory that holds it is started again; the floor is above every view in which any of the keys signed anything, in any run. "+
		"Remove --consensus.first-start-head and --consensus.vote-floor from the start command now",
		"head", state.LockedQC.BlockHash, "view", state.LockedQC.View, "floor", floor)
	return nil
}

// endAbstentionAtStart puts the floor in force for a member whose lock is
// known to be high enough. The record has both already. Must only be called
// before the engine starts processing events.
func (e *ConsensusEngine) endAbstentionAtStart(floor ViewNumber) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.voteFloor, e.floorPending, e.floorGiven, e.floorBarred = max(e.voteFloor, floor), false, false, false
	e.floorLocked = true
	e.operatorFloor = max(e.operatorFloor, floor)
}

// warnGivenFloorOnReplay: a floor alone makes the output of a replay unfit for
// a start from its head.
func (s *Service) warnGivenFloorOnReplay() {
	_ = s.db.View(s.ctx, func(tx kv.Tx) error {
		if head, err := LoadReplayHead(tx); err == nil && head != nil {
			log.Warn("hotstuff: this data directory is the output of a replay, and it is started with a vote floor alone: the member waits for the commit of a running chain. "+
				"It can't be used for --consensus.first-start-head any more", "head", head.QC.BlockHash, "number", head.Number)
		}
		return nil
	})
}
