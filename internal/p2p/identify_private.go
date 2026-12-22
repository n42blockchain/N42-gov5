package p2p

// Identify-private mode (conf.P2PConfig.IdentifyPrivate, CLI
// --p2p.identify-private, default off).
//
// Purpose: let a devnet round route every P2P byte through a fault-injection
// proxy. Without this mode go-libp2p learns each peer's real listen addresses
// from identify, and any redial (for example after the yamux keepalive closes
// an idle link) goes straight to the real port, bypassing the proxy.
//
// When enabled:
//   - This node announces no listen addresses: the host AddrsFactory returns
//     an empty list, so identify (and identify push) carries an empty
//     listenAddrs field and a signed peer record without addresses.
//   - Observed-address discovery from identify is disabled
//     (libp2p.DisableIdentifyAddressDiscovery).
//   - The libp2p peerstore is wrapped by pinnedPeerstore. For any remote peer
//     it only ever holds the "pinned" addresses: the configured static peers
//     (--p2p.peer), the bootstrap nodes (--p2p.bootstrap-node ENRs), the relay
//     node and addresses passed explicitly to Service.Connect (admin_addPeer).
//     Pinned addresses are stored with a permanent TTL. Every other write of a
//     remote address is dropped: identify listen addresses and signed peer
//     records, host.Connect address hints, swarm dial bookkeeping, gossipsub
//     peer-exchange (PX) records and discovery-sourced addresses. TTL updates
//     and clears on pinned peers are ignored, so the pinned address never
//     expires and is the only one any redial can use.
//   - discv5 still runs when discovery is on (bootnodes are dialed and
//     re-dialed at their configured address), but randomly discovered nodes
//     are not dialed.
//   - Inbound connections from unpinned peers are still accepted; they are
//     just never dialed back, because no address is stored for them.
//
// This is an ordinary configuration option, not a fault-injection hook.

import (
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/record"
	"github.com/libp2p/go-libp2p/p2p/host/peerstore/pstoremem"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/pkg/errors"

	"github.com/n42blockchain/N42/common/utils"
)

// pinnedPeerstore wraps a libp2p peerstore so that remote peers only ever
// have operator-configured (pinned) addresses. See the file comment.
type pinnedPeerstore struct {
	peerstore.Peerstore
	cab  peerstore.CertifiedAddrBook // nil when the base store has none
	self peer.ID

	mu     sync.RWMutex
	pinned map[peer.ID][]ma.Multiaddr
}

var _ peerstore.CertifiedAddrBook = (*pinnedPeerstore)(nil)

func newPinnedPeerstore(base peerstore.Peerstore, self peer.ID) *pinnedPeerstore {
	cab, _ := peerstore.GetCertifiedAddrBook(base)
	return &pinnedPeerstore{
		Peerstore: base,
		cab:       cab,
		self:      self,
		pinned:    make(map[peer.ID][]ma.Multiaddr),
	}
}

