package p2p

import (
	"maps"
	"net"
	"runtime"
	"strings"

	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"

	"github.com/n42blockchain/N42/conf"
)

const (
	// Limit for rate limiter when processing new inbound dials.
	ipLimit = 4

	// Burst limit for inbound dials.
	ipBurst = 8

	// High watermark buffer signifies the buffer till which
	// we will handle inbound requests.
	highWatermarkBuffer = 10
)

// isProtectedPeer reports whether pid is a configured static peer or a listed
// consensus member — the permanent mesh of a fixed validator set. Protected peers bypass bad-score
// rejection: a transient scoring episode (status revalidation timeouts under
// import load, rate-limit penalties) must never permanently exile a validator,
// or the mesh only ever degrades until consensus loses quorum. The map is
// populated once in NewService before any connection exists (lock-free reads).
func (s *Service) isProtectedPeer(pid peer.ID) bool {
	if _, ok := s.protectedPeers[pid]; ok {
		return true
	}
	_, ok := s.memberPeers[pid]
	return ok
}

// allProtectedPeers is every id isProtectedPeer is true for.
func (s *Service) allProtectedPeers() map[peer.ID]struct{} {
	all := maps.Clone(s.memberPeers)
	if all == nil {
		all = make(map[peer.ID]struct{}, len(s.protectedPeers))
	}
	maps.Copy(all, s.protectedPeers)
	return all
}

// listedMembers are the peer ids of --consensus.member-peers (<index>=<peer id>
// or <peer id>). An entry that can't be read is left to the node, which refuses
// to start with it.
func listedMembers(entries []string) map[peer.ID]struct{} {
	members := make(map[peer.ID]struct{})
	for _, raw := range entries {
		for _, e := range strings.Split(raw, ",") {
			ids, err := ParsePeerIDs([]string{e[strings.IndexByte(e, '=')+1:]})
			if err != nil {
				continue
			}
			for _, id := range ids {
				members[id] = struct{}{}
			}
		}
	}
	return members
}

// missesProtectedPeer reports whether a protected peer is not connected.
func (s *Service) missesProtectedPeer() bool {
	for _, set := range []map[peer.ID]struct{}{s.protectedPeers, s.memberPeers} {
		for pid := range set {
			if pid != s.host.ID() && s.host.Network().Connectedness(pid) != network.Connected {
				return true
			}
		}
	}
	return false
}

// InterceptPeerDial tests whether we're permitted to Dial the specified peer.
func (s *Service) InterceptPeerDial(pid peer.ID) (allow bool) {
	if !s.allowedByList(pid) {
		return false
	}
	if s.isDenied(pid) {
		return false
	}
	if s.peers.IsBad(pid) && !s.isProtectedPeer(pid) {
		log.Debug("Rejecting dial to bad peer", "peer", pid)
		return false
	}
	return true
}

// InterceptAddrDial tests whether we're permitted to dial the specified
// multiaddr for the given peer.
func (s *Service) InterceptAddrDial(pid peer.ID, m multiaddr.Multiaddr) (allow bool) {
	if !s.allowedByList(pid) {
		return false
	}
	if s.isDenied(pid) {
		return false
	}
	if s.peers.IsBad(pid) && !s.isProtectedPeer(pid) {
		return false
	}
	return filterConnections(s.addrFilter, m)
}

// InterceptAccept checks whether the incidental inbound connection is allowed.
func (s *Service) InterceptAccept(n network.ConnMultiaddrs) (allow bool) {
	// Deny all incoming connections before we are ready
	if !s.started.Load() {
		return false
	}
	if !s.validateDial(n.RemoteMultiaddr()) {
		// Allow other go-routines to run in the event
		// we receive a large amount of junk connections.
		runtime.Gosched()
		log.Trace("Not accepting inbound dial from ip address", "peer", n.RemoteMultiaddr(), "reason", "exceeded dial limit")
		return false
	}
	// The peer id is not known yet. At the limit the handshake is allowed only
	// while a configured peer is missing; InterceptSecured then refuses
	// everybody else.
	if s.isPeerAtLimit(true /* inbound */) && !s.missesProtectedPeer() {
		log.Trace("Not accepting inbound dial", "peer", n.RemoteMultiaddr(), "reason", "at peer limit")
		return false
	}
	return filterConnections(s.addrFilter, n.RemoteMultiaddr())
}

