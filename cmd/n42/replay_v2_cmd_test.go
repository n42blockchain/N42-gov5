package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/params"
)

func TestReplayTargetNetworkBinding(t *testing.T) {
	t.Parallel()

	target := t.TempDir()
	const chainName = "mainnet_qmdb_staggered"
	chainCfg := params.ChainConfigByChainName(chainName)
	if chainCfg == nil {
		t.Fatal("missing test chain config")
	}

	if err := validateReplayTargetNetworkBinding(target, chainName, chainCfg); err != nil {
		t.Fatalf("empty target validation: %v", err)
	}
	if err := persistReplayTargetNetworkBinding(target, chainName, chainCfg); err != nil {
		t.Fatalf("persist target binding: %v", err)
	}
	if err := validateReplayTargetNetworkBinding(target, chainName, chainCfg); err != nil {
		t.Fatalf("persisted target validation: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(target, "network.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := string(raw)
	for _, want := range []string{
		`"chain": "mainnet_qmdb_staggered"`,
		`"commitment": "qmdb"`,
		`"consensus": "hotstuff"`,
	} {
		if !strings.Contains(manifest, want) {
			t.Fatalf("network manifest missing %s:\n%s", want, manifest)
		}
	}

	mainnetCfg := params.ChainConfigByChainName("mainnet")
	err = validateReplayTargetNetworkBinding(target, "mainnet", mainnetCfg)
	if !errors.Is(err, node.ErrDatadirNetworkMismatch) {
		t.Fatalf("mismatched target error = %v, want %v", err, node.ErrDatadirNetworkMismatch)
	}
}

// A profile-1 replay never credits a sender; the flag is refused before the
// genesis or a key is read.
func TestReplayP1RefusesAutoTopup(t *testing.T) {
	app := &cli.App{Commands: []*cli.Command{replayV2Command}}
	run := func(extra ...string) error {
		return app.Run(append([]string{"n42", "replay-v2", "--source", t.TempDir(), "--target", t.TempDir(), "--p1-genesis", "missing.json"}, extra...))
	}
	if err := run("--auto-topup"); err == nil || !strings.Contains(err.Error(), "--auto-topup") {
		t.Fatalf("with --auto-topup: %v", err)
	}
	if err := run(); err == nil || strings.Contains(err.Error(), "--auto-topup") {
		t.Fatalf("without --auto-topup: %v", err)
	}
}
