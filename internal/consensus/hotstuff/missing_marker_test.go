// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A chain without a marker gets one at the start: the higher one of the last commit of the
// record and the block the member joined at. On two chains neither is taken.
func TestMissingMarkerIsWritten(t *testing.T) {
	for _, tc := range []struct {
		name   string
		joined int // height of the block joined at, 0: none
		last   func(m *ffMember) QuorumCertificate
		want   int // height of the marker, 0: none
		beside bool
	}{
		{name: "the last commit", last: func(m *ffMember) QuorumCertificate { return m.commits[4] }, want: 4},
		{name: "above the block joined at", joined: 2, last: func(m *ffMember) QuorumCertificate { return m.commits[4] }, want: 4},
		{name: "below the block joined at", joined: 4, last: func(m *ffMember) QuorumCertificate { return m.commits[2] }, want: 4},
		{name: "without its header", joined: 3, last: func(m *ffMember) QuorumCertificate { return m.commits[6] }, want: 3},
		{name: "no commit", joined: 3, last: func(*ffMember) QuorumCertificate { return GenesisQC() }, want: 3},
		{name: "on another chain", joined: 3, last: func(m *ffMember) QuorumCertificate { return m.kQC }, beside: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFFMember(t, false, 19)
			m.store(m.k)
			m.store(m.chain[4]) // the applied head again
			m.update(func(tx kv.RwTx) error {
				if tc.joined != 0 {
					next := m.chain[tc.joined+1]
					rawdb.WriteHeader(tx, next)
					if err := rawdb.WriteSnapshotPivot(tx, uint64(tc.joined), next.Hash()); err != nil {
						return err
					}
				}
				if err := tx.Delete(modules.HeadBlockKey, []byte("HotStuffCommittedHead")); err != nil {
					return err
				}
				return SaveConsensusState(tx, &ConsensusState{View: 40, LockedQC: m.commits[4], LastCommittedQC: tc.last(m), HighestTimeoutView: 1})
			})
			m.start()
			defer m.stop(false)
			var marker, want types.Hash
			m.update(func(tx kv.RwTx) error { marker = rawdb.ReadHotStuffCommittedHead(tx); return nil })
			if tc.want != 0 {
				want = m.chain[tc.want].Hash()
			}
			if marker != want {
				t.Fatalf("the marker is %x, want %x", marker, want)
			}
			if tc.beside {
				m.update(func(tx kv.RwTx) error { rawdb.WriteHeader(tx, m.chain[5]); return nil })
				if v := chVerdict(m.e, m.chain[5].Hash()); v != headWait || !waitsForCommit(t, m.e) {
					t.Fatalf("on two chains: %v, want wait", v)
				}
			}
		})
	}
}
