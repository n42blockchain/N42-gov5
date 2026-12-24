// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	logv3 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

const (
	memberDirsEnv    = "N42_TEST_MEMBER_DIRS"     // directories of stopped members, by filepath.ListSeparator
	memberDirsTmpEnv = "N42_TEST_MEMBER_DIRS_TMP" // where the copies go, on the same file system
)

// Directories that members of a real chain left are started on as after an upgrade: no member
// halts, the committed head and what was executed above it get a vote, and a commit whose
// header is missing is found on the chain by its hash. Only the database is copied, the
// directories themselves and their keys are never opened.
func TestStartOnMemberDirectories(t *testing.T) {
	dirs, tmp := filepath.SplitList(os.Getenv(memberDirsEnv)), os.Getenv(memberDirsTmpEnv)
	if len(dirs) == 0 || tmp == "" {
		t.Skipf("%s and %s are not set", memberDirsEnv, memberDirsTmpEnv)
	}
	modules.N42Init()
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			work, err := os.MkdirTemp(tmp, "member-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(work) })
			data := filepath.Join(work, "chaindata")
			if err := os.Mkdir(data, 0o700); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("cp", "--reflink=always", filepath.Join(dir, "chaindata", "mdbx.dat"), data).CombinedOutput(); err != nil {
				t.Fatalf("copy: %v: %s", err, out)
			}
			db, err := mdbx.NewMDBX(logv3.New()).Path(data).Label(kv.ChainDB).
				WithTableCfg(func(kv.TableCfg) kv.TableCfg { return modules.N42TableCfg }).Open(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			startOnMemberDirectory(t, db, work)
		})
	}
}

func startOnMemberDirectory(t *testing.T, db kv.RwDB, halt string) {
	var (
		genesis, marker, applied types.Hash
		markerNum, appliedNum    uint64
		cfg                      *params.ChainConfig
	)
	if err := db.View(context.Background(), func(tx kv.Tx) (err error) {
		if genesis, err = rawdb.ReadCanonicalHash(tx, 0); err != nil {
			return err
		}
		if cfg, err = rawdb.ReadChainConfig(tx, genesis); err != nil {
			return err
		}
		marker = rawdb.ReadHotStuffCommittedHead(tx)
		if n := rawdb.ReadHeaderNumber(tx, marker); n != nil {
			markerNum = *n
		}
		var h [32]byte
		appliedNum, h, _, err = rawdb.ReadQMDBApplied(tx)
		applied = h
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if cfg == nil || !cfg.IsProfile1() || markerNum == 0 {
		t.Fatalf("precondition: profile 1 %v, committed height %d", cfg != nil && cfg.IsProfile1(), markerNum)
	}
	t.Logf("committed %d, executed %d", markerNum, appliedNum)

	hs := New(cfg.HotStuff, cfg)
	set := hs.Profile1ValidatorSet()
	id := H2V4ChainIdentity{ChainID: cfg.ChainID.Uint64(), GenesisHash: genesis}
	chain := NewDBCommittedChain(context.Background(), db)
	start := func(t *testing.T) (*ConsensusEngine, *Service) {
		t.Helper()
		em := NewEpochManagerWithLength(set, feEpoch)
		em.SetFixedSet()
		// A key of its own: this member signs nothing here.
		e := NewConsensusEngineWithEpochManager(0, newTestSetup(t, 1).keys[0], em, 1000, 10000, make(chan EngineOutput, 1<<14))
		e.EnableH2V4(id)
		e.SetProfile1(set)
		e.SetCommittedChain(chain)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		hs.engine, hs.dataDir = e, halt
		s := &Service{engine: hs, db: db, ctx: ctx, cancel: cancel}
		e.SetRestoreFailureSink(s.restoreFailureSink)
		e.setForkHalt(s.haltOnFoundFork(halt))
		if err := s.cleanRecordsAtStart(nil); err != nil {
			t.Fatal(err)
		}
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		if err := s.writeMissingMarker(); err != nil {
			t.Fatal(err)
		}
		s.takeStoredCommits()
		e.compareLateCommits()
		if err := e.commitAgainstLock(); err != nil {
			t.Fatal(err)
		}
		if s.safetyHalted.Load() {
			t.Fatal("halted")
		}
		return e, s
	}

	// Twice, as the first start may write.
	for i := range 2 {
		e, _ := start(t)
		if v := chVerdict(e, marker); v != headAllow {
			t.Fatalf("start %d: the committed head gets verdict %v", i, v)
		}
		if v := chVerdict(e, applied); v != headAllow {
			t.Fatalf("start %d: the executed head %d gets verdict %v", i, appliedNum, v)
		}
	}

	// The commits named by the headers of the last blocks come late, each without the header
	// of its block. The views are the certificates', which can be above those in the headers.
	late, again := 0, 0
	for h, steps := marker, 0; steps < 200; steps++ {
		n, parent, ok := chain.HeaderInfo(h)
		if !ok || n < 2 {
			break
		}
		qc := chain.HeaderCommit(h)
		h = parent
		if qc == nil {
			continue
		}
		num, _, ok := chain.HeaderInfo(qc.BlockHash)
		if !ok || num == 0 {
			continue
		}
		if sealed, _ := chain.headerExtra(qc.BlockHash); qc.View > sealed {
			again++
		}
		key := modules.HeaderKey(num, qc.BlockHash)
		var saved []byte
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			v, err := tx.GetOne(modules.Headers, key)
			if err != nil {
				return err
			}
			saved = append(saved, v...)
			return tx.Delete(modules.Headers, key)
		}); err != nil {
			t.Fatal(err)
		}
		e, s := start(t)
		e.mu.Lock()
		err := e.checkCommitQCLocked(qc)
		if err == nil {
			e.noteSource(qc)
		}
		e.mu.Unlock()
		if err != nil {
			t.Fatalf("the certificate for block %d: %v", num, err)
		}
		e.compareLateCommits()
		if v := chVerdict(e, applied); v != headAllow || s.safetyHalted.Load() {
			t.Fatalf("the header at %d is missing: verdict %v, halted %v", num, v, s.safetyHalted.Load())
		}
		if _, waits := e.ch.waiting.index[qc.BlockHash]; waits {
			t.Fatalf("the commit at %d was not met on the chain", num)
		}
		if err := db.Update(context.Background(), func(tx kv.RwTx) error { return tx.Put(modules.Headers, key, saved) }); err != nil {
			t.Fatal(err)
		}
		late++
	}
	t.Logf("%d late commits, %d of them of a later view than their header", late, again)
	if late == 0 {
		t.Fatal("no header names a commit")
	}
}