// InterceptSecured tests whether a given connection, now authenticated,
// is allowed. Rejects peers off the Profile-1 validator connection allowlist
// (allowlist.go), bad peers and inbound connections at peer limit. The limit
// does not hold for a configured peer: strangers that came first must not keep
// it out. The exemption adds at most the number of configured peers.
func (s *Service) InterceptSecured(dir network.Direction, pid peer.ID, _ network.ConnMultiaddrs) (allow bool) {
	if !s.allowedByListDir(pid, dir) {
		return false
	}
	if s.isDenied(pid) {
		log.Debug("Rejecting secured connection from denied peer", "peer", pid, "direction", dir)
		return false
	}
	if s.peers.IsBad(pid) && !s.isProtectedPeer(pid) {
		log.Debug("Rejecting secured connection from bad peer", "peer", pid, "direction", dir)
		return false
	}
	if dir == network.DirInbound && !s.isProtectedPeer(pid) && s.isPeerAtLimit(true /* inbound */) {
		log.Debug("Rejecting secured inbound connection", "peer", pid, "reason", "at peer limit")
		return false
	}
	return true
}

// InterceptUpgraded tests whether a fully capable connection is allowed.
func (_ *Service) InterceptUpgraded(_ network.Conn) (allow bool, reason control.DisconnectReason) {
	return true, 0
}

func (s *Service) validateDial(addr multiaddr.Multiaddr) bool {
	ip, err := manet.ToIP(addr)
	if err != nil {
		return false
	}
	// Loopback is exempt from the per-IP inbound rate limit: a local multi-node
	// mesh (all validators on 127.0.0.1) shares one bucket, so a reconnect
	// burst after a transient drop would have the nodes rejecting EACH OTHER
	// ("exceeded dial limit") — and there is no DoS case for the local host.
	if ip.IsLoopback() {
		return true
	}
	return s.ipLimiter.Add(ip.String(), 1) > 0
}

var privateCIDRList = []string{
	// Private ip addresses specified by rfc-1918.
	// See: https://tools.ietf.org/html/rfc1918
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	// Reserved address space for CGN devices, specified by rfc-6598
	// See: https://tools.ietf.org/html/rfc6598
	"100.64.0.0/10",
	// IPv4 Link-Local addresses, specified by rfc-3926
	// See: https://tools.ietf.org/html/rfc3927
	"169.254.0.0/16",
}

// configureFilter looks at the provided allow lists and
// deny lists to appropriately create a filter.
func configureFilter(cfg *conf.P2PConfig) (*multiaddr.Filters, error) {
	addrFilter := multiaddr.NewFilters()

	switch cfg.AllowListCIDR {
	case "public":
		cfg.DenyListCIDR = append(cfg.DenyListCIDR, privateCIDRList...)
	case "private":
		var err error
		if addrFilter, err = privateCIDRFilter(addrFilter, multiaddr.ActionAccept); err != nil {
			return nil, err
		}
	case "":
		// No allow list configured.
	default:
		_, ipnet, err := net.ParseCIDR(cfg.AllowListCIDR)
		if err != nil {
			return nil, err
		}
		addrFilter.AddFilter(*ipnet, multiaddr.ActionAccept)
	}

	for _, cidr := range cfg.DenyListCIDR {
		switch cidr {
		case "private":
			var err error
			if addrFilter, err = privateCIDRFilter(addrFilter, multiaddr.ActionDeny); err != nil {
				return nil, err
			}
		case "public":
			var err error
			if addrFilter, err = privateCIDRFilter(addrFilter, multiaddr.ActionAccept); err != nil {
				return nil, err
			}
		default:
			_, ipnet, err := net.ParseCIDR(cidr)
			if err != nil {
				return nil, err
			}
			if action, _ := addrFilter.ActionForFilter(*ipnet); action == multiaddr.ActionAccept {
				log.Warn("Address is in conflict with previous rule", "address", ipnet.String())
			}
			addrFilter.AddFilter(*ipnet, multiaddr.ActionDeny)
		}
	}
	return addrFilter, nil
}

// privateCIDRFilter applies the given action to all private CIDR ranges.
// It logs a warning if a new rule conflicts with a previously applied rule.
func privateCIDRFilter(addrFilter *multiaddr.Filters, action multiaddr.Action) (*multiaddr.Filters, error) {
	for _, privCidr := range privateCIDRList {
		_, ipnet, err := net.ParseCIDR(privCidr)
		if err != nil {
			return nil, err
		}
		if curAction, found := addrFilter.ActionForFilter(*ipnet); found && curAction != action {
			log.Warn("Address is in conflict with previous rule", "address", ipnet.String())
		}
		addrFilter.AddFilter(*ipnet, action)
	}
	return addrFilter, nil
}

// filterConnections checks IP subnets against the filter. When an allow list
// is configured, only connections from those subnets are permitted. Otherwise,
// connections are allowed unless explicitly blocked.
func filterConnections(f *multiaddr.Filters, a multiaddr.Multiaddr) bool {
	acceptedNets := f.FiltersForAction(multiaddr.ActionAccept)
	if len(acceptedNets) == 0 {
		return !f.AddrBlocked(a)
	}

	ip, err := manet.ToIP(a)
	if err != nil {
		log.Trace("Multiaddress has invalid ip", "err", err)
		return false
	}
	for _, ipnet := range acceptedNets {
		if ipnet.Contains(ip) {
			return true
		}
	}
	return false
}
