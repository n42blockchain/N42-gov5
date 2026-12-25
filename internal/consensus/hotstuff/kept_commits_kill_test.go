// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	logv3 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const (
	keptKillRoot     = "N42_KEPT_KILL_ROOT"
	keptKillSeparate = "N42_KEPT_KILL_SEPARATE"
	keptKillOther    = "N42_KEPT_KILL_OTHER"
	keptKillLine     = "KEPT-KILL SIGNED "
)

// keptKillMember is a member whose databases are directories under root, so another process
// can start it again. Its chain is here from block 30 on, whose parent is not, up to the
// marker at 34, block n committed in view 370+n. k is a block at height 33 beside it.
func keptKillMember(t *testing.T, root string, separate, fill bool) *ffMember {
	db, err := mdbx.NewMDBX(logv3.New()).Path(filepath.Join(root, "chaindata")).Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	m := &ffMember{t: t, setup: deterministicVoteSetup(t), db: db, votes: filepath.Join(root, "hotstuff-votes"),
		haltDir: root, separate: separate, started: !fill}
	m.chain, m.commits = make([]*block.Header, 35), make([]QuorumCertificate, 35)
	if fill {
		csHeader(t, db, 0, types.Hash{}, 0, nil)
	}
	parent := types.Hash{29}
	var last *QuorumCertificate
	for n := uint64(30); n <= 34; n++ {
		h := ffHeader(t, n, parent, ViewNumber(370+n), last)
		m.chain[n], m.commits[n] = h, p1CommitQC(t, m.setup, csStartIdentity, ViewNumber(370+n), h.Hash())
		parent, last = h.Hash(), &m.commits[n]
		if fill {
			m.store(h)
			m.update(func(tx kv.RwTx) error {
				rawdb.WriteHeadBlockHash(tx, h.Hash())
				if err := rawdb.WriteCanonicalHash(tx, h.Hash(), n); err != nil {
					return err
				}
				return rawdb.WriteHotStuffCommittedHead(tx, h.Hash())
			})
		}
	}
	m.k = ffHeader(t, 33, m.chain[32].Hash(), 500, nil)
	if fill {
		m.update(func(tx kv.RwTx) error {
			return SaveConsensusState(tx, &ConsensusState{View: 700, LockedQC: m.commits[34], LastCommittedQC: m.commits[34], HighestTimeoutView: 1})
		})
	}
	return m
}

// TestKeptCommitsKillHelper is the process that is killed. It learns 40 commits of earlier
// views than the marker's, then k, then 40 of later ones, none with a header here. If asked,
// one more comes just before k, which then has the record's slot for an undecided commit.
// After each one the process signs a view report and says so.
func TestKeptCommitsKillHelper(t *testing.T) {
	root := os.Getenv(keptKillRoot)
	if root == "" {
		t.Skip("subprocess helper")
	}
	m := keptKillMember(t, root, os.Getenv(keptKillSeparate) == "true", true)
	m.start()
	n := 0
	learn := func(view ViewNumber, h types.Hash) {
		qc := p1CommitQC(t, m.setup, csStartIdentity, view, h)
		m.e.noteHeaderCommit(&qc)
		if _, err := m.e.BuildViewReport(types.Hash{byte(n + 1)}); err != nil {
			t.Fatal(err)
		}
		n++
		fmt.Printf("%s%d\n", keptKillLine, n)
	}
	for i := range 40 {
		learn(200+ViewNumber(i), types.Hash{0xE0, byte(i)})
	}
	if os.Getenv(keptKillOther) == "true" {
		learn(450, types.Hash{0xE2})
	}
	learn(500, m.k.Hash())
	for i := range 40 {
		learn(600+ViewNumber(i), types.Hash{0xE1, byte(i)})
	}
	time.Sleep(time.Hour) // until the kill
}

// A member learns more commits than the kept list has room for, and its process is killed by
// SIGKILL: right after the one that holds the votes was followed by a signature, after the first
// commit past the bound, when only one of an earlier view had to go, and after the last one, when
// the middle of the list has moved past it. A new start still holds that commit, and halts
// once its header shows it on another chain. That is so where the record names it, and where
// the record names another one and the list alone has it.
func TestCommitThatHoldsVotesOutlivesAKilledProcess(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		separate, other, more := i&1 != 0, i&2 != 0, i>>1 // more: the one before k
		for _, killAt := range []int{41 + more, maxKeptCommits + 1, 81 + more} {
			t.Run(fmt.Sprintf("separate=%v/the record names another=%v/killed at %d", separate, other, killAt), func(t *testing.T) {
				root := t.TempDir()
				keptKillAt(t, binary, root, separate, other, killAt)

				m := keptKillMember(t, root, separate, false)
				k := m.k.Hash()
				has := func(certs []QuorumCertificate, h types.Hash) bool {
					return slices.ContainsFunc(certs, func(qc QuorumCertificate) bool { return qc.BlockHash == h })
				}
				var stored []QuorumCertificate
				var record *ConsensusState
				read := func(tx kv.RwTx) error {
					v, err := tx.GetOne(modules.HotStuffState, keptCommitsKey)
					if err == nil {
						stored, err = decodeKeptCommits(v)
					}
					if err == nil {
						record, err = LoadConsensusState(tx)
					}
					return err
				}
				if separate {
					m.updateVotes(read)
				} else {
					m.update(read)
				}
				if len(stored) < min(killAt, maxKeptCommits) || !has(stored, k) {
					t.Fatalf("%d commits on disk, the one that holds the votes: %v", len(stored), has(stored, k))
				}
				named := record.UndecidedCommit != nil && record.UndecidedCommit.BlockHash == k
				if named == other || record.LockedQC.BlockHash == k && other {
					t.Fatalf("the record names %+v, locked on %x", record.UndecidedCommit, record.LockedQC.BlockHash)
				}

				m.start()
				defer func() { m.stop(false) }()
				m.e.mu.Lock()
				held := m.e.heldCommit(k)
				m.e.mu.Unlock()
				child := ffHeader(t, 35, m.chain[34].Hash(), 701, nil)
				if v := m.verdicts(child.Hash()); !held || m.s.SafetyHalted() || v != ([3]headVerdict{headWait, headWait, headWait}) {
					t.Fatalf("the commit is held %v, halted %v, verdicts %v", held, m.s.SafetyHalted(), v)
				}
				m.e.takeHeaderLink(m.k)
				m.wait("the halt", func() bool { _, _, _ = m.e.WaitsForCommit(); return m.s.SafetyHalted() })
				if file := m.haltFile(); !strings.Contains(file, k.Hex()) {
					t.Fatalf("file %q", file)
				}
			})
		}
	}
}

// keptKillAt starts the helper over root and kills it when it says that it signed killAt times.
func keptKillAt(t *testing.T, binary, root string, separate, other bool, killAt int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestKeptCommitsKillHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), keptKillRoot+"="+root, fmt.Sprintf("%s=%v", keptKillSeparate, separate), fmt.Sprintf("%s=%v", keptKillOther, other))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reached, said := false, []string{}
	for lines := bufio.NewScanner(out); lines.Scan(); {
		said = append(said, lines.Text())
		if lines.Text() == fmt.Sprintf("%s%d", keptKillLine, killAt) {
			reached = true
			if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = cmd.Wait()
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !reached || !ok || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("the process ended with %v, line reached %v\n%s", cmd.ProcessState, reached, strings.Join(said[max(0, len(said)-40):], "\n"))
	}
}
