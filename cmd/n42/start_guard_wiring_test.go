package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"
)

const guardChildEnv = "START_GUARD_CHILD"

// TestStartGuardChild is the child of the wiring tests below: it runs the
// real flag set and actions on its arguments. The refusals of init and
// init-snapshot exit the process, so they need one of their own.
func TestStartGuardChild(t *testing.T) {
	if os.Getenv(guardChildEnv) != "1" {
		t.Skip("child process of the start guard tests")
	}
	args := []string{"n42"}
	for i, a := range os.Args {
		if a == "--" {
			args = append(args, os.Args[i+1:]...)
			break
		}
	}
	app := &cli.App{Name: "n42", Flags: AllFlags(), Commands: []*cli.Command{initCommand, initSnapshotCommand}, Action: appRun}
	if err := app.Run(args); err != nil {
		fmt.Println("Error:", err)
		p := DefaultConfig.TxPoolCfg
		fmt.Println("Pool limits:", p.AccountSlots, p.GlobalSlots, p.AccountQueue, p.GlobalQueue)
		os.Exit(1)
	}
	os.Exit(0)
}

// runGuardChild runs args in a child with extra environment and returns its
// output. The child must fail and must not create the datadir.
func runGuardChild(t *testing.T, dataDir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestStartGuardChild$", "--"}, args...)...)
	cmd.Dir = t.TempDir()
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "N42_") && !strings.HasPrefix(kv, "NO_SYNC=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(cmd.Env, guardChildEnv+"=1"), env...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("%v succeeded:\n%s", args, out)
	}
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("a refused command touched the datadir (%v):\n%s", err, out)
	}
	return string(out)
}

// Every case has a second, later error to fall into, so a missing call shows
// as the wrong message and never starts anything.

// TestInitRefusesForbiddenEnv: init writes the genesis of a Profile-1 datadir. It
// refuses what the node's start refuses, before the datadir is touched.
func TestInitRefusesForbiddenEnv(t *testing.T) {
	genesis, err := filepath.Abs("../../internal/testdata/profile1/am39/genesis-mxa1-am39.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "d")
	for _, env := range []string{"NO_SYNC=true", "N42_MINER_ADOPT_APPENDS=1"} {
		name, _, _ := strings.Cut(env, "=")
		out := runGuardChild(t, dir, []string{env}, "init", "--chain", "private", "--profile", "n42", "--data.dir", dir, genesis)
		if !strings.Contains(out, "unset: "+name) {
			t.Fatalf("%s: %s", env, out)
		}
	}
}

func TestInitSnapshotRefusesForbiddenEnv(t *testing.T) {
	genesis, err := filepath.Abs("../../internal/testdata/profile1/am39/genesis-mxa1-am39.json")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "d")
	for _, env := range []string{"NO_SYNC=true", "N42_STATE_WRITE_QMDB_ONLY=1"} {
		name, _, _ := strings.Cut(env, "=")
		// No --bundle: that is refused right after the environment check.
		out := runGuardChild(t, dir, []string{env}, "init-snapshot", "--chain", "private", "--profile", "n42", "--data.dir", dir, genesis)
		if !strings.Contains(out, "unset: "+name+" (") {
			t.Fatalf("%s: init-snapshot did not refuse it:\n%s", env, out)
		}
	}
	out := runGuardChild(t, dir, []string{"NO_SYNC=false"}, "init-snapshot", "--chain", "private", "--profile", "n42", "--data.dir", dir, genesis)
	if !strings.Contains(out, "exactly one of --bundle and --from-peers") {
		t.Fatalf("clean environment: init-snapshot stopped elsewhere:\n%s", out)
	}
}

func TestInitCommandsRefuseVoteFloor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	for _, sub := range []string{"init", "init-snapshot"} {
		// The genesis file does not exist: the next check after the floor.
		out := runGuardChild(t, dir, nil, "--consensus.vote-floor", "42", sub, "--data.dir", dir, filepath.Join(dir, "none.json"))
		if !strings.Contains(out, "--consensus.vote-floor 42 refused") {
			t.Fatalf("%s did not refuse the floor:\n%s", sub, out)
		}
	}
}

func TestAppRunRefusesConfigOverride(t *testing.T) {
	tmp := t.TempDir()
	dir := filepath.Join(tmp, "d")
	file := filepath.Join(tmp, "n42.yaml")
	// The bogus profile is refused by the validation that follows the load.
	if err := os.WriteFile(file, []byte("node:\n  profile: bogus\n  consensus_vote_floor: 50\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := runGuardChild(t, dir, nil, "--config", file, "--data.dir", dir, "--consensus.vote-floor", "100")
	if !strings.Contains(out, `--consensus.vote-floor gives "100" but the file makes node.consensus_vote_floor "50"`) {
		t.Fatalf("appRun did not refuse the override:\n%s", out)
	}
}

// TestAppRunRefusesUnknownWord: the flags behind a word that is no command are
// not read, so the node would start with the defaults in the default datadir.
func TestAppRunRefusesUnknownWord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	for _, args := range [][]string{
		{"--data.dir", dir, "node", "--chain", "testnet"},
		{"--data.dir", dir, "version"},
	} {
		// The refusal of the bogus profile comes later in the start.
		out := runGuardChild(t, dir, nil, append([]string{"--profile", "bogus"}, args...)...)
		if want := "unknown command \"" + args[2] + "\""; !strings.Contains(out, want) {
			t.Fatalf("%v: no %s in:\n%s", args, want, out)
		}
	}
}
