package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/erigontech/mdbx-go/mdbx"
)

// buildEnv writes a small env with a plain table, a DupSort table with several
// duplicates per key, a table with an unusual name, an empty table and a
// BlockWitness table.
func buildEnv(t *testing.T, path string) {
	t.Helper()
	// The write transaction must begin and commit on one OS thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	env, err := mdbx.NewEnv(mdbx.Default)
	if err != nil {
		t.Fatal(err)
	}
	defer env.Close()
	_ = env.SetOption(mdbx.OptMaxDB, 64)
	if err := env.SetGeometry(-1, -1, 1<<30, 1<<20, -1, 4096); err != nil {
		t.Fatal(err)
	}
	if err := env.Open(path, mdbx.WriteMap|mdbx.SafeNoSync, 0o664); err != nil {
		t.Fatal(err)
	}
	txn, err := env.BeginTxn(nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := txn.OpenDBISimple("Plain", mdbx.Create)
	dup, err := txn.OpenDBISimple("Dup", mdbx.Create|mdbx.DupSort)
	if err != nil {
		t.Fatal(err)
	}
	odd, _ := txn.OpenDBISimple("NotInAnyCfg", mdbx.Create)
	if _, err := txn.OpenDBISimple("Empty", mdbx.Create); err != nil {
		t.Fatal(err)
	}
	wit, _ := txn.OpenDBISimple(witnessTable, mdbx.Create)
	for i := 0; i < 500; i++ {
		k := []byte(fmt.Sprintf("key%05d", i))
		must(t, txn.Put(plain, k, bytes.Repeat([]byte{byte(i)}, i%40), 0))
		must(t, txn.Put(odd, k, []byte("x"), 0))
		must(t, txn.Put(wit, k, bytes.Repeat([]byte{1}, 100), 0))
		for j := 0; j < 1+i%5; j++ { // include single-value keys
			must(t, txn.Put(dup, k, []byte(fmt.Sprintf("v%d-%d", j, i)), 0))
		}
	}
	if _, err := txn.Sequence(plain, 7); err != nil {
		t.Fatal(err)
	}
	if _, err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestDropWitnessDatadir(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	buildEnv(t, filepath.Join(src, "chaindata"))
	must(t, os.WriteFile(filepath.Join(src, "checkpoint.json"), []byte(`{"a":1}`), 0o644))
	must(t, os.MkdirAll(filepath.Join(src, "sub", "deep"), 0o755))
	must(t, os.WriteFile(filepath.Join(src, "sub", "deep", "f.bin"), []byte("bytes"), 0o600))
	must(t, os.WriteFile(filepath.Join(src, "LOCK"), nil, 0o644))

	dst := filepath.Join(root, "dst")
	var out bytes.Buffer
	if err := run(options{src: src, dst: dst, out: &out}); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "BlockWitness rows in destination: 0 (source had 500)") {
		t.Fatalf("unexpected report:\n%s", out.String())
	}
	got, err := os.ReadFile(filepath.Join(dst, "sub", "deep", "f.bin"))
	if err != nil || string(got) != "bytes" {
		t.Fatalf("nested file not copied: %v %q", err, got)
	}
	if _, err := os.Stat(filepath.Join(dst, "LOCK")); err == nil {
		t.Fatal("LOCK must not be copied")
	}
	if _, err := os.Stat(filepath.Join(dst, "checkpoint.json")); err != nil {
		t.Fatal(err)
	}
	assertMarker(t, dst)
	assertNoPath(t, dst+partialSuffix)
}

// assertMarker checks the completion marker of a finished output.
func assertMarker(t *testing.T, dst string) {
	t.Helper()
	m, err := os.ReadFile(filepath.Join(dst, markerName))
	if err != nil {
		t.Fatalf("marker missing: %v", err)
	}
	if !strings.HasSuffix(string(m), "\nVERIFY OK\n") || !strings.Contains(string(m), "BlockWitness rows in destination: 0") {
		t.Fatalf("unexpected marker:\n%s", m)
	}
}

func assertNoPath(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("%s must not exist (err=%v)", p, err)
	}
}

func setHook(t *testing.T, h func(stage string) error) {
	t.Helper()
	testHook = h
	t.Cleanup(func() { testHook = nil })
}

