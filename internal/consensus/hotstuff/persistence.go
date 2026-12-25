// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// HotStuff durable state persistence via the kv store.
// hotstuffStateKey is the single MDBX key under which the engine
// writes its view, locked QC, highest QC and vote history blobs.
// Load and Save functions round-trip the state across restarts so
// recovery cannot equivocate after a crash mid-round.

package hotstuff

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// persistence key
var hotstuffStateKey = []byte("state")

// consensusStateMagicV2 tags the versioned ConsensusState record. It doubles as
// the version discriminator: a legacy (v1) record starts with the view as a
// little-endian uint64, so its first eight bytes can never equal this magic —
// interpreted that way the magic is ~3.6e18, a view number no chain can reach.
// LoadConsensusState therefore distinguishes the two layouts with no ambiguity
// and no migration step.
var consensusStateMagicV2 = []byte("N42HSSv2")

// consensusStateHeaderV2 is the fixed-size prefix of a v2 record:
// magic(8) + view(8) + consecutiveTimeouts(4) + lastVotedView(8) +
// lastVotedHash(32) + lastCommitVotedView(8) + lastCommitVotedHash(32).
const consensusStateHeaderV2 = 8 + 8 + 4 + 8 + 32 + 8 + 32

// sealReservationLen is the payload of a non-empty seal reservation slot:
// view(8) + hash(32).
const sealReservationLen = 8 + 32

// The flags byte after the vote floor.
const (
	voteFloorFlagPending = 1 << 0
	voteFloorFlagGiven   = 1 << 1
	voteFloorFlagZero    = 1 << 2
	voteFloorFlagBarred  = 1 << 3
	voteFloorFlagLocked  = 1 << 4
)

// ConsensusState holds the persisted consensus state for crash recovery.
//
// The LastVoted* fields are the durable record of this node's outstanding vote
// commitments. HotStuff safety requires a vote to be on disk BEFORE it is
// released to the network: without it a node that restarts inside a view can
// cast a second, conflicting vote for the same view — equivocation, which this
// node's own detector (voting.go) would slash — and can resume with a LockedQC
// that names a branch it never applied, which wedges block production
// permanently (see cmd/hotstuff-reset).
type ConsensusState struct {
	View                ViewNumber
	ConsecutiveTimeouts uint32
	LockedQC            QuorumCertificate
	LastCommittedQC     QuorumCertificate

	// LastVotedView/LastVotedHash record the Round 1 (Prepare) vote this node
	// last released. Zero view = never voted.
	LastVotedView ViewNumber
	LastVotedHash types.Hash

	// LastCommitVotedView/LastCommitVotedHash record the Round 2 (Commit) vote
	// this node last released. Zero view = never commit-voted.
	LastCommitVotedView ViewNumber
	LastCommitVotedHash types.Hash

	// HighestTimeoutView is the highest view this node sent a Timeout for
	// (E7a): no Round-1 vote and no CommitVote is cast in a view at or below
	// it. Journalled before the Timeout leaves the node, like a vote (AM35,
	// AM38 item 9). Zero = never timed out. Stored as an optional trailing
	// field of the v2 record; a record without it decodes as zero.
	HighestTimeoutView ViewNumber

	// VoteFloor is the AM43 vote floor: no vote in a view <= it, taken from
	// the operator knob (--consensus.vote-floor). VoteFloorPending marks a
	// node that started without a journal and without the knob: it abstains
	// (no vote at all), and a restart without the knob keeps abstaining
	// instead of treating the record as a full journal. Both are optional
	// trailing fields after HighestTimeoutView.
	VoteFloor        ViewNumber
	VoteFloorPending bool
	// LeastVoteFloor is a floor this member held or collected before it
	// abstained anew: a later floor is raised to it. It ends no abstention.
	// Written only while the floor is pending, as an optional trailing slot
	// after the undecided commit, u32-length-prefixed (8 bytes). Older decoders
	// ignore it.
	LeastVoteFloor ViewNumber
	// VoteFloorGiven: the operator gave LeastVoteFloor, or a lower floor that
	// was raised to it. After a restart a commit above it ends the abstention,
	// without a new collection. Bit 1 of the flags byte, written only while the
	// floor is pending. Older decoders ignore it.
	VoteFloorGiven bool
	// VoteFloorBarred: a message that names this member's key was lost unchecked, or an
	// own message above the floor was heard, after the operator gave the floor, so that floor ends no abstention any more. A floor given anew does,
	// or one from view reports. Bit 3 of the flags byte, written only while the
	// floor is pending, never beside VoteFloorGiven. Older decoders ignore it.
	VoteFloorBarred bool
	// VoteFloorZero: the operator ended an abstention with floor 0, so the
	// record is a member's although it may show no signature yet. Bit 2 of the
	// flags byte, never written while the floor is pending. Profile 1 only.
	// Older decoders ignore it.
	VoteFloorZero bool
	// VoteFloorLocked: VoteFloor came into force together with a lock that covers
	// what the key may have forgotten: by a commit above the floor, or by the start
	// from a replayed head. Bit 4 of the flags byte, written only beside a floor in
	// force. Older decoders ignore it, and a record that they write is without it.
	VoteFloorLocked bool
	// endsAbstention marks, in memory only, the one write that ends an
	// abstention (tryEndAbstentionLocked): the merge then takes the floor
	// although the abstaining record is in a later view. The member signed
	// nothing on the way there.
	endsAbstention bool
	// ownHeard is written beside the record, under a key of its own
	// (own_heard.go). LoadConsensusState does not read it.
	ownHeard *ownHeard
	// chaindataFirst, in memory only: with a separate vote store the write goes to
	// chaindata as well, before that store.
	chaindataFirst bool

	// EntryTC and EntryJC are the V14-1 durability records (JC amendment,
	// AM38 item 9): the highest TC this node holds ("entered by TC") and the
	// highest join certificate it formed ("entered by JC"). The record that
	// enters view w is written with the view entry, before anything signed
	// in w (the JC also before the Timeout(w) record), so a restart still
	// holds a QC, TC or JC with enter(cert) >= w. Optional trailing fields after
	// the vote floor, each u32-length-prefixed (length 0: none). Profile 1
	// only.
	EntryTC *TimeoutCertificate
	EntryJC *JoinCertificate
	// EntryQC is the highest verified QC this node entered a view by, or was
	// given while it abstained (noteCertWhileAbstaining)
	// ("entered by QC": a QC view jump, a view-report QC), written
	// unclamped. The lock above is clamped to a durably held block on
	// profile 1 (AM35, persistableLock), so it may sit below the QC the
	// view was entered by; EntryQC keeps enter(cert) >= w for such views.
	// It counts for enter() and V14-1 reports. A PrepareQC here is never restored
	// as the lock; a CommitQC above LastCommittedQC is an undecided commit and
	// is (restoreUndecidedCommit). Third optional field of the entry section, after
	// entry_jc.
	EntryQC *QuorumCertificate
	// UndecidedCommit is a verified CommitQC above LastCommittedQC whose block
	// is not known to be on this node's chain (undecided_commit.go). EntryQC
	// holds it too until a higher QC takes that slot. A record whose
	// LastCommittedQC reaches its view drops it, unless the vote rule still holds
	// it (undecidedSlot). Optional trailing slot after
	// the restore marks, u32-length-prefixed. Older decoders ignore it.
	UndecidedCommit *QuorumCertificate
	// others are the engine's blocks of the other chain once a fork was found, and seen
	// what they were when this state was taken, in memory only: see offOtherChain.
	others *atomic.Pointer[[]types.Hash]
	seen   *[]types.Hash
	// kept is the engine's list of commits written beside the record, no part of it
	// (kept_commits.go).
	kept *atomic.Pointer[[]QuorumCertificate]
	// forkKept is the engine's: the list may let go of the other chain.
	forkKept *atomic.Bool

	// SealReservedView/SealReservedHash reserve, on profile 1, the view of
	// the last block this leader sealed and released (pushed or written,
	// so peers can see it), and its hash. The leader's block for a view is
	// its Round-1 commitment there, and the push runs before the proposal
	// (where LastVoted* is written), so a crash between the two would
	// otherwise leave no record and a restart could seal a second block for
	// the view. Journalled at the push gate, before the block leaves the
	// node; a restart refuses any other block for the view. Optional
	// trailing slot after entry_qc, u32-length-prefixed like the entry
	// certificates: length 0 (none) or 40, view(8) + hash(32).
	SealReservedView ViewNumber
	SealReservedHash types.Hash

	// UnverifiedLock* and UnverifiedCommit* are the AM50 "unverified at
	// restore" marks: the LockedQC (and the LastCommittedQC, AM50 7a) this
	// record holds could not be CHECKED at a restart (its validator set was
	// not known exactly, AM50-1c (i)). A mark counts only while it names the
	// QC of this same record (view and block hash); a higher QC replaces it.
	// It is kept in the record of the QC it names, so a second restart does
	// not forget it and trust the QC unverified (design lesson 2). Optional
	// trailing slot after the seal reservation, u32-length-prefixed: length
	// 0 (none) or n*41 bytes of kind(1) + view(8) + hash(32), kind 1 = the
	// lock, 2 = the committed QC. Older decoders ignore it.
	UnverifiedLockView   ViewNumber
	UnverifiedLockHash   types.Hash
	UnverifiedCommitView ViewNumber
	UnverifiedCommitHash types.Hash
	// FailedCommit* (kind 3) names a LastCommittedQC of this record that was
	// CHECKED against its exact set and FAILED (AM48 1.5b: the
	// start goes on without it). The QC stays in the record (the merge never lowers it)
	// but is never installed in the round state again, at any restart and
	// whatever the view (review F3). Not an AM50 "unverified" mark: the
	// profile-1 mark guard does not count it.
	FailedCommitView ViewNumber
	FailedCommitHash types.Hash
	// failedCommitSig is the aggregate signature of the certificate the
	// kind-3 mark condemned, carried by in-memory snapshots only (never
	// encoded; a decoded record leaves it nil). An in-memory snapshot never
	// holds the failed QC itself, so this is how its mark names the on-disk
	// certificate exactly: a valid C' for the same view and block (another
	// signature) written by a fresher snapshot is not condemned by a stale
	// one (review R3-1).
	failedCommitSig []byte

	// Captured under the engine lock for the independent vote store. These
	// fields use the existing epoch records, not the consensus-state wire codec.
	VoteEpoch *voteEpochSnapshot
}

