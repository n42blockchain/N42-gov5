// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

// The streams of other peers can use up their own places, not those of the listed
// members, and a member is bounded by its own count.
func TestV11QuotaKeepsThePlacesOfMembers(t *testing.T) {
	q := newV11StreamQuota(2, 3)
	var leave []func()
	for _, pid := range []peer.ID{"a", "a", "b"} {
		done, ok := q.acquire(pid, false)
		require.True(t, ok)
		leave = append(leave, done)
	}
	_, ok := q.acquire("c", false)
	require.False(t, ok, "over the bound for all")

	for _, m := range []peer.ID{"m0", "m1", "m2", "m3"} {
		first, ok := q.acquire(m, true)
		require.True(t, ok)
		_, ok = q.acquire(m, true)
		require.True(t, ok)
		_, ok = q.acquire(m, true)
		require.False(t, ok, "over the bound for one peer")
		first()
		_, ok = q.acquire(m, true)
		require.True(t, ok)
	}
	// The members took none of the places of the others.
	leave[2]()
	_, ok = q.acquire("c", false)
	require.True(t, ok)
	_, ok = q.acquire("d", false)
	require.False(t, ok)
}
