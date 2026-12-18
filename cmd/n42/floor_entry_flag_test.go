package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/conf"
)

// N8: --consensus.floor-entry against a --config file. urfave/cli writes
// the flag (or its "off" default) into DefaultConfig while parsing, and
// appRun decodes the config file into DefaultConfig after that, so a
// consensus_floor_entry key in the file wins over the default and over the
// flag; a file without the key keeps the flag's value.
func TestFloorEntryFlagConfigFileWins(t *testing.T) {
	saved := DefaultConfig
	savedCfg := cfgFile
	defer func() { DefaultConfig, cfgFile = saved, savedCfg }()

	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	withKey := write("with.yaml", "node:\n  consensus_floor_entry: fixed-base\n")
	without := write("without.yaml", "node:\n  data_dir: "+dir+"\n")

	run := func(args ...string) string {
		DefaultConfig, cfgFile = saved, ""
		DefaultConfig.NodeCfg.ConsensusFloorEntry = ""
		app := &cli.App{Flags: AllFlags(), Writer: io.Discard, ErrWriter: io.Discard,
			// The config step of appRun, verbatim.
			Action: func(*cli.Context) error {
				if len(cfgFile) > 0 {
					return conf.LoadConfigFromFile(cfgFile, &DefaultConfig)
				}
				return nil
			}}
		if err := app.Run(append([]string{"n42"}, args...)); err != nil {
			t.Fatal(err)
		}
		return DefaultConfig.NodeCfg.ConsensusFloorEntry
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "off"},
		{[]string{"--consensus.floor-entry", "direct"}, "direct"},
		{[]string{"--config", withKey}, "fixed-base"},
		{[]string{"--config", withKey, "--consensus.floor-entry", "direct"}, "fixed-base"},
		{[]string{"--config", without}, "off"},
		{[]string{"--config", without, "--consensus.floor-entry", "direct"}, "direct"},
	} {
		if got := run(c.args...); got != c.want {
			t.Fatalf("%v: floor entry %q, want %q", c.args, got, c.want)
		}
	}
}
