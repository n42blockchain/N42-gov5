// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A commit of block 7 is known, and its headers down to block 6. A pulled range is compared
// with it block by block. On its chain everything goes on, also above it. On another chain
// block 5 goes on, since nothing shows its place yet, and block 6 does not. If the range is
// certified the member halts, also at each later start, with the halt file and without it.
func TestPulledBlocksBesideAKnownCommit(t *testing.T) {
	for _, tc := range []struct {
		name            string
		same, certified bool
	}{{"the commit's chain", true, true}, {"another chain", false, true}, {"another chain, not certified", false, false}} {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, own vote store %v", tc.name, separate), func(t *testing.T) {
				m := newFFMember(t, separate, 26)
				m.record(26, m.commits[4])
				m.update(func(tx kv.RwTx) error {
					rawdb.WriteHeader(tx, m.chain[7])
					rawdb.WriteHeader(tx, m.chain[6])
					return nil
				})
				m.start()
				m.decide(29, m.chain[7].Hash(), m.commits[7])
				pulled := m.chain[5:9]
				if !tc.same {
					pulled = nil
					for i, parent := uint64(5), m.chain[4].Hash(); i <= 8; i++ {
						h := ffHeader(t, i, parent, ViewNumber(30+i), nil)
						pulled, parent = append(pulled, h), h.Hash()
					}
				}
				if tc.certified {
					var hashes []types.Hash
					for _, h := range pulled {
						hashes = append(hashes, h.Hash())
					}
					// The certificate names the last block, as the header above it does.
					top := pulled[len(pulled)-1].Hash()
					qc := p1CommitQC(t, m.setup, csStartIdentity, 60, top)
					extra, err := BuildHeaderExtra(61, &qc)
					if err != nil {
						t.Fatal(err)
					}
					if r := m.s.VerifyHeaderQC(extra); r.Verdict != syncanchor.Verified {
						t.Fatalf("the certificate of the range: %v", r)
					}
					m.s.NoteCertifiedRange(hashes, top)
				}
				executed := 0
				for _, h := range pulled {
					if err := m.s.MayExecuteBlock(h); err != nil {
						want := consensus.ErrBesideCommit
						if tc.certified {
							want = consensus.ErrMemberHalted
						}
						if !errors.Is(err, want) {
							t.Fatalf("block %d: %v, want %v", h.Number.Uint64(), err, want)
						}
						break
					}
					m.store(h)
					executed++
				}
				if tc.same {
					if executed != 4 || m.s.SafetyHalted() {
						t.Fatalf("%d blocks executed, halted %v", executed, m.s.SafetyHalted())
					}
					m.stop(false)
					return
				}
				if executed != 1 || m.s.SafetyHalted() != tc.certified {
					t.Fatalf("%d blocks executed, halted %v", executed, m.s.SafetyHalted())
				}
				if !tc.certified {
					m.stop(false)
					return
				}
				if body := m.haltFile(); !strings.Contains(body, m.chain[7].Hash().Hex()) || !strings.Contains(body, "number 5 to 5") {
					t.Fatalf("halt file %q", body)
				}
				for _, h := range []*block.Header{pulled[1], m.chain[8]} { // nothing at all any more
					if err := m.s.MayExecuteBlock(h); !errors.Is(err, consensus.ErrMemberHalted) {
						t.Fatalf("after the halt: %v", err)
					}
				}
				for _, file := range []bool{true, false} {
					m.stop(false)
					if !file {
						if err := os.Remove(SafetyHaltFilePath(m.haltDir)); err != nil {
							t.Fatal(err)
						}
					}
					m.start()
					m.haltedBy(m.chain[7].Hash(), pulled[3].Hash())
					m.update(func(tx kv.RwTx) error { rawdb.WriteHeader(tx, pulled[1]); return nil })
					for _, h := range []*block.Header{pulled[0], pulled[1]} {
						if v := chVerdict(m.e, h.Hash()); v == headAllow {
							t.Fatalf("halt file %v: a vote for block %d is allowed", file, h.Number.Uint64())
						}
					}
				}
				m.stop(false)
			})
		}
	}
}

