// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// followerCommitQCKey holds, in the HotStuffState table, the highest verified
// CommitQC a keyless follower committed a block by (DecideFollower). It lets
// the follower serve commit_qc/1 for its own tip: a member answers that from
// the LastCommittedQC of its consensus record, which a follower never writes.
//
// It is deliberately NOT part of the consensus "state" record. That record's
// presence is what recovery reads as the vote journal (AM43: no record is no
// journal), so a follower datadir later started with a key must still find
// none and abstain until it has a floor.
var followerCommitQCKey = []byte("follower_commit_qc")

// SaveFollowerCommitQC records qc unless a QC of the same or a higher view is
// already recorded (monotonic: an older Decide retried late never moves it
// back). A record that does not decode is overwritten: it can only be
// replaced by a verified QC, and keeping it would refuse every later save.
func SaveFollowerCommitQC(tx kv.RwTx, qc *QuorumCertificate) error {
	if qc == nil || qc.View == 0 {
		return nil
	}
	v, err := tx.GetOne(modules.HotStuffState, followerCommitQCKey)
	if err != nil {
		return err
	}
	if len(v) > 0 {
		prev, derr := decodeQC(v)
		switch {
		case derr != nil:
			log.Warn("hotstuff: follower commit QC record unreadable, overwriting it", "view", qc.View, "err", derr)
		case prev.View >= qc.View:
			return nil
		}
	}
	b, err := encodeQC(qc)
	if err != nil {
		return fmt.Errorf("encode follower commit qc: %w", err)
	}
	return tx.Put(modules.HotStuffState, followerCommitQCKey, b)
}

// LoadFollowerCommitQC returns the recorded follower CommitQC, or nil when
// there is none. A record that does not decode is an error.
func LoadFollowerCommitQC(tx kv.Getter) (*QuorumCertificate, error) {
	v, err := tx.GetOne(modules.HotStuffState, followerCommitQCKey)
	if err != nil || len(v) == 0 {
		return nil, err
	}
	qc, err := decodeQC(v)
	if err != nil {
		return nil, fmt.Errorf("follower commit qc record: %w", err)
	}
	return qc, nil
}
