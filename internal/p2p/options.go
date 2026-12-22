package p2p

import (
	"crypto/ecdsa"
	"fmt"
	"net"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/pkg/errors"

	"github.com/n42blockchain/N42/params"
	"github.com/n42blockchain/N42/common/utils"
)

// MultiAddressBuilder takes in an ip address string and port to produce a go multiaddr format.
func MultiAddressBuilder(ipAddr string, port uint) (ma.Multiaddr, error) {
	parsedIP := net.ParseIP(ipAddr)
	if parsedIP.To4() == nil && parsedIP.To16() == nil {
		return nil, errors.Errorf("invalid ip address provided: %s", ipAddr)
	}
	if parsedIP.To4() != nil {
		return ma.NewMultiaddr(fmt.Sprintf("/ip4/%s/tcp/%d", ipAddr, port))
	}
	return ma.NewMultiaddr(fmt.Sprintf("/ip6/%s/tcp/%d", ipAddr, port))
}

// buildOptions for the libp2p host.
func (s *Service) buildOptions(ip net.IP, priKey *ecdsa.PrivateKey) []libp2p.Option {
	cfg := s.cfg
	if cfg.IdentifyPrivate {
		return s.buildIdentifyPrivateOptions(priKey)
	}

	// Determine the listen address: bind to local interface, not the external IP.
	// The external/public IP is only used for advertising (AddrsFactory below),
	// not for binding. Behind NAT, binding to a public IP fails with EADDRNOTAVAIL.
	listenIP := "0.0.0.0"
	if cfg.LocalIP != "" {
		if net.ParseIP(cfg.LocalIP) == nil {
			log.Crit("Invalid local ip provided", "ip", cfg.LocalIP)
		}
		listenIP = cfg.LocalIP
	}
	options := s.baseOptions(listenIP, priKey)

	if cfg.EnableUPnP {
		options = append(options, libp2p.NATPortMap()) // Allow to use UPnP
	}
	if cfg.RelayNodeAddr != "" {
		options = append(options, libp2p.AddrsFactory(withRelayAddrs(cfg.RelayNodeAddr)))
	} else {
		// Disable relay if it has not been set.
		options = append(options, libp2p.DisableRelay())
	}
	// Advertise external address: explicit --p2p.host-ip or auto-detected public IP.
	advertiseIP := cfg.HostAddress
	if advertiseIP == "" && ip != nil && !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsUnspecified() {
		advertiseIP = ip.String()
	}
	if advertiseIP != "" {
		options = append(options, libp2p.AddrsFactory(func(addrs []ma.Multiaddr) []ma.Multiaddr {
			external, err := MultiAddressBuilder(advertiseIP, uint(cfg.TCPPort))
			if err != nil {
				log.Error("Unable to create external multiaddress", "err", err)
			} else {
				addrs = append(addrs, external)
			}
			return addrs
		}))
	}
	if cfg.HostDNS != "" {
		options = append(options, libp2p.AddrsFactory(func(addrs []ma.Multiaddr) []ma.Multiaddr {
			external, err := ma.NewMultiaddr(fmt.Sprintf("/dns4/%s/tcp/%d", cfg.HostDNS, cfg.TCPPort))
			if err != nil {
				log.Error("Unable to create external multiaddress", "err", err)
			} else {
				addrs = append(addrs, external)
			}
			return addrs
		}))
	}
	return options
}

// baseOptions returns the options shared by the normal and the
// identify-private host: identity, listen addresses, transports, gater.
func (s *Service) baseOptions(listenIP string, priKey *ecdsa.PrivateKey) []libp2p.Option {
	cfg := s.cfg
	listen, err := MultiAddressBuilder(listenIP, uint(cfg.TCPPort))
	if err != nil {
		log.Crit("Failed to p2p listen", "err", err)
	}
	listenAddrs := []ma.Multiaddr{listen}
	if cfg.QUICEnabled {
		// QUIC listens on the TCP port number (different protocol, no conflict).
		// UDPPort is reserved for Discovery v5.
		quicAddr, qErr := ma.NewMultiaddr(fmt.Sprintf("/ip4/%s/udp/%d/quic-v1", listenIP, cfg.TCPPort))
		if qErr == nil {
			listenAddrs = append(listenAddrs, quicAddr)
			log.Info("QUIC listener enabled", "addr", quicAddr)
		}
	}
	ifaceKey, err := utils.ConvertToInterfacePrivkey(priKey)
	if err != nil {
		log.Crit("Failed to retrieve private key", "err", err)
	}
	id, err := peer.IDFromPublicKey(ifaceKey.GetPublic())
	if err != nil {
		log.Crit("Failed to retrieve peer id", "err", err)
	}
	log.Info("P2P node initialized", "peer_id", id.String()[:16]+"...")

	return []libp2p.Option{
		privKeyOption(priKey),
		libp2p.ListenAddrs(listenAddrs...),
		libp2p.UserAgent(params.Version),
		libp2p.ConnectionGater(s),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.DefaultMuxers,
		libp2p.Security(noise.ID, noise.New),
		libp2p.Ping(false),
	}
}

// buildIdentifyPrivateOptions builds the host options for identify-private
// mode (see identify_private.go): no announced addresses, no observed-address
// discovery, the pinned peerstore, no UPnP, no relay, no external address.
func (s *Service) buildIdentifyPrivateOptions(priKey *ecdsa.PrivateKey) []libp2p.Option {
	cfg := s.cfg
	listenIP := "0.0.0.0"
	if cfg.LocalIP != "" {
		if net.ParseIP(cfg.LocalIP) == nil {
			log.Crit("Invalid local ip provided", "ip", cfg.LocalIP)
		}
		listenIP = cfg.LocalIP
	}
	options := s.baseOptions(listenIP, priKey)
	options = append(options,
		libp2p.Peerstore(s.pinnedStore),
		libp2p.AddrsFactory(func([]ma.Multiaddr) []ma.Multiaddr { return nil }),
		libp2p.DisableIdentifyAddressDiscovery(),
		libp2p.DisableRelay(),
	)
	if cfg.EnableUPnP || cfg.HostAddress != "" || cfg.HostDNS != "" {
		log.Warn("p2p identify-private: UPnP, host-ip and host-dns are not announced")
	}
	log.Info("P2P identify-private mode: no announced addresses, dialing configured addresses only")
	return options
}

func multiAddressBuilderWithID(ipAddr, protocol string, port uint, id peer.ID) (ma.Multiaddr, error) {
	parsedIP := net.ParseIP(ipAddr)
	if parsedIP.To4() == nil && parsedIP.To16() == nil {
		return nil, errors.Errorf("invalid ip address provided: %s", ipAddr)
	}
	if id.String() == "" {
		return nil, errors.New("empty peer id given")
	}
	if parsedIP.To4() != nil {
		return ma.NewMultiaddr(fmt.Sprintf("/ip4/%s/%s/%d/p2p/%s", ipAddr, protocol, port, id.String()))
	}
	return ma.NewMultiaddr(fmt.Sprintf("/ip6/%s/%s/%d/p2p/%s", ipAddr, protocol, port, id.String()))
}

// Adds a private key to the libp2p option if the option was provided.
// If the private key file is missing or cannot be read, or if the
// private key contents cannot be marshaled, an exception is thrown.
func privKeyOption(privkey *ecdsa.PrivateKey) libp2p.Option {
	return func(cfg *libp2p.Config) error {
		ifaceKey, err := utils.ConvertToInterfacePrivkey(privkey)
		if err != nil {
			return err
		}
		log.Debug("ECDSA private key generated")
		return cfg.Apply(libp2p.Identity(ifaceKey))
	}
}
