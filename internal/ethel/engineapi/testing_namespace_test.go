// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package engineapi

import (
	"context"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/params"
)

func TestTestingMethodsAreForTestNetworks(t *testing.T) {
	for _, id := range []int64{1, 11155111, 17000, 560048} {
		_, err := (&Service{chainCfg: &params.ChainConfig{ChainID: big.NewInt(id)}}).Testing()
		require.ErrorContains(t, err, "public network")
	}
	_, err := (&Service{}).Testing()
	require.Error(t, err)

	methods, err := (&Service{chainCfg: &params.ChainConfig{ChainID: big.NewInt(1337)}}).Testing()
	require.NoError(t, err)
	_, err = methods.BuildBlockV1(context.Background(), types.Hash{}, &api.PayloadAttributesV4{}, nil, nil)
	require.ErrorContains(t, err, "not running")
	_, err = methods.CommitBlockV1(context.Background(), &api.PayloadAttributesV4{}, nil, nil)
	require.ErrorContains(t, err, "not running")
}
