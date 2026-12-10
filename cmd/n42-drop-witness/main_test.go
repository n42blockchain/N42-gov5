package main

import (
	"bytes"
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
