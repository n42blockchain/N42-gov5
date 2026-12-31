// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

//go:build n42el

package main

import (
	"context"
	"testing"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/ethel"
)

// storageProbe notes whether the node's storage is open around the service
// registered before it.
type storageProbe struct {
	node               *ethel.Node
	caplin             *caplinService
	started            chan bool
	openWhenStopStarts bool
}

func (p *storageProbe) Name() string { return "probe" }
func (p *storageProbe) Start(context.Context) error {
	p.started <- p.node.DB() != nil && p.caplin.handle != nil && p.caplin.handle.svc != nil
	return nil
}
func (p *storageProbe) Stop() error {
	p.openWhenStopStarts = p.node.DB() != nil && p.caplin.handle != nil
	return nil
}

func TestCaplinRunsWhileTheStorageIsOpen(t *testing.T) {
	cfg := conf.DefaultEthELCfg()
	cfg.DataDir, cfg.Storage.MapSize = t.TempDir(), datasize.GB
	cfg.Bootstrap.Enabled = false
	node, err := ethel.NewNode(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := &caplinService{cfg: conf.BeaconCfg{Enabled: true, DataDir: t.TempDir()}, node: node}
	p := &storageProbe{node: node, caplin: c, started: make(chan bool, 1)}
	node.Register(c, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- node.Start(ctx) }()
	select {
	case ok := <-p.started:
		if !ok {
			t.Error("the consensus layer started without the storage")
		}
	case err := <-done:
		t.Fatalf("the node ended early: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if err := node.Stop(); err != nil {
		t.Error(err)
	}
	if !p.openWhenStopStarts {
		t.Error("the storage closed before the consensus layer stopped")
	}
}
