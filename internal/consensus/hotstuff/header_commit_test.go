// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The CommitQC in the header of an imported block reaches the vote rule of a member that
// waits for none, also where it commits nothing: its block is not here, or a canonical row
// at its height is empty or names it although the marker's headers do not.
func TestCommitInAnImportedHeaderIsOffered(t *testing.T) {
	defer func(d time.Duration) { commitAskInterval = d }(commitAskInterval)
	commitAskInterval = 100 * time.Millisecond
	carry := func(m *ffMember, qc QuorumCertificate) {
		extra, err := BuildHeaderExtra(qc.View+1, &qc)
		if err != nil {
			t.Fatal(err)
		}
		m.s.maybeCommitFromHeaderQC(extra)
	}
	held := func(m *ffMember) (above types.Hash, waiting int, known ViewNumber) {
		m.e.mu.Lock()
		defer m.e.mu.Unlock()
		return m.e.ch.aboveMarker, len(m.e.ch.waiting.list), m.e.ch.src.known.view
	}
	started := func(t *testing.T, before func(m *ffMember)) *ffMember {
		m := newFFMember(t, true, 26)
		m.record(26, m.commits[4])
		before(m)
		m.start()
		t.Cleanup(func() { m.stop(true) })
		m.wait("the commit of the record is placed", func() bool { above, waiting, _ := held(m); return above == (types.Hash{}) && waiting == 0 })
		return m
	}
	t.Run("its block is not here", func(t *testing.T) {
		m := started(t, func(*ffMember) {})
		carry(m, m.kQC)
		m.wait("the header is asked for", func() bool { return m.asked(m.k.Hash()) })
		if m.haltFile() != "" {
			t.Fatal("halted without the header")
		}
		m.s.NotifyCommittedHeader(m.k)
		m.wait("the halt", func() bool { return m.haltFile() != "" })
	})
	for _, row := range []string{"names it", "is empty"} {
		t.Run("the row "+row, func(t *testing.T) {
			m := started(t, func(m *ffMember) {
				m.store(m.k)
				m.update(func(tx kv.RwTx) error {
					if row == "is empty" {
						return rawdb.TruncateCanonicalHash(tx, 3, false)
					}
					return rawdb.WriteCanonicalHash(tx, m.k.Hash(), 3)
				})
			})
			carry(m, m.kQC)
			m.wait("the halt", func() bool { return m.haltFile() != "" })
		})
	}
	t.Run("placed commits are passed over", func(t *testing.T) {
		m := started(t, func(*ffMember) {})
		above, waiting, known := held(m)
		for i := 1; i <= 4; i++ {
			before := m.net.count()
			carry(m, m.commits[i])
			if a, w, k := held(m); a != above || w != waiting || k != known || m.net.count() != before {
				t.Fatalf("commit %d: above %x, %d wait, known view %d", i, a, w, k)
			}
		}
	})
	t.Run("a later view of a placed commit is news", func(t *testing.T) {
		m := started(t, func(*ffMember) {})
		views := func() commitViews {
			m.e.mu.Lock()
			defer m.e.mu.Unlock()
			return m.e.ownViews(m.commits[4].BlockHash)
		}
		before := views()
		for _, view := range []ViewNumber{before.high, before.high + 5} {
			carry(m, p1CommitQC(t, m.setup, csStartIdentity, view, m.commits[4].BlockHash))
			if got := views(); got != (commitViews{before.low, view}) {
				t.Fatalf("views %v after a certificate of view %d", got, view)
			}
		}
		time.Sleep(3 * commitAskInterval)
		if above, waiting, _ := held(m); above != (types.Hash{}) || waiting != 0 || m.haltFile() != "" {
			t.Fatalf("the marker's own block is held: above %x, %d wait", above, waiting)
		}
	})
	t.Run("no commit", func(t *testing.T) {
		m := started(t, func(*ffMember) {})
		above, waiting, known := held(m)
		bad := m.kQC.Clone()
		bad.View++
		for i, qc := range []QuorumCertificate{p1VoteQC(t, m.setup, csStartIdentity, 26, m.k.Hash()), bad} {
			carry(m, qc)
			if a, w, k := held(m); a != above || w != waiting || k != known {
				t.Fatalf("certificate %d was taken", i)
			}
		}
	})
}
