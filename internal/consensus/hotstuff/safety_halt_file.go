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

// maxHaltFileLogged bounds what a start logs of the file: it can have many links.
const maxHaltFileLogged = 4096

var errNoHaltDataDir = errors.New("no datadir configured for the safety halt file")

// haltFileRetry is the pause between attempts to write the halt file.
var haltFileRetry = 10 * time.Second

// SafetyHaltFilePath is the halt file's path in dataDir.
func SafetyHaltFilePath(dataDir string) string {
	return filepath.Join(dataDir, SafetyHaltFileName)
}

// writeSafetyHaltFile records the halt in dataDir and makes it durable: the
// file is synced, then the directory entry. An existing file is kept, the
// first conflict is the evidence; its mere presence is the halt. It is
// synced again all the same, since the write that made it may have failed
// half way. links are the lines for the next start (halt_links.go).
func writeSafetyHaltFile(dataDir, evidence, links string) error {
	if dataDir == "" {
		return errNoHaltDataDir
	}
	path := SafetyHaltFilePath(dataDir)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		if f, err = os.Open(path); err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close(), syncHaltDir(dataDir))
	}
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(f, "time: %s\n%s\n"+
		"A verified CommitQC named a block that does not extend this node's committed chain.\n"+
		"The node starts halted while this file exists: it neither votes nor produces,\n"+
		"and it answers no view report request, so a member that lost its record gets no vote floor from it.\n"+
		"Decide which chain is correct before moving the file out of the datadir. The consensus record of this node\n"+
		"may hold the conflicting QC as its lock or its last commit: examine it, and rebuild the node if it was on\n"+
		"the wrong side.\n%s",
		time.Now().UTC().Format(time.RFC3339), evidence, links)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err
	}
	return syncHaltDir(dataDir)
}

func syncHaltDir(dataDir string) error {
	dir, err := os.Open(dataDir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// haltRecord is a halt still to be written.
type haltRecord struct{ dataDir, evidence, links string }

// recordSafetyHalt writes the halt file. A failed write is tried again until
// it succeeds, for the last time when the service stops: until then only this
// process knows that the node must stay halted.
func (s *Service) recordSafetyHalt(evidence string) {
	links := ""
	if ce := s.consensusEngine(); ce != nil {
		ce.mu.Lock()
		links = ce.haltLinks()
		ce.mu.Unlock()
	}
	s.recordSafetyHaltIn(s.engine.DataDir(), evidence, links)
}

func (s *Service) recordSafetyHaltIn(dataDir, evidence, links string) {
	err := writeSafetyHaltFile(dataDir, evidence, links)
	if err == nil {
		return
	}
	log.Error("hotstuff: safety halt NOT recorded on disk: only this process knows that it must stay halted, "+
		"do not restart it", "err", err)
	if errors.Is(err, errNoHaltDataDir) {
		return
	}
	s.haltUnwritten.Store(&haltRecord{dataDir, evidence, links})
	every := haltFileRetry
	go func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(every):
			}
			if s.writeHaltAgain() {
				return
			}
		}
	}()
}

// writeHaltAgain writes a halt that is not on disk yet, and reports whether none is
// left to write.
func (s *Service) writeHaltAgain() bool {
	r := s.haltUnwritten.Load()
	if r == nil {
		return true
	}
	if err := writeSafetyHaltFile(r.dataDir, r.evidence, r.links); err != nil {
		log.Error("hotstuff: safety halt still NOT recorded on disk", "err", err)
		return false
	}
	s.haltUnwritten.Store(nil)
	log.Warn("hotstuff: safety halt recorded on disk after a retry", "file", SafetyHaltFilePath(r.dataDir))
	return true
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
	if ce := s.consensusEngine(); ce != nil {
		ce.takeHaltLinks(string(body))
	}
	log.Error("hotstuff: STARTING HALTED -- an earlier run met a conflicting commit. This node neither votes nor "+
		"produces, and it answers no view report request. Operator action required: decide which chain is correct before the file is moved; it says what else is on disk.",
		"file", path, "err", errors.Join(err, rerr), "evidence", string(body[:min(len(body), maxHaltFileLogged)]))
}
