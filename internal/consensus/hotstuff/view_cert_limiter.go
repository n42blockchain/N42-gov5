package hotstuff

import (
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/log"
)

// viewCertLimiterCap bounds the per-peer map of the view_cert server. It is
// far above G (R2: at least G entries); only an allowed reply is recorded,
// so at most G entries are younger than the interval and pruning entries
// older than it always makes room (a full map never forces a refusal).
const viewCertLimiterCap = 4096

// ViewCertGlobalRate is R2's global bound G = 2(n-1)+8 replies per second
// for a validator set of n.
func ViewCertGlobalRate(n int) int {
	if n < 1 {
		n = 1
	}
	return 2*(n-1) + 8
}

// viewCertLimiter is the R2 server limiter: one reply per peer (libp2p id)
// per interval and at most G replies per interval in total. It serves any
// connected peer: there is no member gate (draft 5).
type viewCertLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	global   func() int // G for the current set
	peers    map[peer.ID]time.Time
	recent   []time.Time // allowed replies within the last interval, oldest first
	cap      int
	now      func() time.Time

	refused    int // refusals since the last refusal log line
	lastLogged time.Time
}

func newViewCertLimiter(interval time.Duration, global func() int) *viewCertLimiter {
	return &viewCertLimiter{interval: interval, global: global, peers: make(map[peer.ID]time.Time),
		cap: viewCertLimiterCap, now: time.Now}
}

// allow reports whether pid may get a reply now; only an allowed reply is
// recorded. reason names the limit that refused it.
func (l *viewCertLimiter) allow(pid peer.ID) (ok bool, reason string) {
	g := l.global()
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if t, seen := l.peers[pid]; seen && now.Sub(t) < l.interval {
		return false, "per-peer"
	}
	for len(l.recent) > 0 && now.Sub(l.recent[0]) >= l.interval {
		l.recent = l.recent[1:]
	}
	if len(l.recent) >= g {
		return false, "global"
	}
	if len(l.peers) >= l.cap {
		for p, t := range l.peers {
			if now.Sub(t) >= l.interval {
				delete(l.peers, p)
			}
		}
	}
	l.peers[pid] = now
	l.recent = append(l.recent, now)
	return true, ""
}

// noteRefusal logs refusals at debug, at most one line per second with the
// count since the previous line (R2: rate-limited refusal logging).
func (l *viewCertLimiter) noteRefusal(pid peer.ID, view uint64, reason string) {
	l.mu.Lock()
	l.refused++
	now := l.now()
	if now.Sub(l.lastLogged) < time.Second {
		l.mu.Unlock()
		return
	}
	n := l.refused
	l.refused, l.lastLogged = 0, now
	l.mu.Unlock()
	log.Debug("hotstuff: view_cert request refused", "peer", pid, "view", view, "reason", reason, "refusedSinceLastLine", n)
}
