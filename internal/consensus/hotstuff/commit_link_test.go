// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/testlog"
)

func (w *linkWaits) shift(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for h, s := range w.seen {
		s.first = s.first.Add(-d)
		w.seen[h] = s
	}
}

type failingChain struct{ err error }

func (c *failingChain) CommitToCanonical(types.Hash) error { return c.err }

// Commits that wait for one missing header are an ERROR after three minutes, once,
// and it names the header; on a member, on a follower and in its catch-up. The next
// block that waits for the same header adds no line.
func TestMissingHeaderIsAnError(t *testing.T) {
	missing := types.Hash{0x4d, 0x15}
	err := fmt.Errorf("commit: %w", &consensus.MissingLinkError{Number: 77, Hash: missing})
	s, c := newPendingRig(t)
	now := time.Now()
	hashes := map[byte]types.Hash{}
	for b := byte(1); b <= 2; b++ {
		hashes[b] = pcHeader(t, s, 80+uint64(b), types.Hash{b})
		c.set(hashes[b], err)
	}
	_, f := namesFixture(t, &failingChain{err: err})
	_, g := namesFixture(t, &failingChain{err: err})
	for name, r := range map[string]struct {
		links  *linkWaits
		commit func(b byte)
	}{
		"member": {&s.linkWaits, func(b byte) {
			pcCommit(s, ViewNumber(b), hashes[b])
			now = now.Add(maxPendingCommitPause)
			s.retryDuePendingCommits(now)
		}},
		"follower": {&f.links, func(b byte) { f.commit(ViewNumber(b), types.Hash{b}, nil) }},
		"catch-up": {&g.links, func(b byte) { _ = g.CommitExecuted(types.Hash{b}) }},
	} {
		lines := func(b byte) []string {
			return testlog.Lines(t, "level=error", func() { r.commit(b) })
		}
		if l := lines(1); len(l) != 0 {
			t.Fatalf("%s, at first: %q", name, l)
		}
		r.links.shift(linkWaitAlarm - time.Minute)
		if l := lines(1); len(l) != 0 {
			t.Fatalf("%s, after two minutes: %q", name, l)
		}
		r.links.shift(time.Minute)
		l := lines(2)
		if len(l) != 1 || !strings.Contains(l[0], missing.Hex()) || !strings.Contains(l[0], "missingNumber=77") {
			t.Fatalf("%s, after three minutes: %q", name, l)
		}
		for b := byte(1); b <= 2; b++ {
			if l := lines(b); len(l) != 0 {
				t.Fatalf("%s, again: %q", name, l)
			}
		}
	}
}