// SaveConsensusState persists the current consensus state to the database.
// Always writes the v2 layout; LoadConsensusState still reads v1 records.
//
// The write is monotonic: it can only ever move the record FORWARD. Two
// goroutines write this key — the engine goroutine via JournalVote (always
// current, holding the engine mutex) and the service's periodic/shutdown
// persistState, which snapshots under the mutex and writes later, so its
// snapshot can be stale by the time its transaction runs. Without the merge
// below, that stale write un-says a vote already on disk, and a restart in that
// window re-votes in a view it had already committed to — the exact
// equivocation the vote journal exists to prevent.
func SaveConsensusState(tx kv.RwTx, state *ConsensusState) error {
	return saveConsensusStateChecked(tx, state, nil)
}

// committedQCCheck checks a committed QC for the record merge (review
// finding E): ok when it verifies, checked false when it cannot be checked
// (its validator set is not known exactly).
type committedQCCheck func(qc *QuorumCertificate) (ok, checked bool)

// saveConsensusStateChecked is SaveConsensusState whose merge prefers, of
// two different certificates for the same view and block, the committed QC
// that verifies under check (nil: no check, the incoming copy is kept).
func saveConsensusStateChecked(tx kv.RwTx, state *ConsensusState, check committedQCCheck) error {
	if err := state.saveKeptCommits(tx); err != nil {
		return err
	}
	if err := saveOwnHeard(tx, state.ownHeard); err != nil {
		return err
	}
	state, err := mergeMonotonic(tx, state, check)
	if err != nil {
		return err
	}
	return writeConsensusState(tx, state)
}

// offOtherChain leaves out of a write what lies on the other chain once a fork was found:
// from a state taken before that both certificate slots, whatever they hold, and from the
// record on disk the slots that name a block of it. Lock and votes stay. It is asked in the
// write transaction, so a write after the record was put right cannot bring a certificate
// back.
func (s *ConsensusState) offOtherChain(prev *ConsensusState) (state, disk *ConsensusState) {
	if s == nil || s.others == nil || s.others.Load() == nil {
		return s, prev
	}
	others := s.others.Load()
	c := *s
	if s.seen != others {
		c.UndecidedCommit, c.EntryQC = nil, nil
	}
	if prev != nil {
		p := *prev
		p.dropSlots(*others)
		prev = &p
	}
	return &c, prev
}

// dropSlots empties the slot of an undecided commit and the entry certificate if they name
// one of the blocks, and reports whether one did.
func (s *ConsensusState) dropSlots(blocks []types.Hash) (dropped bool) {
	for _, slot := range []**QuorumCertificate{&s.UndecidedCommit, &s.EntryQC} {
		if qc := *slot; qc != nil && slices.Contains(blocks, qc.BlockHash) {
			dropped, *slot = true, nil
		}
	}
	return dropped
}

// DropEntryCertificates removes the selected entry certificates (V14-1)
// from the record on disk, which the monotonic merge of SaveConsensusState
// would otherwise keep forever. Recovery calls it for a journalled entry
// certificate that does not verify (one recorded unverified by an older
// binary, or a damaged record), so it is neither restored nor written back.
// Every other field is left as it is. No record: nothing to do.
func DropEntryCertificates(tx kv.RwTx, tc, jc, qc, undecided bool) error {
	st, err := LoadConsensusState(tx)
	if err != nil || st == nil {
		return err
	}
	if tc {
		st.EntryTC = nil
	}
	if jc {
		st.EntryJC = nil
	}
	if qc {
		st.EntryQC = nil
	}
	if undecided {
		st.UndecidedCommit = nil
	}
	return writeConsensusState(tx, st)
}

// RaiseJournalledVoteFloor raises the AM43 vote floor of the record on disk
// to floor, which ends a journalled abstention, and leaves every other field
// as it is. Floor 0 ends an abstention too: the operator said that the key
// never signed. It never lowers the floor: a record already at or above floor
// that does not abstain is not written. A missing record is an error, since
// the caller recovered one.
func RaiseJournalledVoteFloor(tx kv.RwTx, floor ViewNumber) error {
	st, err := LoadConsensusState(tx)
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("raise vote floor to %d: no hotstuff state record", floor)
	}
	if floor <= st.VoteFloor && !st.VoteFloorPending {
		return nil
	}
	st.VoteFloor, st.VoteFloorPending = max(floor, st.VoteFloor), false
	return writeConsensusState(tx, st)
}

