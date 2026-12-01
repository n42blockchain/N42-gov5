package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRefuseProfile1ForbiddenEnv(t *testing.T) {
	if err := refuseProfile1ForbiddenEnv([]string{"PATH=/bin", "HOME=/root"}); err != nil {
		t.Fatalf("clean environment refused: %v", err)
	}
	err := refuseProfile1ForbiddenEnv([]string{"PATH=/bin", "N42_PROPOSE_BEFORE_WRITE=1"})
	if err == nil || !strings.Contains(err.Error(), "N42_PROPOSE_BEFORE_WRITE") {
		t.Fatalf("forbidden variable not refused: %v", err)
	}
}

func TestRefuseProfile1EnvAllowlist(t *testing.T) {
	if err := refuseProfile1ForbiddenEnv([]string{"N42_SYNC_ANCHOR=enforce", "N42_MDBX_SYNC=durable"}); err != nil {
		t.Fatalf("allowed variables refused: %v", err)
	}
	err := refuseProfile1ForbiddenEnv([]string{"N42_ZED=1", "N42_MDBX_SYNC=safe-nosync", "N42_A="})
	if err == nil || !strings.Contains(err.Error(), "N42_A, N42_MDBX_SYNC, N42_ZED") || !strings.Contains(err.Error(), "allows only") {
		t.Fatalf("got %v, want every offender sorted and the allowlist rule", err)
	}
}

func TestRefuseNonEmptyChaindata(t *testing.T) {
	dir := t.TempDir()
	if err := refuseNonEmptyChaindata(dir); err != nil {
		t.Fatalf("a datadir without chaindata: %v", err)
	}
	chain := filepath.Join(dir, "chaindata")
	if err := os.Mkdir(chain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := refuseNonEmptyChaindata(dir); err != nil {
		t.Fatalf("an empty chaindata: %v", err)
	}
	if err := os.WriteFile(filepath.Join(chain, "mdbx.dat"), []byte{1}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := refuseNonEmptyChaindata(dir); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("got %v, want a non-empty datadir refusal", err)
	}
}
