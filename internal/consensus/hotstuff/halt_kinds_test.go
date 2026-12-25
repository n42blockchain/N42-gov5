// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"os"
	"strings"
	"testing"
)

// Halts of two kinds are both in the file, whichever comes first, and each once.
func TestHaltFileHasEachKind(t *testing.T) {
	fork := func(s *Service, dir string) {
		s.writeHalt(s.newHalt(s.haltOnTwoChains(), dir, "two chains here", "", nil, nil), true)
	}
	own := func(s *Service, dir string) {
		s.haltInMemory()
		if !s.recordHalt(kindHalt{dir, "a second signer here", secondSignerMeaning}) {
			t.Fatal("not on disk")
		}
	}
	for name, order := range map[string][]func(*Service, string){"the fork first": {fork, own, fork, own}, "the other first": {own, fork, own, fork}} {
		dir := t.TempDir()
		s := &Service{ctx: context.Background()}
		for _, halt := range order {
			halt(s, dir)
		}
		body, err := os.ReadFile(SafetyHaltFilePath(dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"two chains here", forkHaltMark, "a second signer here", secondSignerMeaning} {
			if n := strings.Count(string(body), want); n != 1 {
				t.Errorf("%s: %q is there %d times in %q", name, want, n, body)
			}
		}
		if !s.SafetyHalted() || s.EvidenceUnwritten() {
			t.Errorf("%s: halted %v, unwritten %v", name, s.SafetyHalted(), s.EvidenceUnwritten())
		}
	}
}

// A halt of any kind that is not on disk yet is held evidence.
func TestHaltOfAnotherKindIsEvidenceUntilWritten(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, dir := &Service{ctx: ctx}, t.TempDir()+"/later"
	if s.recordHalt(kindHalt{dir, "evidence", ownExecutionMeaning}) || !s.EvidenceUnwritten() {
		t.Fatal("no directory, and the halt counts as written")
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !s.writeKindsAgain() || s.EvidenceUnwritten() {
		t.Fatal("not written once the directory is there")
	}
}
