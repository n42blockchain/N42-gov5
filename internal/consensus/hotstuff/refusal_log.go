// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Rate-limited logging of refused inbound consensus messages.
//
// A flooding peer must not be able to fill the disk through our logs (one
// n42-26 flooder wrote 47 MB of ERROR lines in 2.5 min). Every refused,
// ignored or invalid inbound consensus message -- non-member, over budget,
// malformed, out-of-range field, bad signature, invalid embedded
// certificate -- on gossip, /hotstuff_direct and AM42 is counted per reason
// (a Prometheus counter) and logged at most once per peer per interval, the
// line carrying the per-reason counts since that peer's previous line. A
// global cap bounds the lines per interval over all peers, so many peer ids
// cannot multiply the volume either.

package hotstuff

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/log"
)

// Refusal reasons.
const (
	refuseNonMember  = "nonmember"
	refuseOverBudget = "over_budget"
	refuseMalformed  = "malformed" // snappy / SSZ / envelope decode
	refuseFields     = "fields"    // AM36 stateless field checks
	refuseSignature  = "bad_signature"
	refuseInvalid    = "invalid" // other verified refusals (embedded QC/TC)
	refuseCutOff     = "cut_off" // gossip from a peer cut off for failed verifications
)

var refusalCounters = map[string]prometheus.Counter{}

func init() {
	for _, r := range []string{refuseNonMember, refuseOverBudget, refuseMalformed, refuseFields, refuseSignature, refuseInvalid, refuseCutOff} {
		refusalCounters[r] = prometheus.GetOrCreateCounter("hotstuff_inbound_refused_"+r+"_total", false)
	}
}

const (
	// refusalLogInterval: at most one line per peer per interval.
	refusalLogInterval = 10 * time.Second
	// refusalLogGlobalMax: at most this many lines per interval, all peers.
	refusalLogGlobalMax = 32
	// refusalLogPeersMax bounds the per-peer table; above it, peers idle
	// for refusalLogIdle are pruned.
	refusalLogPeersMax = 4096
	refusalLogIdle     = time.Minute
)

type refusalPeer struct {
	lastLine time.Time
	lastSeen time.Time
	counts   map[string]uint64
	via      string
	lastErr  string
}

// refusalLogger is the per-peer rate-limited refusal log. The zero value is
// ready; logf and now default to log.Warn and time.Now.
type refusalLogger struct {
	mu          sync.Mutex
	peers       map[peer.ID]*refusalPeer
	windowStart time.Time
	windowLines int
	suppressed  uint64 // lines withheld by the global cap since the last line
	logf        func(msg string, ctx ...interface{})
	now         func() time.Time
}

// note records one refused message from pid and logs a line if pid's
// interval has passed (and the global cap allows).
func (r *refusalLogger) note(pid peer.ID, reason, via string, err error) {
	if c := refusalCounters[reason]; c != nil {
		c.Inc()
	}
	now := time.Now()
	if r.now != nil {
		now = r.now()
	}
	r.mu.Lock()
	if r.peers == nil {
		r.peers = make(map[peer.ID]*refusalPeer)
	}
	p := r.peers[pid]
	if p == nil {
		if len(r.peers) >= refusalLogPeersMax {
			for id, q := range r.peers {
				if now.Sub(q.lastSeen) >= refusalLogIdle {
					delete(r.peers, id)
				}
			}
		}
		p = &refusalPeer{counts: make(map[string]uint64)}
		r.peers[pid] = p
	}
	p.lastSeen = now
	p.counts[reason]++
	p.via = via
	if err != nil {
		p.lastErr = err.Error()
	}
	if !p.lastLine.IsZero() && now.Sub(p.lastLine) < refusalLogInterval {
		r.mu.Unlock()
		return
	}
	if now.Sub(r.windowStart) >= refusalLogInterval {
		r.windowStart, r.windowLines = now, 0
	}
	if r.windowLines >= refusalLogGlobalMax {
		// Keep the counts; this peer gets its line in a later window.
		r.suppressed++
		r.mu.Unlock()
		return
	}
	r.windowLines++
	p.lastLine = now
	counts := formatRefusalCounts(p.counts)
	p.counts = make(map[string]uint64)
	lastVia, lastErr, suppressed := p.via, p.lastErr, r.suppressed
	r.suppressed = 0
	r.mu.Unlock()

	logf := r.logf
	if logf == nil {
		logf = log.Warn
	}
	ctx := []interface{}{"peer", pid, "refused", counts, "via", lastVia, "interval", refusalLogInterval}
	if lastErr != "" {
		ctx = append(ctx, "lastErr", lastErr)
	}
	if suppressed > 0 {
		ctx = append(ctx, "linesSuppressed", suppressed)
	}
	logf("hotstuff: refused inbound consensus messages", ctx...)
}

func formatRefusalCounts(m map[string]uint64) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(parts, ",")
}

// keyedLogLimiter bounds the engine's refusal lines, which do not know the
// delivering peer (the engine sees only the decoded message): at most one
// line per key per interval, carrying the number withheld since the last
// one. Keys are the message text, or text plus a validator index where one
// line per signer is wanted.
type keyedLogLimiter struct {
	mu   sync.Mutex
	keys map[string]*keyedLogEntry
	now  func() time.Time
}

type keyedLogEntry struct {
	last       time.Time
	suppressed uint64
}

// keyedLogMax bounds the key table (keys are code-chosen; the bound only
// guards a per-signer key against a huge validator index).
const keyedLogMax = 4096

// allow reports whether a line for key may be written now, and how many
// were withheld since the previous one.
func (l *keyedLogLimiter) allow(key string, interval time.Duration) (bool, uint64) {
	now := time.Now()
	if l.now != nil {
		now = l.now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.keys == nil {
		l.keys = make(map[string]*keyedLogEntry)
	}
	e := l.keys[key]
	if e == nil {
		if len(l.keys) >= keyedLogMax {
			for k, v := range l.keys {
				if now.Sub(v.last) >= refusalLogIdle {
					delete(l.keys, k)
				}
			}
			if len(l.keys) >= keyedLogMax {
				return false, 0
			}
		}
		e = &keyedLogEntry{}
		l.keys[key] = e
	}
	if !e.last.IsZero() && now.Sub(e.last) < interval {
		e.suppressed++
		return false, 0
	}
	e.last = now
	s := e.suppressed
	e.suppressed = 0
	return true, s
}

// engineRefusalLog limits the engine's per-message refusal lines.
var engineRefusalLog keyedLogLimiter

// engineRefusalLogf is the writer for engineRefusalLog lines (tests swap it).
var engineRefusalLogf = log.Warn

// warnRefusal counts an engine-side refusal under reason and writes msg at
// most once per refusalLogInterval, with the count withheld since the last
// line.
func warnRefusal(reason, msg string, ctx ...interface{}) {
	if c := refusalCounters[reason]; c != nil {
		c.Inc()
	}
	ok, suppressed := engineRefusalLog.allow(msg, refusalLogInterval)
	if !ok {
		return
	}
	if suppressed > 0 {
		ctx = append(ctx, "suppressedSinceLast", suppressed)
	}
	engineRefusalLogf(msg, ctx...)
}
