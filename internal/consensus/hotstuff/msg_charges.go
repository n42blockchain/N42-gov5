// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/log"
)

// chargeLogEvery: the charges of this time make one log line.
const chargeLogEvery = time.Minute

// checkCharges is what one peer, or all strangers together, were charged since
// the last line: how many failed checks, and the time they took by the clock.
// last is the peer charged last.
type checkCharges struct {
	count uint64
	cost  time.Duration
	last  peer.ID
}

// noteChargeLocked counts a charge and names its peer in the next line, also when
// none of its messages has to wait. The first charge after a line starts the time
// of the next one, so a node without charges writes nothing. Strangers have one
// entry: their number is not bounded.
func (b *checkBudget) noteChargeLocked(from peer.ID, cost time.Duration) {
	metricCheckCharges.Inc()
	metricCheckChargedMicros.Add(int(cost.Microseconds()))
	bucket := from
	if b.peers[from] == nil {
		bucket = ""
	}
	if b.charged == nil {
		b.charged = make(map[peer.ID]checkCharges)
		b.after(chargeLogEvery, b.logCharges)
	}
	c := b.charged[bucket]
	b.charged[bucket] = checkCharges{c.count + 1, c.cost + cost, from}
}

func (b *checkBudget) logCharges() {
	b.mu.Lock()
	charged := b.charged
	b.charged = nil
	b.mu.Unlock()
	if len(charged) == 0 {
		return
	}
	names, checks := chargeLine(charged)
	log.Warn("hotstuff: peers charged for false consensus messages", "peers", names, "checks", checks, "within", chargeLogEvery)
}

// chargeLine names the peers, the costliest first.
func chargeLine(charged map[peer.ID]checkCharges) (names string, checks uint64) {
	buckets := make([]peer.ID, 0, len(charged))
	for id, c := range charged {
		buckets = append(buckets, id)
		checks += c.count
	}
	slices.SortFunc(buckets, func(x, y peer.ID) int {
		return cmp.Or(cmp.Compare(charged[y].cost, charged[x].cost), cmp.Compare(x, y))
	})
	parts := make([]string, len(buckets))
	for i, id := range buckets {
		c := charged[id]
		who := c.last.String()
		if id == "" {
			who = "not configured, last " + who
		}
		parts[i] = fmt.Sprintf("%s: %d checks, %v", who, c.count, c.cost.Round(time.Microsecond))
	}
	return strings.Join(parts, "; "), checks
}
