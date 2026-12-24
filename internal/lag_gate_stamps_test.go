// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/state"
)

// TestLagGateStamps: the first ask, the first yes and the first result of a
// block are kept, for the last blocks only, and nothing at all with the switch
// off.
func TestLagGateStamps(t *testing.T) {
	h := func(b byte) types.Hash { return types.Hash{b} }
	var g lagGateStamps
	if !contentionDiagEnabled {
		restore := state.SetPrehookCreditIndexForTest(false)
		g.noteResult(h(1))
		g.noteAsk(h(2), h(1), true)
		restore()
		require.Zero(t, g.asks, "stamps with the switch off")
		require.Zero(t, g.results, "stamps with the switch off")
	}
	defer state.SetPrehookCreditIndexForTest(true)()

	// The view asks before the result is there.
	g.noteAsk(h(2), h(1), false)
	first, res := g.of(h(2))
	require.False(t, first.asked.IsZero())
	require.True(t, first.opened.IsZero())
	require.True(t, res.IsZero())
	time.Sleep(time.Millisecond)
	g.noteResult(h(1))
	g.noteAsk(h(2), h(1), true)
	opened, res := g.of(h(2))
	require.Equal(t, first.asked, opened.asked)
	require.True(t, res.After(opened.asked))
	require.False(t, opened.opened.Before(res))
	require.Equal(t, "result", lastGateCondition(opened.asked, res, 0))
	require.Equal(t, "pace", lastGateCondition(opened.asked, res, time.Millisecond))
	time.Sleep(time.Millisecond)
	g.noteResult(h(1))
	g.noteAsk(h(2), types.Hash{}, true)
	again, res2 := g.of(h(2))
	require.Equal(t, opened, again)
	require.Equal(t, res, res2)

	// The result is there first.
	g.noteResult(h(3))
	time.Sleep(time.Millisecond)
	g.noteAsk(h(4), h(3), true)
	a, res := g.of(h(4))
	require.Equal(t, "view", lastGateCondition(a.asked, res, 0))
	// A result this node read from its store has no stamp.
	require.Equal(t, "view", lastGateCondition(a.asked, time.Time{}, 0))

	for i := 0; i < lagGateStampSlots; i++ {
		g.noteAsk(h(byte(100+i)), h(1), true)
		g.noteResult(h(byte(100 + i)))
	}
	gone, res := g.of(h(2))
	require.Zero(t, gone)
	require.True(t, res.IsZero())
}
