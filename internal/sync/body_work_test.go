// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// Three bodies are decoded at one time, two of them at most of other views than the
// current one. Among those that wait the current view goes first, the leader's push
// before the copies of the others, and the members before other peers.
func TestBodyWorkOrder(t *testing.T) {
	var w bodyWork
	ctx := context.Background()
	started := make(chan string, 10)
	leave := map[string]func(){}
	enter := func(name string, turn bodyTurn) {
		waits := func() int {
			w.mu.Lock()
			defer w.mu.Unlock()
			return len(w.waiting) + len(w.runs)
		}
		n := waits()
		ready := make(chan func(), 1)
		go func() {
			if release, ok := w.enter(ctx, turn); ok {
				ready <- release
				started <- name
			}
		}()
		require.Eventually(t, func() bool { return waits() == n+1 }, time.Second, time.Millisecond)
		leave[name] = func() { (<-ready)() }
	}
	next := func(want string) {
		t.Helper()
		select {
		case got := <-started:
			require.Equal(t, want, got)
		case <-time.After(time.Second):
			t.Fatal("nothing starts: ", want)
		}
	}
	idle := func() { t.Helper(); settle(); require.Empty(t, started) }

	enter("old 1", bodyTurn{member: true})
	next("old 1")
	enter("old 2", bodyTurn{})
	next("old 2")
	enter("old 3", bodyTurn{})
	enter("old 4", bodyTurn{member: true})
	idle()
	enter("copy 1", bodyTurn{current: true})
	next("copy 1")
	enter("copy 2", bodyTurn{current: true})
	enter("member's copy", bodyTurn{current: true, member: true})
	enter("push", bodyTurn{current: true, member: true, leader: true})
	idle()
	leave["old 1"]()
	next("push")
	leave["push"]()
	next("member's copy")
	leave["member's copy"]()
	next("old 4") // two of the peers that aren't members run
	leave["copy 1"]()
	next("copy 2")
	leave["old 2"]()
	next("old 3")

	// One that gives up leaves its place to the others.
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	_, ok := w.enter(short, bodyTurn{current: true, member: true})
	require.False(t, ok)
	for _, name := range []string{"old 3", "old 4", "copy 2"} {
		leave[name]()
	}
	require.Empty(t, w.runs)
	require.Empty(t, w.waiting)
}

// The current view is that of the header, or that of the proposal that names it.
func TestCurrentBody(t *testing.T) {
	x := newBoundNet(t)
	bs := family(3)
	x.view(10, bs[0])
	x.view(9, bs[1:]...)
	x.n.mu.Lock()
	x.n.proposed = map[types.Hash]uint64{bs[1].Hash(): 10}
	x.n.mu.Unlock()
	for i, want := range []bool{true, true, false} {
		require.Equal(t, want, x.s.currentBody(bs[i].Header().(*block.Header)))
	}
}

// A body that was asked for by hash is decoded in one of the places too.
func TestFetchedBodyWork(t *testing.T) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.n.quietly(b, true)
	x.serve(b)
	var release []func()
	for range maxBodyWork {
		done, ok := x.s.bodyWork.enter(context.Background(), bodyTurn{current: true, member: true})
		require.True(t, ok)
		release = append(release, done)
	}
	x.s.FetchBlockByHash(b.Hash())
	x.wait("the body", func() bool {
		x.s.bodyWork.mu.Lock()
		defer x.s.bodyWork.mu.Unlock()
		return len(x.s.bodyWork.waiting) == 1
	})
	require.False(t, x.has(b))
	release[0]()
	x.wait("the block", func() bool { return x.has(b) })
}

// brokenBodyChain fails in the check of a body.
type brokenBodyChain struct{ *boundChain }

func (brokenBodyChain) CheckBlockBody(block.IBlock) error { panic("the check of the body") }

// However the work on a body ends, its decoding place is free then.
func TestBodyWorkPlaceIsFreed(t *testing.T) {
	x := newBoundNet(t)
	x.s.cfg.chain = brokenBodyChain{x.c}
	b := family(1)[0]
	x.view(10, b)
	serve := func() *fakeStream {
		from, to := newFakeStreamPair("a peer", "me")
		go func() { _ = WriteBlockChunk(from, x.c, b); _ = from.Close() }()
		return to
	}
	var charge *bodyCharge
	require.Panics(t, func() {
		_, _ = x.s.readPushedBlock(serve(), "a peer", &charge, func(*block.Header) {}, nil)
	})
	require.Empty(t, x.s.bodyWork.runs, "a push")
	f := x.s.joinFetch(b.Hash(), roadEngine, fetchWant{maxView: anyView})
	defer f.release()
	require.Panics(t, func() { _, _, _ = x.s.readFetchedFrom(f, serve(), "a peer", func() {}) })
	require.Empty(t, x.s.bodyWork.runs, "a fetched body")
}