// Without a known commit above the committed head nothing is compared, and a block without
// a usable number is left to the import.
func TestPulledBlocksWithoutAKnownCommit(t *testing.T) {
	m := newFFMember(t, false, 26)
	m.record(26, m.commits[4])
	m.start()
	defer m.stop(false)
	for _, h := range []*block.Header{m.chain[5], m.chain[6], m.k, {}} {
		if err := m.s.MayExecuteBlock(h); err != nil {
			t.Fatal(err)
		}
	}
}

// A marker of zero bytes is no reason to execute nothing: the next blocks are compared with the
// commit of the record, executed and committed, and the first commit writes the marker again.
func TestPulledBlocksWithADamagedMarker(t *testing.T) {
	m := newFFMember(t, false, 26)
	m.record(26, m.commits[4])
	m.update(func(tx kv.RwTx) error { return rawdb.WriteHotStuffCommittedHead(tx, types.Hash{}) })
	m.start()
	defer m.stop(false)
	for i, h := range m.chain[5:8] {
		if err := m.s.MayExecuteBlock(h); err != nil {
			t.Fatalf("block %d: %v", h.Number.Uint64(), err)
		}
		m.store(h)
		m.s.NotifyBlockImported(h.Hash(), types.Hash{})
		m.decide(ViewNumber(27+i), h.Hash(), m.commits[5+i])
		m.wait("the marker is written", func() bool {
			num, hash, present, err := m.e.ch.chain.CommittedHead()
			return err == nil && present && num == h.Number.Uint64() && hash == h.Hash()
		})
	}
	if m.s.SafetyHalted() {
		t.Fatal("halted")
	}
}

// A marker that names no block here counts as none. A failed read refuses the block, as an
// internal error: the block is tried again and is not a bad one.
func TestPulledBlockAndTheReadOfTheMarker(t *testing.T) {
	for _, tc := range []struct {
		err     error
		refused bool
	}{
		{errMarkerUnreadable, false},
		{fmt.Errorf("%w: %x", errCommittedHeadHeaderMissing, 1), false},
		{fmt.Errorf("%w: %w", errMarkerUnreadable, errMarkerNotRead), true},
		{errors.New("no reader left"), true},
	} {
		r := newWaitingRig(t)
		r.chain.mu.Lock()
		r.chain.headErr = tc.err
		r.chain.mu.Unlock()
		err := r.a.e.takePulled(ffHeader(t, 2, wcBlock(0xA0, 1), 40, nil))
		if (err != nil) != tc.refused || tc.refused && !consensus.IsInternalError(err) {
			t.Fatalf("marker %v: %v", tc.err, err)
		}
	}
}

// The log says once what a marker without a header means, not for each block, and says nothing
// of the kind for one of zero bytes.
func TestMarkerWithoutAHeaderIsSaid(t *testing.T) {
	for _, missing := range []bool{true, false} {
		r := newWaitingRig(t)
		r.chain.mu.Lock()
		r.chain.headErr = errMarkerUnreadable
		if missing {
			r.chain.headErr = fmt.Errorf("%w: %x", errCommittedHeadHeaderMissing, 1)
		}
		r.chain.mu.Unlock()
		lines := testlog.Lines(t, "no commit is carried out until that header comes", func() {
			for i := range 3 {
				if err := r.a.e.takePulled(ffHeader(t, 2, wcBlock(0xA0, 1), ViewNumber(40+i), nil)); err != nil {
					t.Errorf("block %d: %v", i, err)
				}
			}
		})
		if want := map[bool]int{true: 1}[missing]; len(lines) != want {
			t.Fatalf("header missing %v: the log says %q", missing, lines)
		}
	}
}