// writeConsensusState encodes state and writes it as is, without the merge.
func writeConsensusState(tx kv.RwTx, state *ConsensusState) error {
	lockedQCBytes, err := encodeQC(&state.LockedQC)
	if err != nil {
		return fmt.Errorf("encode locked_qc: %w", err)
	}
	committedQCBytes, err := encodeQC(&state.LastCommittedQC)
	if err != nil {
		return fmt.Errorf("encode committed_qc: %w", err)
	}

	// v2: header + lockedQC_len(4) + lockedQC + committedQC_len(4) + committedQC
	// + highestTimeoutView(8). Both QCs are length-prefixed (v1 length-prefixed
	// only the first and let the second run to the end of the buffer), so new
	// trailing fields append without breaking an older decoder, which ignores
	// them. highestTimeoutView (E7a) is the first such trailing field.
	// AM43 then appends voteFloor(8) + flags(1) (voteFloorFlag*), and
	// V14-1 the entry certificates: tcLen(4) + tc + jcLen(4) + jc + qcLen(4)
	// + qc. A decoder ignores whatever follows the last field it knows (a
	// reader that knows only entry_tc and entry_jc skips entry_qc).
	var tcBytes, jcBytes, qcBytes, undecidedBytes []byte
	if state.EntryTC != nil {
		if tcBytes, err = encodeTC(state.EntryTC); err != nil {
			return fmt.Errorf("encode entry_tc: %w", err)
		}
	}
	if state.EntryJC != nil {
		if jcBytes, err = EncodeJC(state.EntryJC); err != nil {
			return fmt.Errorf("encode entry_jc: %w", err)
		}
	}
	if state.EntryQC != nil {
		if qcBytes, err = encodeQC(state.EntryQC); err != nil {
			return fmt.Errorf("encode entry_qc: %w", err)
		}
	}
	if state.UndecidedCommit != nil {
		if undecidedBytes, err = encodeQC(state.UndecidedCommit); err != nil {
			return fmt.Errorf("encode undecided_commit: %w", err)
		}
	}
	// The seal reservation follows entry_qc, so a record carrying one
	// writes the entry section and the entry_qc length (possibly zero) too.
	// The AM50 marks follow the seal reservation slot (possibly empty), and
	// the undecided commit follows the marks slot (possibly empty).
	reserved := state.SealReservedView != 0
	marks := encodeRestoreMarks(state)
	writeLeast := state.VoteFloorPending && state.LeastVoteFloor > 0
	writeUndecided := undecidedBytes != nil || writeLeast
	writeMarks := marks != nil || writeUndecided
	writeSeal := reserved || writeMarks
	entrySection := tcBytes != nil || jcBytes != nil || qcBytes != nil || writeSeal
	writeQC := qcBytes != nil || writeSeal
	size := consensusStateHeaderV2 + 4 + len(lockedQCBytes) + 4 + len(committedQCBytes) + 8 + 9
	if entrySection {
		size += 4 + len(tcBytes) + 4 + len(jcBytes)
		if writeQC {
			size += 4 + len(qcBytes)
		}
		if writeSeal {
			size += 4
		}
		if reserved {
			size += sealReservationLen
		}
		if writeMarks {
			size += 4 + len(marks)
		}
		if writeUndecided {
			size += 4 + len(undecidedBytes)
		}
		if writeLeast {
			size += 4 + 8
		}
	}
	buf := make([]byte, size)

	pos := copy(buf, consensusStateMagicV2)
	binary.LittleEndian.PutUint64(buf[pos:], state.View)
	pos += 8
	binary.LittleEndian.PutUint32(buf[pos:], state.ConsecutiveTimeouts)
	pos += 4
	binary.LittleEndian.PutUint64(buf[pos:], state.LastVotedView)
	pos += 8
	pos += copy(buf[pos:], state.LastVotedHash[:])
	binary.LittleEndian.PutUint64(buf[pos:], state.LastCommitVotedView)
	pos += 8
	pos += copy(buf[pos:], state.LastCommitVotedHash[:])

	binary.LittleEndian.PutUint32(buf[pos:], uint32(len(lockedQCBytes)))
	pos += 4
	pos += copy(buf[pos:], lockedQCBytes)
	binary.LittleEndian.PutUint32(buf[pos:], uint32(len(committedQCBytes)))
	pos += 4
	pos += copy(buf[pos:], committedQCBytes)
	binary.LittleEndian.PutUint64(buf[pos:], state.HighestTimeoutView)
	pos += 8
	binary.LittleEndian.PutUint64(buf[pos:], state.VoteFloor)
	pos += 8
	if state.VoteFloorPending {
		buf[pos] = voteFloorFlagPending
		if state.VoteFloorBarred {
			buf[pos] |= voteFloorFlagBarred
		} else if state.VoteFloorGiven && writeLeast {
			buf[pos] |= voteFloorFlagGiven
		}
	} else {
		if state.VoteFloorZero {
			buf[pos] |= voteFloorFlagZero
		}
		if state.VoteFloorLocked && state.VoteFloor > 0 {
			buf[pos] |= voteFloorFlagLocked
		}
	}
	pos++
	if entrySection {
		binary.LittleEndian.PutUint32(buf[pos:], uint32(len(tcBytes)))
		pos += 4
		pos += copy(buf[pos:], tcBytes)
		binary.LittleEndian.PutUint32(buf[pos:], uint32(len(jcBytes)))
		pos += 4
		pos += copy(buf[pos:], jcBytes)
		if writeQC {
			binary.LittleEndian.PutUint32(buf[pos:], uint32(len(qcBytes)))
			pos += 4
			pos += copy(buf[pos:], qcBytes)
		}
		switch {
		case reserved:
			binary.LittleEndian.PutUint32(buf[pos:], sealReservationLen)
			pos += 4
			binary.LittleEndian.PutUint64(buf[pos:], state.SealReservedView)
			pos += 8
			pos += copy(buf[pos:], state.SealReservedHash[:])
		case writeSeal:
			binary.LittleEndian.PutUint32(buf[pos:], 0)
			pos += 4
		}
		if writeMarks {
			binary.LittleEndian.PutUint32(buf[pos:], uint32(len(marks)))
			pos += 4
			pos += copy(buf[pos:], marks)
		}
		if writeUndecided {
			binary.LittleEndian.PutUint32(buf[pos:], uint32(len(undecidedBytes)))
			pos += 4
			pos += copy(buf[pos:], undecidedBytes)
		}
		if writeLeast {
			binary.LittleEndian.PutUint32(buf[pos:], 8)
			binary.LittleEndian.PutUint64(buf[pos+4:], state.LeastVoteFloor)
		}
	}

	return tx.Put(modules.HotStuffState, hotstuffStateKey, buf)
}

// mergeMonotonic folds the record already on disk into the state about to be
// written so no field can regress. It runs inside the caller's write
// transaction, and MDBX serializes writers, so the read-modify-write is atomic
// against the other writer.
//
// The independent monotonic commitments are compared separately:
//
//   - the vote commitments (LastVoted*, LastCommitVoted*) — a released vote is
//     append-only and must never be withdrawn. Conflicting non-zero hashes at
//     the same view are rejected because accepting either would hide an SR9
//     double-vote;
//   - the round snapshot (View, ConsecutiveTimeouts, LockedQC, LastCommittedQC)
//     — the view and timeout counter follow the newer snapshot, while each QC is
//     independently kept at its highest view. A delayed same-view snapshot must
//     never overwrite a newer lock learned later in that view.
//
// Both reset tools (cmd/hotstuff-reset, cmd/qs-hsreset) DELETE the key rather
// than writing a lower state, so deliberate rollback still works.
func mergeMonotonic(tx kv.RwTx, state *ConsensusState, check committedQCCheck) (*ConsensusState, error) {
	prev, err := LoadConsensusState(tx)
	if err != nil {
		// An unreadable record must not silently become a blank slate: refusing
		// the write keeps whatever is on disk, which is the safe direction.
		return nil, fmt.Errorf("read previous hotstuff state: %w", err)
	}
	state, prev = state.offOtherChain(prev)
	if prev == nil {
		return state, nil
	}
	return mergeConsensusStatesChecked(state, prev, check)
}

func mergeConsensusStates(state, prev *ConsensusState) (*ConsensusState, error) {
	return mergeConsensusStatesChecked(state, prev, nil)
}

