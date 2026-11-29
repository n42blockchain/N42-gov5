package offlineguard

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/internal/offlineguard/guardtest"
)

func TestInspect(t *testing.T) {
	cases := []struct {
		name    string
		profile uint64
		journal bool
	}{{"p1", 1, false}, {"p1j", 1, true}, {"legacy", 0, true}}
	for _, c := range cases {
		dir := filepath.Join(t.TempDir(), "chaindata")
		guardtest.MakeDatadir(t, dir, c.profile, c.journal)
		info, err := Inspect(dir)
		if err != nil {
			t.Fatal(c.name, err)
		}
		if info.IsProfile1 != (c.profile == 1) || info.HasConsensusJournal != c.journal {
			t.Fatalf("%s: %+v", c.name, info)
		}
	}
}

func TestRefuse(t *testing.T) {
	p1 := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, p1, 1, false)
	p1v := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, p1v, 1, true)
	old := filepath.Join(t.TempDir(), "chaindata")
	guardtest.MakeDatadir(t, old, 0, true)

	if err := RefuseOnProfile1(p1, "x"); !errors.Is(err, ErrRefused) {
		t.Fatalf("p1 not refused: %v", err)
	}
	if err := RefuseOnProfile1(old, "x"); err != nil {
		t.Fatal(err)
	}
	if err := RefuseOnProfile1(filepath.Join(t.TempDir(), "none"), "x"); err != nil {
		t.Fatal(err)
	}
	if err := RefuseOnProfile1Validator(p1, "x"); err != nil {
		t.Fatalf("p1 follower refused: %v", err)
	}
	if err := RefuseOnProfile1Validator(p1v, "x"); !errors.Is(err, ErrRefused) {
		t.Fatalf("p1 validator not refused: %v", err)
	}
	if err := RefuseOnProfile1Validator(old, "x"); err != nil {
		t.Fatal(err)
	}
}

func TestVoteStoreDirIsJournal(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "chaindata")
	guardtest.MakeDatadir(t, dir, 1, false)
	if err := os.Mkdir(filepath.Join(base, "hotstuff-votes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RefuseOnProfile1Validator(base, "x"); !errors.Is(err, ErrRefused) {
		t.Fatalf("vote store not detected: %v", err)
	}
}

func TestProtectedTable(t *testing.T) {
	for _, n := range []string{"HotStuffState", "CommitmentBranches", "qmdbMeta", "QMDBUndoWindow"} {
		if !ProtectedTable(n) {
			t.Fatal(n)
		}
	}
	if ProtectedTable("Account") {
		t.Fatal("Account")
	}
}

func TestInspectFailsClosed(t *testing.T) {
	empty := t.TempDir()
	if info, err := Inspect(empty); err != nil || info.IsProfile1 {
		t.Fatalf("empty datadir: %+v %v", info, err)
	}
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, "chaindata", "layer0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RefuseOnProfile1(other, "x"); err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("unreadable layout must error (not a plain refusal): %v", err)
	}
	if _, err := Inspect(other); err == nil {
		t.Fatal("unreadable layout accepted as not-P1")
	}
}
