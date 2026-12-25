package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/conf"
)

// overrideRun applies args and a config file the way appRun does, against a
// private configuration, and returns it with the outcome.
func overrideRun(t *testing.T, yaml string, args ...string) (conf.Config, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "n42.yaml")
	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfg conf.Config
	app := &cli.App{
		Name: "t",
		Flags: []cli.Flag{
			&cli.Uint64Flag{Name: "consensus.vote-floor", Action: func(_ *cli.Context, v uint64) error {
				cfg.NodeCfg.ConsensusVoteFloor = &v
				return nil
			}},
			&cli.StringFlag{Name: "consensus.replay-head", Destination: &cfg.NodeCfg.ConsensusReplayHead},
			&cli.BoolFlag{Name: "engine.miner", Destination: &cfg.NodeCfg.Miner},
			&cli.StringFlag{Name: "engine.etherbase", Destination: &cfg.Miner.Etherbase},
			&cli.StringFlag{Name: "data.dir", Value: "./n42data", Destination: &cfg.NodeCfg.DataDir},
			&cli.StringFlag{Name: "chain", Value: "mainnet", Destination: &cfg.NodeCfg.Chain},
			&cli.StringFlag{Name: "profile", Destination: &cfg.NodeCfg.Profile},
			&cli.PathFlag{Name: "keystore", Aliases: []string{"account.keystore"}, Destination: &cfg.NodeCfg.KeyStoreDir},
			&cli.BoolFlag{Name: "mine", Destination: &cfg.NodeCfg.Miner},
			&cli.StringFlag{Name: "etherbase", Destination: &cfg.Miner.Etherbase},
			&cli.BoolFlag{Name: "testnet", Action: func(_ *cli.Context, b bool) error {
				if b {
					cfg.NodeCfg.Chain = "testnet"
				}
				return nil
			}},
			&cli.BoolFlag{Name: "dev", Action: func(_ *cli.Context, b bool) error {
				if b {
					cfg.NodeCfg.Chain, cfg.NodeCfg.Profile = "private", "n42"
				}
				return nil
			}},
		},
		Action: func(ctx *cli.Context) error { return loadConfigOverFlags(ctx, file, &cfg) },
	}
	err := app.Run(append([]string{"t"}, args...))
	return cfg, err
}

func TestConfigFileMustNotOverrideExplicitFlag(t *testing.T) {
	for _, c := range []struct {
		name, yaml string
		args       []string
		want       []string
	}{
		{"floor lowered", "node:\n  consensus_vote_floor: 50\n", []string{"--consensus.vote-floor", "100"},
			[]string{`--consensus.vote-floor gives "100"`, `node.consensus_vote_floor "50"`}},
		{"replayed head changed", "node:\n  consensus_replay_head: \"0xbb\"\n", []string{"--consensus.replay-head", "0xaa"},
			[]string{`--consensus.replay-head gives "0xaa"`, `node.consensus_replay_head "0xbb"`}},
		{"floor dropped", "node:\n  consensus_vote_floor: null\n", []string{"--consensus.vote-floor", "100"},
			[]string{`--consensus.vote-floor gives "100"`, `node.consensus_vote_floor "unset"`}},
		{"floor zero raised", "node:\n  consensus_vote_floor: 5\n", []string{"--consensus.vote-floor", "0"},
			[]string{`gives "0"`, `node.consensus_vote_floor "5"`}},
		{"miner off", "node:\n  miner: false\n", []string{"--engine.miner"},
			[]string{`--engine.miner gives "true"`, `node.miner "false"`}},
		{"miner on", "node:\n  miner: true\n", []string{"--engine.miner=false"},
			[]string{`--engine.miner gives "false"`, `node.miner "true"`}},
		{"etherbase", "miner:\n  etherbase: \"0x02\"\n", []string{"--engine.etherbase", "0x01"},
			[]string{`"0x01"`, `miner.etherbase "0x02"`}},
		{"datadir", "node:\n  data_dir: /b\n", []string{"--data.dir", "/a"},
			[]string{`"/a"`, `node.data_dir "/b"`}},
		{"chain and profile", "node:\n  chain: testnet\n  profile: eth\n", []string{"--chain", "private", "--profile", "n42"},
			[]string{`"private"`, `node.chain "testnet"`, `"n42"`, `node.profile "eth"`}},
		{"keystore", "node:\n  key_store_dir: /b\n", []string{"--keystore", "/a"},
			[]string{`--keystore gives "/a"`, `node.key_store_dir "/b"`}},
		{"keystore dropped", "node:\n  key_store_dir: \"\"\n", []string{"--account.keystore", "/a"},
			[]string{`--keystore gives "/a"`, `node.key_store_dir ""`}},
		{"mine alias", "node:\n  miner: false\n", []string{"--mine"},
			[]string{`--mine gives "true"`, `node.miner "false"`}},
		{"etherbase alias", "miner:\n  etherbase: \"0x02\"\n", []string{"--etherbase", "0x01"},
			[]string{`--etherbase gives "0x01"`, `miner.etherbase "0x02"`}},
		{"testnet preset", "node:\n  chain: private\n", []string{"--testnet"},
			[]string{`--testnet gives "testnet"`, `node.chain "private"`}},
		{"dev preset", "node:\n  chain: testnet\n  profile: eth\n", []string{"--dev"},
			[]string{`--dev gives "private"`, `node.chain "testnet"`, `--dev gives "n42"`, `node.profile "eth"`}},
		{"datadir in memory is not the working directory", "node:\n  data_dir: \"\"\n", []string{"--data.dir", "."},
			[]string{`--data.dir gives "."`, `node.data_dir ""`}},
		{"malformed addresses that parse alike", "miner:\n  etherbase: zz\n", []string{"--engine.etherbase", "0x"},
			[]string{`--engine.etherbase gives "0x"`, `miner.etherbase "zz"`}},
		{"empty profile depends on the chain", "node:\n  profile: \"\"\n", []string{"--profile", "n42"},
			[]string{`--profile gives "n42"`, `node.profile ""`}},
	} {
		_, err := overrideRun(t, c.yaml, c.args...)
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		for _, w := range append(c.want, "contradicts the command line") {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: message lacks %q: %v", c.name, w, err)
			}
		}
	}
}