func mergeConsensusStatesChecked(state, prev *ConsensusState, check committedQCCheck) (*ConsensusState, error) {
	if prev == nil {
		return state, nil
	}
	if state == nil {
		return prev, nil
	}

	merged := *state
	if err := mergeVoteCommitment(
		&merged.LastVotedView, &merged.LastVotedHash,
		prev.LastVotedView, prev.LastVotedHash,
		"prepare",
	); err != nil {
		return nil, err
	}
	if err := mergeVoteCommitment(
		&merged.LastCommitVotedView, &merged.LastCommitVotedHash,
		prev.LastCommitVotedView, prev.LastCommitVotedHash,
		"commit",
	); err != nil {
		return nil, err
	}
	// A released block is never un-reserved either; two different blocks
	// reserved for one view is the equivocation the reservation prevents.
	if err := mergeVoteCommitment(
		&merged.SealReservedView, &merged.SealReservedHash,
		prev.SealReservedView, prev.SealReservedHash,
		"seal reservation",
	); err != nil {
		return nil, err
	}
	if prev.View > merged.View {
		merged.View = prev.View
		merged.ConsecutiveTimeouts = prev.ConsecutiveTimeouts
	} else if prev.View == merged.View && prev.ConsecutiveTimeouts > merged.ConsecutiveTimeouts {
		merged.ConsecutiveTimeouts = prev.ConsecutiveTimeouts
	}
	// E7a: a sent Timeout is never withdrawn either.
	if prev.HighestTimeoutView > merged.HighestTimeoutView {
		merged.HighestTimeoutView = prev.HighestTimeoutView
	}
	// AM43: the floor only rises. An established floor that covers the view of
	// the abstaining record, its least floor, and the view its certificates lead
	// to (rule 5e), ends its abstention, so a stale abstaining snapshot
	// cannot re-open it. A lower one, from an older vote store, does not: the
	// key may have signed in the views between. It is dropped then, because
	// RestoreVoteFloor takes a floor above zero as the end of the abstention; the
	// floor that ends it must cover the view and is higher anyway.
	if prev.VoteFloor > merged.VoteFloor {
		merged.VoteFloor = prev.VoteFloor
	}
	abstains := func(rec *ConsensusState) bool {
		// The rule of a chain without tenures enters no view later than the real
		// one, so a floor set under the real rule always passes. The view that a
		// TC leads to at a longer tenure is rec.View already.
		return rec.VoteFloorPending && (merged.VoteFloor == 0 ||
			merged.VoteFloor < max(rec.View, rec.LeastVoteFloor, JournalEnter(rec, EnterRule{})))
	}
	merged.VoteFloorPending = state.VoteFloorPending && prev.VoteFloorPending || abstains(state) || abstains(prev)
	if state.endsAbstention {
		merged.VoteFloorPending = false
	}
	merged.endsAbstention = false
	merged.LeastVoteFloor = max(merged.LeastVoteFloor, prev.LeastVoteFloor)
	if merged.VoteFloorPending {
		merged.VoteFloor = 0
	}
	merged.VoteFloorBarred = merged.VoteFloorPending && (state.VoteFloorBarred || prev.VoteFloorBarred)
	merged.VoteFloorGiven = merged.VoteFloorPending && !merged.VoteFloorBarred && (state.VoteFloorGiven || prev.VoteFloorGiven)
	merged.VoteFloorZero = !merged.VoteFloorPending && (state.VoteFloorZero || prev.VoteFloorZero)
	merged.VoteFloorLocked = !merged.VoteFloorPending && (state.VoteFloorLocked || prev.VoteFloorLocked)
	// V14-1: the entry certificates are never lowered either. Each kind is
	// kept at its highest view: VAT(t) is non-decreasing in t, and a JC
	// enters min(view_i). A TC's HighQC counts for its enter() too (ruling
	// 57) and can be higher in the TC of the lower view. Where it won the
	// entry, it is the EntryQC of the record (AM48 1.3). Where it was of the
	// view the member was in, it was raised in place, and the recorded view
	// covers it. A later QC of a lower enter() never displaces a TC entry.
	if prev.EntryTC != nil && (merged.EntryTC == nil || prev.EntryTC.View > merged.EntryTC.View) {
		merged.EntryTC = prev.EntryTC
	}
	if prev.EntryJC != nil && (merged.EntryJC == nil || prev.EntryJC.View() > merged.EntryJC.View()) {
		merged.EntryJC = prev.EntryJC
	}
	if prev.EntryQC != nil && (merged.EntryQC == nil || prev.EntryQC.View > merged.EntryQC.View) {
		merged.EntryQC = prev.EntryQC
	}
	if err := mergeCommittedQC(&merged.LastCommittedQC, state, prev, check); err != nil {
		return nil, err
	}
	if err := mergeLockedQC(&merged.LockedQC, &merged.LastCommittedQC, state, prev, check); err != nil {
		return nil, err
	}
	// AM50: a mark survives the merge whenever it names the QC the merged
	// record keeps, from either side. A stale write therefore never drops
	// the mark of the lock it keeps (the safe direction: at worst a verified
	// lock is checked again at the next restart); a higher QC drops it.
	merged.UnverifiedLockView, merged.UnverifiedLockHash = mergeRestoreMark(&merged.LockedQC,
		state.UnverifiedLockView, state.UnverifiedLockHash, prev.UnverifiedLockView, prev.UnverifiedLockHash)
	merged.UnverifiedCommitView, merged.UnverifiedCommitHash = mergeRestoreMark(&merged.LastCommittedQC,
		state.UnverifiedCommitView, state.UnverifiedCommitHash, prev.UnverifiedCommitView, prev.UnverifiedCommitHash)
	merged.FailedCommitView, merged.FailedCommitHash = mergeFailedCommitMark(&merged.LastCommittedQC, state, prev)
	// One stays until it is decided, or passed by a decided one. A committed QC that failed
	// its check decides nothing, and between two stores (check) nothing says that one of an
	// earlier view has a place. The engine names such a one beside its later commit as long
	// as it has none (undecidedSlot).
	passed := func(u *QuorumCertificate) bool {
		return u.View <= merged.LastCommittedQC.View && merged.FailedCommitView == 0 && check == nil
	}
	if u := merged.UndecidedCommit; u != nil && u.View > state.LastCommittedQC.View && passed(u) {
		merged.UndecidedCommit = nil
	}
	// An older state that is written late has not decided it: its own last commit counts.
	if u := prev.UndecidedCommit; u != nil && !(passed(u) && u.View <= state.LastCommittedQC.View) && (merged.UndecidedCommit == nil || u.View > merged.UndecidedCommit.View) {
		merged.UndecidedCommit = u
	}
	return &merged, nil
}

// committedFailed reports whether rec's LastCommittedQC is the QC a kind-3
// failed mark condemned. A mark from rec itself names it by view and block.
// A mark carried by the other record names it only when it names the very
// same certificate, signature included: either the other record holds that
// certificate itself, or (an in-memory snapshot, which never installs the
// failed QC) it carries the failed certificate's signature. So a runtime
// failure of a kind-2 C puts the kind-3 mark onto the on-disk C (review
// R3-4), while a valid QC for the same block is never condemned with it
// (review N2), not even by a stale snapshot written after the fresh one
// that already replaced the failed QC (review R3-1). Matching by view and
// block alone, when the other record holds a lower QC, would condemn that
// valid C' again.
func committedFailed(rec, other *ConsensusState) bool {
	qc := &rec.LastCommittedQC
	if qc.View == 0 {
		return false
	}
	if restoreMarkNames(rec.FailedCommitView, rec.FailedCommitHash, qc) {
		return true
	}
	if !restoreMarkNames(other.FailedCommitView, other.FailedCommitHash, qc) {
		return false
	}
	if sameQC(&other.LastCommittedQC, qc) {
		return true
	}
	return len(other.failedCommitSig) != 0 && bytes.Equal(other.failedCommitSig, qc.AggregateSignature)
}

// mergeCommittedQC is mergeQCMonotonic for the last committed QC, except
// that a committed QC that FAILED its check is no floor (review N1): a QC
// from the other record at the same or a higher view replaces it instead of
// conflicting with it, so a valid commit for that view never makes every
// state write fail. dst starts as state's QC. A failed QC never replaces one
// that is not failed; unverified (kind 2) QCs keep the monotonic rule.
//
// Review finding E: two different certificates for the same view and block
// (a damaged copy in one store) keep the incoming one, unless check says the
// incoming copy fails and the other verifies. If both verify, or either
// cannot be checked, the incoming copy is kept as before.
func mergeCommittedQC(dst *QuorumCertificate, state, prev *ConsensusState, check committedQCCheck) error {
	stateQC, prevQC := &state.LastCommittedQC, &prev.LastCommittedQC
	stateFailed, prevFailed := committedFailed(state, prev), committedFailed(prev, state)
	switch {
	case prevFailed && !stateFailed && stateQC.View >= prevQC.View:
		warnFailedCommitReplaced(prevQC, stateQC)
		return nil // state's QC replaces the failed one
	case stateFailed && !prevFailed && prevQC.View >= stateQC.View:
		warnFailedCommitReplaced(stateQC, prevQC)
		*dst = *prevQC
		return nil
	}
	if check != nil && stateQC.View != 0 && stateQC.View == prevQC.View &&
		stateQC.BlockHash == prevQC.BlockHash && !sameQC(stateQC, prevQC) && preferPrevCommittedQC(stateQC, prevQC, check) {
		log.Warn("hotstuff: record merge kept the stored committed QC: the incoming copy for the same view and block fails its check",
			"view", prevQC.View, "block", prevQC.BlockHash)
		*dst = *prevQC
		return nil
	}
	return mergeQCMonotonic(dst, *prevQC, "last committed")
}

// preferPrevCommittedQC reports whether the incoming copy was checked and
// fails while the stored copy verifies.
func preferPrevCommittedQC(stateQC, prevQC *QuorumCertificate, check committedQCCheck) bool {
	if ok, checked := check(stateQC); !checked || ok {
		return false
	}
	ok, checked := check(prevQC)
	return checked && ok
}

// warnFailedCommitReplaced logs (WARN + counter) a failed committed QC
// replaced by a different certificate at the SAME view (review R3-2). On a
// running node this is the expected one-off when a valid commit QC for the
// failed view arrives (review N1/N2). Merging the independent vote store
// into chaindata at start (openVoteStore), it means the two stores held
// different C for one view, one side marked failed: the unmarked side wins
// and the start goes on. Refusing the start there is deliberately not done:
// the kind-3 side was checked against its exact set and failed, so it is
// no evidence of a commit, and refusing would only turn a corrupted record
// into a node that never starts. The winner is not trusted blindly either:
// a C above the restored view goes through the restart plan's check, like
// any on-disk C, and so does a C at or below it whose set is known exactly
// (review finding C).
func warnFailedCommitReplaced(failed, kept *QuorumCertificate) {
	if failed.View != kept.View || sameQC(failed, kept) {
		return
	}
	metricFailedCommitReplaced.Inc()
	log.Warn("hotstuff: committed QC marked failed replaced by another certificate at the same view",
		"view", failed.View, "failedBlock", failed.BlockHash, "keptView", kept.View, "keptBlock", kept.BlockHash)
}

