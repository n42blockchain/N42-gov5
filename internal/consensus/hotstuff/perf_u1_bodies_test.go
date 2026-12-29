// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
)

// TestPerfU1LeaderVoteIsNotCounted: of 7 members 5 make a certificate. With
// the switch on, 4 commit votes besides the leader's own are not enough, 5
// are, and the leader is not among the signers; with it off 4 are enough. In
// both forms of the leader's self vote.
func TestPerfU1LeaderVoteIsNotCounted(t *testing.T) {
	defer func(on, early bool) { perfU1Bodies, commitJournalEarly = on, early }(perfU1Bodies, commitJournalEarly)
	for _, early := range []bool{false, true} {
		for _, on := range []bool{false, true} {
			perfU1Bodies, commitJournalEarly = on, early
			setup := newTestSetup(t, 7)
			e, out := newTestEngine(t, setup, 1) // the leader of view 1
			e.SetVoteJournal(&commitJournalRecorder{})
			hash := types.Hash{0x31}
			leaderToPrepareQC(t, setup, e, out, hash)
			for _, i := range []int{3, 4} {
				require.NoError(t, e.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: ConsensusMsg{Type: MsgVote, Payload: &Vote{
					View: 1, BlockHash: hash, Voter: ValidatorIndex(i), Signature: setup.keys[i].Sign(SigningMessage(1, hash)).Marshal()}}}))
			}

			committed := func(voters ...int) *QuorumCertificate {
				sendCommitVotes(t, setup, e, hash, voters...)
				for _, o := range drainOutputs(out) {
					if o.Type == OutputBlockCommitted {
						return o.QC
					}
				}
				return nil
			}
			qc := committed(0, 2, 3, 4)
			if on {
				require.Nil(t, qc, "early=%v: certificate with the leader's vote", early)
				qc = committed(5)
			}
			require.NotNil(t, qc, "early=%v on=%v", early, on)
			require.Equal(t, !on, qc.Signers[1], "early=%v on=%v: leader among the signers", early, on)
			require.Equal(t, uint32(5), uint32(qc.SignerCount()))
		}
	}
}
