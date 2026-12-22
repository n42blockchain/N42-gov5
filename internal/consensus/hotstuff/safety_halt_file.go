// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The durable side of the safety halt (safety_halt.go). A restart does not
// reliably meet the conflicting commit again, so without a record it would
// bring a halted node back into the vote. The file is the halt: a node that
// finds it starts halted, until an operator moves it out of the datadir.

package hotstuff

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/n42blockchain/N42/log"
)

// SafetyHaltFileName is the halt file's name in the node's datadir.
const SafetyHaltFileName = "hotstuff-safety-halt"

// SafetyHaltFilePath is the halt file's path in dataDir.
func SafetyHaltFilePath(dataDir string) string {
	return filepath.Join(dataDir, SafetyHaltFileName)
}

// writeSafetyHaltFile records the halt in dataDir and makes it durable: the
// file is synced, then the directory entry. An existing file is kept, the
// first conflict is the evidence; its mere presence is the halt.
func writeSafetyHaltFile(dataDir, evidence string) error {
	if dataDir == "" {
		return errors.New("no datadir configured for the safety halt file")
	}
	f, err := os.OpenFile(SafetyHaltFilePath(dataDir), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(f, "time: %s\n%s\n"+
		"A verified CommitQC named a block that does not extend this node's committed chain.\n"+
		"The node starts halted while this file exists: it neither votes nor produces.\n"+
		"Move the file out of the datadir only after deciding which chain is correct.\n",
		time.Now().UTC().Format(time.RFC3339), evidence)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err
	}
	dir, err := os.Open(dataDir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// restoreSafetyHalt halts the node when dataDir holds the halt file, or when
// its presence cannot be determined (treated as present).
func (s *Service) restoreSafetyHalt(dataDir string) {
	if dataDir == "" {
		return
	}
	path := SafetyHaltFilePath(dataDir)
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	body, rerr := os.ReadFile(path)
	s.safetyHalted.Store(true)
	metricSafetyHalted.Set(1)
	log.Error("hotstuff: STARTING HALTED -- an earlier run met a conflicting commit. This node neither votes nor "+
		"produces. Operator action required: decide which chain is correct, then move the file out of the datadir and restart.",
		"file", path, "err", errors.Join(err, rerr), "evidence", string(body))
}