// sameQC reports whether a and b are the same certificate (view, block and
// aggregate signature). The Signers bitmap is deliberately not compared
// (review R3-3): the aggregate signature verifies only against the
// aggregate key of the signers that produced it, so two certificates with
// the same view, block and aggregate signature are the same certificate,
// and one of them can differ only by a corrupted bitmap. That corner is
// treated conservatively: a C that failed only because of its bitmap and a
// C' with the same signature count as one certificate, so the kind-3 mark
// stays on C'. The cost is liveness and serving (C' is not installed or
// served until a higher commit QC arrives), never safety.
func sameQC(a, b *QuorumCertificate) bool {
	return a.View == b.View && a.BlockHash == b.BlockHash && bytes.Equal(a.AggregateSignature, b.AggregateSignature)
}

// mergeFailedCommitMark keeps a kind-3 mark only while the merged record
// still holds the very certificate it condemned; any replacement -- a valid
// QC for the same view, even for the same block (review N2) -- retires it.
func mergeFailedCommitMark(merged *QuorumCertificate, state, prev *ConsensusState) (ViewNumber, types.Hash) {
	stillFailed := committedFailed(state, prev) && sameQC(merged, &state.LastCommittedQC) ||
		committedFailed(prev, state) && sameQC(merged, &prev.LastCommittedQC)
	if !stillFailed {
		return 0, types.Hash{}
	}
	return mergeRestoreMark(merged, state.FailedCommitView, state.FailedCommitHash, prev.FailedCommitView, prev.FailedCommitHash)
}

// CommittedQCMarked reports whether the record's LastCommittedQC carries an
// AM50 unverified mark (7a) or the failed mark (review F3): such a QC is not
// held, so no server may offer it (commit_qc/1, review F4).
func (st *ConsensusState) CommittedQCMarked() bool {
	return restoreMarkNames(st.UnverifiedCommitView, st.UnverifiedCommitHash, &st.LastCommittedQC) ||
		restoreMarkNames(st.FailedCommitView, st.FailedCommitHash, &st.LastCommittedQC)
}

// mergeRestoreMark returns the AM50 mark (a or b) that names qc, or none.
func mergeRestoreMark(qc *QuorumCertificate, aView ViewNumber, aHash types.Hash, bView ViewNumber, bHash types.Hash) (ViewNumber, types.Hash) {
	switch {
	case restoreMarkNames(aView, aHash, qc):
		return aView, aHash
	case restoreMarkNames(bView, bHash, qc):
		return bView, bHash
	}
	return 0, types.Hash{}
}

// restoreMarkNames reports whether the mark (view, hash) names qc.
func restoreMarkNames(view ViewNumber, hash types.Hash, qc *QuorumCertificate) bool {
	return view != 0 && qc != nil && qc.View == view && qc.BlockHash == hash
}

const (
	restoreMarkKindLock   = 1
	restoreMarkKindCommit = 2
	restoreMarkKindFailed = 3
	restoreMarkLen        = 1 + 8 + 32
)

// encodeRestoreMarks encodes the AM50 marks that name a QC of state, or
// nil when there is none. A mark that names no QC of the record is not
// written.
func encodeRestoreMarks(state *ConsensusState) []byte {
	var out []byte
	put := func(kind byte, view ViewNumber, hash types.Hash) {
		var e [restoreMarkLen]byte
		e[0] = kind
		binary.LittleEndian.PutUint64(e[1:], view)
		copy(e[9:], hash[:])
		out = append(out, e[:]...)
	}
	if restoreMarkNames(state.UnverifiedLockView, state.UnverifiedLockHash, &state.LockedQC) {
		put(restoreMarkKindLock, state.UnverifiedLockView, state.UnverifiedLockHash)
	}
	if restoreMarkNames(state.UnverifiedCommitView, state.UnverifiedCommitHash, &state.LastCommittedQC) {
		put(restoreMarkKindCommit, state.UnverifiedCommitView, state.UnverifiedCommitHash)
	}
	if restoreMarkNames(state.FailedCommitView, state.FailedCommitHash, &state.LastCommittedQC) {
		put(restoreMarkKindFailed, state.FailedCommitView, state.FailedCommitHash)
	}
	return out
}

// decodeRestoreMarks reads the AM50 marks slot into st. Each kind at most
// once, a non-zero view; anything else is corruption.
func decodeRestoreMarks(st *ConsensusState, b []byte) error {
	if len(b)%restoreMarkLen != 0 || len(b) > 3*restoreMarkLen {
		return fmt.Errorf("hotstuff state corrupted: restore_marks of %d bytes", len(b))
	}
	for ; len(b) > 0; b = b[restoreMarkLen:] {
		view := binary.LittleEndian.Uint64(b[1:])
		var hash types.Hash
		copy(hash[:], b[9:restoreMarkLen])
		switch {
		case view == 0:
			return fmt.Errorf("hotstuff state corrupted: restore mark at view 0")
		case b[0] == restoreMarkKindLock && st.UnverifiedLockView == 0:
			st.UnverifiedLockView, st.UnverifiedLockHash = view, hash
		case b[0] == restoreMarkKindCommit && st.UnverifiedCommitView == 0:
			st.UnverifiedCommitView, st.UnverifiedCommitHash = view, hash
		case b[0] == restoreMarkKindFailed && st.FailedCommitView == 0:
			st.FailedCommitView, st.FailedCommitHash = view, hash
		default:
			return fmt.Errorf("hotstuff state corrupted: restore mark kind %d", b[0])
		}
	}
	return nil
}

func mergeVoteCommitment(dstView *ViewNumber, dstHash *types.Hash, prevView ViewNumber, prevHash types.Hash, round string) error {
	if prevView > *dstView {
		*dstView = prevView
		*dstHash = prevHash
		return nil
	}
	if prevView != *dstView || prevView == 0 {
		return nil
	}
	if *dstHash == (types.Hash{}) {
		*dstHash = prevHash
		return nil
	}
	if prevHash != (types.Hash{}) && prevHash != *dstHash {
		return fmt.Errorf("conflicting durable %s votes at view %d: %x != %x", round, prevView, prevHash, *dstHash)
	}
	return nil
}

// mergeLockedQC is mergeQCMonotonic for the lock, except that two locks for
// the same view naming different blocks resolve to the one that is the
// merged record's committed QC, when check verifies that QC (never without
// a check, nor for a QC marked failed or one not checkable). A restart
// replaces such a lock by the verified committed QC (C+E follow-up ruling
// (b), planRestartLocked) and journals it in the vote store and chaindata in
// two transactions; without this rule a crash between them would leave two
// stores whose merge fails at every later start. Any other conflict is
// still refused. dst starts as state's lock; committed is the merged QC.
func mergeLockedQC(dst, committed *QuorumCertificate, state, prev *ConsensusState, check committedQCCheck) error {
	other := &prev.LockedQC
	if check != nil && other.View != 0 && other.View == dst.View && other.View == committed.View &&
		dst.BlockHash != (types.Hash{}) && other.BlockHash != (types.Hash{}) && other.BlockHash != dst.BlockHash &&
		!committedFailed(state, prev) && !committedFailed(prev, state) && committedVerifies(committed, check) {
		switch {
		case sameQC(dst, committed):
			warnLockConflictResolved(other, dst)
			return nil
		case sameQC(other, committed):
			warnLockConflictResolved(dst, other)
			*dst = *other
			return nil
		}
	}
	return mergeQCMonotonic(dst, *other, "locked")
}

// committedVerifies reports whether check verified qc.
func committedVerifies(qc *QuorumCertificate, check committedQCCheck) bool {
	ok, checked := check(qc)
	return checked && ok
}

// warnLockConflictResolved logs a same-view lock conflict the record merge
// resolved to the committed QC (mergeLockedQC).
func warnLockConflictResolved(dropped, kept *QuorumCertificate) {
	log.Warn("hotstuff: record merge kept the lock that is the committed QC; the other lock at the same view names another block",
		"view", kept.View, "keptBlock", kept.BlockHash, "droppedBlock", dropped.BlockHash)
}

