// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package engineapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/params"
)

// TestingAPI serves testing_buildBlockV1 and testing_commitBlockV1. Whoever can
// call it can change the chain, so only a test network may turn it on.
type TestingAPI struct{ s *Service }

// Testing returns the testing methods of a chain that is no public network.
func (s *Service) Testing() (*TestingAPI, error) {
	if s.chainCfg == nil || s.chainCfg.ChainID == nil {
		return nil, errors.New("no chain configuration")
	}
	switch id := s.chainCfg.ChainID.Uint64(); id {
	case params.EthereumMainnetChainConfig.ChainID.Uint64(), 11155111, 17000, 560048:
		return nil, fmt.Errorf("chain %d is a public network", id)
	}
	return &TestingAPI{s}, nil
}

func (t *TestingAPI) engine() (*api.EngineAPIv4, error) {
	if t.s.v4 == nil {
		return nil, errors.New("the engine API is not running")
	}
	return t.s.v4, nil
}

// BuildBlockV1 builds a block of the given transactions; null takes the pool's.
func (t *TestingAPI) BuildBlockV1(_ context.Context, parent types.Hash, attrs *api.PayloadAttributesV4, txs *[]hexutil.Bytes, extraData *hexutil.Bytes) (*api.GetPayloadResponseV6, error) {
	engine, err := t.engine()
	if err != nil {
		return nil, err
	}
	return api.BuildTestingPayload(engine, parent, attrs, txs, bytesOf(extraData))
}

// CommitBlockV1 builds a block on the head and makes it the head.
func (t *TestingAPI) CommitBlockV1(ctx context.Context, attrs *api.PayloadAttributesV4, txs *[]hexutil.Bytes, extraData *hexutil.Bytes) (types.Hash, error) {
	engine, err := t.engine()
	if err != nil {
		return types.Hash{}, err
	}
	return api.CommitTestingPayload(ctx, engine, attrs, txs, bytesOf(extraData))
}

func bytesOf(b *hexutil.Bytes) []byte {
	if b == nil {
		return nil
	}
	return *b
}
