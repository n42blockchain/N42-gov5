// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// codeRecWriter is a w2RecWriter that also records every code write.
type codeRecWriter struct {
	*w2RecWriter
	code map[types.Address]string
}

func (w *codeRecWriter) UpdateAccountCode(a types.Address, h types.Hash, code []byte) error {
	w.code[a] = fmt.Sprintf("hash=%x code=%x", h, code)
	return nil
}

// writeSet is what CommitBlock hands a writer: the account rows (nonce,
// balance, code hash), the slot writes and the code writes. Unlike
// ibs.IntermediateRoot(), which is keccak("") on a state a parallel run
// left behind, it is a real function of the post-state.
type writeSet struct {
	acc  map[types.Address]string
	slot map[string]string
	code map[types.Address]string
}

// commitWrites commits ibs through a recording writer and returns the set.
// It fails when nothing was written, so a run that wrote nothing cannot
// compare equal to another one that wrote nothing.
func commitWrites(t *testing.T, ibs *state.IntraBlockState, rules *params.Rules) writeSet {
	t.Helper()
	rec := &codeRecWriter{w2RecWriter: newW2RecWriter(), code: map[types.Address]string{}}
	require.NoError(t, ibs.CommitBlock(rules, rec))
	ws := writeSet{acc: rec.acc, slot: rec.slot, code: rec.code}
	require.NotEmpty(t, ws.acc, "the run committed no account write")
	return ws
}

// requireSameWrites requires two write sets to be identical.
func requireSameWrites(t *testing.T, want, got writeSet, what string) {
	t.Helper()
	require.NotEmpty(t, want.acc, "%s: the reference write set is empty", what)
	require.Zero(t, w2Diff(t, &w2RecWriter{acc: want.acc, slot: want.slot}, &w2RecWriter{acc: got.acc, slot: got.slot}), "%s: account and slot write sets differ", what)
	require.Equal(t, want.code, got.code, "%s: code writes differ", what)
}
