// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"fmt"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/ethel"
)

// caplinService runs the consensus layer between the opening and the closing
// of the node's storage.
type caplinService struct {
	cfg    conf.BeaconCfg
	node   *ethel.Node
	hashed bool
	handle *caplinHandle
}

func (s *caplinService) Name() string { return "caplin" }

func (s *caplinService) Start(ctx context.Context) (err error) {
	if s.handle, err = startCaplin(ctx, s.cfg, s.node, s.hashed); err != nil {
		return fmt.Errorf("start caplin: %w", err)
	}
	return nil
}

func (s *caplinService) Stop() error {
	s.handle.Stop()
	return nil
}
