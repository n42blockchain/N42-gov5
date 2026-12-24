// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// anchored is a member at block 4 that was installed with a certificate for block 7 and the
// headers at heights, highest first.
func anchored(t *testing.T, heights []int) *ffMember {
	m := newFFMember(t, false, 19)
	m.floor = 2000 // headers of later views are stored before the first start
	m.prepare = func(s *Service) {
		s.commitAsk = commitAsk{} // no round compares meanwhile
		qc := p1CommitQC(t, m.setup, csStartIdentity, 40, m.chain[7].Hash())
		var headers []*block.Header
		for _, n := range heights {
			headers = append(headers, m.chain[n])
		}
		s.SetSnapshotCommit(&qc, headers)
	}
	return m
}

// headers stores headers without their blocks.
func (m *ffMember) headers(hs ...*block.Header) {
	m.t.Helper()
	m.update(func(tx kv.RwTx) error {
		for _, h := range hs {
			rawdb.WriteHeader(tx, h)
		}
		return nil
	})
}

func (m *ffMember) note(view ViewNumber, h types.Hash) {
	m.e.mu.Lock()
	defer m.e.mu.Unlock()
	m.e.noteCommitted(&QuorumCertificate{View: view, BlockHash: h})
}

// verdicts are those of the three places that sign for a block.
func (m *ffMember) verdicts(h types.Hash) (all [3]headVerdict) {
	m.e.mu.Lock()
	defer m.e.mu.Unlock()
	for i, site := range []string{"prepare", "commit", "propose"} {
		all[i] = m.e.committedHeadVerdict(100, h, site)
	}
	return all
}

// The certificate of the snapshot is a commit above the marker whose headers are here: no
// vote waits for it, and none is given on a branch that misses it. A verified commit on such
// a branch halts the member. A restart changes nothing.
func TestSnapshotCommitAboveTheMarker(t *testing.T) {
	allow, refuse := [3]headVerdict{}, [3]headVerdict{headRefuse, headRefuse, headRefuse}
	for _, restart := range []bool{false, true} {
		for _, at := range []int{6, 7} { // the height of the block beside its chain
			for _, view := range []ViewNumber{30, 50} { // of the commit there, before and after 40
				t.Run(fmt.Sprintf("restart=%v/beside it at %d/view %d", restart, at, view), func(t *testing.T) {
					m := anchored(t, []int{7, 6, 5})
					beside := ffHeader(t, uint64(at), m.chain[at-1].Hash(), 60, nil)
					child := ffHeader(t, uint64(at+1), beside.Hash(), 61, nil)
					m.headers(m.chain[5], m.chain[8], beside, child)
					m.start()
					defer func() { m.stop(false) }()
					if restart {
						m.stop(true)
						m.start()
					}
					for _, n := range []int{5, 7, 8} {
						if v := m.verdicts(m.chain[n].Hash()); v != allow {
							t.Fatalf("block %d of its chain: %v", n, v)
						}
					}
					for _, h := range []*block.Header{beside, child} {
						if v := m.verdicts(h.Hash()); v != refuse {
							t.Fatalf("block %d beside it: %v", h.Number, v)
						}
					}
					if m.s.SafetyHalted() {
						t.Fatal("halted for a proposal")
					}
					m.note(view, beside.Hash())
					if !m.s.SafetyHalted() || m.haltFile() == "" {
						t.Fatal("two commits on two chains: not halted")
					}
				})
			}
		}
	}
}

// With a header missing between, it is a commit with a gap below it: the votes wait and the
// header is asked for. The header ends that.
func TestSnapshotCommitWithAGap(t *testing.T) {
	m := anchored(t, []int{7, 5})
	m.headers(m.chain[5], m.chain[8])
	m.start()
	defer m.stop(false)
	wait := [3]headVerdict{headWait, headWait, headWait}
	if v := m.verdicts(m.chain[8].Hash()); v != wait {
		t.Fatalf("with a gap: %v", v)
	}
	if _, need, _ := m.e.WaitsForCommit(); !slices.Contains(need, m.chain[6].Hash()) {
		t.Fatalf("asked for %x", need)
	}
	m.e.HoldCommittedBlock(m.chain[6])
	if v := m.verdicts(m.chain[8].Hash()); v != ([3]headVerdict{}) || m.s.SafetyHalted() {
		t.Fatalf("whole: %v, halted %v", v, m.s.SafetyHalted())
	}
}

// Once the marker is above its block, it is no commit to compare with any more.
func TestSnapshotCommitPassed(t *testing.T) {
	m := anchored(t, []int{7, 6, 5})
	m.headers(m.chain[5:]...)
	m.update(func(tx kv.RwTx) error {
		for _, h := range m.chain[5:] {
			if err := rawdb.WriteCanonicalHash(tx, h.Hash(), h.Number.Uint64()); err != nil {
				return err
			}
		}
		return rawdb.WriteHotStuffCommittedHead(tx, m.chain[8].Hash())
	})
	m.start()
	defer m.stop(false)
	m.e.mu.Lock()
	above := m.e.ch.aboveMarker
	m.e.mu.Unlock()
	if above != (types.Hash{}) {
		t.Fatalf("still held: %x", above)
	}
}