func TestConfigFileWithoutConflictLoads(t *testing.T) {
	same := "node:\n  consensus_vote_floor: 100\n  miner: true\n  data_dir: /a/\n  chain: private\nminer:\n  etherbase: \"0x00000000000000000000000000000000000012AB\"\n"
	args := []string{"--consensus.vote-floor", "100", "--engine.miner", "--data.dir", "/a", "--chain", "private", "--engine.etherbase", "0x00000000000000000000000000000000000012ab"}
	if _, err := overrideRun(t, same, args...); err != nil {
		t.Fatalf("equal values refused: %v", err)
	}
	cfg, err := overrideRun(t, "node:\n  http: true\n", args...)
	if err != nil {
		t.Fatalf("file without the keys refused: %v", err)
	}
	if f := cfg.NodeCfg.ConsensusVoteFloor; f == nil || *f != 100 || !cfg.NodeCfg.Miner || cfg.NodeCfg.DataDir != "/a" {
		t.Fatalf("command-line values lost: %+v", cfg.NodeCfg)
	}
	// Defaults are not explicit: the file decides, as before. --dev=false
	// sets nothing.
	cfg, err = overrideRun(t, same, "--dev=false")
	if err != nil {
		t.Fatalf("file over defaults refused: %v", err)
	}
	if f := cfg.NodeCfg.ConsensusVoteFloor; f == nil || *f != 100 || cfg.NodeCfg.Chain != "private" {
		t.Fatalf("file values not applied: %+v", cfg.NodeCfg)
	}
}

// Another spelling of the same value is not a conflict.
func TestConfigFileSameValueOtherSpelling(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const addr = "00000000000000000000000000000000000012ab"
	for _, c := range []struct {
		name, yaml string
		args       []string
	}{
		{"relative datadir", "node:\n  data_dir: " + filepath.Join(wd, "d") + "\n", []string{"--data.dir", "./d"}},
		{"relative keystore", "node:\n  key_store_dir: k/\n", []string{"--keystore", filepath.Join(wd, "k")}},
		{"address without 0x", "miner:\n  etherbase: \"" + strings.ToUpper(addr) + "\"\n", []string{"--engine.etherbase", "0x" + addr}},
		{"profile alias", "node:\n  profile: ethereum\n", []string{"--profile", "eth"}},
		{"chain case", "node:\n  chain: Private\n", []string{"--chain", "private"}},
	} {
		if _, err := overrideRun(t, c.yaml, c.args...); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

// Every guarded flag exists on the real command line.
func TestGuardedSettingFlagsExist(t *testing.T) {
	names := map[string]bool{}
	for _, f := range AllFlags() {
		for _, n := range f.Names() {
			names[n] = true
		}
	}
	for _, s := range guardedSettings {
		for _, n := range append(append([]string{}, s.flags...), s.presets...) {
			if !names[n] {
				t.Errorf("%s: no flag --%s", s.key, n)
			}
		}
	}
}
