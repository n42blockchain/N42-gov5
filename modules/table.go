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
// Canonical MDBX bucket name registry for the N42 data model.
// Groups table constants into PlainState (Account, Storage, Code,
// Reward, Deposit, ContractCode), HistoryState
// (AccountChangeSet, AccountsHistory, StorageChangeSet), and
// DatabaseInfo/ChainConfig metadata tables. These names are the
// authoritative identifiers used by all rawdb/state accessors.

package modules

import (
	"sort"
	"strings"

	"github.com/n42blockchain/N42/lib/kv"
)

//const PlainState = "PlainState"

// StateInfo
const (
	// DatabaseInfo is used to store information about data layout.
	DatabaseInfo = "DbInfo"
	ChainConfig  = "ChainConfig"
)

// PlainState
const (
	//key - contract code hash
	//value - contract code
	Code    = "Code"    // contract code hash -> contract code
	Account = "Account" // address(un hashed) -> account encoded
	Storage = "Storage" // address(20B) + slot(32B) -> storage value
	Reward  = "Reward"  // ...
	Deposit = "Deposit" // Deposit info

	//key - addressHash
	//value - code hash
	ContractCode = "HashedCodeHash"
)

// HistoryState
const (
	AccountChangeSet = "AccountChangeSet" // blockNum_u64 ->  address + account(encoded)
	AccountsHistory  = "AccountHistory"   // address + shard_id_u64 -> roaring bitmap  - list of block where it changed

	StorageChangeSet = "StorageChangeSet" // blockNum_u64 -> address + plain_storage_key + value
	StorageHistory   = "StorageHistory"   // address + storage_key + shard_id_u64 -> roaring bitmap - list of block where it changed
)

// Changeset V1 dictionaries: replace 20B addr / 32B codeHash inside ethexec
// changeset blobs with 3B big-endian ids backed by these MDBX tables. Ids are
// monotonic (assigned at intern time, never recycled). Both forward and
// reverse maps are stored so encoding can re-use existing ids and decoding can
// resolve ids back to raw values.
const (
	// CodeHashDict: codeHashID(3B BE) -> codeHash(32B). id=0 reserved for "no code".
	CodeHashDict = "CodeHashDict"
	// CodeHashIndex: codeHash(32B) -> codeHashID(3B BE). Reverse lookup for intern.
	CodeHashIndex = "CodeHashIndex"
	// AddrDict: addrID(3B BE) -> address(20B). id=0 reserved (never assigned).
	AddrDict = "AddrDict"
	// AddrIndex: address(20B) -> addrID(3B BE). Reverse lookup for intern.
	AddrIndex = "AddrIndex"
	// DictMeta: counter_key(string) -> uint32 BE. Holds "addr_next" / "codehash_next".
	DictMeta = "DictMeta"
)

