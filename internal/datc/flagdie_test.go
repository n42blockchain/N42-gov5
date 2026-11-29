// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Flag-validation die() paths for several run* entry points. Each worker is
// invoked with args missing a required flag; the subprocess pattern lets the
// test assert the exit code and stderr message without os.Exit tearing down
// the real test binary.

package datc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFlagDieHelper(t *testing.T) {
	which := os.Getenv("DATC_HELPER")
	switch which {
	case "reframe-noout":
		runReframe(nil)
	case "setstart-noforce":
		runSetStart([]string{"-out", os.Getenv("DATC_TEST_DIR")})
	case "benchplan-nojson":
		runBenchPlan([]string{"-out", os.Getenv("DATC_TEST_DIR"), "-contracts", "x"})
	default:
		t.Skip("run via the matching TestXxxExits")
	}
}

// assertNoTmpLeak snapshots os.TempDir()/<prefix>* now and fails the test at
// cleanup if a new entry appeared (a dying child must not leave dirs behind).
func assertNoTmpLeak(t *testing.T, prefix string) {
	t.Helper()
	before := map[string]bool{}
	old, _ := filepath.Glob(filepath.Join(os.TempDir(), prefix+"*"))
	for _, p := range old {
		before[p] = true
	}
	t.Cleanup(func() {
		now, _ := filepath.Glob(filepath.Join(os.TempDir(), prefix+"*"))
		for _, p := range now {
			// Registered first, so this runs after the test's own TempDir removal.
			if !before[p] {
				t.Errorf("leaked temp entry %s", p)
			}
		}
	})
}

func TestRunReframeMissingOutExits(t *testing.T) {
	code, out := runHelperSubprocess(t, "^TestFlagDieHelper$", "DATC_HELPER=reframe-noout")
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (output: %s)", code, out)
	}
	if !contains(out, "--out required") {
		t.Fatalf("expected --out required message, got %q", out)
	}
}

func TestRunSetStartMissingForceExits(t *testing.T) {
	code, out := runHelperSubprocess(t, "^TestFlagDieHelper$", "DATC_HELPER=setstart-noforce", "DATC_TEST_DIR="+t.TempDir())
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (output: %s)", code, out)
	}
	if !contains(out, "--out and --force required") {
		t.Fatalf("expected --out and --force required message, got %q", out)
	}
}

func TestRunBenchPlanMissingJSONExits(t *testing.T) {
	code, out := runHelperSubprocess(t, "^TestFlagDieHelper$", "DATC_HELPER=benchplan-nojson", "DATC_TEST_DIR="+t.TempDir())
	if code != 1 {
		t.Fatalf("expected exit 1, got %d (output: %s)", code, out)
	}
	if !contains(out, "--out, --contracts and --json required") {
		t.Fatalf("expected the combined required-flags message, got %q", out)
	}
}
