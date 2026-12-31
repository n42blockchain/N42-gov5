// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/n42blockchain/N42/proto/types_pb"
)

// A block message that lacks a part every writer sets is refused.
func TestBlockFromProtoRefusesMissingPart(t *testing.T) {
	good := NewBlock(&Header{Number: uint256.NewInt(1), Difficulty: uint256.NewInt(0)}, nil).(*Block).ToProtoMessage().(*types_pb.Block)
	// Through the bytes.
	decode := func(m *types_pb.Block) error {
		raw, err := proto.Marshal(m)
		require.NoError(t, err)
		var got types_pb.Block
		require.NoError(t, proto.Unmarshal(raw, &got))
		return new(Block).FromProtoMessage(&got)
	}
	require.NoError(t, decode(good))
	for name, drop := range map[string]func(*types_pb.Block){
		"everything": func(m *types_pb.Block) { proto.Reset(m) },
		"header":     func(m *types_pb.Block) { m.Header = nil },
		"body":       func(m *types_pb.Block) { m.Body = nil },
		"bloom":      func(m *types_pb.Block) { m.Header.Bloom = nil },
		"bloom hi":   func(m *types_pb.Block) { m.Header.Bloom.Hi = nil },
		"bloom lo":   func(m *types_pb.Block) { m.Header.Bloom.Lo = nil },
	} {
		m := proto.Clone(good).(*types_pb.Block)
		drop(m)
		require.Error(t, decode(m), name)
	}
}