// Block
const (
	Headers      = "Header"       // block_num_u64 + hash -> header
	HeaderNumber = "HeaderNumber" // header_hash -> num_u64
	// BadHeaderNumber: header_hash -> BE8(number) for blocks that FAILED validation
	// on import. Consulted only by the leader's same-height sibling convergence
	// (a failed sibling is never re-proposed); import itself never reads it.
	BadHeaderNumber = "BadHeaderNumber"
	// ExecutedResult: block_hash -> root(32) receiptsRoot(32) bloom(256) gasUsed(8),
	// this node's own execution result of the block. Under deferred execution
	// (ChainConfig.DeferredExecutionTime) the next block's header is checked
	// against it, and the builder stamps it into the header it builds on top.
	ExecutedResult = "ExecutedResult"
	HeaderTD        = "HeadersTotalDifficulty" // block_num_u64 + hash -> td
	HeaderCanonical = "CanonicalHeader"        // block_num_u64 -> header hash

	// headBlockKey tracks the latest know full block's hash.
	HeadBlockKey = "LastBlock"

	HeadHeaderKey = "LastHeader"

	BlockBody       = "BlockBody"               // block_num_u64 + hash -> block body
	BlockTx         = "BlockTransaction"        // tbl_sequence_u64 -> (tx)
	NonCanonicalTxs = "NonCanonicalTransaction" // tbl_sequence_u64 -> rlp(tx)
	MaxTxNum        = "MaxTxNum"                // block_number_u64 -> max_tx_num_in_block_u64
	TxLookup        = "BlockTransactionLookup"  // hash -> transaction/receipt lookup metadata

	BlockVerify  = "BlockVerify"
	BlockRewards = "BlockRewards"

	// Frames holds every gateway frame a stored frame-referenced block
	// names (docs/QS_MULTI_MILLION_DESIGN.md P1b): FrameHash -> encoded frame
	// (header || payload || signature). The block body record holds only the
	// ordered hash list.
	Frames = "Frames"
	// FrameLogIndex: frame hash -> (segment, offset, length) in the frame
	// log, plus the log position the index covers (rawdb/frame_log.go). It
	// lives in the frame store only.
	FrameLogIndex = "FrameLogIndex"

	// Transaction senders - stored separately from the block bodies
	Senders = "TxSender" // block_num_u64 + blockHash -> sendersList (no serialization format, every 20 bytes is new sender)

	Receipts = "Receipt"        // block_num_u64 -> canonical block receipts (non-canonical are not stored)
	Log      = "TransactionLog" // block_num_u64 + txId -> logs of transaction

	// BlockAccessLists stores the raw canonical RLP of a block's EIP-7928 Block
	// Access List, keyed by block hash, so the out-of-band BAL service can serve
	// it to peers without re-deriving it. Only written on eth-el when the BAL fork
	// is active.
	BlockAccessLists = "BlockAccessList" // block_hash -> raw BAL RLP

	// MobileRegistryAnchors persists the mobile attestation accumulator root
	// per epoch (docs/mobile-attestation-design.md §3.3): epoch_u64 -> root(32)
	// || headBlock(8) || timeMs(8). A durable, per-node, cross-checkable anchor
	// log — NOT state-root-committed (that is the deferred consensus-path step).
	MobileRegistryAnchors = "MobileRegistryAnchor" // epoch_u64 -> root||headBlock||timeMs

	// Stores bitmap indices - in which block numbers saw logs of given 'address' or 'topic'
	// [addr or topic] + [4 bytes shard number] -> bitmap(blockN)
	// indices are sharded - because some bitmaps are >1Mb and when new incoming blocks process it
	//	 updates ~300 of bitmaps - by append small amount new values. It cause much big writes (MDBX does copy-on-write).
	//
	// if last existing shard size merge it with delta
	// if serialized size of delta > ShardLimit - break down to multiple shards
	// shard number - it's biggest value in bitmap
	LogTopicIndex   = "LogTopicIndex"
	LogAddressIndex = "LogAddressIndex"

	// CallTraceSet is the name of the table that contain the mapping of block number to the set (sorted) of all accounts
	// touched by call traces. It is DupSort-ed table
	// 8-byte BE block number -> account address -> two bits (one for "from", another for "to")
	CallTraceSet = "CallTraceSet"
	// Indices for call traces - have the same format as LogTopicIndex and LogAddressIndex
	// Store bitmap indices - in which block number we saw calls from (CallFromIndex) or to (CallToIndex) some addresses
	CallFromIndex = "CallFromIndex"
	CallToIndex   = "CallToIndex"

	Sequence = "Sequence" // tbl_name -> seq_u64

	Stake = "Stake" // stakes   ast_stake -> bytes

	// SnapSyncProgress stores snap sync download progress for crash recovery.
	// key: "pivot" -> pivot block number + hash
	// key: "account_cursor" -> last downloaded account address
	// key: "state" -> "running" | "completed"
	SnapSyncProgress = "SnapSyncProgress"

	// BlobSidecars stores blob sidecars for EIP-4844 blob transactions.
	// key: block_num(8) + block_hash(32) = 40 bytes
	// value: protobuf-encoded list of BlobSidecar
	BlobSidecars = "BlobSidecars"

	// SnapshotIndex stores metadata for periodic state snapshots.
	// key: block_number (8 bytes big-endian)
	// value: JSON-encoded SnapshotMeta (creation time, counts, etc.)
	// The pruner uses the oldest retained snapshot height as the lower
	// bound for changeset retention.
	SnapshotIndex = "SnapshotIndex"

	// DataColumns stores PeerDAS (EIP-7594) data columns.
	// key: block_hash(32) + col_index(8) = 40 bytes
	// value: encoded DataColumn (block number, KZG proof, column data)
	DataColumns = "DataColumns"

	// HotStuffState stores HotStuff-2 BFT consensus state for crash recovery.
	// key: "state" (fixed)
	// value: view(8) + consecutiveTimeouts(4) + lockedQC(var) + lastCommittedQC(var)
	HotStuffState = "HotStuffState"

	// SnapshotAccount stores the flat snapshot of account state.
	// key: address (20 bytes)
	// value: protobuf-encoded StateAccount (same format as Account table)
	SnapshotAccount = "SnapshotAccount"

	// SnapshotStorage stores the flat snapshot of contract storage.
	// key: address(20) + storageKey(32) = 52 bytes
	// value: storage value (DupSort, same format as Storage table)
	SnapshotStorage = "SnapshotStorage"

	// SnapshotMeta stores snapshot disk layer metadata for crash recovery.
	// key: "disk_root" -> root_hash(32) + block_num(8) = 40 bytes
	// key: "gen_marker" -> address(20) — generation cursor
	// key: "gen_complete" -> 0x01 — flag indicating generation is done
	SnapshotMeta = "SnapshotMeta"

	// SnapshotJournal stores serialized diff layers for crash recovery.
	// key: block_num (8 bytes big-endian)
	// value: serialized diff layer (accounts, deletions, storage)
	SnapshotJournal = "SnapshotJournal"

	// TxPoolJournal stores internal/txspool crash recovery data.
	// key: transaction hash (32 bytes)
	// value: protobuf-encoded transaction
	TxPoolJournal = "TxPoolJournal"

	// JMTNode stores Jellyfish Merkle Tree nodes, content-addressed by Blake3 hash.
	// key: blake3_hash (32 bytes)
	// value: serialized JMT node (internal/leaf/extension)
	JMTNode = "JMTNode"

	// JMTRoot stores the latest JMT root hash for crash recovery.
	// key: "root" (fixed)
	// value: blake3_hash (32 bytes)
	JMTRoot = "JMTRoot"

	// BMTNode stores content-addressed Binary Merkle Tree nodes.
	// key: blake3_hash (32 bytes)
	// value: internal(65B) or leaf(33+B)
	BMTNode = "BMTNode"

	// BMTRoot stores the latest BMT root hash and version for recovery.
	BMTRoot = "BMTRoot"

	// QMDB-twig store (append-only, position-addressed). Keys are sequential.
	// QMDBEntries: BE8(slot) -> keyHash(32) || value
	QMDBEntries = "qmdbEntries"
	// AccountChangePacks: BE8(block) || first address -> packed account
	// changes (N42_CHANGESET_PACK, modules/changeset/packed.go)
	AccountChangePacks = "AccountChangePacks"
	// QMDBEntryPacks: BE8(slot/32) -> 32 packed entries (N42_QMDB_ENTRY_PACK)
	QMDBEntryPacks = "qmdbEntryPacks"
	// QMDBTwigs: BE8(twigID) -> twigRoot(32) || activeBits(256)
	QMDBTwigs = "qmdbTwigs"
	// QMDBMeta: "root"|"version"|"nextSlot"|"liveCount"|"replay_chain_head"|"replay_src_height"
	QMDBMeta = "qmdbMeta"
	// QMDBIndex: keyHash(32) -> BE8(slot) — the persistent live-key index (replaces
	// the in-RAM map so it does not grow the Go heap with the live key set).
	QMDBIndex = "qmdbIndex"
	// QMDBTwigLeaves: BE8(twigID) -> 2048*32B leaf array. Redundant with the entry
	// log, but lets an evicted twig rehydrate in ONE sequential read instead of
	// 2048 random entry+index lookups.
	QMDBTwigLeaves = "qmdbTwigLeaves"

	// QMDB full-history layer (split twig commitment; lib/qmdb/history.go).
	// QMDBDeathStamps: BE8(twigID) -> 2048 * u32 LE death blocks (0 = alive)
	QMDBDeathStamps = "qmdbDeathStamps"
	// QMDBBlockPos: BE8(block) -> BE8(nextSlot) — E(block), the append cursor.
	QMDBBlockPos = "qmdbBlockPos"
	// QMDBKeyVers: keyHash(32) -> BE8(slot), DupSort — per-key version positions.
	QMDBKeyVers = "qmdbKeyVers"
	// QMDBTopBand: BE8(block) -> upCap(8 LE) || upper[1..64)*32B — shallow upper
	// nodes journal for historical proofs.
	QMDBTopBand = "qmdbTopBand"

	// VerkleNode stores content-addressed Verkle nodes.
	// key: commitment_bytes (64 bytes)   value: serialized_node (97B internal / 288B+ leaf)
	VerkleNode = "VerkleNode"

	// VerkleRoot stores the latest Verkle root commitment and version for recovery.
	VerkleRoot = "VerkleRoot"

	// HashedAccounts stores accounts keyed by keccak256(address).
	// Used by CalcTrieRoot (erigon2.7 trie) for standard Ethereum state root.
	// key: keccak256(address) [32B]
	// value: account encoded (V2 format)
	HashedAccounts = "HashedAccount"

	// HashedStorage stores storage keyed by keccak256(address).
	// DupSort: key = keccak256(address)[32B], value = keccak256(slot)[32B] + value
	HashedStorage = "HashedStorage"

	// TrieOfAccounts stores intermediate trie node hashes for the account trie.
	// key: nibble prefix (variable length)
	// value: MarshalTrieNode(hasState, hasTree, hasHash, hashes)
	TrieOfAccounts = "TrieAccount"

	// TrieOfStorage stores intermediate trie node hashes for storage tries.
	// DupSort: key = accountHash[32B] + nibble prefix
	TrieOfStorage = "TrieStorage"

	// MPTBranch stores Ethereum MPT (HexPatriciaHashed) branch nodes.
	// key: nibble prefix (variable length)
	// value: [afterMap:2B][cell encodings...]
	MPTBranch = "MPTBranch"

	// MPTRoot stores the latest MPT state root hash for crash recovery.
	// key: "root" (fixed)
	// value: state root hash (32 bytes)
	MPTRoot = "MPTRoot"

	// LtHashDigest stores the 2048-byte running LtHash state digest for crash recovery.
	// key: "digest" (fixed)
	// value: 2048 bytes (lattice hash digest)
	LtHashDigest = "LtHashDigest"

	// BlockWitness stores per-block execution witness (input data stream).
	// A stateless client (mobile SDK) can verify/execute a block using only
	// the block header + transactions + this witness, without full state.
	// key: block number (8 bytes, big-endian)
	// value: serialized witness (accounts + storage + code accessed), nil for empty blocks
	BlockWitness = "BlockWitness"

	// ConsensusEvidence stores per-block consensus evidence (QC + mobile BLS).
	// Moved out of Header.Extra to keep extraData ≤32 bytes (ETH standard).
	// key: block_number (8 bytes, big-endian)
	// value: ConsensusEvidence (compact binary, 140-1600 bytes)
	ConsensusEvidence = "ConsensusEvidence"

	// CommitteeRegistration records validator hand-overs: a real validator's BLS
	// public key takes over a simulated committee-pool slot. Persisted so the
	// hand-over survives restart.
	// key: pool slot (4 bytes, big-endian)
	// value: 48-byte BLS12-381 G1 public key
	CommitteeRegistration = "CommitteeRegistration"

	// QMDBUndoWindow holds the recent-blocks undo records that let eth_getProof
	// serve QMDB membership proofs at the last W block heights (the QMDB root is
	// history-dependent; see lib/qmdb/undo.go). Pruned to the window each block.
	// key: block number (8 bytes, big-endian)
	// value: qmdb.BlockUndo (compact binary, typically a few hundred bytes)
	QMDBUndoWindow = "QMDBUndoWindow"

	// ChangeSetStaged holds the changesets of blocks imported during a range
	// catch-up with history deferred: one row per block instead of thousands
	// of DupSort rows. The background history backfill moves each row into
	// AccountChangeSet/StorageChangeSet and deletes it. While any row exists
	// the node's history is incomplete and historical queries are refused.
	// key: block number (8 bytes, big-endian)
	// value: changeset.EncodeStagedBlock blob
	ChangeSetStaged = "ChangeSetStaged"

	// ContentStore stores content-addressed blobs for the CAS precompile.
	// key: keccak256(data) (32 bytes)
	// value: raw data (up to 24KB)
	ContentStore = "ContentStore"

	// TorrentHashMap maps keccak256 content hashes to BitTorrent infohashes.
	// key: keccak256(data) (32 bytes)
	// value: infohash (20 bytes) + metainfo length (4 bytes) + metainfo
	TorrentHashMap = "TorrentHashMap"

	// Ed2kHashMap maps keccak256 content hashes to ed2k/eDonkey hashes.
	// key: keccak256(data) (32 bytes)
	// value: ed2k hash (16 bytes, MD4)
	Ed2kHashMap = "Ed2kHashMap"

	// MagnetURIStore stores magnet URIs for content discovery.
	// key: keccak256(data) (32 bytes)
	// value: magnet URI string (UTF-8)
	MagnetURIStore = "MagnetURIStore"
)

