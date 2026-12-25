// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The mark that a replay leaves beside the consensus record it writes. A replay
// makes blocks and the CommitQC of its head with the keys of the validators,
// but it knows nothing of what these keys signed elsewhere. The mark says that
// the record is a replay's and names its head, so a start can tell it from the
// record of a member.

package hotstuff

import (
	"encoding/binary"
	"fmt"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// replayHeadKey holds, in the HotStuffState table of chaindata, the number of
// the replayed head (u64 LE) and its CommitQC, which names the hash.
var replayHeadKey = []byte("replay_head")

// ReplayHead is the head that a replay left in this database.
type ReplayHead struct {
	Number uint64
	QC     QuorumCertificate
}

// Unused reports whether st is still the record that the replay wrote with the
// mark: no member has taken a floor, a later view or a signature into it.
func (h *ReplayHead) Unused(st *ConsensusState) bool {
	return st.VoteFloorPending && st.onlyReplayed() && sameCertified(&st.LockedQC, &h.QC)
}

// SaveReplayState writes the consensus record of a replay whose head is block
// number, with the mark. Only a replay calls it. A database whose record is not
// marked already, or shows more than a replay writes, may have served a member:
// it gets the record but no mark, and marked is false.
func SaveReplayState(tx kv.RwTx, number uint64, state *ConsensusState) (marked bool, err error) {
	prev, err := LoadConsensusState(tx)
	if err != nil {
		return false, err
	}
	head, err := LoadReplayHead(tx)
	if err != nil {
		return false, err
	}
	if prev == nil {
		marked = head == nil
	} else {
		marked = head != nil && prev.onlyReplayed() && sameCertified(&prev.LastCommittedQC, &head.QC)
	}
	if err := SaveConsensusState(tx, state); err != nil {
		return false, err
	}
	if !marked {
		return false, tx.Delete(modules.HotStuffState, replayHeadKey)
	}
	qc, err := encodeQC(&state.LastCommittedQC)
	if err != nil {
		return false, fmt.Errorf("encode the CommitQC of the replayed head: %w", err)
	}
	return true, tx.Put(modules.HotStuffState, replayHeadKey, append(binary.LittleEndian.AppendUint64(nil, number), qc...))
}

// LoadReplayHead returns the mark, nil when there is none. A mark that does not
// decode is an error.
func LoadReplayHead(tx kv.Tx) (*ReplayHead, error) {
	v, err := readRecoveryRecord(tx, replayHeadKey, "replay head")
	if err != nil || v == nil {
		return nil, err
	}
	if len(v) < 8 {
		return nil, fmt.Errorf("replay head record: %d bytes", len(v))
	}
	qc, err := decodeQC(v[8:])
	if err != nil {
		return nil, fmt.Errorf("replay head record: %w", err)
	}
	return &ReplayHead{Number: binary.LittleEndian.Uint64(v), QC: *qc}, nil
}

func sameCertified(a, b *QuorumCertificate) bool {
	return a.View == b.View && a.BlockHash == b.BlockHash
}

// onlyReplayed reports whether the record shows nothing but what a replay
// writes: locked on and committed at its head, in the view after it, with no
// signature of the key, no floor, no later certificate and no restore mark.
func (st *ConsensusState) onlyReplayed() bool {
	head := st.LockedQC.View
	if head == 0 || !sameCertified(&st.LockedQC, &st.LastCommittedQC) || st.View != head+1 {
		return false
	}
	if st.showsSignature() ||
		st.VoteFloor|st.LeastVoteFloor != 0 || st.VoteFloorGiven || st.VoteFloorZero ||
		st.UnverifiedLockView|st.UnverifiedCommitView|st.FailedCommitView != 0 {
		return false
	}
	return (st.EntryTC == nil || st.EntryTC.View <= head) &&
		(st.EntryJC == nil || st.EntryJC.View() <= head) &&
		(st.EntryQC == nil || st.EntryQC.View <= head) &&
		(st.UndecidedCommit == nil || st.UndecidedCommit.View <= head)
}
