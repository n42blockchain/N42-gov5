// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params"
)

// guardedSetting is a start setting that decides what this node signs, with
// which key, or which chain and datadir it runs on. The --config file is
// decoded over the values the command line has already set, so without a check
// the file wins silently over an explicit flag.
type guardedSetting struct {
	key     string   // key in the config file
	flags   []string // flags that set the value directly
	presets []string // boolean flags that set it only when true
	value   func(*conf.Config) string
	// canon maps values that the start treats as the same to one spelling.
	// nil compares the value itself.
	canon func(string) string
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
		key: "node.consensus_replay_head", flags: []string{"consensus.replay-head"},
		value: func(c *conf.Config) string { return c.NodeCfg.ConsensusReplayHead }, canon: strings.ToLower,
	},
	{
		key: "node.miner", flags: []string{"engine.miner", "mine"},
		value: func(c *conf.Config) string { return strconv.FormatBool(c.NodeCfg.Miner) },
	},
	{
		key: "miner.etherbase", flags: []string{"engine.etherbase", "etherbase"},
		value: func(c *conf.Config) string { return c.Miner.Etherbase }, canon: canonAddress,
	},
	{
		key: "node.data_dir", flags: []string{"data.dir"},
		value: func(c *conf.Config) string { return c.NodeCfg.DataDir }, canon: canonPath,
	},
	{
		key: "node.key_store_dir", flags: []string{"keystore"},
		value: func(c *conf.Config) string { return c.NodeCfg.KeyStoreDir }, canon: canonPath,
	},
	{
		key: "node.chain", flags: []string{"chain"}, presets: []string{"testnet", "dev", "ethdev"},
		value: func(c *conf.Config) string { return c.NodeCfg.Chain }, canon: canonChain,
	},
	{
		key: "node.profile", flags: []string{"profile"}, presets: []string{"dev", "ethdev"},
		value: func(c *conf.Config) string { return c.NodeCfg.Profile }, canon: canonProfile,
	},
}

// canonAddress drops the letter case (a checksum) and the optional 0x of a
// full-length address. Anything else stays as written: the address parser
// pads, crops and zeroes malformed input, so two malformed values that parse
// alike are not known to mean the same.
func canonAddress(s string) string {
	digits := strings.TrimPrefix(strings.ToLower(s), "0x")
	if raw, err := hex.DecodeString(digits); err != nil || len(raw) != types.AddressLength {
		return s
	}
	return "0x" + digits
}

// canonPath makes a path absolute and clean. Symbolic links are not followed.
// An empty path is a mode of its own (in memory, or the default keystore),
// not the working directory.
func canonPath(s string) string {
	if s == "" {
		return s
	}
	abs, err := filepath.Abs(s)
	if err != nil {
		return s
	}
	return abs
}

// canonChain is the name the start itself resolves the chain to.
func canonChain(s string) string {
	preset, err := params.ResolveNetworkPreset(s, "")
	if err != nil {
		return s
	}
	return preset.Chain
}

// canonProfile resolves the aliases of a profile (eth, ethereum). An empty
// profile stays empty: its meaning depends on the chain.
func canonProfile(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	profile, err := params.ResolveExecutionProfile(s)
	if err != nil {
		return s
	}
	return profile.String()
}

func (s guardedSetting) same(a, b string) bool {
	return a == b || (s.canon != nil && s.canon(a) == s.canon(b))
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

// txPoolLimitFlags set the pool's limits. What none of them and no config file
// gives gets the default of the chain when the pool is made (FillLimits).
var txPoolLimitFlags = map[string]func(*conf.TxPoolConfig) *uint64{
	"txpool.globalslots":  func(c *conf.TxPoolConfig) *uint64 { return &c.GlobalSlots },
	"txpool.globalqueue":  func(c *conf.TxPoolConfig) *uint64 { return &c.GlobalQueue },
	"txpool.accountslots": func(c *conf.TxPoolConfig) *uint64 { return &c.AccountSlots },
	"txpool.accountqueue": func(c *conf.TxPoolConfig) *uint64 { return &c.AccountQueue },
	"txpool.pendingbytes": func(c *conf.TxPoolConfig) *uint64 { return &c.PendingBytes },
	"txpool.queuebytes":   func(c *conf.TxPoolConfig) *uint64 { return &c.QueueBytes },
}

// keepGivenPoolLimits drops the pool limits that are only the flags' defaults.
// It runs before the config file is read.
func keepGivenPoolLimits(ctx *cli.Context, c *conf.TxPoolConfig) {
	given := *c // the flags write into c
	c.ClearLimits()
	for name, limit := range txPoolLimitFlags {
		if ctx.IsSet(name) {
			*limit(c) = *limit(&given)
		}
	}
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
		if after := s.value(cfg); name != "" && !s.same(before[i], after) {
			conflicts = append(conflicts, fmt.Sprintf("--%s gives %q but the file makes %s %q", name, before[i], s.key, after))
		}
	}
	if len(conflicts) > 0 {
		return fmt.Errorf("config file %s contradicts the command line: %s; remove one of the two or make them equal",
			file, strings.Join(conflicts, "; "))
	}
	return nil
}
