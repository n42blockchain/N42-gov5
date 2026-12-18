// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// P2P networking configuration.
// NetWorkConfig exposes ListenersAddress / BootstrapPeers and the
// LocalPeerKey for the base networking layer. P2PConfig covers the
// libp2p stack: discovery toggles, StaticPeers, Discv5BootStrapAddr,
// UPnP, relay and host metadata plus TCPPort and datadir paths used
// by internal/p2p to build the libp2p host.

package conf

type NetWorkConfig struct {
	ListenersAddress []string `json:"listeners" yaml:"listeners"`
	BootstrapPeers   []string `json:"bootstraps" yaml:"bootstraps"`
	LocalPeerKey     string   `json:"private" yaml:"network_private"`
	Bootstrapped     bool     `json:"discover" yaml:"discover"`
}

type P2PConfig struct {
	NoDiscovery         bool     `json:"no_discovery" yaml:"no_discovery"`
	EnableUPnP          bool     `json:"enable_upnp" yaml:"enable_upnp"`
	StaticPeerID        bool     `json:"static_peer_id" yaml:"static_peer_id"`
	StaticPeers         []string `json:"static_peers" yaml:"static_peers"`
	BootstrapNodeAddr   []string `json:"bootstrap_node_addr" yaml:"bootstrap_node_addr"`
	Discv5BootStrapAddr []string `json:"discv5_bootstrap_addr" yaml:"discv5_bootstrap_addr"`
	RelayNodeAddr       string   `json:"relay_node_addr" yaml:"relay_node_addr"`
	LocalIP             string   `json:"local_ip" yaml:"local_ip"`
	HostAddress         string   `json:"host_address" yaml:"host_address"`
	HostDNS             string   `json:"host_dns" yaml:"host_dns"`
	PrivateKey          string   `json:"private_key" yaml:"private_key"`
	DataDir             string   `json:"data_dir" yaml:"data_dir"`
	MetaDataDir         string   `json:"metadata_dir" yaml:"metadata_dir"`
	TCPPort             int      `json:"tcp_port" yaml:"tcp_port"`
	UDPPort             int      `json:"udp_port" yaml:"udp_port"`
	MaxPeers            int      `json:"max_peers" yaml:"max_peers"`
	AllowListCIDR       string   `json:"allow_list_cidr" yaml:"allow_list_cidr"`
	DenyListCIDR        []string `json:"deny_list_cidr" yaml:"deny_list_cidr"`
	MinSyncPeers        int      `json:"min_sync_peers" yaml:"min_sync_peers"`

	// AllowPeers (--p2p.allow-peers) lists the operator's own relay and
	// follower peer ids a Profile-1 validator may connect with, next to the
	// consensus members (--consensus.member-peers) and the static peers
	// (internal/p2p/allowlist.go). Ignored on other nodes.
	AllowPeers []string `json:"allow_peers,omitempty" yaml:"allow_peers,omitempty"`

	// IdentifyPrivate (default false) makes the node dial peers only at
	// configured addresses (static peers, bootstrap nodes, relay node,
	// admin_addPeer) and announce no listen addresses in identify. The libp2p
	// peerstore keeps no address learned from identify, signed peer records,
	// gossipsub peer exchange or discovery, so every redial goes to the
	// configured address (e.g. a netfault proxy). See
	// internal/p2p/identify_private.go for the full contract.
	IdentifyPrivate bool `json:"identify_private" yaml:"identify_private"`

	// GenesisHashOverride, when set to a 0x-prefixed 32-byte hex hash, forces the
	// genesis hash used for the P2P fork digest and status handshake instead of the
	// chain's configured (hardcoded) genesis hash. Use this to sync a deployed
	// network whose on-wire genesis hash differs from the local binary's constant
	// (e.g., legacy mainnet peers on 0x138734b7... vs the post-header-refactor
	// 0x594aad... constant). Empty = use the configured chain genesis hash.
	GenesisHashOverride string `json:"genesis_hash_override" yaml:"genesis_hash_override"`

	// QUIC transport: listen on UDP for QUIC-v1 connections (default true).
	QUICEnabled bool `json:"quic_enabled" yaml:"quic_enabled"`

	// GossipSub tuning (0 = use defaults).
	GossipSubQueueSize   int `json:"gossip_queue_size" yaml:"gossip_queue_size"`     // default 1024
	GossipSubHeartbeatMs int `json:"gossip_heartbeat_ms" yaml:"gossip_heartbeat_ms"` // default 500

	// Transaction gossip via GossipSub (enabled in the node's default config).
	TxGossipEnabled  bool `json:"tx_gossip_enabled" yaml:"tx_gossip_enabled"`
	TxGossipBatchSize int  `json:"tx_gossip_batch_size" yaml:"tx_gossip_batch_size"` // default 50
	TxGossipFlushMs   int  `json:"tx_gossip_flush_ms" yaml:"tx_gossip_flush_ms"`     // default 100

	// ConsensusGossipGuard (default false;
	// --p2p.consensus-gossip-guard) turns on the consensus gossip guard of
	// docs/design/consensus-gossip-verify-before-forward.md section 10: a
	// per-peer budget for consensus messages in pubsub's RPC inspector,
	// inline BLS verification before forwarding in the consensus topic
	// validator, and no IDONTWANT before validation. Budget and window: 0 =
	// defaults (128 messages per 1000 ms).
	//
	// With peer scoring on (discovery on) the guard needs
	// BehaviourPenaltyWeight = 0 (--p2p.behaviour-penalty-weight 0), else the
	// node refuses to start, naming both settings: the guard's drops would
	// count as broken promises of honest peers. --p2p.no-discovery turns
	// scoring off and also satisfies the check (allowlisted validators).
	ConsensusGossipGuard    bool `json:"consensus_gossip_guard,omitempty" yaml:"consensus_gossip_guard,omitempty"`
	ConsensusGossipBudget   int  `json:"consensus_gossip_budget,omitempty" yaml:"consensus_gossip_budget,omitempty"`
	ConsensusGossipWindowMs int  `json:"consensus_gossip_window_ms,omitempty" yaml:"consensus_gossip_window_ms,omitempty"`
	// ConsensusGossipOwnBudget / OwnWindowMs size the guard's own-signed
	// lane (a message signed by the validator index mapped to its sending
	// peer): 0 = defaults (16 messages per 1000 ms).
	ConsensusGossipOwnBudget   int `json:"consensus_gossip_own_budget,omitempty" yaml:"consensus_gossip_own_budget,omitempty"`
	ConsensusGossipOwnWindowMs int `json:"consensus_gossip_own_window_ms,omitempty" yaml:"consensus_gossip_own_window_ms,omitempty"`
	// ConsensusGossipDecodeBudget is the guard's signer-decode budget per
	// mapped peer per ConsensusGossipWindowMs, charged to copies that are
	// not the peer's own: 0 = default (4096). Size it for the wire rate of
	// a relayed flood, not for the admit rate, so a member relaying a flood
	// keeps its own messages on the own-signed lane.
	ConsensusGossipDecodeBudget int `json:"consensus_gossip_decode_budget,omitempty" yaml:"consensus_gossip_decode_budget,omitempty"`

	// BehaviourPenaltyWeight (--p2p.behaviour-penalty-weight) overrides
	// gossipsub's behaviour (broken-promise) penalty weight, -15.92 when
	// nil. It applies only with peer scoring on (discovery on); 0 turns the
	// penalty off and is required with ConsensusGossipGuard and scoring on.
	// A positive value is refused at start.
	BehaviourPenaltyWeight *float64 `json:"behaviour_penalty_weight,omitempty" yaml:"behaviour_penalty_weight,omitempty"`

	P2PLimit *P2PLimit
}

type P2PLimit struct {
	BlockBatchLimit            int `json:"block_batch_limit" yaml:"block_batch_limit"`
	BlockBatchLimitBurstFactor int `json:"block_batch_limit_burst_factor" yaml:"block_batch_limit_burst_factor"`
	BlockBatchLimiterPeriod    int `json:"block_batch_limiter_period" yaml:"block_batch_limiter_period"`
}