// Pin records addrs as the only dialable addresses of p. Repeated calls add
// to the set. Pinning the local peer is a no-op.
func (ps *pinnedPeerstore) Pin(p peer.ID, addrs ...ma.Multiaddr) {
	if p == ps.self || p == "" || len(addrs) == 0 {
		return
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	cur := ps.pinned[p]
	for _, a := range addrs {
		if a == nil {
			continue
		}
		dup := false
		for _, c := range cur {
			if c.Equal(a) {
				dup = true
				break
			}
		}
		if !dup {
			cur = append(cur, a)
		}
	}
	ps.pinned[p] = cur
	ps.Peerstore.AddAddrs(p, cur, peerstore.PermanentAddrTTL)
}

// PinAddrInfos pins every AddrInfo's addresses.
func (ps *pinnedPeerstore) PinAddrInfos(infos []peer.AddrInfo) {
	for _, info := range infos {
		ps.Pin(info.ID, info.Addrs...)
	}
}

// PinnedAddrs returns a copy of the pinned addresses of p.
func (ps *pinnedPeerstore) PinnedAddrs(p peer.ID) []ma.Multiaddr {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return append([]ma.Multiaddr(nil), ps.pinned[p]...)
}

func (ps *pinnedPeerstore) isPinned(p peer.ID) bool {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	_, ok := ps.pinned[p]
	return ok
}

// AddAddr drops remote addresses; only the local peer passes through.
func (ps *pinnedPeerstore) AddAddr(p peer.ID, addr ma.Multiaddr, ttl time.Duration) {
	if p == ps.self {
		ps.Peerstore.AddAddr(p, addr, ttl)
	}
}

// AddAddrs drops remote addresses; only the local peer passes through.
func (ps *pinnedPeerstore) AddAddrs(p peer.ID, addrs []ma.Multiaddr, ttl time.Duration) {
	if p == ps.self {
		ps.Peerstore.AddAddrs(p, addrs, ttl)
	}
}

// SetAddr drops remote addresses; only the local peer passes through.
func (ps *pinnedPeerstore) SetAddr(p peer.ID, addr ma.Multiaddr, ttl time.Duration) {
	if p == ps.self {
		ps.Peerstore.SetAddr(p, addr, ttl)
	}
}

// SetAddrs drops remote addresses; only the local peer passes through.
func (ps *pinnedPeerstore) SetAddrs(p peer.ID, addrs []ma.Multiaddr, ttl time.Duration) {
	if p == ps.self {
		ps.Peerstore.SetAddrs(p, addrs, ttl)
	}
}

// UpdateAddrs is ignored for pinned peers so their addresses never expire.
func (ps *pinnedPeerstore) UpdateAddrs(p peer.ID, oldTTL, newTTL time.Duration) {
	if ps.isPinned(p) {
		return
	}
	ps.Peerstore.UpdateAddrs(p, oldTTL, newTTL)
}

// ClearAddrs is ignored for pinned peers.
func (ps *pinnedPeerstore) ClearAddrs(p peer.ID) {
	if ps.isPinned(p) {
		return
	}
	ps.Peerstore.ClearAddrs(p)
}

// ConsumePeerRecord accepts only the local peer's own record; remote signed
// peer records (identify, gossipsub PX) are dropped.
func (ps *pinnedPeerstore) ConsumePeerRecord(env *record.Envelope, ttl time.Duration) (bool, error) {
	if ps.cab == nil {
		return false, nil
	}
	rec, err := env.Record()
	if err != nil {
		return false, err
	}
	pr, ok := rec.(*peer.PeerRecord)
	if !ok || pr.PeerID != ps.self {
		return false, nil
	}
	return ps.cab.ConsumePeerRecord(env, ttl)
}

// GetPeerRecord returns the stored signed record (only ever the local one).
func (ps *pinnedPeerstore) GetPeerRecord(p peer.ID) *record.Envelope {
	if ps.cab == nil {
		return nil
	}
	return ps.cab.GetPeerRecord(p)
}

// setupPinnedPeerstore creates the identify-private peerstore and pins the
// configured static peers, bootstrap nodes and relay node.
func (s *Service) setupPinnedPeerstore() error {
	ifaceKey, err := utils.ConvertToInterfacePrivkey(s.privKey)
	if err != nil {
		return err
	}
	self, err := peer.IDFromPublicKey(ifaceKey.GetPublic())
	if err != nil {
		return err
	}
	base, err := pstoremem.NewPeerstore()
	if err != nil {
		return err
	}
	ps := newPinnedPeerstore(base, self)

	var maddrs []ma.Multiaddr
	if len(s.cfg.StaticPeers) > 0 {
		static, err := PeersFromStringAddrs(s.cfg.StaticPeers)
		if err != nil {
			return errors.Wrap(err, "identify-private: static peers")
		}
		maddrs = append(maddrs, static...)
	}
	if len(s.cfg.Discv5BootStrapAddr) > 0 {
		boot, err := s.bootnodes()
		if err != nil {
			return errors.Wrap(err, "identify-private: bootstrap nodes")
		}
		maddrs = append(maddrs, boot...)
	}
	if s.cfg.RelayNodeAddr != "" {
		relay, err := multiAddrFromString(s.cfg.RelayNodeAddr)
		if err != nil {
			return errors.Wrap(err, "identify-private: relay node")
		}
		maddrs = append(maddrs, relay)
	}
	if len(maddrs) > 0 {
		infos, err := peer.AddrInfosFromP2pAddrs(maddrs...)
		if err != nil {
			return errors.Wrap(err, "identify-private: configured peers")
		}
		ps.PinAddrInfos(infos)
		for _, info := range infos {
			log.Info("p2p identify-private: pinned peer address", "peer", info.ID, "addrs", info.Addrs)
		}
	}
	s.pinnedStore = ps
	return nil
}
