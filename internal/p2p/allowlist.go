// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Profile-1 validator connection allowlist (consensus gossip-flood fix,
// phase 1; RULING-flood-phase1-connection-allowlist-2026-12-16).
//
// A Profile-1 validator accepts and dials connections only with configured
// peer ids: the consensus members (--consensus.member-peers), the operator's
// own relays and followers (--p2p.allow-peers), and, added automatically,
// the static peers (--p2p.peer) and the relay node (--p2p.relay-node). The
// check is in the connection gater (InterceptPeerDial, InterceptAddrDial,
// InterceptSecured), by peer id, never by IP. A refused peer has no
// connection, so no stream: no gossip, no IDONTWANT, no pubsub seen-cache
// entry, no sync or req/resp, no direct consensus stream.
//
// A validator with no member and no allow-peer id configured (the frozen
// launchers pass none) starts without the allowlist, as before, and logs an
// ERROR line every allowlistEmptyEvery with the gauge
// p2p_connection_allowlist_empty set to 1. A configured member unconnected
// for longer than allowlistStaleAfter is logged as an ERROR line naming the
// member (its validator index when the entry gives one) and its peer id (a
// stale peer id is the expected operator mistake), again every
// allowlistStaleAfter while it lasts. A refused inbound connection is logged
// at WARN with the peer id, at most once per peer per allowlistRefusedEvery
// and allowlistRefusedMax lines per interval over all peers.
//
// Followers and other non-validators never call SetConnectionAllowlist and
// are unaffected.

var (
	allowlistEmptyEvery   = time.Minute
	allowlistStaleAfter   = 60 * time.Second
	allowlistWatchEvery   = 5 * time.Second
	allowlistRefusedEvery = time.Minute
	allowlistRefusedMax   = 32
	allowlistEmptyGauge   = promauto.NewGauge(prometheus.GaugeOpts{Name: "p2p_connection_allowlist_empty", Help: "1 when a Profile-1 validator runs without a connection allowlist"})
	allowlistSizeGauge    = promauto.NewGauge(prometheus.GaugeOpts{Name: "p2p_connection_allowlist_size", Help: "Peer ids on the Profile-1 validator connection allowlist"})
	allowlistStaleGauge   = promauto.NewGauge(prometheus.GaugeOpts{Name: "p2p_connection_allowlist_members_unconnected", Help: "Configured consensus members unconnected for longer than 60 s"})
	allowlistRefusedTotal = promauto.NewCounter(prometheus.CounterOpts{Name: "p2p_connection_allowlist_refused_total", Help: "Connections and dials refused by the Profile-1 validator connection allowlist"})
)

// allowlistEmptyMsg is the ERROR line of a Profile-1 validator without a
// list: until it has one, runbook R7 (docs/CHAIN94_OPERATOR_RULES.md) is
// what keeps non-members off its consensus ports.
const allowlistEmptyMsg = "p2p: Profile-1 validator runs WITHOUT a connection allowlist, any peer can connect: " +
	"its consensus ports must stay closed to non-members (runbook R7) until --consensus.member-peers/--p2p.allow-peers are set"

// connAllowlist is the immutable allowlist installed by
// SetConnectionAllowlist.
type connAllowlist struct {
	ids     map[peer.ID]struct{}
	members []peer.ID
	labels  map[peer.ID]string // member -> "validator 3" / "member entry 2"
}