func mergeQCMonotonic(dst *QuorumCertificate, prev QuorumCertificate, name string) error {
	if prev.View > dst.View {
		*dst = prev
		return nil
	}
	if prev.View != dst.View || prev.View == 0 {
		return nil
	}
	if dst.BlockHash == (types.Hash{}) {
		*dst = prev
		return nil
	}
	if prev.BlockHash != (types.Hash{}) && prev.BlockHash != dst.BlockHash {
		return fmt.Errorf("conflicting %s QCs at view %d: %x != %x", name, prev.View, prev.BlockHash, dst.BlockHash)
	}
	return nil
}

// LoadConsensusState loads the persisted consensus state from the database.
// Returns nil if no state exists. Records written by a pre-v2 binary decode
// with the vote fields left zero ("never voted"), which is the conservative
// reading: the node treats every view as un-voted and re-derives its position
// from the network.
func LoadConsensusState(tx kv.Tx) (*ConsensusState, error) {
	val, err := readRecoveryRecord(tx, hotstuffStateKey, "hotstuff state")
	if err != nil {
		return nil, fmt.Errorf("read hotstuff state: %w", err)
	}
	if val == nil {
		return nil, nil // no persisted state
	}
	if len(val) >= len(consensusStateMagicV2) && bytes.Equal(val[:len(consensusStateMagicV2)], consensusStateMagicV2) {
		return decodeConsensusStateV2(val)
	}
	return decodeConsensusStateV1(val)
}

// A short or empty stored record is corruption, not a fresh node. Some KV
// implementations return nil for both an empty value and a missing key, so
// check presence before deciding that recovery has nothing to restore.
func readRecoveryRecord(tx kv.Tx, key []byte, name string) ([]byte, error) {
	val, err := tx.GetOne(modules.HotStuffState, key)
	if err != nil || len(val) >= 16 {
		return val, err
	}
	present, err := tx.Has(modules.HotStuffState, key)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	return nil, fmt.Errorf("%s record truncated: %d bytes", name, len(val))
}

func decodeConsensusStateV2(val []byte) (*ConsensusState, error) {
	if len(val) < consensusStateHeaderV2+8 {
		return nil, fmt.Errorf("hotstuff state corrupted: v2 record too short (%d bytes)", len(val))
	}
	st := &ConsensusState{}
	pos := len(consensusStateMagicV2)
	st.View = binary.LittleEndian.Uint64(val[pos:])
	pos += 8
	st.ConsecutiveTimeouts = binary.LittleEndian.Uint32(val[pos:])
	pos += 4
	st.LastVotedView = binary.LittleEndian.Uint64(val[pos:])
	pos += 8
	copy(st.LastVotedHash[:], val[pos:pos+32])
	pos += 32
	st.LastCommitVotedView = binary.LittleEndian.Uint64(val[pos:])
	pos += 8
	copy(st.LastCommitVotedHash[:], val[pos:pos+32])
	pos += 32

	lockedQCBytes, next, err := readLenPrefixed(val, pos, "locked_qc")
	if err != nil {
		return nil, err
	}
	lockedQC, err := decodeQC(lockedQCBytes)
	if err != nil {
		return nil, fmt.Errorf("decode locked_qc: %w", err)
	}
	committedQCBytes, next, err := readLenPrefixed(val, next, "committed_qc")
	if err != nil {
		return nil, err
	}
	// Optional trailing field (E7a); absent in records written before it.
	switch rest := len(val) - next; {
	case rest >= 8:
		st.HighestTimeoutView = binary.LittleEndian.Uint64(val[next:])
		next += 8
	case rest != 0:
		return nil, fmt.Errorf("hotstuff state corrupted: truncated highest_timeout_view (%d bytes)", rest)
	}
	// Optional trailing fields (AM43): voteFloor(8) + flags(1).
	switch rest := len(val) - next; {
	case rest >= 9:
		st.VoteFloor = binary.LittleEndian.Uint64(val[next:])
		st.VoteFloorPending = val[next+8]&voteFloorFlagPending != 0
		st.VoteFloorGiven = st.VoteFloorPending && val[next+8]&voteFloorFlagGiven != 0
		st.VoteFloorBarred = st.VoteFloorPending && val[next+8]&voteFloorFlagBarred != 0
		st.VoteFloorZero = !st.VoteFloorPending && val[next+8]&voteFloorFlagZero != 0
		st.VoteFloorLocked = !st.VoteFloorPending && st.VoteFloor > 0 && val[next+8]&voteFloorFlagLocked != 0
		next += 9
	case rest != 0:
		return nil, fmt.Errorf("hotstuff state corrupted: truncated vote_floor (%d bytes)", rest)
	}
	// Optional trailing fields (V14-1): entry TC, entry JC, entry QC.
	if len(val) > next {
		tcBytes, after, err := readLenPrefixed(val, next, "entry_tc")
		if err != nil {
			return nil, err
		}
		jcBytes, end, err := readLenPrefixed(val, after, "entry_jc")
		if err != nil {
			return nil, err
		}
		// entry_qc is absent in records written before it. Bytes after it
		// are a later version's trailing fields: ignored, as every earlier
		// decoder ignores the fields appended after it (the pin ignores this
		// whole section), so a rollback still loads the record.
		if end < len(val) {
			qcBytes, afterQC, err := readLenPrefixed(val, end, "entry_qc")
			if err != nil {
				return nil, err
			}
			if len(qcBytes) > 0 {
				if st.EntryQC, err = decodeQC(qcBytes); err != nil {
					return nil, fmt.Errorf("decode entry_qc: %w", err)
				}
			}
			// Optional seal reservation slot, after entry_qc; bytes after
			// it are a later version's fields, ignored as above.
			if afterQC < len(val) {
				res, afterSeal, err := readLenPrefixed(val, afterQC, "seal_reservation")
				if err != nil {
					return nil, err
				}
				switch len(res) {
				case 0:
				case sealReservationLen:
					st.SealReservedView = binary.LittleEndian.Uint64(res)
					copy(st.SealReservedHash[:], res[8:])
				default:
					return nil, fmt.Errorf("hotstuff state corrupted: seal_reservation of %d bytes", len(res))
				}
				// Optional AM50 marks, after the seal reservation; bytes
				// after them are a later version's fields, ignored as above.
				if afterSeal < len(val) {
					marks, afterMarks, err := readLenPrefixed(val, afterSeal, "restore_marks")
					if err != nil {
						return nil, err
					}
					if err := decodeRestoreMarks(st, marks); err != nil {
						return nil, err
					}
					if afterMarks < len(val) {
						b, afterUndecided, err := readLenPrefixed(val, afterMarks, "undecided_commit")
						if err != nil {
							return nil, err
						}
						if len(b) > 0 {
							if st.UndecidedCommit, err = decodeQC(b); err != nil {
								return nil, fmt.Errorf("decode undecided_commit: %w", err)
							}
						}
						if afterUndecided < len(val) {
							least, _, err := readLenPrefixed(val, afterUndecided, "least_vote_floor")
							if err != nil {
								return nil, err
							}
							switch len(least) {
							case 0:
							case 8:
								st.LeastVoteFloor = binary.LittleEndian.Uint64(least)
							default:
								return nil, fmt.Errorf("hotstuff state corrupted: least_vote_floor of %d bytes", len(least))
							}
						}
					}
				}
			}
		}
		if len(tcBytes) > 0 {
			if st.EntryTC, err = decodeTC(tcBytes); err != nil {
				return nil, fmt.Errorf("decode entry_tc: %w", err)
			}
		}
		if len(jcBytes) > 0 {
			if st.EntryJC, err = decodeJCLayout(jcBytes); err != nil {
				return nil, fmt.Errorf("decode entry_jc: %w", err)
			}
		}
	}
	committedQC, err := decodeQC(committedQCBytes)
	if err != nil {
		return nil, fmt.Errorf("decode committed_qc: %w", err)
	}
	st.LockedQC = *lockedQC
	st.LastCommittedQC = *committedQC
	st.VoteFloorGiven = st.VoteFloorGiven && !st.VoteFloorBarred && st.LeastVoteFloor > 0 // no floor was given then
	return st, nil
}

