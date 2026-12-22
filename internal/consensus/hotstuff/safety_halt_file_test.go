// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
)

func haltByConflict(s *Service, producer *hsTOutputProducer, incoming types.Hash) {
	producer.canonErr = &consensus.ConflictingCommitError{
		Target: incoming, TargetNumber: 9, Height: 9,
		Committed: types.HexToHash("0xaa"), Incoming: incoming,
		CommittedHead: types.HexToHash("0xaa"), CommittedHeadNumber: 9,
	}
	s.handleOutput(EngineOutput{Type: OutputBlockCommitted, View: 12, Hash: incoming}, time.Time{})
}

// A halt survives the restart: the next service on the datadir starts halted,
// and moving the file away lets the one after it take part again.
func TestSafetyHaltSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s, _, producer := hsTNewOutputService(t)
	s.engine.SetDataDir(dir)
	incoming := types.HexToHash("0xbb")
	haltByConflict(s, producer, incoming)
	body, err := os.ReadFile(SafetyHaltFilePath(dir))
	if err != nil || !strings.Contains(string(body), incoming.Hex()) {
		t.Fatalf("halt file: err %v, body %q", err, body)
	}

	restart := func() (*Service, *hsTOutputProducer) {
		s2, _, p2 := hsTNewOutputService(t)
		s2.ctx, s2.cancel = context.WithCancel(context.Background())
		s2.engine.SetDataDir(dir)
		if err := s2.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s2.Stop)
		return s2, p2
	}
	s2, p2 := restart()
	if !s2.SafetyHalted() {
		t.Fatal("restarted node is not halted")
	}
	s2.triggerBlockProduction(13, types.HexToHash("0xaa"))
	if len(p2.triggered) != 0 {
		t.Fatal("restarted halted node produced a block")
	}
	if !s2.haltDropsOutput(EngineOutput{Type: OutputBroadcast, Message: &ConsensusMsg{Type: MsgVote}}) {
		t.Fatal("restarted halted node would vote")
	}

	if err := os.Rename(SafetyHaltFilePath(dir), SafetyHaltFilePath(dir)+".moved"); err != nil {
		t.Fatal(err)
	}
	if s3, _ := restart(); s3.SafetyHalted() {
		t.Fatal("node halted although the file was moved away")
	}
}

// The first conflict is the evidence; a later one does not overwrite it.
func TestSafetyHaltFileKeepsTheFirstEvidence(t *testing.T) {
	dir := t.TempDir()
	for _, e := range []string{"first", "second"} {
		if err := writeSafetyHaltFile(dir, e); err != nil {
			t.Fatal(err)
		}
	}
	body, err := os.ReadFile(SafetyHaltFilePath(dir))
	if err != nil || !strings.Contains(string(body), "first") || strings.Contains(string(body), "second") {
		t.Fatalf("err %v, body %q", err, body)
	}
}

// Anything at the file's place halts, even when it cannot be read as a file.
func TestSafetyHaltUnreadableFileHalts(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(SafetyHaltFilePath(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	s, _, _ := hsTNewOutputService(t)
	s.restoreSafetyHalt(dir)
	if !s.SafetyHalted() {
		t.Fatal("unreadable halt file did not halt the node")
	}
}