// TestFailureLeavesNoOutput forces a failure at every stage of the run and
// checks that neither --dst nor the work dir nor a marker is left behind.
func TestFailureLeavesNoOutput(t *testing.T) {
	for _, stage := range []string{"copied", "verified", "marked", "before-rename", "renamed"} {
		for _, mode := range []string{"datadir", "chaindata"} {
			t.Run(stage+"/"+mode, func(t *testing.T) {
				root := t.TempDir()
				src := filepath.Join(root, "src")
				if mode == "datadir" {
					buildEnv(t, filepath.Join(src, "chaindata"))
					must(t, os.WriteFile(filepath.Join(src, "network.json"), []byte("{}"), 0o644))
				} else {
					buildEnv(t, src)
				}
				dst := filepath.Join(root, "dst")
				forced := errors.New("forced failure")
				setHook(t, func(s string) error {
					if s == stage {
						return forced
					}
					return nil
				})
				var out bytes.Buffer
				if err := run(options{src: src, dst: dst, out: &out}); !errors.Is(err, forced) {
					t.Fatalf("want forced failure, got %v", err)
				}
				assertNoPath(t, dst)
				assertNoPath(t, dst+partialSuffix)
				if strings.Contains("\n"+out.String(), "\nVERIFY OK\n") {
					t.Fatalf("VERIFY OK printed on failure:\n%s", out.String())
				}
			})
		}
	}
}

// TestVerifyFailureLeavesNoOutput tampers with the work env between copy and
// verify, so the verify itself fails; an empty pre-existing --dst is kept
// as it was and gets no marker.
func TestVerifyFailureLeavesNoOutput(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "chaindata")
	buildEnv(t, src)
	dst := filepath.Join(root, "dst")
	must(t, os.Mkdir(dst, 0o755))
	setHook(t, func(s string) error {
		if s != "copied" {
			return nil
		}
		env, err := mdbx.NewEnv(mdbx.Default)
		if err != nil {
			return err
		}
		defer env.Close()
		_ = env.SetOption(mdbx.OptMaxDB, 64)
		if err := env.Open(dst+partialSuffix, 0, 0o664); err != nil {
			return err
		}
		txn, err := env.BeginTxn(nil, 0)
		if err != nil {
			return err
		}
		dbi, err := txn.OpenDBISimple("Plain", 0)
		if err == nil {
			err = txn.Put(dbi, []byte("zzz-extra"), []byte("x"), 0)
		}
		if err != nil {
			txn.Abort()
			return err
		}
		_, err = txn.Commit()
		return err
	})
	err := run(options{src: src, dst: dst, out: &bytes.Buffer{}})
	if err == nil || !strings.Contains(err.Error(), "verify: table Plain differs") {
		t.Fatalf("want verify failure on Plain, got %v", err)
	}
	ents, rerr := os.ReadDir(dst)
	if rerr != nil || len(ents) != 0 {
		t.Fatalf("pre-existing empty dst must stay empty: %v %v", rerr, ents)
	}
	assertNoPath(t, dst+partialSuffix)
}

// TestRefusesLeftoverPartial: a work dir of a killed run blocks the next run
// and is left untouched for the operator to inspect and remove.
func TestRefusesLeftoverPartial(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "chaindata")
	buildEnv(t, src)
	dst := filepath.Join(root, "dst")
	must(t, os.MkdirAll(dst+partialSuffix, 0o755))
	must(t, os.WriteFile(filepath.Join(dst+partialSuffix, "mdbx.dat"), []byte("half"), 0o644))
	err := run(options{src: src, dst: dst, out: &bytes.Buffer{}})
	if err == nil || !strings.Contains(err.Error(), "earlier unfinished run") {
		t.Fatalf("want leftover refusal, got %v", err)
	}
	assertNoPath(t, dst)
	if _, err := os.Stat(filepath.Join(dst+partialSuffix, "mdbx.dat")); err != nil {
		t.Fatalf("leftover work dir must be left as is: %v", err)
	}
}

// TestEmptyDstIsReplaced: an existing empty --dst is replaced by the output.
func TestEmptyDstIsReplaced(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "chaindata")
	buildEnv(t, src)
	dst := filepath.Join(root, "dst")
	must(t, os.Mkdir(dst, 0o755))
	if err := run(options{src: src, dst: dst, out: &bytes.Buffer{}}); err != nil {
		t.Fatal(err)
	}
	assertMarker(t, dst)
	if _, err := os.Stat(filepath.Join(dst, "mdbx.dat")); err != nil {
		t.Fatal(err)
	}
	assertNoPath(t, dst+partialSuffix)
}

func TestDropWitnessChaindataDirAndRefusals(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "chaindata")
	buildEnv(t, src)
	dst := filepath.Join(root, "out")
	if err := run(options{src: src, dst: dst, out: &bytes.Buffer{}}); err != nil {
		t.Fatal(err)
	}
	// dst now exists and is not empty
	if err := run(options{src: src, dst: dst, out: &bytes.Buffer{}}); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("want non-empty refusal, got %v", err)
	}
	if err := run(options{src: filepath.Join(root, "nope"), dst: filepath.Join(root, "o2"), out: &bytes.Buffer{}}); err == nil {
		t.Fatal("want error for missing source")
	}
}

func TestHoldersSeesOpenFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "mdbx.dat")
	fh, err := os.Create(f)
	must(t, err)
	defer fh.Close()
	if h := holders(f, false); len(h) == 0 {
		t.Fatal("holders did not report this process")
	}
	if h := holders(f, true); len(h) != 0 {
		t.Fatalf("unexpected holders: %v", h)
	}
}
