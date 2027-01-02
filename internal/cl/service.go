// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Service unit for the cl package.
// Defines the Service types.
// Provides constructors NewService.
// Exports helpers such as NewService, Engine, DB, and Start.

//go:build n42el

// Package cl is the N42 fork of Erigon's Caplin consensus-layer
// implementation. The entire subtree is gated behind the `n42el` build tag
// and is linked only into cmd/ethexec, never into the native cmd/n42 path.

package cl

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/eladapter"
	"github.com/n42blockchain/N42/internal/cl/kvadapter"
	libkv "github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
)

// ExecutionEngine is the seam between Caplin and the N42 EL. The current
// implementation is *eladapter.Adapter, which satisfies the 14-method
// cl/phase1/execution_client.ExecutionEngine interface.
type ExecutionEngine = *eladapter.Adapter

// Service owns the Caplin lifecycle: dedicated MDBX, ExecutionEngine
// adapter, and (in later commits) the phase1 stage loop. It mirrors the
// internal/distributed/messaging/service.go pattern so cmd/ethexec wiring
// is symmetric with other optional N42 services.
type Service struct {
	cfg    conf.BeaconCfg
	engine ExecutionEngine

	db libkv.RwDB // Caplin MDBX, nil while disabled or stopped

	// lastFinalized is the execution block hash the follower last drove the EL
	// to via forkChoiceUpdated; used to skip redundant updates.
	lastFinalized common.Hash

	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
}

// NewService constructs a Caplin service. It does not start any goroutines,
// open any sockets, or touch the database — call Start to bring it up.
// The given context controls the lifetime of any goroutines a future Start
// implementation will spawn.
func NewService(ctx context.Context, cfg conf.BeaconCfg, engine ExecutionEngine) *Service {
	ctx, cancel := context.WithCancel(ctx)
	return &Service{
		cfg:    cfg,
		engine: engine,
		ctx:    ctx,
		cancel: cancel,
	}
}

// Engine returns the ExecutionEngine adapter so future stage-loop wiring
// can call into the EL via Caplin's canonical 14-method interface.
func (s *Service) Engine() ExecutionEngine { return s.engine }

// DB returns the dedicated Caplin MDBX handle, valid only between Start
// and Stop.
func (s *Service) DB() libkv.RwDB { return s.db }

// Start opens the dedicated Caplin MDBX environment. The phase1 stage loop
// is not yet wired in — see PHASE6_NOTES.md.
func (s *Service) Start() error {
	if !s.cfg.Enabled {
		log.Info("Caplin disabled (BeaconCfg.Enabled=false)")
		return nil
	}

	if s.cfg.StaticPeer != "" {
		if _, err := peer.AddrInfoFromString(s.cfg.StaticPeer); err != nil {
			return fmt.Errorf("caplin: invalid static peer: %w", err)
		}
	}
	var networkConfig *clparams.NetworkConfig
	var beaconCfg *clparams.BeaconChainConfig
	var netType clparams.NetworkType
	independent := s.cfg.SentinelDiscoveryPort > 0 || s.cfg.StaticPeer != ""
	_, noAnchor := os.Stat(ownAnchorPath(s.cfg.DataDir))
	follow := s.engine != nil && (s.cfg.CheckpointSyncURL != "" || independent && noAnchor == nil)
	if follow {
		if s.cfg.ConfigFile != "" {
			bc, nc, err := clparams.CustomConfig(s.cfg.ConfigFile)
			if err != nil {
				return fmt.Errorf("caplin: load config: %w", err)
			}
			if clparams.GetBeaconConfig() != nil {
				return fmt.Errorf("caplin: beacon config already initialized")
			}
			// CustomConfig uses mainnet defaults. Never inherit its peers.
			nc.BootNodes, nc.StaticPeers = nil, nil
			networkConfig, beaconCfg, netType = &nc, &bc, clparams.CustomNetwork
		} else {
			var err error
			networkConfig, beaconCfg, netType, err = clparams.GetConfigsByNetworkName(s.cfg.Network)
			if err != nil {
				return fmt.Errorf("caplin: unknown network %q: %w", s.cfg.Network, err)
			}
		}
	}
	db, err := kvadapter.Open(s.ctx, kvadapter.Config{DataDir: s.cfg.DataDir})
	if err != nil {
		return err
	}
	s.db = db

	if follow {
		if netType == clparams.CustomNetwork || (independent && clparams.GetBeaconConfig() == nil) {
			clparams.InitGlobalStaticConfig(beaconCfg, &clparams.CaplinConfig{CustomConfigPath: s.cfg.ConfigFile})
		}
		clparams.ConfigurableCheckpointsURLs = []string{s.cfg.CheckpointSyncURL}
		if independent {
			// B+ independent fork choice (#34): run real attestation-weighted
			// LMD-GHOST over a diverse beacon peer set and drive the EL to the
			// independently-chosen head — adversarial-environment safe.
			go s.runIndependentForkChoice(networkConfig, beaconCfg, netType)
			log.Info("Caplin independent fork choice enabled",
				"checkpointURL", s.cfg.CheckpointSyncURL, "discoveryPort", s.cfg.SentinelDiscoveryPort)
		} else {
			// Lightweight EL-follower: pins finality from the checkpoint and
			// follows the EL's own devp2p tip (no beacon P2P). Not adversarial-safe.
			go s.runFinalityFollower(beaconCfg, netType)
			log.Info("Caplin lightweight EL-follower enabled", "checkpointURL", s.cfg.CheckpointSyncURL)
		}
	} else if s.engine != nil {
		log.Warn("Caplin follows no chain: no checkpoint address, and no finalized state of its own in the data directory")
	}

	log.Info("Caplin started",
		"network", s.cfg.Network,
		"datadir", s.cfg.DataDir,
		"sentinelPort", s.cfg.SentinelPort,
	)
	return nil
}

// Stop is idempotent and safe to call from a deferred shutdown path.
func (s *Service) Stop() {
	s.once.Do(func() {
		s.cancel()
		if s.db != nil {
			s.db.Close()
			s.db = nil
		}
		if s.cfg.Enabled {
			log.Info("Caplin stopped")
		}
	})
}