// ParsePeerIDs parses peer ids given as bare ids or multiaddrs ending in
// /p2p/<id>; entries may be comma-separated. Duplicates are dropped.
func ParsePeerIDs(entries []string) ([]peer.ID, error) {
	var out []peer.ID
	seen := make(map[peer.ID]struct{})
	for _, raw := range entries {
		for _, e := range strings.Split(raw, ",") {
			e = strings.TrimSpace(e)
			if e == "" {
				continue
			}
			var id peer.ID
			if strings.HasPrefix(e, "/") {
				addr, err := ma.NewMultiaddr(e)
				if err != nil {
					return nil, fmt.Errorf("peer %q: %w", e, err)
				}
				ai, err := peer.AddrInfoFromP2pAddr(addr)
				if err != nil {
					return nil, fmt.Errorf("peer %q names no peer id: %w", e, err)
				}
				id = ai.ID
			} else {
				d, err := peer.Decode(e)
				if err != nil {
					return nil, fmt.Errorf("peer %q: %w", e, err)
				}
				id = d
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

// SetConnectionAllowlist turns the Profile-1 validator connection allowlist
// on. members are the consensus member peer ids (watched for staleness),
// labels names each in the ERROR lines (the node passes "validator <i>" for
// an "<i>=<id>" entry, else "member entry <k>"); extra are the operator's
// relays and followers. The static peers and the
// relay node are added. With neither members nor extra the allowlist stays
// off and an ERROR line is logged every allowlistEmptyEvery. Call it once,
// before Start; connections already open to peers off the list are closed.
func (s *Service) SetConnectionAllowlist(members []peer.ID, labels map[peer.ID]string, extra []peer.ID) {
	self := s.selfID()
	if len(members) == 0 && len(extra) == 0 {
		allowlistEmptyGauge.Set(1)
		allowlistSizeGauge.Set(0)
		s.allowlistError(allowlistEmptyMsg)
		s.goEvery(allowlistEmptyEvery, func(time.Time) { s.allowlistError(allowlistEmptyMsg) })
		return
	}
	a := &connAllowlist{ids: make(map[peer.ID]struct{}), labels: labels}
	add := func(id peer.ID) {
		if id != "" && id != self {
			a.ids[id] = struct{}{}
		}
	}
	for _, id := range members {
		add(id)
		if id != self {
			a.members = append(a.members, id)
		}
	}
	for _, id := range extra {
		add(id)
	}
	for id := range s.protectedPeers {
		add(id)
	}
	if s.cfg != nil && s.cfg.RelayNodeAddr != "" {
		if ai, err := MakePeer(s.cfg.RelayNodeAddr); err == nil {
			add(ai.ID)
		}
	}
	s.allowlist.Store(a)
	allowlistEmptyGauge.Set(0)
	allowlistSizeGauge.Set(float64(len(a.ids)))
	log.Info("p2p: Profile-1 validator connection allowlist on", "peers", len(a.ids), "members", len(a.members),
		"self", self.String())
	if s.host != nil {
		for _, pid := range s.host.Network().Peers() {
			if !s.allowedByList(pid) {
				_ = s.host.Network().ClosePeer(pid)
			}
		}
	}
	s.reportUndialledMembers(a)
	s.watchAllowlistMembers(a, time.Now())
}

const (
	allowlistNoMembersMsg = "p2p: connection allowlist on but no members listed (--consensus.member-peers is empty): " +
		"the other validators are refused unless they are --p2p.peer static peers"
	allowlistNoDialMsg = "p2p: consensus members with no dial address: with the allowlist on, discovery is off and a member " +
		"is dialled only if it is a --p2p.peer static peer; two members that each wait for the other to dial never connect"
)

// reportUndialledMembers logs, at start, the operator mistakes the
// allowlist turns into silent isolation: a list with no consensus member
// (only --p2p.allow-peers), and members that are not --p2p.peer static
// peers. Discovery is off with the list on (discoveryEnabled), so the
// static peers are the only addresses this node dials; the member list
// gives identities only, never addresses (a multiaddr in an entry is
// parsed for its peer id). A member missing here stays unconnected unless
// it dials in, and the stale-member ERROR then repeats every
// allowlistStaleAfter.
func (s *Service) reportUndialledMembers(a *connAllowlist) {
	if len(a.members) == 0 {
		s.allowlistError(allowlistNoMembersMsg)
		return
	}
	var missing []string
	for _, id := range a.members {
		if _, ok := s.protectedPeers[id]; ok {
			continue
		}
		label := a.labels[id]
		if label == "" {
			label = "member"
		}
		missing = append(missing, label+"="+id.String())
	}
	if len(missing) > 0 {
		s.allowlistError(allowlistNoDialMsg, "members", strings.Join(missing, ","))
	}
}

// allowedByList reports whether the connection allowlist (if on) admits
// pid, counting a refusal.
func (s *Service) allowedByList(pid peer.ID) bool {
	return s.allowedByListDir(pid, network.DirOutbound)
}

// allowedByListDir is allowedByList; a refused inbound connection is also
// logged (noteRefusedInbound).
func (s *Service) allowedByListDir(pid peer.ID, dir network.Direction) bool {
	a := s.allowlist.Load()
	if a == nil {
		return true
	}
	if _, ok := a.ids[pid]; ok {
		return true
	}
	s.allowlistRefused.Add(1)
	allowlistRefusedTotal.Inc()
	if dir == network.DirInbound {
		s.noteRefusedInbound(pid, time.Now())
	}
	return false
}

// noteRefusedInbound logs a refused inbound peer at WARN: at most once per
// peer per allowlistRefusedEvery, and allowlistRefusedMax lines per
// interval over all peers, so many peer ids cannot fill the log either.
func (s *Service) noteRefusedInbound(pid peer.ID, now time.Time) {
	s.allowlistWarnMu.Lock()
	if s.allowlistWarned == nil {
		s.allowlistWarned = make(map[peer.ID]time.Time)
	}
	if now.Sub(s.allowlistWarnWindow) >= allowlistRefusedEvery {
		s.allowlistWarnWindow, s.allowlistWarnLines = now, 0
		for id, at := range s.allowlistWarned {
			if now.Sub(at) >= allowlistRefusedEvery {
				delete(s.allowlistWarned, id)
			}
		}
	}
	last, seen := s.allowlistWarned[pid]
	ok := (!seen || now.Sub(last) >= allowlistRefusedEvery) && s.allowlistWarnLines < allowlistRefusedMax
	if ok {
		s.allowlistWarned[pid] = now
		s.allowlistWarnLines++
	}
	s.allowlistWarnMu.Unlock()
	if ok {
		s.allowlistWarn("p2p: refused an inbound connection from a peer off the allowlist", "peer", pid.String())
	}
}

// watchAllowlistMembers logs an ERROR line for each configured member
// unconnected for longer than allowlistStaleAfter, repeated every
// allowlistStaleAfter while it lasts.
func (s *Service) watchAllowlistMembers(a *connAllowlist, start time.Time) {
	if s.host == nil || len(a.members) == 0 {
		return
	}
	since := make(map[peer.ID]time.Time, len(a.members))
	logged := make(map[peer.ID]time.Time, len(a.members))
	for _, id := range a.members {
		since[id] = start
	}
	staleAfter := allowlistStaleAfter // read once: the watcher outlives a test's restore
	s.goEvery(allowlistWatchEvery, func(now time.Time) {
		stale := 0
		for _, id := range a.members {
			if s.host.Network().Connectedness(id) == network.Connected {
				since[id] = now
				delete(logged, id)
				continue
			}
			down := now.Sub(since[id])
			if down <= staleAfter {
				continue
			}
			stale++
			if last, ok := logged[id]; ok && now.Sub(last) < staleAfter {
				continue
			}
			logged[id] = now
			label := a.labels[id]
			if label == "" {
				label = "member"
			}
			s.allowlistError("p2p: configured consensus member not connected; check its peer id",
				"member", label, "peer", id.String(), "for", down.Round(time.Second))
		}
		allowlistStaleGauge.Set(float64(stale))
	})
}

// discoveryEnabled reports whether Start runs discv5: as main (not
// --p2p.no-discovery) unless the connection allowlist is on. With the list
// on, every peer discv5 found would be refused at the dial anyway, and the
// listener would only keep a public unauthenticated UDP port open and
// publish this validator's ENR (address and ports); so discovery is forced
// off, with one INFO line. Peer scoring (peerScoringEnabled) still follows
// the flag only.
func (s *Service) discoveryEnabled() bool {
	if s.cfg.NoDiscovery {
		return false
	}
	if s.allowlist.Load() != nil {
		log.Info("p2p: discovery off because the connection allowlist is on (no discv5 UDP listener, no ENR published)")
		return false
	}
	return true
}

// goEvery runs fn every d until the service context ends.
func (s *Service) goEvery(d time.Duration, fn func(now time.Time)) {
	if s.ctx == nil {
		return
	}
	go func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case now := <-t.C:
				fn(now)
			}
		}
	}()
}

// allowlistWarn logs an allowlist WARN line (through allowlistWarnLog when
// a test set it).
func (s *Service) allowlistWarn(msg string, ctx ...interface{}) {
	if f := s.allowlistWarnLog; f != nil {
		f(msg, ctx...)
		return
	}
	log.Warn(msg, ctx...)
}

// allowlistError logs an allowlist ERROR line (through allowlistLog when a
// test set it).
func (s *Service) allowlistError(msg string, ctx ...interface{}) {
	if f := s.allowlistLog; f != nil {
		f(msg, ctx...)
		return
	}
	log.Error(msg, ctx...)
}

func (s *Service) selfID() peer.ID {
	if s.host == nil {
		return ""
	}
	return s.host.ID()
}

// allowlistState is the allowlist bookkeeping kept on Service.
type allowlistState struct {
	allowlist        atomic.Pointer[connAllowlist]
	allowlistRefused atomic.Uint64
	// allowlistLog replaces log.Error for the allowlist's ERROR lines
	// (tests); set before SetConnectionAllowlist.
	allowlistLog     func(msg string, ctx ...interface{})
	allowlistWarnLog func(msg string, ctx ...interface{})

	// Refused-inbound WARN limiter (noteRefusedInbound).
	allowlistWarnMu     sync.Mutex
	allowlistWarned     map[peer.ID]time.Time
	allowlistWarnWindow time.Time
	allowlistWarnLines  int
}

// guardTrustedPeer reports a peer the node chose: on the connection
// allowlist (when it is on) or a static peer. The consensus gossip guard
// starts such a peer's bucket full and never puts it in the overflow
// entry (third review NS2).
func (s *Service) guardTrustedPeer(pid peer.ID) bool {
	if _, ok := s.protectedPeers[pid]; ok {
		return true
	}
	a := s.allowlist.Load()
	if a == nil {
		return false
	}
	_, ok := a.ids[pid]
	return ok
}