// decodeConsensusStateV1 reads the original layout:
// view(8) + consecutiveTimeouts(4) + lockedQC_len(4) + lockedQC + committedQC.
func decodeConsensusStateV1(val []byte) (*ConsensusState, error) {
	view := binary.LittleEndian.Uint64(val[0:8])
	consecutiveTimeouts := binary.LittleEndian.Uint32(val[8:12])
	lockedQCLen := binary.LittleEndian.Uint32(val[12:16])

	if uint64(len(val)) < 16+uint64(lockedQCLen) {
		return nil, fmt.Errorf("hotstuff state corrupted: buffer too short for locked_qc")
	}

	lockedQC, err := decodeQC(val[16 : 16+lockedQCLen])
	if err != nil {
		return nil, fmt.Errorf("decode locked_qc: %w", err)
	}

	committedQCData := val[16+lockedQCLen:]
	committedQC, err := decodeQC(committedQCData)
	if err != nil {
		return nil, fmt.Errorf("decode committed_qc: %w", err)
	}

	return &ConsensusState{
		View:                view,
		ConsecutiveTimeouts: consecutiveTimeouts,
		LockedQC:            *lockedQC,
		LastCommittedQC:     *committedQC,
		// Vote fields intentionally zero: a v1 record carries no vote history.
	}, nil
}

// readLenPrefixed reads a uint32 length prefix at pos and returns the payload
// plus the offset just past it.
func readLenPrefixed(val []byte, pos int, field string) ([]byte, int, error) {
	if pos < 0 || len(val) < 4 || pos > len(val)-4 {
		return nil, 0, fmt.Errorf("hotstuff state corrupted: missing %s length", field)
	}
	n := uint64(binary.LittleEndian.Uint32(val[pos:]))
	pos += 4
	if n > uint64(len(val)-pos) {
		return nil, 0, fmt.Errorf("hotstuff state corrupted: buffer too short for %s", field)
	}
	return val[pos : pos+int(n)], pos + int(n), nil
}

// Staged epoch persistence key
var stagedEpochKey = []byte("staged_epoch")

// SaveStagedEpoch persists the staged validator set so it survives crashes
// between commit and epoch boundary (Rust: staged_epoch_info).
func SaveStagedEpoch(tx kv.RwTx, epoch uint64, validators []ValidatorInfo, f uint32) error {
	// Format: epoch(8) + f(4) + count(4) + [addr(20) + pkLen(4) + pk(48)]...
	count := len(validators)
	size := 8 + 4 + 4
	for _, v := range validators {
		pkBytes := v.PublicKey.Marshal()
		size += 20 + 4 + len(pkBytes)
	}

	buf := make([]byte, size)
	binary.LittleEndian.PutUint64(buf[0:8], epoch)
	binary.LittleEndian.PutUint32(buf[8:12], f)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(count))

	offset := 16
	for _, v := range validators {
		copy(buf[offset:offset+20], v.Address[:])
		offset += 20
		pkBytes := v.PublicKey.Marshal()
		binary.LittleEndian.PutUint32(buf[offset:offset+4], uint32(len(pkBytes)))
		offset += 4
		copy(buf[offset:offset+len(pkBytes)], pkBytes)
		offset += len(pkBytes)
	}

	return tx.Put(modules.HotStuffState, stagedEpochKey, buf[:offset])
}

// LoadStagedEpoch loads a previously staged epoch. Returns nil if none exists.
func LoadStagedEpoch(tx kv.Tx) (epoch uint64, validators []ValidatorInfo, f uint32, err error) {
	val, err := readRecoveryRecord(tx, stagedEpochKey, "staged epoch")
	if err != nil {
		return 0, nil, 0, fmt.Errorf("read staged epoch: %w", err)
	}
	if val == nil {
		return 0, nil, 0, nil // no staged epoch
	}

	epoch = binary.LittleEndian.Uint64(val[0:8])
	f = binary.LittleEndian.Uint32(val[8:12])
	count := binary.LittleEndian.Uint32(val[12:16])
	if uint64(count) > uint64(len(val)-16)/24 {
		return 0, nil, 0, fmt.Errorf("staged epoch validator count exceeds record length")
	}
	validators = make([]ValidatorInfo, 0, count)

	offset := 16
	for i := uint32(0); i < count; i++ {
		if offset+24 > len(val) {
			return 0, nil, 0, fmt.Errorf("staged epoch data truncated at validator %d", i)
		}
		var addr types.Address
		copy(addr[:], val[offset:offset+20])
		offset += 20
		pkLen := binary.LittleEndian.Uint32(val[offset : offset+4])
		offset += 4
		if uint64(pkLen) > uint64(len(val)-offset) {
			return 0, nil, 0, fmt.Errorf("staged epoch data truncated at validator %d pubkey", i)
		}
		pk, pErr := bls.PublicKeyFromBytes(val[offset : offset+int(pkLen)])
		if pErr != nil {
			return 0, nil, 0, fmt.Errorf("validator %d BLS key: %w", i, pErr)
		}
		offset += int(pkLen)
		validators = append(validators, ValidatorInfo{Address: addr, PublicKey: pk})
	}

	return epoch, validators, f, nil
}

// ClearStagedEpoch removes persisted staged epoch data after advance.
func ClearStagedEpoch(tx kv.RwTx) error {
	return tx.Delete(modules.HotStuffState, stagedEpochKey)
}

// ActivatePersistedEpoch atomically promotes an epoch record and consumes its
// staged record. Keeping both writes in one transaction prevents crash recovery
// from observing a half-transition.
func ActivatePersistedEpoch(tx kv.RwTx, epoch uint64, validators []ValidatorInfo, f uint32) error {
	return activatePersistedEpochRecord(tx, epoch, validators, f, true)
}

// activatePersistedEpochRecord is ActivatePersistedEpoch with the AM50
// activation tag stated by the caller (see SaveActiveEpochRecord).
func activatePersistedEpochRecord(tx kv.RwTx, epoch uint64, validators []ValidatorInfo, f uint32, activation bool) error {
	if len(validators) == 0 {
		return fmt.Errorf("refuse to activate empty validator set for epoch %d", epoch)
	}
	if err := SaveActiveEpochRecord(tx, epoch, validators, f, activation); err != nil {
		return err
	}
	return ClearStagedEpoch(tx)
}

// activeEpochKey stores the ACTIVE (applied) validator set, so a node that
// restarts after a reconfiguration restores the reconfigured set instead of
// reverting to the genesis set. LoadStagedEpoch's format is reused verbatim.
var activeEpochKey = []byte("active_epoch")

// SaveActiveEpoch persists the current active validator set + epoch. Called on
// every epoch transition (activation), so the on-disk record always reflects the
// live set. Reuses the staged-epoch wire format (same bytes, different key).
func SaveActiveEpoch(tx kv.RwTx, epoch uint64, validators []ValidatorInfo, f uint32) error {
	return SaveActiveEpochRecord(tx, epoch, validators, f, true)
}

// activeEpochActivationTag follows the validators of an active record whose
// epoch is the epoch the set was ACTIVATED in (AM50-1c (i)): only such a
// record may make its set exact for that epoch at restore. A record without
// it -- written before AM50, by an older binary, or carrying a forward-carried
// epoch -- restores the set but never as exact. Older decoders ignore
// trailing bytes, so the tag is backward compatible; an older binary that
// rewrites the record drops it, which is the safe direction.
var activeEpochActivationTag = []byte("am50-activation-epoch")

// SaveActiveEpochRecord is SaveActiveEpoch with the activation tag written
// only when activation is true.
func SaveActiveEpochRecord(tx kv.RwTx, epoch uint64, validators []ValidatorInfo, f uint32, activation bool) error {
	count := len(validators)
	size := 16 + len(activeEpochActivationTag)
	for _, v := range validators {
		size += 20 + 4 + len(v.PublicKey.Marshal())
	}
	buf := make([]byte, size)
	binary.LittleEndian.PutUint64(buf[0:8], epoch)
	binary.LittleEndian.PutUint32(buf[8:12], f)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(count))
	offset := 16
	for _, v := range validators {
		copy(buf[offset:offset+20], v.Address[:])
		offset += 20
		pkBytes := v.PublicKey.Marshal()
		binary.LittleEndian.PutUint32(buf[offset:offset+4], uint32(len(pkBytes)))
		offset += 4
		copy(buf[offset:offset+len(pkBytes)], pkBytes)
		offset += len(pkBytes)
	}
	if activation {
		offset += copy(buf[offset:], activeEpochActivationTag)
	}
	return tx.Put(modules.HotStuffState, activeEpochKey, buf[:offset])
}

