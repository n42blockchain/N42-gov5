package main

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/internal/offlineguard"
	"github.com/n42blockchain/N42/internal/offlineguard/guardtest"
)

// The vote record of a Profile-1 validator is not deleted; other chains keep
// the tool as it was.
func TestResetRefusesProfile1Validator(t *testing.T) {
	p1 := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, p1, 1, true)
	if err := resetOne(p1); !errors.Is(err, offlineguard.ErrRefused) {
		t.Fatalf("Profile-1 validator: %v, want refused", err)
	}
	if info, err := offlineguard.Inspect(p1); err != nil || !info.HasConsensusJournal {
		t.Fatalf("record after the refusal: %+v, %v", info, err)
	}
	old := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, old, 0, true)
	if err := resetOne(old); err != nil {
		t.Fatal(err)
	}
	if info, err := offlineguard.Inspect(old); err != nil || info.HasConsensusJournal {
		t.Fatalf("record after the reset: %+v, %v", info, err)
	}
}
