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
// Top-level node configuration.
// NodeConfig holds the NodePrivate key, Profile, HTTP / WS / IPC
// listeners (host, port, api, cors, origins), datadir paths and
// related keystore location (datadirDefaultKeyStore = "keystore").
// Consumed by cmd/n42 and cmd/rpcdaemon to bootstrap RPC servers.

package conf

import (
	"os"
	"path/filepath"
	"time"
)

const datadirDefaultKeyStore = "keystore"

type NodeConfig struct {
	NodePrivate string `json:"private" yaml:"private"`
	Profile     string `json:"profile" yaml:"profile"`
	HTTP        bool   `json:"http" yaml:"http" `
	HTTPHost    string `json:"http_host" yaml:"http_host" `
	HTTPPort    string `json:"http_port" yaml:"http_port"`
	// RPCMaxGasPrice is the native transaction RPC price ceiling in wei.
	// Zero retains the default 1000 gwei ceiling.
	RPCMaxGasPrice uint64 `json:"rpc_max_gas_price" yaml:"rpc_max_gas_price"`
	HTTPApi        string `json:"http_api" yaml:"http_api"`
	HTTPCors       string `json:"http_cors" yaml:"http_cors"`

	// RPCMaxFilters caps the polling filters (eth_newFilter,
	// eth_newBlockFilter, eth_newPendingTransactionFilter) installed at
	// once. Zero keeps the default of 10000.
	RPCMaxFilters int `json:"rpc_max_filters,omitempty" yaml:"rpc_max_filters,omitempty"`

	WS               bool   `json:"ws" yaml:"ws" `
	WSHost           string `json:"ws_host" yaml:"ws_host" `
	WSPort           string `json:"ws_port" yaml:"ws_port"`
	WSApi            string `json:"ws_api" yaml:"ws_api"`
	WSOrigins        string `json:"ws_origins,omitempty" yaml:"ws_origins,omitempty"`
	IPCPath          string `json:"ipc_path" yaml:"ipc_path"`
	DataDir          string `json:"data_dir" yaml:"data_dir"`
	MinFreeDiskSpace int    `json:"min_free_disk_space" yaml:"min_free_disk_space"`
	Chain            string `json:"chain" yaml:"chain"`
	Miner            bool   `json:"miner" yaml:"miner"`

	AuthRPC          bool     `json:"auth_rpc" yaml:"auth_rpc"`
	AuthAddr         string   `json:"auth_addr" yaml:"auth_addr"`
	AuthPort         int      `json:"auth_port" yaml:"auth_port"`
	AuthVirtualHosts []string `json:"auth_virtual_hosts" yaml:"auth_virtual_hosts"`
	JWTSecret        string   `json:"jwt_secret" yaml:"jwt_secret"`

	// KeyStoreDir is the folder that contains private keys.
	// If empty, defaults to DataDir/keystore; if DataDir is also empty,
	// an ephemeral directory is created and destroyed when the node stops.
	KeyStoreDir string `json:"key_store_dir" yaml:"key_store_dir"`

	// Rate limiting configuration
	HTTPRateLimit      int `json:"http_rate_limit" yaml:"http_rate_limit"`             // Max requests per second per IP (0 = disabled)
	HTTPRateLimitBurst int `json:"http_rate_limit_burst" yaml:"http_rate_limit_burst"` // Max burst size for rate limiting

	// ParallelEVM enables Block-STM parallel transaction execution.
	// When enabled, blocks with >4 transactions are executed in parallel
	// using optimistic concurrency with automatic conflict detection.
	ParallelEVM bool `json:"parallel_evm" yaml:"parallel_evm"`

	// TxLookupRepairOff skips the startup TxLookup repair (internal/node/
	// txlookup_repair.go), which fills lookup rows canonical blocks are
	// missing. Zero keeps it on. CLI: --txlookup.repair=false.
	TxLookupRepairOff bool `json:"txlookup_repair_off" yaml:"txlookup_repair_off"`

	// Prefetch enables state prefetching before block execution.
	// Pre-loads sender, recipient, and access list state into cache.
	Prefetch bool `json:"prefetch" yaml:"prefetch"`

	// PrivateAPIAddr is the address to expose the gRPC KV service for RPCDaemon.
	// When set (e.g., "127.0.0.1:9090"), the core node starts a gRPC server
	// that RPCDaemon instances can connect to for remote database access.
	// Leave empty to disable (default).
	PrivateAPIAddr string `json:"private_api_addr" yaml:"private_api_addr"`

	// JMTCommitment enables the Jellyfish Merkle Tree state commitment.
	// When enabled, Header.Root is computed from a Blake3-based JMT
	// instead of the legacy incremental Keccak hash.
	// Requires offline migration for existing databases (cmd/n42 migrate-jmt).
	JMTCommitment bool `json:"jmt_commitment" yaml:"jmt_commitment"`

	// AncientDB enables the freezer/ancient DB for moving old block data
	// to append-only flat files, reducing hot MDBX database size.
	AncientDB bool `json:"ancient_db" yaml:"ancient_db"`

	// AncientFreezeThreshold is the number of blocks behind chain head
	// before blocks are eligible for freezing. Default: 90000.
	AncientFreezeThreshold uint64 `json:"ancient_freeze_threshold,omitempty" yaml:"ancient_freeze_threshold,omitempty"`

	// CSWarmDir points to a "warm" CS freezer produced by
	// cmd/n42-cs-prune. When non-empty the node opens this directory
	// in read-only mode and uses it as the primary changeset source
	// for Reorg (with the live freezer as fallback via a TieredSource).
	// Leave empty to use the live freezer directly (back-compat).
	// Pruned to keep ~7 days of changesets in <2.5 GB vs ~400 GB raw.
	CSWarmDir string `json:"cs_warm_dir,omitempty" yaml:"cs_warm_dir,omitempty"`

	// QMDBHistory keeps the QMDB full-history journal so eth_getProof can
	// serve verifiable proofs at any height from the journal's start (QMDB
	// chains only; off by default). Dead entry rows are kept on disk and each
	// block journals its death stamps, key versions, cursor and top band.
	QMDBHistory bool `json:"qmdb_history,omitempty" yaml:"qmdb_history,omitempty"`
	// QMDBHistoryReseed discards a journal that cannot continue (the node ran
	// without QMDBHistory for a while) and starts a new one at the applied
	// head, instead of refusing to start.
	QMDBHistoryReseed bool `json:"qmdb_history_reseed,omitempty" yaml:"qmdb_history_reseed,omitempty"`
	// QMDBUndoWindow is the number of recent blocks whose QMDB undo records
	// are kept (recent-heights proofs, sibling-switch unwinds). 0 = default
	// 256; values below 256 are raised to 256.
	QMDBUndoWindow uint64 `json:"qmdb_undo_window,omitempty" yaml:"qmdb_undo_window,omitempty"`
	// CatchUpPipeline overlaps each block's write with the next block's
	// execution during anchor-gated range catch-up (QMDB chains; off by
	// default; inert on every other import path).
	CatchUpPipeline bool `json:"catchup_pipeline,omitempty" yaml:"catchup_pipeline,omitempty"`
	// CatchUpPipelineBatch writes that many pipelined catch-up blocks in one
	// transaction (1, the default, is one block per transaction). Only with
	// CatchUpPipeline.
	CatchUpPipelineBatch int `json:"catchup_pipeline_batch,omitempty" yaml:"catchup_pipeline_batch,omitempty"`
	// CatchUpCoalesceCommit canonicalizes a pipelined catch-up batch with
	// one commit (the newest block's header QC) instead of one per block.
	// Only with CatchUpPipeline.
	CatchUpCoalesceCommit bool `json:"catchup_coalesce_commit,omitempty" yaml:"catchup_coalesce_commit,omitempty"`

	// SyncServeState (--sync.serve-state) gives the state of a committed block
	// to joining nodes. Profile 1 on QMDB only, not on a node with a validator
	// key. Default off.
	SyncServeState bool `json:"sync_serve_state,omitempty" yaml:"sync_serve_state,omitempty"`

	// SyncDeferHistory (--sync.defer-history): during an anchor-enforced range
	// catch-up, stage each block's changesets in one row and skip the history
	// index, then backfill both in the background once the node follows the
	// head. Node-local (no consensus effect); historical state and snapshot
	// serving are refused until the backfill completes. Default off.
	SyncDeferHistory bool `json:"sync_defer_history,omitempty" yaml:"sync_defer_history,omitempty"`
	// SyncHistoryBackfillRate (--sync.history-backfill-rate) caps the
	// deferred-history backfill at this many blocks per second in each of its
	// two phases (restore staged changesets, then index them), bounding the
	// IO it adds to a production node. 0 = unthrottled (default).
	SyncHistoryBackfillRate uint64 `json:"sync_history_backfill_rate,omitempty" yaml:"sync_history_backfill_rate,omitempty"`

	// ConsensusVoteFloor is the AM43 rule 7 operator vote floor
	// (--consensus.vote-floor): this validator key signed nothing above this
	// view. It needs no W0 collection and never lowers a floor taken from an
	// existing journal. A Profile-1 validator without a vote record still
	// signs nothing until it holds a commit above it. nil = unset; zero is
	// valid (the key never signed anything).
	ConsensusVoteFloor *uint64 `json:"consensus_vote_floor,omitempty" yaml:"consensus_vote_floor,omitempty"`

	// ConsensusFirstStartHead (--consensus.first-start-head) names the replayed
	// head that every member of a Profile-1 chain starts from, <number>:<hash>;
	// "" = unset. Command line only: no config file reads or writes it. See
	// docs/REPLAY_V2_PROFILE1.md, "Live continuation".
	ConsensusFirstStartHead string `json:"-" yaml:"-"`

	// ConsensusVoidViews (--consensus.void-views) names the views in which a Profile-1
	// chain has no block and no certificate, <number>:<hash>:<L>:<F>; "" = unset, or
	// the ones the data directory has. Command line only.
	ConsensusVoidViews string `json:"-" yaml:"-"`

	// ConsensusFloorFromReports (--consensus.floor-from-reports) lets a Profile-1
	// validator without a vote floor take one from the view reports of the others.
	// Command line only, for one start: no config file reads or writes it.
	ConsensusFloorFromReports bool `json:"-" yaml:"-"`

	// ConsensusFloorEntry (--consensus.floor-entry) selects the floor-entry
	// prototype: "" or "off" (default, walk up by TCs), "direct" (enter the
	// operator floor at start) or "fixed-base" (no back-off below the floor).
	// See docs/design/vote-floor-entry.md.
	ConsensusFloorEntry string `json:"consensus_floor_entry,omitempty" yaml:"consensus_floor_entry,omitempty"`

	// ConsensusMemberPeers (--consensus.member-peers) lists the consensus
	// member peer ids (bare ids or multiaddrs ending in /p2p/<id>, each
	// optionally prefixed with the member's validator index, "3=<id>").
	// Non-empty turns the consensus member gate on: direct-stream consensus
	// input from any other peer is ignored before decode. On a Profile-1
	// validator the ids are also on the connection allowlist, and an empty
	// list is refused unless ConsensusNoMemberList is set. Elsewhere empty
	// (default) leaves both off.
	ConsensusMemberPeers []string `json:"consensus_member_peers,omitempty" yaml:"consensus_member_peers,omitempty"`
	// ConsensusNoMemberList (--consensus.no-member-list) lets a Profile-1
	// validator start without ConsensusMemberPeers. For test networks only:
	// any peer can then connect and send it consensus messages to check.
	ConsensusNoMemberList bool `json:"consensus_no_member_list,omitempty" yaml:"consensus_no_member_list,omitempty"`
	// ConsensusPeerRate / ConsensusPeerBurst (--consensus.peer-rate,
	// --consensus.peer-burst) are the gate's per-peer /hotstuff_direct
	// message budget (msg/s, bucket depth); 0 = default (1024, 4096).
	ConsensusPeerRate  float64 `json:"consensus_peer_rate,omitempty" yaml:"consensus_peer_rate,omitempty"`
	ConsensusPeerBurst float64 `json:"consensus_peer_burst,omitempty" yaml:"consensus_peer_burst,omitempty"`
	// ConsensusNonMemberDeny (--consensus.nonmember-deny) is how long a
	// non-member cut off for flooding a direct stream is refused;
	// 0 = default (2m).
	ConsensusNonMemberDeny time.Duration `json:"consensus_nonmember_deny,omitempty" yaml:"consensus_nonmember_deny,omitempty"`

	// ZKProving enables ZK proof generation and/or verification.
	ZKProving bool `json:"zk_proving" yaml:"zk_proving"`

	// Stateless mode — validate blocks using witnesses only.
	// When enabled, the node validates incoming blocks by verifying
	// Merkle proofs in the block witness rather than maintaining
	// full state. Requires witness propagation to be active.
	StatelessEnabled bool `json:"stateless_enabled" yaml:"stateless_enabled"`

	GraphQL GraphQLCfg `json:"graphql" yaml:"graphql"`

	ExternalSigner        string `json:"external_signer" yaml:"external_signer"`
	UseLightweightKDF     bool   `json:"use_lightweight_kdf" yaml:"use_lightweight_kdf"`
	InsecureUnlockAllowed bool   `json:"insecure_unlock_allowed" yaml:"insecure_unlock_allowed"`
	PasswordFile          string `json:"password_file" yaml:"password_file"`
}