const (
	SignersDB   = "signersDB"
	PoaSnapshot = "poaSnapshot"
)

var n42Tables = []string{
	Code,
	Account,
	Storage,

	DatabaseInfo,
	ChainConfig,
	BlockAccessLists,
	MobileRegistryAnchors,

	AccountsHistory,
	AccountChangeSet,
	StorageHistory,
	StorageChangeSet,

	CodeHashDict,
	CodeHashIndex,
	AddrDict,
	AddrIndex,
	DictMeta,

	Headers,
	HeaderTD,
	HeaderCanonical,
	HeaderNumber,
	BadHeaderNumber,
	ExecutedResult,

	HeadBlockKey,
	HeadHeaderKey,

	BlockBody,
	BlockTx,

	TxLookup,
	Senders,
	Receipts,
	Log,

	LogTopicIndex,
	LogAddressIndex,

	SignersDB,
	PoaSnapshot,
	Sequence,

	Reward,
	Deposit,
	BlockVerify,
	BlockRewards,
	Frames,
	SnapSyncProgress,
	SnapshotIndex,
	BlobSidecars,
	DataColumns,
	HotStuffState,
	SnapshotAccount,
	SnapshotStorage,
	SnapshotMeta,
	SnapshotJournal,
	TxPoolJournal,
	JMTNode,
	JMTRoot,
	BMTNode,
	BMTRoot,
	QMDBEntries,
	AccountChangePacks,
	QMDBEntryPacks,
	QMDBTwigs,
	QMDBMeta,
	QMDBIndex,
	QMDBTwigLeaves,
	QMDBDeathStamps,
	QMDBBlockPos,
	QMDBKeyVers,
	QMDBTopBand,
	VerkleNode,
	VerkleRoot,
	ConsensusEvidence,
	CommitteeRegistration,
	QMDBUndoWindow,
	ChangeSetStaged,
	HashedAccounts,
	HashedStorage,
	TrieOfAccounts,
	TrieOfStorage,
	MPTBranch,
	MPTRoot,
	LtHashDigest,
	BlockWitness,
	ContentStore,
	TorrentHashMap,
	Ed2kHashMap,
	MagnetURIStore,
}

