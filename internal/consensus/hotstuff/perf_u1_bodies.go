// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"os"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/log"
)

// perfU1Bodies is N42_PERF_U1_BODIES=1 (perf branches only, see
// internal/perf_u1_bodies.go; the chain's constructor refuses it on Profile 1
// and chain id 94). In table U1-B a vote counts only if its member had the
// block synced before the vote left. The leader votes before its own block is
// on disk, so its commit vote is not counted and every CommitQC needs a full
// quorum of the other members. The log lines are the leg's proof.
var perfU1Bodies = os.Getenv("N42_PERF_U1_BODIES") == "1"

// addOwnCommitVote counts the leader's own commit vote, except under
// perfU1Bodies. Caller must hold e.mu.
func (e *ConsensusEngine) addOwnCommitVote(sig common.Signature) {
	if e.commitCollector != nil && !perfU1Bodies {
		_ = e.commitCollector.AddVote(e.myIndex, sig)
	}
}

func logU1VoteSynced(view ViewNumber, hash types.Hash) {
	if perfU1Bodies {
		log.Info("PERF U1: commit vote record synced", "view", view, "hash", hash.Hex(), "tUs", time.Now().UnixMicro())
	}
}

// logU1VoteLeaves is called right before the commit vote is handed to the
// network. The vote record may be older: a held vote is journalled early.
func logU1VoteLeaves(view ViewNumber, hash types.Hash) {
	if perfU1Bodies {
		log.Info("PERF U1: commit vote leaves", "view", view, "hash", hash.Hex(), "tUs", time.Now().UnixMicro())
	}
}

func logU1CommitQC(qc *QuorumCertificate) {
	if !perfU1Bodies {
		return
	}
	var signers []int
	for i, ok := range qc.Signers {
		if ok {
			signers = append(signers, i)
		}
	}
	log.Info("PERF U1: commit certificate", "view", qc.View, "hash", qc.BlockHash.Hex(), "signers", signers, "tMs", time.Now().UnixMilli())
}
