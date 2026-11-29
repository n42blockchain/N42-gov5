// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/internal/snapshot"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

type gapDBChain struct {
	common.IBlockChain
	db kv.RwDB
}

func (c *gapDBChain) DB() kv.RwDB { return c.db }

// The snapshot server is honest about deferred catch-up history: while the
// backfill runs it advertises no snapshot and refuses ranges that would read
// the missing changesets or the incomplete index; afterwards it serves them.
func TestSnapshotServingDuringHistoryGap(t *testing.T) {
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	db := memdb.NewTestDB(t)
	svc, fp := newSnapshotTestService(t)
	svc.cfg.chain = &gapDBChain{db: db}
	ctx := context.Background()

	acc := changeset.NewAccountChangeSet()
	if err := acc.Add(make([]byte, 20), []byte{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Update(ctx, func(tx kv.RwTx) error {
		if err := snapshot.SaveSnapshot(tx, &snapshot.Meta{BlockNumber: 5}); err != nil {
			return err
		}
		if err := changeset.WriteStaged(tx, 3, acc, changeset.NewStorageChangeSet()); err != nil {
			return err
		}
		return changeset.WriteHistoryLag(tx, changeset.HistoryLag{From: 3, To: 3})
	}); err != nil {
		t.Fatal(err)
	}

	info := func() int {
		client, server := newSnapshotStreamPair(t, fp)
		defer client.Close()
		errc := make(chan error, 1)
		go func() {
			errc <- svc.snapshotInfoRPCHandler(ctx, &sync_pb.GetSnapshotInfoRequest{}, server)
		}()
		code, msg, err := ReadStatusCode(client, fp.Encoding())
		if err != nil || code != responseCodeSuccess {
			t.Fatalf("info status %d %q %v", code, msg, err)
		}
		resp := &sync_pb.SnapshotInfoResponse{}
		if err := fp.Encoding().DecodeWithMaxLength(client, resp); err != nil {
			t.Fatal(err)
		}
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
		return len(resp.Snapshots)
	}
	changeSets := func() (uint8, string) {
		client, server := newSnapshotStreamPair(t, fp)
		defer client.Close()
		go func() {
			_ = svc.changeSetRangeRPCHandler(ctx, &sync_pb.GetChangeSetRangeRequest{FromBlock: 1, ToBlock: 10}, server)
		}()
		code, msg, err := ReadStatusCode(client, fp.Encoding())
		if err != nil {
			t.Fatal(err)
		}
		return code, msg
	}
	accounts := func() (uint8, string) {
		client, server := newSnapshotStreamPair(t, fp)
		defer client.Close()
		go func() {
			_ = svc.snapshotAccountRangeRPCHandler(ctx, &sync_pb.GetSnapshotAccountRangeRequest{SnapshotBlock: 5}, server)
		}()
		code, msg, err := ReadStatusCode(client, fp.Encoding())
		if err != nil {
			t.Fatal(err)
		}
		return code, msg
	}

	// Before the backfill.
	if n := info(); n != 0 {
		t.Fatalf("advertised %d snapshots during the history gap", n)
	}
	if code, msg := changeSets(); code == responseCodeSuccess || !strings.Contains(msg, "history not yet available") {
		t.Fatalf("changeset range during the gap: code %d %q", code, msg)
	}
	if code, msg := accounts(); code == responseCodeSuccess || !strings.Contains(msg, "history not yet available") {
		t.Fatalf("account range during the gap: code %d %q", code, msg)
	}

	// The backfill completes.
	if err := db.Update(ctx, func(tx kv.RwTx) error {
		if _, err := changeset.RestoreStaged(tx, 3); err != nil {
			return err
		}
		return changeset.DeleteHistoryLag(tx)
	}); err != nil {
		t.Fatal(err)
	}
	if n := info(); n != 1 {
		t.Fatalf("advertised %d snapshots after the backfill, want 1", n)
	}
	if code, msg := changeSets(); code != responseCodeSuccess {
		t.Fatalf("changeset range after the backfill: code %d %q", code, msg)
	}
	if code, msg := accounts(); code != responseCodeSuccess {
		t.Fatalf("account range after the backfill: code %d %q", code, msg)
	}
}