// KeyDirConfig determines the settings for the key directory.
func (c *NodeConfig) KeyDirConfig() (string, error) {
	switch {
	case filepath.IsAbs(c.KeyStoreDir):
		return c.KeyStoreDir, nil
	case c.DataDir != "" && c.KeyStoreDir == "":
		return filepath.Join(c.DataDir, datadirDefaultKeyStore), nil
	case c.KeyStoreDir != "":
		return filepath.Abs(c.KeyStoreDir)
	default:
		return "", nil
	}
}

// getKeyStoreDir retrieves the key directory and will create
// an ephemeral one if necessary.
func getKeyStoreDir(conf *NodeConfig) (keydir string, isEphemeral bool, err error) {
	keydir, err = conf.KeyDirConfig()
	if err != nil {
		return "", false, err
	}
	if keydir == "" {
		keydir, err = os.MkdirTemp("", "N42-keystore")
		if err != nil {
			return "", false, err
		}
		isEphemeral = true
	}
	if err = os.MkdirAll(keydir, 0700); err != nil {
		return "", false, err
	}
	return keydir, isEphemeral, nil
}

// ExtRPCEnabled returns the indicator whether node enables the external
// RPC(http, ws or graphql).
func (c *NodeConfig) ExtRPCEnabled() bool {
	return c.HTTPHost != "" || c.WSHost != ""
}
