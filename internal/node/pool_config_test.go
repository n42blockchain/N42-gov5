// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"testing"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params"
)

func TestChainPoolConfig(t *testing.T) {
	cfg := &conf.Config{ChainCfg: &params.ChainConfig{}, TxPoolCfg: conf.DefaultTxPoolConfig()}
	cfg.TxPoolCfg.ClearLimits()
	if c := chainPoolConfig(cfg); c != conf.DefaultTxPoolConfig() {
		t.Fatalf("other chains: %+v", c)
	}
	cfg.ChainCfg.N42Profile = params.N42Profile1
	cfg.TxPoolCfg.GlobalSlots = 7
	if c := chainPoolConfig(cfg); c.GlobalSlots != 7 || c.GlobalQueue != 8192 || c.AccountQueue != 1024 || c.PendingBytes != 64<<20 || c.QueueBytes != 64<<20 {
		t.Fatalf("profile 1: %+v", c)
	}
}
