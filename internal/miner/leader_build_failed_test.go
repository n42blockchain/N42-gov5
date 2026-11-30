// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"errors"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
)

// Only a leader build pinned to a parent and lost because that parent is no
// longer the applied head reaches the consensus hook.
func TestLeaderBuildFailedHookFilter(t *testing.T) {
	parent := types.Hash{1}
	lost := fmt.Errorf("miner: speculative root computer unavailable: %w",
		fmt.Errorf("miner tree reloaded: %w", internal.ErrMinerParentNotApplied))
	deferred := fmt.Errorf("miner: deferred execution: %w", internal.ErrDeferredParentNotApplied)
	cases := []struct {
		name string
		req  *newWorkReq
		err  error
		want bool
	}{
		{"lost parent", &newWorkReq{parentHash: parent}, lost, true},
		{"deferred parent", &newWorkReq{parentHash: parent}, deferred, true},
		{"other error", &newWorkReq{parentHash: parent}, errors.New("boom"), false},
		{"speculative", &newWorkReq{parentHash: parent, speculative: true}, lost, false},
		{"unpinned", &newWorkReq{}, lost, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := &worker{}
			var got []types.Hash
			fn := func(p types.Hash, _ error) { got = append(got, p) }
			w.leaderBuildFailed.Store(&fn)
			w.noteLeaderBuildFailed(c.req, c.err)
			if (len(got) == 1) != c.want || (c.want && got[0] != parent) {
				t.Fatalf("hook calls %v, want reported=%v", got, c.want)
			}
		})
	}
	(&worker{}).noteLeaderBuildFailed(&newWorkReq{parentHash: parent}, lost) // no hook: no panic
}
