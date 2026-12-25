package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/conf"
)

// --consensus.floor-from-reports comes from the command line only: a config file does
// not set it, and a saved configuration does not have it.
func TestFloorFromReportsIsOnTheCommandLineOnly(t *testing.T) {
	saved, savedFile := DefaultConfig, cfgFile
	t.Cleanup(func() { DefaultConfig, cfgFile = saved, savedFile })
	dir := t.TempDir()
	file := filepath.Join(dir, "n42.yaml")
	var keys strings.Builder
	keys.WriteString("node:\n")
	for _, k := range []string{"consensus_floor_from_reports", "consensusfloorfromreports", "ConsensusFloorFromReports", "-"} {
		keys.WriteString("  \"" + k + "\": true\n")
	}
	if err := os.WriteFile(file, []byte(keys.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"--config", file}, false},
		{[]string{"--consensus.floor-from-reports"}, true},
		{[]string{"--config", file, "--consensus.floor-from-reports"}, true},
	} {
		DefaultConfig, cfgFile = saved, ""
		app := &cli.App{Flags: AllFlags(), Writer: io.Discard, ErrWriter: io.Discard, Action: func(*cli.Context) error {
			if len(cfgFile) > 0 {
				return conf.LoadConfigFromFile(cfgFile, &DefaultConfig)
			}
			return nil
		}}
		if err := app.Run(append([]string{"n42"}, c.args...)); err != nil {
			t.Fatal(err)
		}
		if got := DefaultConfig.NodeCfg.ConsensusFloorFromReports; got != c.want {
			t.Errorf("%v: %v, want %v", c.args, got, c.want)
		}
	}
	out := filepath.Join(dir, "out.yaml")
	if err := conf.SaveConfigToFile(out, DefaultConfig); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(raw)), "from_reports") || strings.Contains(strings.ToLower(string(raw)), "fromreports") {
		t.Error("the saved configuration has the flag")
	}
	for _, f := range AllFlags() {
		if b, ok := f.(*cli.BoolFlag); ok && b.Name == "consensus.floor-from-reports" && len(b.EnvVars) > 0 {
			t.Errorf("the environment sets it: %v", b.EnvVars)
		}
	}
}