// LoadActiveEpochRecord is LoadActiveEpoch plus whether the record carries
// the activation tag (its epoch is the set's activation epoch).
func LoadActiveEpochRecord(tx kv.Tx) (epoch uint64, validators []ValidatorInfo, f uint32, activation, ok bool, err error) {
	epoch, validators, f, ok, err = LoadActiveEpoch(tx)
	if err != nil || !ok {
		return epoch, validators, f, false, ok, err
	}
	val, err := readRecoveryRecord(tx, activeEpochKey, "active epoch")
	if err != nil {
		return 0, nil, 0, false, false, err
	}
	return epoch, validators, f, bytes.HasSuffix(val, activeEpochActivationTag) && activeEpochRecordLen(val) == len(val)-len(activeEpochActivationTag), true, nil
}

// activeEpochRecordLen is the length of the record's validator part (the
// bytes LoadActiveEpoch reads); val decoded without error.
func activeEpochRecordLen(val []byte) int {
	count := binary.LittleEndian.Uint32(val[12:16])
	offset := 16
	for i := uint32(0); i < count; i++ {
		offset += 20
		offset += 4 + int(binary.LittleEndian.Uint32(val[offset:offset+4]))
	}
	return offset
}

// LoadActiveEpoch loads the persisted active validator set. Returns ok=false when
// none has been recorded (no reconfiguration has ever applied on this node).
func LoadActiveEpoch(tx kv.Tx) (epoch uint64, validators []ValidatorInfo, f uint32, ok bool, err error) {
	val, gErr := readRecoveryRecord(tx, activeEpochKey, "active epoch")
	if gErr != nil {
		return 0, nil, 0, false, fmt.Errorf("read active epoch: %w", gErr)
	}
	if val == nil {
		return 0, nil, 0, false, nil
	}
	epoch = binary.LittleEndian.Uint64(val[0:8])
	f = binary.LittleEndian.Uint32(val[8:12])
	count := binary.LittleEndian.Uint32(val[12:16])
	if uint64(count) > uint64(len(val)-16)/24 {
		return 0, nil, 0, false, fmt.Errorf("active epoch validator count exceeds record length")
	}
	validators = make([]ValidatorInfo, 0, count)
	offset := 16
	for i := uint32(0); i < count; i++ {
		if offset+24 > len(val) {
			return 0, nil, 0, false, fmt.Errorf("active epoch data truncated at validator %d", i)
		}
		var addr types.Address
		copy(addr[:], val[offset:offset+20])
		offset += 20
		pkLen := binary.LittleEndian.Uint32(val[offset : offset+4])
		offset += 4
		if uint64(pkLen) > uint64(len(val)-offset) {
			return 0, nil, 0, false, fmt.Errorf("active epoch data truncated at validator %d pubkey", i)
		}
		pk, pErr := bls.PublicKeyFromBytes(val[offset : offset+int(pkLen)])
		if pErr != nil {
			return 0, nil, 0, false, fmt.Errorf("validator %d BLS key: %w", i, pErr)
		}
		offset += int(pkLen)
		validators = append(validators, ValidatorInfo{Address: addr, PublicKey: pk})
	}
	return epoch, validators, f, true, nil
}

// --- Vote persistence for crash recovery ---

var pendingVotesKey = []byte("pending_votes")

// PendingVotesState captures in-flight vote state for crash recovery.
type PendingVotesState struct {
	View         ViewNumber
	BlockHash    types.Hash
	PrepareVotes map[ValidatorIndex][]byte // validator → raw BLS sig bytes
	CommitVotes  map[ValidatorIndex][]byte
}

// SavePendingVotes persists pending votes to the database.
// Format: view(8) + blockHash(32) + prepareCount(4) + [idx(4)+sigLen(4)+sig(var)]... + commitCount(4) + ...
func SavePendingVotes(tx kv.RwTx, pv *PendingVotesState) error {
	if pv == nil {
		return tx.Delete(modules.HotStuffState, pendingVotesKey)
	}
	size := 8 + 32 + 4 + 4
	for _, sig := range pv.PrepareVotes {
		size += 4 + 4 + len(sig)
	}
	for _, sig := range pv.CommitVotes {
		size += 4 + 4 + len(sig)
	}
	buf := make([]byte, size)
	pos := 0
	binary.LittleEndian.PutUint64(buf[pos:], uint64(pv.View))
	pos += 8
	copy(buf[pos:], pv.BlockHash[:])
	pos += 32
	binary.LittleEndian.PutUint32(buf[pos:], uint32(len(pv.PrepareVotes)))
	pos += 4
	for idx, sig := range pv.PrepareVotes {
		binary.LittleEndian.PutUint32(buf[pos:], uint32(idx))
		pos += 4
		binary.LittleEndian.PutUint32(buf[pos:], uint32(len(sig)))
		pos += 4
		copy(buf[pos:], sig)
		pos += len(sig)
	}
	binary.LittleEndian.PutUint32(buf[pos:], uint32(len(pv.CommitVotes)))
	pos += 4
	for idx, sig := range pv.CommitVotes {
		binary.LittleEndian.PutUint32(buf[pos:], uint32(idx))
		pos += 4
		binary.LittleEndian.PutUint32(buf[pos:], uint32(len(sig)))
		pos += 4
		copy(buf[pos:], sig)
		pos += len(sig)
	}
	return tx.Put(modules.HotStuffState, pendingVotesKey, buf[:pos])
}

// LoadPendingVotes loads persisted pending votes.
func LoadPendingVotes(tx kv.Tx) (*PendingVotesState, error) {
	data, err := readRecoveryRecord(tx, pendingVotesKey, "pending votes")
	if err != nil || data == nil {
		return nil, err
	}
	if len(data) < 48 {
		return nil, fmt.Errorf("pending votes record truncated: %d bytes", len(data))
	}
	pv := &PendingVotesState{View: binary.LittleEndian.Uint64(data), BlockHash: types.BytesToHash(data[8:40])}
	pos := 40
	readVotes := func() (map[ValidatorIndex][]byte, error) {
		if len(data)-pos < 4 {
			return nil, fmt.Errorf("pending votes missing count")
		}
		count := uint64(binary.LittleEndian.Uint32(data[pos:]))
		pos += 4
		if count > uint64(len(data)-pos)/8 {
			return nil, fmt.Errorf("pending votes impossible count")
		}
		m := make(map[ValidatorIndex][]byte, int(count))
		for i := uint64(0); i < count; i++ {
			if len(data)-pos < 8 {
				return nil, fmt.Errorf("pending votes truncated entry")
			}
			idx := ValidatorIndex(binary.LittleEndian.Uint32(data[pos:]))
			pos += 4
			size := uint64(binary.LittleEndian.Uint32(data[pos:]))
			pos += 4
			if size == 0 || size > uint64(len(data)-pos) {
				return nil, fmt.Errorf("pending votes invalid signature length")
			}
			if _, ok := m[idx]; ok {
				return nil, fmt.Errorf("pending votes duplicate validator %d", idx)
			}
			m[idx] = append([]byte(nil), data[pos:pos+int(size)]...)
			pos += int(size)
		}
		return m, nil
	}
	if pv.PrepareVotes, err = readVotes(); err != nil {
		return nil, err
	}
	if pv.CommitVotes, err = readVotes(); err != nil {
		return nil, err
	}
	if pos != len(data) {
		return nil, fmt.Errorf("pending votes trailing bytes")
	}
	return pv, nil
}

// ClearPendingVotes removes persisted pending votes after commit.
func ClearPendingVotes(tx kv.RwTx) error {
	return tx.Delete(modules.HotStuffState, pendingVotesKey)
}

// SaveEquivocationEvidence persists equivocation evidence for future slashing.
// The key is equivocation/<view>/<validator>/<kind> (see equivocationKey), so
// vote, commit-vote and proposal evidence for one (view, validator) are kept
// side by side instead of overwriting each other.
// An empty kind is stored as equivocationUnknownKind, never on the legacy key.
func SaveEquivocationEvidence(tx kv.RwTx, view ViewNumber, validator ValidatorIndex, kind string, prevHash, newHash types.Hash) error {
	if kind == "" {
		kind = equivocationUnknownKind
	}
	if strings.Contains(kind, "/") {
		return fmt.Errorf("equivocation evidence kind %q contains '/'", kind)
	}
	key := equivocationKey(view, validator, kind)
	// Value: prevHash(32) + newHash(32) = 64 bytes
	val := make([]byte, 64)
	copy(val[0:32], prevHash[:])
	copy(val[32:64], newHash[:])
	return tx.Put(modules.HotStuffState, key, val)
}
