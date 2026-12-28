package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// A certificate counts votes for one block only. In both rounds quorum-1 votes
// for block A and one valid vote for block B in the same view make none; the
// missing vote for A then makes it.
func TestCertificateCountsVotesForOneBlock(t *testing.T) {
	setup := newTestSetup(t, 4) // quorum 3
	leader, outputCh := newTestEngine(t, setup, 1)
	a, b := types.Hash{0xa}, types.Hash{0xb}
	if err := leader.ProcessEvent(ConsensusEvent{Type: EventBlockReady, Hash: a}); err != nil {
		t.Fatal(err)
	}
	drainOutputs(outputCh)

	// The leader's own vote is in, so each round needs two more for A.
	prepare := func(voter ValidatorIndex, h types.Hash) ConsensusMsg {
		return ConsensusMsg{Type: MsgVote, Payload: &Vote{View: 1, BlockHash: h, Voter: voter, Signature: setup.keys[voter].Sign(leader.voteSigningMessage(1, h)).Marshal()}}
	}
	commit := func(voter ValidatorIndex, h types.Hash) ConsensusMsg {
		return ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: 1, BlockHash: h, Voter: voter, Signature: setup.keys[voter].Sign(leader.commitSigningMessage(1, h)).Marshal()}}
	}
	for _, round := range []struct {
		name  string
		vote  func(ValidatorIndex, types.Hash) ConsensusMsg
		count func() int
		done  func(EngineOutput) bool
	}{
		{"prepare", prepare, leader.prepareVoteCollectorCount, func(o EngineOutput) bool { return o.Type == OutputBroadcast && o.Message.Type == MsgPrepareQC }},
		{"commit", commit, leader.commitVoteCollectorCount, func(o EngineOutput) bool { return o.Type == OutputBlockCommitted && o.Hash == a }},
	} {
		if n := round.count(); n != 1 {
			t.Fatalf("%s: %d votes before the first message, want the leader's own", round.name, n)
		}
		certified := func(voter ValidatorIndex, h types.Hash) bool {
			t.Helper()
			if err := leader.ProcessEvent(ConsensusEvent{Type: EventMessage, Msg: round.vote(voter, h)}); err != nil {
				t.Fatalf("%s: vote of %d: %v", round.name, voter, err)
			}
			for _, o := range drainOutputs(outputCh) {
				if round.done(o) {
					return true
				}
			}
			return false
		}
		if certified(0, a) || certified(2, b) {
			t.Fatalf("%s: a certificate from two votes for one block and one for another", round.name)
		}
		if !certified(3, a) {
			t.Fatalf("%s: no certificate from three votes for one block", round.name)
		}
	}
}
