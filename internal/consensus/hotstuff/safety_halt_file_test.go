// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/testlog"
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

// The file and the log lines of a halt say what is done, in this order: report and leave
// everything as it is, start nothing else with the key; the owner of the chain decides. None
// of them asks the operator to choose a chain or to take the file away.
func TestSafetyHaltTextsSayTheOrder(t *testing.T) {
	dir := t.TempDir()
	s, _, producer := hsTNewOutputService(t)
	s.engine.SetDataDir(dir)
	texts := map[string][]string{}
	line := func(what, begin string, f func()) { texts[what] = testlog.Lines(t, begin, f) }
	line("a conflicting commit", "CONFLICTING COMMIT", func() { haltByConflict(s, producer, types.HexToHash("0xbb")) })
	line("the start", "STARTING HALTED", func() { s.restoreSafetyHalt(dir) })
	s2, _, _ := hsTNewOutputService(t)
	line("a found fork", "HALTED", func() { s2.haltOnFoundFork(t.TempDir())("two certificates") })
	texts["the file"] = []string{haltFileText("two certificates", "")}
	for what, lines := range texts {
		if len(lines) != 1 {
			t.Fatalf("%s: %d texts", what, len(lines))
		}
		text := strings.ToLower(strings.Join(strings.Fields(lines[0]), " "))
		at := 0
		for _, step := range []string{"report this halt", "leave the halt file and the data directory as they are", "start nothing else with this key",
			"the owner of the chain decides which chain is correct",
			"the member stays halted; keep the directory and the evidence file as they are and wait for the owner's written word"} {
			i := strings.Index(text[at:], step)
			if i < 0 {
				t.Fatalf("%s does not say %q in its place: %s", what, step, text)
			}
			at += i
		}
		for _, no := range []string{"determine which", "before restarting", "rebuild", "delete", "move the", "then restart"} {
			if strings.Contains(text, no) {
				t.Fatalf("%s says %q: %s", what, no, text)
			}
		}
	}
}

// The first conflict is the evidence; a later one does not overwrite it.
func TestSafetyHaltFileKeepsTheFirstEvidence(t *testing.T) {
	dir := t.TempDir()
	for _, e := range []string{"first", "second"} {
		if err := writeHaltFile(dir, haltFileText(e, ""), forkHaltMark); err != nil {
			t.Fatal(err)
		}
	}
	body, err := os.ReadFile(SafetyHaltFilePath(dir))
	if err != nil || !strings.Contains(string(body), "first") || strings.Contains(string(body), "second") {
		t.Fatalf("err %v, body %q", err, body)
	}
}

// A write of the file that failed half way is done again, but only over a beginning of its own
// text. What somebody put there since stays, and a file moved away is written anew.
func TestSafetyHaltFileCutOffIsReplaced(t *testing.T) {
	text := haltFileText("the evidence", "")
	for name, tc := range map[string]struct {
		body string
		kept bool
	}{
		"nothing written":  {"", false},
		"cut off":          {text[:len(text)/2], false},
		"all of it":        {text, false},
		"edited since":     {text[:len(text)/2] + "\na note", true},
		"another text":     {"another halt", true},
		"moved away since": {"-", false},
	} {
		dir := t.TempDir()
		if tc.body != "-" {
			if err := os.WriteFile(SafetyHaltFilePath(dir), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		r := &haltRecord{dataDir: dir, evidence: "the evidence", cut: text}
		if err := r.file(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		body, err := os.ReadFile(SafetyHaltFilePath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if tc.kept && string(body) != tc.body || !tc.kept && !strings.HasSuffix(string(body), text[len(text)-60:]) {
			t.Fatalf("%s: file %q", name, body)
		}
	}
	// Without a failed write of its own the file is never replaced.
	dir := t.TempDir()
	if err := os.WriteFile(SafetyHaltFilePath(dir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&haltRecord{dataDir: dir, evidence: "the evidence"}).file(); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(SafetyHaltFilePath(dir)); err != nil || len(body) != 0 {
		t.Fatalf("file %q, %v", body, err)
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

// A halted leader that restarts bound to a block it holds pushes nothing when
// sync reports it caught up; the same node without the halt does.
func TestSafetyHaltStopsCaughtUpRepush(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, halted := range []bool{true, false} {
		_, _, s, p, _ := reproposeServiceAt(t, setup, 5, 1)
		s.safetyHalted.Store(halted)
		s.NotifyCaughtUp()
		if got := len(p.repushed); (got == 0) != halted {
			t.Fatalf("halted %v: %d blocks re-pushed", halted, got)
		}
	}
}

// A halt file that cannot be written is tried again until it is there.
func TestSafetyHaltFileIsRetried(t *testing.T) {
	defer func(d time.Duration) { haltFileRetry = d }(haltFileRetry)
	haltFileRetry = 5 * time.Millisecond
	dir := filepath.Join(t.TempDir(), "missing")
	s, _, producer := hsTNewOutputService(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.ctx = ctx
	s.engine.SetDataDir(dir)
	haltByConflict(s, producer, types.HexToHash("0xbb"))
	if !s.SafetyHalted() {
		t.Fatal("not halted")
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		if _, err := os.Stat(SafetyHaltFilePath(dir)); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("halt file never written")
}
