package main

import (
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/internal/offlineguard/guardtest"
)

func TestRefuseProfile1(t *testing.T) {
	p1 := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, p1, 1, false)
	old := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, old, 0, true)
	if err := refuseProfile1(p1, "ethexec unwind"); err == nil {
		t.Fatal("Profile-1 datadir not refused")
	}
	if err := refuseProfile1(old, "ethexec unwind"); err != nil {
		t.Fatalf("non-Profile-1 datadir refused: %v", err)
	}
	if err := refuseProfile1(filepath.Join(t.TempDir(), "none"), "ethexec unwind"); err != nil {
		t.Fatalf("fresh datadir refused: %v", err)
	}
}
