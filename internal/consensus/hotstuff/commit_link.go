// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"errors"
	"sync"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
)

const (
	// linkWaitAlarm is how long commits wait for one missing header before that is
	// an ERROR.
	linkWaitAlarm = 3 * time.Minute
	// linkWaitForget ends the memory of a header no commit waited for meanwhile.
	linkWaitForget = 5 * time.Minute
	maxLinkWaits   = 256
)

// linkWaits remembers since when commits fail for want of a header between their
// block and the committed head. The time belongs to the header: each block above it
// waits for the same one, and a single commit may be forgotten sooner. The zero
// value is ready.
type linkWaits struct {
	mu   sync.Mutex
	seen map[types.Hash]linkWait
	rare consensus.RareLog
}

type linkWait struct{ first, last time.Time }

// note takes the result of a commit of hash at now.
func (w *linkWaits) note(hash types.Hash, err error, now time.Time) {
	var missing *consensus.MissingLinkError
	if !errors.As(err, &missing) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.seen[missing.Hash]
	if !ok || now.Sub(s.last) > linkWaitForget {
		s = linkWait{first: now}
		for h, o := range w.seen {
			if now.Sub(o.last) > linkWaitForget {
				delete(w.seen, h)
			}
		}
		if len(w.seen) >= maxLinkWaits {
			return
		}
		if w.seen == nil {
			w.seen = make(map[types.Hash]linkWait)
		}
	}
	s.last = now
	w.seen[missing.Hash] = s
	if waited := now.Sub(s.first); waited >= linkWaitAlarm && w.rare.Due(missing.Hash) {
		log.Error("hotstuff: commits wait for a header that is missing here, and the committed head stands still; "+
			"if this goes on, this data directory must be repaired or synced again",
			"missing", missing.Hash.Hex(), "missingNumber", missing.Number, "commit", hash, "waited", waited.Round(time.Second))
	}
}
