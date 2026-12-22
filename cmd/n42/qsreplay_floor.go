// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// qsReplayMarkerName holds the original HotStuffCommittedHead while qs-replay
// has it pinned at the replay base. It exists only for the duration of a run.
const qsReplayMarkerName = "qs-replay-floor.marker"

func qsReplayMarkerPath(datadir string) string {
	return filepath.Join(datadir, qsReplayMarkerName)
}

func writeQsReplayMarker(path string, orig types.Hash) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(fmt.Sprintf("%x\n", orig[:]))
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(tmp)
		return werr
	}
	return os.Rename(tmp, path)
}

func readQsReplayMarker(path string) (types.Hash, bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return types.Hash{}, false, nil
	}
	if err != nil {
		return types.Hash{}, false, err
	}
	h := types.HexToHash(strings.TrimSpace(string(raw)))
	if len(strings.TrimSpace(string(raw))) != 64 {
		return types.Hash{}, true, fmt.Errorf("malformed qs-replay marker %s", path)
	}
	return h, true, nil
}

func restoreCommittedHead(db kv.RwDB, orig types.Hash) error {
	// Background context: the run's context is already cancelled on SIGINT.
	return db.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteHotStuffCommittedHead(tx, orig)
	})
}

// recoverQsReplayMarker restores the committed head recorded by a qs-replay
// run that died without cleaning up (SIGKILL, power loss), then removes the
// marker. A node started on such a datadir before the next qs-replay run still
// sees the pinned floor; run qs-replay once (it restores first) or write the
// marker's hash back by hand.
func recoverQsReplayMarker(ctx context.Context, db kv.RwDB, datadir string) error {
	path := qsReplayMarkerPath(datadir)
	orig, ok, err := readQsReplayMarker(path)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if err := restoreCommittedHead(db, orig); err != nil {
		return fmt.Errorf("recover committed head from %s: %w", path, err)
	}
	fmt.Fprintf(os.Stderr, "qs-replay: restored HotStuffCommittedHead %x from an interrupted earlier run\n", orig[:8])
	return os.Remove(path)
}

// withPinnedFloor pins HotStuffCommittedHead at floor for the duration of
// body and puts the original value back when body returns, fails, panics, or
// the process receives SIGINT/SIGTERM (body's context is cancelled; it must
// stop between blocks). The original is first written to a fsynced marker so a
// SIGKILL or power loss, which no handler can catch, is repaired by the next
// qs-replay run (recoverQsReplayMarker).
func withPinnedFloor(parent context.Context, db kv.RwDB, datadir string, floor types.Hash, body func(ctx context.Context) error) (retErr error) {
	var orig types.Hash
	if err := db.View(parent, func(tx kv.Tx) error {
		orig = rawdb.ReadHotStuffCommittedHead(tx)
		return nil
	}); err != nil {
		return fmt.Errorf("read committed head: %w", err)
	}
	marker := qsReplayMarkerPath(datadir)
	if err := writeQsReplayMarker(marker, orig); err != nil {
		return fmt.Errorf("write recovery marker: %w", err)
	}
	if err := db.Update(parent, func(tx kv.RwTx) error {
		return rawdb.WriteHotStuffCommittedHead(tx, floor)
	}); err != nil {
		os.Remove(marker)
		return fmt.Errorf("pin committed floor: %w", err)
	}
	defer func() {
		if err := restoreCommittedHead(db, orig); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("restore committed head (original %x kept in %s): %w", orig[:], marker, err))
			return
		}
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			retErr = errors.Join(retErr, err)
		}
	}()
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return body(ctx)
}
