// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/conf"
)

// guardedSetting is a start setting that decides what this node signs or
// which chain and datadir it runs on. The --config file is decoded over the
// values the command line has already set, so without a check the file wins
// silently over an explicit flag.
type guardedSetting struct {
	key     string   // key in the config file
	flags   []string // flags that set the value directly
	presets []string // boolean flags that set it only when true
	value   func(*conf.Config) string
}

var guardedSettings = []guardedSetting{
	{
		key: "node.consensus_vote_floor", flags: []string{"consensus.vote-floor"},
		value: func(c *conf.Config) string {
			if c.NodeCfg.ConsensusVoteFloor == nil {
				return "unset"
			}
			return strconv.FormatUint(*c.NodeCfg.ConsensusVoteFloor, 10)
		},
	},
	{
		key: "node.miner", flags: []string{"engine.miner", "mine"},
		value: func(c *conf.Config) string { return strconv.FormatBool(c.NodeCfg.Miner) },
	},
	{
		key: "miner.etherbase", flags: []string{"engine.etherbase", "etherbase"},
		// Address case is a checksum, not a different address.
		value: func(c *conf.Config) string { return strconv.Quote(strings.ToLower(c.Miner.Etherbase)) },
	},
	{
		key: "node.data_dir", flags: []string{"data.dir"},
		value: func(c *conf.Config) string {
			if c.NodeCfg.DataDir == "" {
				return `""` // in-memory, not "."
			}
			return strconv.Quote(filepath.Clean(c.NodeCfg.DataDir))
		},
	},
	{
		key: "node.chain", flags: []string{"chain"}, presets: []string{"testnet", "dev", "ethdev"},
		value: func(c *conf.Config) string { return strconv.Quote(c.NodeCfg.Chain) },
	},
	{
		key: "node.profile", flags: []string{"profile"}, presets: []string{"dev", "ethdev"},
		value: func(c *conf.Config) string { return strconv.Quote(c.NodeCfg.Profile) },
	},
}

// givenFlag returns the flag on the command line that set s, or "".
func (s guardedSetting) givenFlag(ctx *cli.Context) string {
	for _, name := range s.flags {
		if ctx.IsSet(name) {
			return name
		}
	}
	for _, name := range s.presets {
		if ctx.Bool(name) {
			return name
		}
	}
	return ""
}

// loadConfigOverFlags decodes the config file over cfg, which already holds
// the command-line values, and refuses when the file changes or drops a
// guarded setting given explicitly on the command line. The same value in
// both places, and a key the file does not mention, are fine.
func loadConfigOverFlags(ctx *cli.Context, file string, cfg *conf.Config) error {
	// Rendered before decoding: the decoder writes through cfg's pointers.
	before := make([]string, len(guardedSettings))
	for i, s := range guardedSettings {
		before[i] = s.value(cfg)
	}
	if err := conf.LoadConfigFromFile(file, cfg); err != nil {
		return err
	}
	var conflicts []string
	for i, s := range guardedSettings {
		name := s.givenFlag(ctx)
		if after := s.value(cfg); name != "" && after != before[i] {
			conflicts = append(conflicts, fmt.Sprintf("--%s gives %s but the file makes %s %s", name, before[i], s.key, after))
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("config file %s contradicts the command line: %s; remove one of the two or make them equal",
			file, strings.Join(conflicts, "; "))
	}
	return nil
}
