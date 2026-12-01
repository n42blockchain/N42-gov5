package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// goldenNoFlagsSHA256 is the hash of the genesis the tool wrote before the
// prelude flags existed (default test validators, no source, no prelude),
// re-pinned when the tool started writing the AM39 configDigest into
// extraData (v1.3 standard genesis).
const goldenNoFlagsSHA256 = "81afbd7b62d03c4656bc1664f2608b65bb58a4ecf9078321171dac78b461b10b"

func TestMain(m *testing.M) {
	if os.Getenv("REPLAY_P1_GENESIS_AS_MAIN") == "1" {
		os.Args = append([]string{"replay-p1-genesis"}, os.Args[1:]...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestGenesisByteIdenticalWithoutPreludeFlags runs the tool without the
// prelude flags and compares the output with the pre-flag golden hash.
func TestGenesisByteIdenticalWithoutPreludeFlags(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "g.json")
	cmd := exec.Command(os.Args[0], "--std", "../../internal/testdata/profile1/standard_genesis.json", "--out", out, "--keys", filepath.Join(dir, "k.json"))
	cmd.Env = append(os.Environ(), "REPLAY_P1_GENESIS_AS_MAIN=1")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != goldenNoFlagsSHA256 {
		t.Errorf("genesis changed without prelude flags: sha256 %s", got)
	}
}