var N42TableCfg = kv.TableCfg{
	AccountChangeSet: {Flags: kv.DupSort},
	StorageChangeSet: {Flags: kv.DupSort},
	QMDBKeyVers:      {Flags: kv.DupSort},
	Storage: {
		Flags:                     kv.DupSort,
		AutoDupSortKeysConversion: true,
		DupFromLen:                52, // addr(20)+slot(32), no incarnation
		DupToLen:                  20, // DupSort key = addr(20)
	},
	SnapshotStorage: {
		Flags:                     kv.DupSort,
		AutoDupSortKeysConversion: true,
		DupFromLen:                52,
		DupToLen:                  20,
	},
	HashedStorage: {
		Flags:                     kv.DupSort,
		AutoDupSortKeysConversion: true,
		DupFromLen:                64, // addrHash(32)+slotHash(32) (incarnation removed)
		DupToLen:                  32, // DupSort key = addrHash(32)
	},
	TrieOfStorage: {Flags: kv.DupSort},
}

func N42Init() {
	sort.SliceStable(n42Tables, func(i, j int) bool {
		return strings.Compare(n42Tables[i], n42Tables[j]) < 0
	})
	for _, name := range n42Tables {
		_, ok := N42TableCfg[name]
		if !ok {
			N42TableCfg[name] = kv.TableCfgItem{}
		}
	}
}
