// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The durable AM50 failure marker (design lesson 1): written when a lock
// kept unverified at restore fails a later check on authoritative inputs
// (file and directory fsynced), and checked before the consensus engine is
// built on every start path (HotStuff.InitEngine, Service.Start). A start
// with the marker present is refused until an operator removes it.

package hotstuff

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// RestoreFailureMarkerName is the marker's file name in the node's datadir.
const RestoreFailureMarkerName = "hotstuff-am50-restore-failure"

// ErrRestoreFailureMarker refuses a start whose datadir holds the marker.
var ErrRestoreFailureMarker = errors.New("hotstuff: AM50 restore-failure marker present, refusing to start")

// RestoreFailureMarkerPath is the marker's path in dataDir.
func RestoreFailureMarkerPath(dataDir string) string {
	return filepath.Join(dataDir, RestoreFailureMarkerName)
}

// CheckRestoreFailureMarker refuses (ErrRestoreFailureMarker) when dataDir
// holds the marker, or when its presence cannot be determined (treated as
// present). An empty dataDir has no marker.
func CheckRestoreFailureMarker(dataDir string) error {
	if dataDir == "" {
		return nil
	}
	path := RestoreFailureMarkerPath(dataDir)
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		body, _ := os.ReadFile(path)
		return fmt.Errorf("%w: %s (move it out of the datadir only after the consensus state was examined): %s",
			ErrRestoreFailureMarker, path, body)
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("%w: cannot check %s: %v", ErrRestoreFailureMarker, path, err)
	}
}

// WriteRestoreFailureMarker writes the marker into dataDir with reason and
// makes it durable: the file is synced, then the directory entry.
func WriteRestoreFailureMarker(dataDir, reason string) error {
	if dataDir == "" {
		return errors.New("no datadir configured for the AM50 failure marker")
	}
	path := RestoreFailureMarkerPath(dataDir)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(f, "time: %s\nreason: %s\n"+
		"A lock this node kept unverified at a restart (AM50) failed its check against its exact validator set.\n"+
		"The consensus state is corrupt. Examine it before removing this file; the node refuses to start while it exists.\n",
		time.Now().Format(time.RFC3339), reason)
	serr := f.Sync()
	cerr := f.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		return err
	}
	dir, err := os.Open(dataDir)
	if err != nil {
		return err
	}
	serr = dir.Sync()
	cerr = dir.Close()
	return errors.Join(serr, cerr)
}
