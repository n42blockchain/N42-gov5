// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/internal/sync/v11"
)

// An answer with twigs ends with the time of its request, however slowly it is
// read, and counts as a reader of its snapshot until then.
func TestTwigsAnswerEndsWithItsRequest(t *testing.T) {
	twigs := make([]syncwire.ServedTwig, 8)
	for i := range twigs {
		twigs[i] = syncwire.ServedTwig{ID: uint64(i), Records: []syncwire.Record{{Kind: syncwire.KindHollow}}}
	}
	srv := &v11.Server{}
	srv.Publish(v11.NewSnapshot(1, types.Hash{1}, types.Hash{}, 8*syncwire.TwigSize, twigs))
	s := &Service{cfg: &config{serveState: true}}
	s.stateSyncOnce.Do(func() { s.stateSync = srv })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	client, server := newFakeStreamPair("reader", "server") // nothing is read from client
	defer client.Close()
	req := syncwire.TwigsRequest{PivotHash: syncwire.Hash{1}, TwigCount: 8}
	done := make(chan struct{})
	go func() { defer close(done); s.qmdbTwigsHandler(ctx, "reader", req.Encode(), server) }()

	time.Sleep(100 * time.Millisecond)
	srv.Publish(&v11.Snapshot{Pivot: 2, PivotHash: types.Hash{2}})
	srv.Publish(&v11.Snapshot{Pivot: 3, PivotHash: types.Hash{3}})
	if n := srv.Copies(); n != 3 {
		t.Errorf("%d copies while a reader holds one that was let go", n)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the answer goes on after the time of its request")
	}
	if n := srv.Copies(); n != 2 {
		t.Errorf("%d copies after the reader", n)
	}
}
