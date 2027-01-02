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
// Top-level JSON-RPC API wiring for the eth_/net_/admin_ namespaces.
// Defines the P2PAdmin abstraction used to expose peer information and
// RPC-wide constants such as rpcEVMTimeout, rpcGasCap and the 128 KiB
// maxCallDataSize guard for eth_call. Brings together filters, rpchelper
// and internal chain subsystems behind a narrow surface consumed by the
// HTTP/WebSocket transports in modules/rpc.

package api

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/accounts"
	"github.com/n42blockchain/N42/common"
	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/api/filters"
	"github.com/n42blockchain/N42/internal/api/rpchelper"
	"github.com/n42blockchain/N42/internal/avm/abi"
	"github.com/n42blockchain/N42/internal/blockhashindex"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/txlookup"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/lib/common/fixedgas"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

const (
	// baseFee is the minimum base fee for gas price estimation in Wei
	baseFee       = 5000000
	rpcEVMTimeout = 5 * time.Second
	rpcGasCap     = 50000000

	// maxCallDataSize is the maximum allowed size for eth_call calldata (128KB).
	maxCallDataSize = 128 * 1024
)

// P2PAdmin is the minimal interface for P2P peer management exposed via admin_* RPC methods.
// Implementations must be safe for concurrent use.
type P2PAdmin interface {
	// PeerInfos returns a snapshot of currently connected peer information.
	PeerInfos() []*PeerInfo
	// SelfNodeID returns the local node's libp2p peer ID string.
	SelfNodeID() string
	// SelfEnode returns the local node's devp2p enode URL when available.
	SelfEnode() string
	// SelfENR returns the local node's serialised ENR string (empty if unavailable).
	SelfENR() string
	// SelfListenAddrs returns the multiaddrs the node is listening on.
	SelfListenAddrs() []string
	// AddPeer connects to the peer at the given multiaddr string.
	AddPeer(addr string) error
	// RemovePeer disconnects from the peer with the given peer ID string.
	RemovePeer(peerID string) error
	// HighestPeerBlock returns the highest block number reported by any connected peer.
	// Returns 0 when no peers are connected or no chain state is available.
	HighestPeerBlock() uint64
}

// MinerAdmin is the minimal interface for miner control exposed via miner_* RPC methods.
type MinerAdmin interface {
	// Mining reports whether the node is currently producing blocks.
	Mining() bool
	// SetCoinbase sets the coinbase (reward) address for block production.
	SetCoinbase(addr types.Address)
}

// API provides an Ethereum-compatible JSON-RPC API to access blockchain data.
type API struct {
	db      kv.RwDB
	bc      common.IBlockChain
	engine  consensus.Engine
	txspool common.ITxsPool

	accountManager *accounts.Manager
	chainConfig    *params.ChainConfig
	rpcMaxGasPrice uint64
	rpcMaxFilters  int // polling filter cap; 0 is filters.DefaultMaxFilters

	gpo   *Oracle
	p2p   P2PAdmin   // optional; nil until SetP2P is called
	miner MinerAdmin // optional; nil until SetMiner is called

	engineOverlay *engineOverlay

	// safeHighWater is the highest block number served for "safe" and
	// "finalized" on a commit-driven chain, so neither tag moves back while
	// the process runs (committedSafeBlock).
	safeHighWater atomic.Uint64

	txIndex        *txlookup.Service       // optional cold tx-hash→block index; nil until SetTxIndexService
	blockHashIndex *blockhashindex.Service // optional cold blockHash→number index; nil until SetBlockHashIndex

	// stateReaderProvider, when set, supplies the state reader for State()
	// instead of the default PlainState path. eth-el sets it to a hashed-canonical
	// reader (WarmOverlayReader latest / historicalstate historical), since eth-el
	// keeps no PlainState. blockNum is the block whose post-state is requested.
	stateReaderProvider func(tx kv.Tx, blockNum uint64) (state.StateReader, error)

	// proofSource, when set, answers eth_getProof for the heights it holds
	// ahead of this node's own state (eth-el: the DATC archive-plus tier).
	proofSource ProofSource

	// historicalState, when set, supplies the state reader for the heights it
	// holds ahead of stateReaderProvider / PlainState (eth-el: the DATC archive).
	historicalState HistoricalStateSource
}

// SetStateReaderProvider installs a custom state-reader factory used by State()
// (and the trace backend) in place of PlainState. Used by the eth-el public RPC
// service to read the hashed-canonical state. No-op guard: nil clears it.
func (n *API) SetStateReaderProvider(fn func(tx kv.Tx, blockNum uint64) (state.StateReader, error)) {
	n.stateReaderProvider = fn
}

// ProofSource answers eth_getProof from something that holds proofs for past
// heights — eth-el's DATC archive (archive-plus tier) — instead of this node's
// own state, which on eth-el has no historical state and no trie-backed proof
// provider. It returns the whole answer, values included, because the node
// could not read those values at a historical height either.
type ProofSource interface {
	// ProveAt answers for the post-state of blockNum. It returns
	// ErrProofNotCovered when it holds no state for that height; any other
	// error is final (a source that cannot prove what it holds must not be
	// papered over by a weaker path).
	ProveAt(ctx context.Context, tx kv.Tx, address types.Address, storageKeys []string, blockNum uint64) (*AccountResult, error)
}

// ErrProofNotCovered: the ProofSource has no state for the requested height;
// eth_getProof falls back to the node's own path.
var ErrProofNotCovered = errors.New("proof source does not cover this height")

// HistoricalStateSource reads state at past heights from something other than
// this node's own history — eth-el's DATC archive, which has every account
// and slot value at every height while the node keeps the tip only. Everything
// that goes through State() is served by it: eth_getBalance, eth_getStorageAt,
// eth_getTransactionCount, eth_getCode, and eth_call at a past block.
type HistoricalStateSource interface {
	// StateAt returns a reader of the post-state of blockNum, or
	// ErrStateNotCovered when the source does not hold that height.
	StateAt(tx kv.Tx, blockNum uint64) (state.StateReader, error)
}

// ErrStateNotCovered: the HistoricalStateSource has no state for the height.
var ErrStateNotCovered = errors.New("historical state source does not cover this height")

// SetHistoricalStateSource installs the historical state source (nil clears it).
func (n *API) SetHistoricalStateSource(src HistoricalStateSource) { n.historicalState = src }

// SetProofSource installs the historical proof source (nil clears it).
func (n *API) SetProofSource(src ProofSource) { n.proofSource = src }

// StateReaderProvider exposes the installed provider (nil on n42), so trace
// backends can build state-at-block over the same reader.
func (n *API) StateReaderProvider() func(tx kv.Tx, blockNum uint64) (state.StateReader, error) {
	return n.stateReaderProvider
}

// SetBlockHashIndex installs the cold-tier blockHash → number lookup (RecSplit
// segments) used by getBlockByHash for historical blocks no longer in the MDBX
// HeaderNumber table. It installs the self-verifying verifier: read the header
// at the candidate number and confirm its recomputed hash == the queried hash,
// so a phantom hit (the index stores no hash) is skipped and the probe
// continues to older segments. No-op if svc is nil.
func (n *API) SetBlockHashIndex(svc *blockhashindex.Service) {
	if svc == nil {
		return
	}
	svc.SetVerifier(func(blockNum uint64, blockHash types.Hash) bool {
		hdr := n.bc.GetHeaderByNumber(uint256.NewInt(blockNum))
		if hdr == nil {
			return false
		}
		return hdr.Hash() == blockHash
	})
	n.blockHashIndex = svc
}

// coldBlockByHash resolves a blockHash to its block via the cold blockHash→number
// index (verified by header-hash recompute), or nil when no index is wired or
// the hash is absent.
func (n *API) coldBlockByHash(hash types.Hash) block.IBlock {
	if n.blockHashIndex == nil {
		return nil
	}
	num := n.blockHashIndex.Lookup(hash)
	if num == nil {
		return nil
	}
	blk, _ := n.bc.GetBlockByNumber(uint256.NewInt(*num))
	return blk
}

// SetTxIndexService installs the cold-tier tx-hash → block lookup (RecSplit
// segments) used by GetTransactionByHash for historical txs no longer in the
// MDBX TxLookup table. It also installs the phantom-rejection verifier the
// lookup needs when the segments were built without the LessFalsePositives
// fingerprint: the verifier reads the candidate block and confirms it actually
// holds the queried hash, so a phantom hit is skipped and the probe continues
// to older segments. No-op if svc is nil.
func (n *API) SetTxIndexService(svc *txlookup.Service) {
	if svc == nil {
		return
	}
	svc.SetVerifier(func(blockNum uint64, h types.Hash) (uint64, bool) {
		blk, _ := n.bc.GetBlockByNumber(uint256.NewInt(blockNum))
		if blk == nil {
			return 0, false
		}
		for i, tx := range blk.Transactions() {
			if tx.Hash() == h {
				return uint64(i), true
			}
		}
		return 0, false
	})
	n.txIndex = svc
}

// NewAPI creates a new protocol API.
func NewAPI(bc common.IBlockChain, db kv.RwDB, engine consensus.Engine, txspool common.ITxsPool, accountManager *accounts.Manager, config *params.ChainConfig) *API {
	return &API{
		db:             db,
		bc:             bc,
		engine:         engine,
		txspool:        txspool,
		accountManager: accountManager,
		chainConfig:    config,
		engineOverlay:  newEngineOverlay(),
	}
}

func (api *API) SetGpo(gpo *Oracle) {
	api.gpo = gpo
}

// SetP2P wires a P2P backend into the API so that admin_* methods can return real peer data.
func (api *API) SetP2P(p P2PAdmin) {
	api.p2p = p
}

// SetMiner wires a miner backend into the API so that miner_* methods reflect actual state.
func (api *API) SetMiner(m MinerAdmin) {
	api.miner = m
}

func (api *API) Apis() []jsonrpc.API {
	api.enableSnapshotTags()
	nonceLock := new(AddrLocker)
	return []jsonrpc.API{
		{
			Namespace: "eth",
			Service:   NewBlockChainAPI(api),
		}, {
			Namespace: "eth",
			Service:   NewN42API(api),
		}, {
			Namespace: "eth",
			Service:   NewTransactionAPI(api, nonceLock),
		}, {
			Namespace: "web3",
			Service:   &Web3API{api},
		}, {
			Namespace: "net",
			Service:   NewNetAPI(api, chainIDUint64(api.GetChainConfig())),
		},
		{
			Namespace: "debug",
			Service:   NewDebugAPI(api),
		},
		{
			Namespace: "txpool",
			Service:   NewTxsPoolAPI(api),
		}, {
			Namespace: "eth",
			Service:   filters.NewFilterAPIWithLimit(api, 5*time.Minute, api.rpcMaxFilters),
		}, {
			Namespace: "n42",
			Service:   NewConsensusAPI(api),
		}, {
			Namespace: "n42",
			Service:   &PQAPI{api},
		},
	}
}

func chainIDUint64(cfg *params.ChainConfig) uint64 {
	if cfg == nil || cfg.ChainID == nil {
		return 0
	}
	return cfg.ChainID.Uint64()
}

func (n *API) TxsPool() common.ITxsPool { return n.txspool }

// SetRPCMaxGasPrice configures native transaction admission before RPC starts.
// Zero keeps the historical 1000 gwei ceiling; it never disables fee checking.
func (n *API) SetRPCMaxGasPrice(wei uint64) { n.rpcMaxGasPrice = wei }

// SetRPCMaxFilters caps the polling filters installed at once; zero keeps
// filters.DefaultMaxFilters. Call it before Apis.
func (n *API) SetRPCMaxFilters(max int) { n.rpcMaxFilters = max }

func (n *API) Database() kv.RwDB              { return n.db }
func (n *API) Engine() consensus.Engine       { return n.engine }
func (n *API) BlockChain() common.IBlockChain { return n.bc }

// overlayHeader finds a header in the engine overlay (blocks not yet stored).
func (n *API) overlayHeader(hash types.Hash) *block.Header {
	if n.engineOverlay == nil {
		return nil
	}
	if blk := n.engineOverlay.blockByHash(hash); blk != nil {
		return blockHeader(blk)
	}
	return nil
}

// ancestorHeader finds a header for BLOCKHASH in the engine overlay or in the
// chain; nil when it is in neither. It can open a read transaction: a caller
// that holds one uses ancestorHeaderIn.
func (n *API) ancestorHeader(hash types.Hash, number uint64) *block.Header {
	if h := n.overlayHeader(hash); h != nil {
		return h
	}
	if n.bc == nil {
		return nil
	}
	h, _ := n.bc.GetHeader(hash, uint256.NewInt(number)).(*block.Header)
	return h
}

// ancestorHeaderIn is ancestorHeader through the caller's own read transaction.
// Read transactions are limited: calls that each held one while they waited
// for a second could block each other for good.
func (n *API) ancestorHeaderIn(tx kv.Tx) func(types.Hash, uint64) *block.Header {
	return func(hash types.Hash, number uint64) *block.Header {
		if h := n.overlayHeader(hash); h != nil {
			return h
		}
		return rawdb.ReadHeader(tx, hash, number)
	}
}

func (n *API) GetEvm(ctx context.Context, msg internal.Message, ibs evmtypes.IntraBlockState, header block.IHeader, vmConfig *vm2.Config) (*vm2.EVM, func() error, error) {
	return n.newEvm(msg, ibs, header, vmConfig, n.ancestorHeader)
}

func (n *API) newEvm(msg internal.Message, ibs evmtypes.IntraBlockState, header block.IHeader, vmConfig *vm2.Config, getHeader func(types.Hash, uint64) *block.Header) (*vm2.EVM, func() error, error) {
	vmError := func() error { return nil }
	if vmConfig == nil {
		vmConfig = &vm2.Config{}
	}

	concreteHeader, ok := header.(*block.Header)
	if !ok {
		return nil, nil, errors.New("GetEvm: invalid header type assertion")
	}

	txContext := internal.NewEVMTxContext(msg)
	context := internal.NewCheckedEVMBlockContext(concreteHeader, getHeader, n.engine, n.GetChainConfig())
	if vmConfig.NoBaseFee && isEthereumChain(n.GetChainConfig()) && msg.GasPrice().IsZero() {
		context.BaseFee = new(uint256.Int) // a call without a gas price sees no base fee
	}

	return vm2.NewEVM(context, txContext, ibs, n.GetChainConfig(), *vmConfig), vmError, nil
}

func (n *API) State(tx kv.Tx, blockNrOrHash jsonrpc.BlockNumberOrHash) evmtypes.IntraBlockState {
	blockNrOrHash, err := n.gateSelector(tx, kindState, blockNrOrHash)
	if err != nil {
		return nil // StateUnavailableError reports why
	}
	if ibs := n.overlayState(tx, blockNrOrHash); ibs != nil {
		return ibs
	}
	// Before the canonical lookup: a node bootstrapped from a snapshot cannot
	// resolve an old block at all, yet the source holds its state.
	if n.historicalState != nil {
		if num, ok := proofBlockNumber(tx, blockNrOrHash); ok {
			if reader, err := n.historicalState.StateAt(tx, num); err == nil && reader != nil {
				return state.New(reader)
			} else if err != nil && !errors.Is(err, ErrStateNotCovered) {
				log.Warn("historical state source failed", "block", num, "err", err)
				return nil
			}
		}
	}
	_, blockHash, err := rpchelper.GetCanonicalBlockNumber(blockNrOrHash, tx)
	if err != nil {
		return nil
	}

	blockNr := rawdb.ReadHeaderNumber(tx, blockHash)
	if nil == blockNr {
		return nil
	}

	// eth-el (or any hashed-canonical backend) plugs its own reader here; the
	// default n42 path reads PlainState as-of blockNr+1.
	if n.stateReaderProvider != nil {
		reader, err := n.stateReaderProvider(tx, *blockNr)
		if err != nil || reader == nil {
			return nil
		}
		return state.New(reader)
	}

	// Sealed horizon gate: below it the changeset rows live in aux era
	// files while the history index still points at them — GetAsOf would
	// silently resolve to zero/latest values. Refuse instead of lying.
	// The pruner's horizon (full prune mode) is the same rule.
	if err := rawdb.CheckHistoricalState(*blockNr); err != nil {
		log.Debug("historical state refused", "block", *blockNr, "err", err)
		return nil
	}

	// Deferred catch-up history (--sync.defer-history): until the background
	// backfill completes, changesets or index entries are missing for a range
	// of blocks, and any as-of lookup below the head may need one of them.
	if err := historyGapRefusal(tx, *blockNr); err != nil {
		log.Debug("historical state refused", "block", *blockNr, "err", err)
		return nil
	}

	// Same rule, different cause: with N42_NO_HISTORY_INDEX the inverted index
	// is not being written, so NewPlainState cannot resolve a past height and
	// would answer from whatever PlainState currently holds — the wrong value,
	// returned confidently. `latest` is unaffected: it reads PlainState, which
	// is exactly what it should read.
	if state.HistoryIndexDisabled() {
		if head := n.currentHeadNumber(); head > 0 && *blockNr < head {
			log.Debug("historical state refused: history index disabled on this node",
				"block", *blockNr, "head", head)
			return nil
		}
	}

	// Historical lookup searches for the first change AFTER the requested
	// height, falling back to current plain state when none is indexed. Even a
	// query below the marker can need a change in the unindexed tail. Refuse
	// all historical queries until the index covers this snapshot's head.
	// Keep latest available: it needs no later change. Read the head through
	// the same transaction as the marker and state so a concurrent import or
	// reorg cannot mix different snapshots in this decision.
	if state.HistoryIndexDeferred() {
		head := rawdb.ReadHeaderNumber(tx, rawdb.ReadHeadBlockHash(tx))
		if head == nil {
			return nil // coverage cannot be established
		}
		indexed, ok, err := rawdb.ReadHistoryIndexedThrough(tx)
		if err != nil {
			ok = false
		}
		if deferredRefusesQuery(*blockNr, *head, indexed, ok) {
			log.Debug("historical state refused: history index has not reached the snapshot head",
				"block", *blockNr, "indexedThrough", indexed, "markerPresent", ok, "head", *head)
			return nil
		}
	}

	stateReader := state.NewPlainState(tx, *blockNr+1)
	return state.New(stateReader)
}

// historyGapRefusal returns changeset.ErrHistoryNotYetAvailable for a query
// below the head while deferred catch-up history is being backfilled. The head
// is read through tx, the same snapshot as the gap.
func historyGapRefusal(tx kv.Tx, blockNr uint64) error {
	gap, err := changeset.ReadHistoryGap(tx)
	if err != nil {
		return err
	}
	if !gap.Active {
		return nil
	}
	head := rawdb.ReadHeaderNumber(tx, rawdb.ReadHeadBlockHash(tx))
	if head != nil && blockNr >= *head {
		return nil // latest reads PlainState, which is complete
	}
	return fmt.Errorf("%w: block %d (deferred catch-up history %d-%d is being backfilled)",
		changeset.ErrHistoryNotYetAvailable, blockNr, gap.From, gap.To)
}

// StateUnavailableError explains a nil State: it returns the deferred-history
// refusal for blockNrOrHash, or nil when State was nil for another reason
// (those keep their existing null result).
func (n *API) StateUnavailableError(tx kv.Tx, blockNrOrHash jsonrpc.BlockNumberOrHash) error {
	blockNrOrHash, err := n.gateSelector(tx, kindState, blockNrOrHash)
	if err != nil {
		return err
	}
	_, blockHash, err := rpchelper.GetCanonicalBlockNumber(blockNrOrHash, tx)
	if err != nil {
		return nil
	}
	blockNr := rawdb.ReadHeaderNumber(tx, blockHash)
	if blockNr == nil {
		return nil
	}
	return historyGapRefusal(tx, *blockNr)
}

// deferredRefusesQuery decides whether the deferred-index gate refuses a query.
// head must be known and belong to the same database snapshot as indexed.
// Historical reads require the complete index through head, including changes
// after blockNr. Current state remains available while backfill is running.
func deferredRefusesQuery(blockNr, head, indexed uint64, markerPresent bool) bool {
	if blockNr >= head {
		return false
	}
	return !markerPresent || indexed < head
}

// currentHeadNumber returns the chain head height, or 0 when it cannot be
// determined. Used by the history-index gate to tell a historical query from a
// `latest` one; 0 makes the gate fail OPEN, which is right here — refusing
// every query because the head is momentarily unreadable would be a worse
// failure than the one the gate prevents, and the sealed-horizon gate above
// treats an unknown horizon the same way.
func (n *API) currentHeadNumber() uint64 {
	if n == nil || n.bc == nil {
		return 0
	}
	cur := n.bc.CurrentBlock()
	if cur == nil {
		return 0
	}
	return cur.Number64().Uint64()
}

func (n *API) blockByEngineHash(hash types.Hash) block.IBlock {
	if n == nil || n.bc == nil || hash == (types.Hash{}) {
		return nil
	}
	if n.engineOverlay != nil {
		if blk := n.engineOverlay.blockByHash(hash); blk != nil {
			return blk
		}
	}
	blk, _ := n.bc.GetBlockByHash(hash)
	return blk
}

// ForkchoiceHeadBlock returns the latest block visible through the Engine overlay.
func (n *API) ForkchoiceHeadBlock() block.IBlock {
	return n.resolveForkchoiceTaggedBlock(jsonrpc.LatestBlockNumber)
}

// ForkchoiceBlockByNumber returns the canonical block visible through the Engine overlay.
func (n *API) ForkchoiceBlockByNumber(number uint64) block.IBlock {
	if n == nil || n.bc == nil {
		return nil
	}
	if n.engineOverlay != nil {
		if blk := n.engineOverlay.blockByNumber(number); blk != nil {
			return blk
		}
	}
	blk, _ := n.bc.GetBlockByNumber(uint256.NewInt(number))
	return blk
}

// ForkchoiceBlockByHash returns a block visible through the Engine overlay or base chain.
func (n *API) ForkchoiceBlockByHash(hash types.Hash) block.IBlock {
	return n.blockByEngineHash(hash)
}

// ForkchoiceBlockHash returns the Engine-visible hash for the given block.
func (n *API) ForkchoiceBlockHash(blk block.IBlock) types.Hash {
	if blk == nil {
		return types.Hash{}
	}
	if n != nil && n.engineOverlay != nil {
		return n.engineOverlay.hashForBlock(blk, n.chainConfig)
	}
	return ethCompatibleBlockHash(blk, n.chainConfig)
}

// MarkRejectedPayloadHash records a payload hash discovered by an external
// sync path as descending from an invalid block. Engine newPayload and
// forkchoiceUpdated calls consult the same overlay and can therefore return
// INVALID even when the invalid ancestor itself arrived over devp2p.
func (n *API) MarkRejectedPayloadHash(hash types.Hash, latestValidHash *types.Hash) {
	if n == nil || n.engineOverlay == nil || hash == (types.Hash{}) {
		return
	}
	n.engineOverlay.markRejectedHash(hash, latestValidHash)
}

func (n *API) resolveForkchoiceTaggedBlock(number jsonrpc.BlockNumber) block.IBlock {
	if n == nil || n.bc == nil {
		return nil
	}
	current := n.bc.CurrentBlock()
	if n.engineOverlay == nil {
		if number == jsonrpc.LatestBlockNumber || number == jsonrpc.PendingBlockNumber || number == jsonrpc.SafeBlockNumber || number == jsonrpc.FinalizedBlockNumber {
			return current
		}
		return nil
	}
	switch number {
	case jsonrpc.LatestBlockNumber, jsonrpc.PendingBlockNumber:
		return n.engineOverlay.headBlock(current)
	case jsonrpc.SafeBlockNumber:
		safeHash, _ := n.engineOverlay.forkchoiceHashes()
		if blk := n.blockByEngineHash(safeHash); blk != nil {
			return blk
		}
	case jsonrpc.FinalizedBlockNumber:
		_, finalizedHash := n.engineOverlay.forkchoiceHashes()
		if blk := n.blockByEngineHash(finalizedHash); blk != nil {
			return blk
		}
	default:
		return nil
	}
	if reader, ok := n.bc.(interface {
		ForkchoiceTaggedBlock(jsonrpc.BlockNumber) block.IBlock
	}); ok {
		return reader.ForkchoiceTaggedBlock(number)
	}
	return n.committedSafeBlock()
}

// committedSafeBlock answers "safe" and "finalized" on a chain whose
// canonical head moves only on a consensus commit (n42 native HotStuff; eth-el
// answers them from the Engine API forkchoice above). It returns the block
// at committed head - 1 (genesis at head 0): execution is deferred by one
// block, so header(H+1).Root certifies the post-state of H and H's
// execution result is certified only once H+1 is committed. The number
// served never moves back while the process runs (safeHighWater). On a
// datadir started from a snapshot bundle the floor is the pivot P (committed,
// QC-anchored, its state in the bundle), never P - 1, whose header is only a
// placeholder below the snapshot; P is held until the chain passes P + 1.
// Below a datadir's first body the head itself is served until the next
// commit. "latest" is the committed head; it can move back once at startup
// when alignCanonicalToApplied pulls a canonical head that ran ahead of
// execution back to the applied head. Nil on any other chain.
func (n *API) committedSafeBlock() block.IBlock {
	cc, ok := n.bc.(interface{ CanonicalByCommitOnly() bool })
	if !ok || !cc.CanonicalByCommitOnly() {
		return nil
	}
	current := n.bc.CurrentBlock()
	if current == nil {
		return nil
	}
	head := current.Number64().Uint64()
	want := uint64(0)
	if head > 0 {
		want = head - 1
	}
	if hw := n.safeHighWater.Load(); hw > want {
		want = hw
	}
	if b, err := n.snapshotBounds(); err == nil && b.IsSnapshot() && want < b.StateFrom {
		want = b.StateFrom
	}
	if want > head {
		want = head // defensive: the canonical head was pulled back below the mark
	}
	var blk block.IBlock
	if want == head {
		blk = current
	} else if b, err := n.bc.GetBlockByNumber(uint256.NewInt(want)); err == nil && b != nil {
		blk = b
	} else {
		blk, want = current, head
	}
	for {
		hw := n.safeHighWater.Load()
		if want <= hw || n.safeHighWater.CompareAndSwap(hw, want) {
			break
		}
	}
	return blk
}

func (n *API) resolveForkchoiceTaggedHeader(number jsonrpc.BlockNumber) *block.Header {
	blk := n.resolveForkchoiceTaggedBlock(number)
	if blk == nil {
		return nil
	}
	return blockHeader(blk)
}

func (n *API) overlayState(tx kv.Tx, blockNrOrHash jsonrpc.BlockNumberOrHash) *state.IntraBlockState {
	if n == nil || n.engineOverlay == nil || n.bc == nil || n.db == nil || tx == nil {
		return nil
	}
	var (
		blk  block.IBlock
		hash types.Hash
	)
	if blockNr, ok := blockNrOrHash.Number(); ok {
		switch blockNr {
		case jsonrpc.LatestBlockNumber, jsonrpc.PendingBlockNumber:
			blk = n.resolveForkchoiceTaggedBlock(blockNr)
		case jsonrpc.SafeBlockNumber, jsonrpc.FinalizedBlockNumber:
			blk = n.resolveForkchoiceTaggedBlock(blockNr)
		default:
			if blockNr >= 0 {
				blk = n.engineOverlay.blockByNumber(uint64(blockNr.Int64()))
			}
		}
		if blk == nil {
			return nil
		}
		hash = n.engineOverlay.hashForBlock(blk, n.chainConfig)
	} else if blockHash, ok := blockNrOrHash.Hash(); ok {
		hash = blockHash
		blk = n.engineOverlay.blockByHash(blockHash)
	} else {
		return nil
	}
	if blk == nil {
		return nil
	}
	overlayState, err := n.engineOverlay.stateOverlayByHash(hash)
	if err != nil || overlayState == nil || overlayState.checkBase(tx, n.GetChainConfig()) != nil {
		return nil
	}
	var base state.StateReader
	if n.stateReaderProvider != nil {
		if base, err = n.stateReaderProvider(tx, overlayState.baseBlockNumber); err != nil {
			return nil
		}
	}
	_, ibs, err := newOverlayStateView(n.db, tx, uint64FromUint256OrZero(blk.Number64()), overlayState, base)
	if err != nil {
		return nil
	}
	return ibs
}

func (n *API) GetChainConfig() *params.ChainConfig {
	return n.chainConfig
}

// doWeb3Call executes a read-only EVM call for the web3:// gateway.
// Returns the raw output bytes from the contract execution.
func (n *API) doWeb3Call(ctx context.Context, tx kv.Tx, to types.Address, calldata []byte, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]byte, error) {
	ibs := n.State(tx, blockNrOrHash)
	if ibs == nil {
		return nil, fmt.Errorf("state not available")
	}

	concreteHeader, ok := n.bc.CurrentBlock().Header().(*block.Header)
	if !ok || concreteHeader == nil {
		return nil, fmt.Errorf("header not available")
	}

	msg := transaction.NewMessage(types.Address{}, &to, 0, uint256.NewInt(0), 50000000,
		uint256.NewInt(0), uint256.NewInt(0), uint256.NewInt(0), nil, nil,
		calldata, nil, false, true)

	vmCfg := vm2.Config{NoBaseFee: true}
	blockCtx := internal.NewCheckedEVMBlockContext(concreteHeader, n.ancestorHeaderIn(tx), n.engine, n.chainConfig)
	txCtx := internal.NewEVMTxContext(msg)
	evm := vm2.NewEVM(blockCtx, txCtx, ibs, n.chainConfig, vmCfg)

	gp := new(common.GasPool).AddGas(50000000)
	result, err := applyMessage(evm, msg, gp, ibs)
	if err != nil {
		return nil, err
	}
	if result.Err != nil {
		return nil, result.Err
	}
	return result.Return(), nil
}

func (n *API) RPCGasCap() uint64 {
	return rpcGasCap
}

// BlockChainAPI provides an API to access Ethereum blockchain data.
type BlockChainAPI struct {
	api *API
}

// NewBlockChainAPI creates a new blockchain API.
func NewBlockChainAPI(api *API) *BlockChainAPI {
	return &BlockChainAPI{api}
}

// ChainId returns the chain ID used for signing replay-protected transactions.
func (api *BlockChainAPI) ChainId() *hexutil.Big {
	if api == nil || api.api == nil {
		return nil
	}
	cfg := api.api.GetChainConfig()
	if cfg == nil || cfg.ChainID == nil {
		return nil
	}
	return (*hexutil.Big)(cfg.ChainID)
}

// stateReadError returns the first failed read of a state. Its getters answer a
// failed read with a zero, which must not go out as the value.
func stateReadError(ibs evmtypes.IntraBlockState) error {
	if e, ok := ibs.(interface{ Error() error }); ok {
		return e.Error()
	}
	return nil
}

// applyMessage runs msg on ibs. A result, or a refusal, that rests on a failed
// read of the state is no answer: that read is the error.
func applyMessage(evm *vm2.EVM, msg internal.Message, gp *common.GasPool, ibs evmtypes.IntraBlockState) (*internal.ExecutionResult, error) {
	result, err := internal.ApplyMessage(evm, msg, gp, true, false)
	if rerr := stateReadError(ibs); rerr != nil {
		return nil, rerr
	}
	return result, err
}

// stateAfter opens the state after the block with that hash, under the same
// rules as State, and the transaction it reads through. The caller rolls tx
// back when it is done, and reads everything else through tx as well
// (ancestorHeaderIn): read transactions are limited, and one that waits for a
// second can block the node.
func (n *API) stateAfter(ctx context.Context, hash types.Hash) (*state.IntraBlockState, kv.Tx, error) {
	tx, err := n.db.BeginRo(ctx)
	if err != nil {
		return nil, nil, err
	}
	at := jsonrpc.BlockNumberOrHashWithHash(hash, false)
	if ibs, ok := n.State(tx, at).(*state.IntraBlockState); ok && ibs != nil {
		return ibs, tx, nil
	}
	err = n.StateUnavailableError(tx, at)
	tx.Rollback()
	if err == nil {
		err = fmt.Errorf("state after block %x is not available", hash)
	}
	return nil, nil, err
}

// GetBalance returns the amount of wei for the given address at the given block.
func (s *BlockChainAPI) GetBalance(ctx context.Context, address avmcommon.Address, blockNrOrHash jsonrpc.BlockNumberOrHash) (*hexutil.Big, error) {
	tx, err := s.api.db.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	state := s.api.State(tx, blockNrOrHash)
	if state == nil {
		return nil, s.api.StateUnavailableError(tx, blockNrOrHash)
	}
	balance := state.GetBalance(*avmtypes.ToastAddress(&address))
	if err := stateReadError(state); err != nil {
		return nil, err
	}
	return (*hexutil.Big)(balance.ToBig()), nil
}

// headNumberReader is implemented by chain backends whose head can be ahead of
// the newest block they hold: an eth-el datadir seeded from a snapshot has the
// head's state and head marker, but the head block itself only in headerc/bodyc
// until the first peer block is imported, so CurrentBlock is nil until then.
type headNumberReader interface {
	HeadNumber() (uint64, bool)
}

func (s *BlockChainAPI) BlockNumber() hexutil.Uint64 {
	currentBlock := s.api.BlockChain().CurrentBlock()
	if s.api != nil && s.api.engineOverlay != nil {
		currentBlock = s.api.engineOverlay.headBlock(currentBlock)
	}
	var number uint64
	if currentBlock != nil {
		if header := currentBlock.Header(); header != nil {
			if num := header.Number64(); num != nil {
				number = num.Uint64()
			}
		}
	}
	if hr, ok := s.api.BlockChain().(headNumberReader); ok {
		if head, ok := hr.HeadNumber(); ok && head > number {
			number = head
		}
	}
	return hexutil.Uint64(number)
}

// EarliestBlock returns the earliest block number that still has full data
// available. After EIP-4444 style history expiry, older blocks are pruned
// and this value advances. Returns 0x0 when all history is available.
func (s *BlockChainAPI) EarliestBlock() hexutil.Uint64 {
	return hexutil.Uint64(s.api.BlockChain().EarliestBlock())
}

func normalizeBlockNumberForHistory(number jsonrpc.BlockNumber, bc common.IBlockChain) (jsonrpc.BlockNumber, error) {
	if number == jsonrpc.PendingBlockNumber || number == jsonrpc.LatestBlockNumber || number == jsonrpc.SafeBlockNumber || number == jsonrpc.FinalizedBlockNumber {
		return number, nil
	}
	if number == jsonrpc.EarliestTagBlockNumber {
		number = jsonrpc.EarliestBlockNumber // ungated callers keep the legacy meaning
	}
	if number < 0 {
		return 0, fmt.Errorf("invalid block number: %d", number)
	}
	if number == jsonrpc.EarliestBlockNumber && bc != nil {
		if earliest := bc.EarliestBlock(); earliest > 0 {
			return jsonrpc.BlockNumber(earliest), nil
		}
	}
	return number, nil
}

// GetCode returns the code stored at the given address in the state for the given block.
func (s *BlockChainAPI) GetCode(ctx context.Context, address avmcommon.Address, blockNrOrHash jsonrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	tx, err := s.api.db.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	state := s.api.State(tx, blockNrOrHash)
	if state == nil {
		return nil, s.api.StateUnavailableError(tx, blockNrOrHash)
	}
	code := state.GetCode(*avmtypes.ToastAddress(&address))
	if err := stateReadError(state); err != nil {
		return nil, err
	}
	return code, nil
}

// GetStorageAt returns the storage from the state at the given address, key and
// block number. The rpc.LatestBlockNumber and rpc.PendingBlockNumber metadata block
// numbers are also allowed.
// The value is 32-byte, zero-padded DATA as the execution-apis spec requires
// (a zero slot is 0x000...000, not "0x").
func (s *BlockChainAPI) GetStorageAt(ctx context.Context, address types.Address, key string, blockNrOrHash jsonrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	tx, err := s.api.db.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	state := s.api.State(tx, blockNrOrHash)
	if state == nil {
		return nil, s.api.StateUnavailableError(tx, blockNrOrHash)
	}
	var va uint256.Int
	k, err := decodeStorageKey(key)
	if err != nil {
		return nil, err
	}
	state.GetState(address, &k, &va)
	if err := stateReadError(state); err != nil {
		return nil, err
	}
	b32 := va.Bytes32()
	return b32[:], nil
}

// decodeStorageKey reads a storage key: hex of at most 32 bytes, with or without
// 0x and leading zeros.
func decodeStorageKey(key string) (types.Hash, error) {
	digits := strings.TrimPrefix(strings.TrimPrefix(key, "0x"), "0X")
	if len(digits) > 2*types.HashLength {
		return types.Hash{}, &engineInvalidParamsError{msg: fmt.Sprintf("storage key too long (want at most 32 bytes): %q", key)}
	}
	if len(digits)%2 == 1 {
		digits = "0" + digits
	}
	raw, err := hex.DecodeString(digits)
	if err != nil {
		return types.Hash{}, &engineInvalidParamsError{msg: fmt.Sprintf("invalid hex in storage key: %q", key)}
	}
	return types.BytesToHash(raw), nil
}

// GetStorageValues returns storage values of several accounts in a single call.
func (s *BlockChainAPI) GetStorageValues(ctx context.Context, requests map[types.Address][]string, blockNrOrHash jsonrpc.BlockNumberOrHash) (map[types.Address][]hexutil.Bytes, error) {
	const maxKeys = 1024
	total := 0
	for _, keys := range requests {
		total += len(keys)
	}
	if total == 0 {
		return nil, &engineInvalidParamsError{msg: "empty request"}
	}
	if total > maxKeys {
		return nil, &engineInvalidParamsError{msg: fmt.Sprintf("too many keys: %d, max %d", total, maxKeys)}
	}

	tx, err := s.api.db.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	ibs := s.api.State(tx, blockNrOrHash)
	if ibs == nil {
		if err := s.api.StateUnavailableError(tx, blockNrOrHash); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("state not available")
	}

	results := make(map[types.Address][]hexutil.Bytes, len(requests))
	for address, keys := range requests {
		values := make([]hexutil.Bytes, len(keys))
		for i, key := range keys {
			k, err := decodeStorageKey(key)
			if err != nil {
				return nil, err
			}
			var va uint256.Int
			ibs.GetState(address, &k, &va)
			b32 := va.Bytes32()
			values[i] = b32[:]
		}
		results[address] = values
	}
	if err := stateReadError(ibs); err != nil {
		return nil, err
	}
	return results, nil
}

// GetUncleCountByBlockHash returns number of uncles in the block for the given block hash
func (s *BlockChainAPI) GetUncleCountByBlockHash(ctx context.Context, blockHash avmcommon.Hash) *hexutil.Uint {
	if block, _ := s.getBlockByHash(avmtypes.ToastHash(blockHash)); block != nil {
		uncles, err := s.api.uncles(ctx, block)
		if err != nil {
			return nil
		}
		n := hexutil.Uint(len(uncles))
		return &n
	}
	return nil
}

// GetUncleByBlockHashAndIndex returns the uncle block for the given block hash and index.
// Only Ethereum proof-of-work blocks have uncles.
func (s *BlockChainAPI) GetUncleByBlockHashAndIndex(ctx context.Context, blockHash avmcommon.Hash, index hexutil.Uint) (map[string]interface{}, error) {
	blk, _ := s.getBlockByHash(avmtypes.ToastHash(blockHash))
	return s.api.uncleByIndex(ctx, blk, index)
}

// Result structs for GetProof
type AccountResult struct {
	Address      types.Address   `json:"address"`
	AccountProof []string        `json:"accountProof"`
	Balance      *hexutil.Big    `json:"balance"`
	CodeHash     types.Hash      `json:"codeHash"`
	Nonce        hexutil.Uint64  `json:"nonce"`
	StorageHash  types.Hash      `json:"storageHash"`
	StorageProof []StorageResult `json:"storageProof"`
}

type StorageResult struct {
	Key   string       `json:"key"`
	Value *hexutil.Big `json:"value"`
	Proof []string     `json:"proof"`
}

// OverrideAccount indicates the overriding fields of account during the execution
// of a message call.
// Note, state and stateDiff can't be specified at the same time. If state is
// set, message execution will only use the data in the given state. Otherwise
// if stateDiff is set, all diff will be applied first and then execute the call
// message.
type OverrideAccount struct {
	Nonce      *hexutil.Uint64                    `json:"nonce"`
	Code       *hexutil.Bytes                     `json:"code"`
	Balance    **hexutil.Big                      `json:"balance"`
	StatsPrint *map[avmcommon.Hash]avmcommon.Hash `json:"state"`
	StateDiff  *map[avmcommon.Hash]avmcommon.Hash `json:"stateDiff"`
}

// StateOverride is the collection of overridden accounts.
type StateOverride map[avmcommon.Address]OverrideAccount

// Apply overrides the fields of specified accounts into the given state.
func (diff *StateOverride) Apply(state *state.IntraBlockState) error {
	if diff == nil {
		return nil
	}
	for addr, account := range *diff {
		// Override account nonce.
		if account.Nonce != nil {
			state.SetNonce(*avmtypes.ToastAddress(&addr), uint64(*account.Nonce))
		}
		// Override account(contract) code.
		if account.Code != nil {
			state.SetCode(*avmtypes.ToastAddress(&addr), *account.Code)
		}
		// Override account balance.
		if account.Balance != nil {
			balance, _ := uint256.FromBig((*big.Int)(*account.Balance))
			state.SetBalance(*avmtypes.ToastAddress(&addr), balance)
		}
		if account.StatsPrint != nil && account.StateDiff != nil {
			return fmt.Errorf("account %s has both 'state' and 'stateDiff'", addr.String())
		}
		if account.StatsPrint != nil {
			statesPrint := make(map[types.Hash]uint256.Int)
			for k, v := range *account.StatsPrint {
				d, _ := uint256.FromBig(v.Big())
				statesPrint[avmtypes.ToastHash(k)] = *d
			}
			state.SetStorage(*avmtypes.ToastAddress(&addr), statesPrint)
		}
		// Apply state diff into specified accounts.
		if account.StateDiff != nil {
			for key, value := range *account.StateDiff {
				k := avmtypes.ToastHash(key)
				v, _ := uint256.FromBig(value.Big())
				state.SetState(*avmtypes.ToastAddress(&addr), &k, *v)
			}
		}
	}
	return nil
}

// BlockOverrides is a set of header fields to override.
type BlockOverrides struct {
	Number     *hexutil.Big
	Difficulty *hexutil.Big
	Time       *hexutil.Uint64
	GasLimit   *hexutil.Uint64
	Coinbase   *types.Address
	Random     *types.Hash
	BaseFee    *hexutil.Big

	// Withdrawals can't be overridden: no call sees them.
	Withdrawals interface{}
}

// Apply overrides the given header fields into the given block context.
func (diff *BlockOverrides) Apply(blockCtx *evmtypes.BlockContext) error {
	if diff == nil {
		return nil
	}
	if diff.Withdrawals != nil {
		return &engineInvalidParamsError{msg: `block override "withdrawals" is not supported for this RPC method`}
	}
	if diff.Number != nil {
		number, err := uint256FromBig(diff.Number.ToInt())
		if err != nil {
			return fmt.Errorf("invalid block override number: %w", err)
		}
		if number != nil {
			blockCtx.BlockNumber = number.Uint64()
		}
	}
	if diff.Difficulty != nil {
		blockCtx.Difficulty = diff.Difficulty.ToInt()
	}
	if diff.Time != nil {
		blockCtx.Time = uint64(*diff.Time)
	}
	if diff.GasLimit != nil {
		blockCtx.GasLimit = uint64(*diff.GasLimit)
	}
	if diff.Coinbase != nil {
		blockCtx.Coinbase = *diff.Coinbase
	}
	if diff.Random != nil {
		blockCtx.PrevRanDao = diff.Random
	}
	if diff.BaseFee != nil {
		baseFee, err := uint256FromBig(diff.BaseFee.ToInt())
		if err != nil {
			return fmt.Errorf("invalid block override base fee: %w", err)
		}
		blockCtx.BaseFee = baseFee
	}
	return nil
}

func DoCall(ctx context.Context, api *API, args TransactionArgs, blockNrOrHash jsonrpc.BlockNumberOrHash, overrides *StateOverride, timeout time.Duration, globalGasCap uint64) (*internal.ExecutionResult, error) {
	defer func(start time.Time) { log.Debug("Executing EVM call finished", "runtime", time.Since(start)) }(time.Now())

	// Reject oversized calldata to prevent memory abuse
	if args.Data != nil && len(*args.Data) > maxCallDataSize {
		return nil, fmt.Errorf("calldata size %d exceeds maximum allowed %d bytes", len(*args.Data), maxCallDataSize)
	}

	var header block.IHeader
	var err error
	if blockNr, ok := blockNrOrHash.Number(); ok {
		blockNr, resolveErr := api.gateNumber(kindState, blockNr)
		if resolveErr != nil {
			return nil, resolveErr
		}
		resolvedBlockNr, resolveErr := normalizeBlockNumberForHistory(blockNr, api.BlockChain())
		if resolveErr != nil {
			return nil, resolveErr
		}
		if resolvedBlockNr < jsonrpc.EarliestBlockNumber {
			header = api.resolveForkchoiceTaggedHeader(resolvedBlockNr)
		} else {
			header = api.BlockChain().GetHeaderByNumber(uint256.NewInt(uint64(resolvedBlockNr.Int64())))
		}
	}
	if hash, ok := blockNrOrHash.Hash(); ok {
		header, err = api.BlockChain().GetHeaderByHash(hash)
	}
	if err != nil {
		return nil, err
	}
	if header == nil {
		return nil, errors.New("block not found")
	}
	tx, err := api.db.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	ibs := api.State(tx, blockNrOrHash)
	if ibs == nil {
		if err := api.StateUnavailableError(tx, blockNrOrHash); err != nil {
			return nil, err
		}
		return nil, errors.New("cannot load state")
	}
	if concreteState, ok := ibs.(*state.IntraBlockState); ok {
		if err := overrides.Apply(concreteState); err != nil {
			return nil, err
		}
	} else if overrides != nil && len(*overrides) > 0 {
		return nil, errors.New("state overrides require *state.IntraBlockState")
	}
	// Setup context so it may be cancelled the call has completed
	// or, in case of unmetered gas, setup a context with a timeout.
	var cancel context.CancelFunc
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	// Make sure the context is cancelled when the call has completed
	// this makes sure resources are cleaned up.
	defer cancel()

	if isEthereumChain(api.GetChainConfig()) {
		if err := args.checkEthereumCall(api.GetChainConfig(), header); err != nil {
			return nil, err
		}
	}
	// Get a new instance of the EVM.
	msg, err := args.ToMessage(globalGasCap, headerBaseFeeBig(header))
	if err != nil {
		return nil, err
	}

	evm, vmError, err := api.newEvm(msg, ibs, header, &vm2.Config{NoBaseFee: true, NoTxGasCap: isEthereumChain(api.GetChainConfig())}, api.ancestorHeaderIn(tx))
	if err != nil {
		return nil, err
	}
	// Wait for the context to be done and cancel the evm. Even if the
	// EVM has finished, cancelling may be done (repeatedly)
	go func() {
		<-ctx.Done()
		evm.Cancel()
	}()

	// Execute the message.
	gasCap := globalGasCap
	if gasCap == 0 {
		gasCap = rpcGasCap
	}
	gp := new(common.GasPool).AddGas(gasCap)
	result, err := applyMessage(evm, msg, gp, ibs)
	if err := vmError(); err != nil {
		return nil, err
	}

	if evm.Cancelled() {
		return nil, fmt.Errorf("execution aborted (timeout = %v)", timeout)
	}
	if err != nil {
		return result, fmt.Errorf("err: %w (supplied gas %d)", err, msg.Gas())
	}
	return result, nil
}

func newRevertError(result *internal.ExecutionResult) *revertError {
	reason, errUnpack := abi.UnpackRevert(result.Revert())
	err := errors.New("execution reverted")
	if errUnpack == nil {
		err = fmt.Errorf("execution reverted: %v", reason)
	}
	return &revertError{
		error:  err,
		reason: hexutil.Encode(result.Revert()),
	}
}

// revertError is an API error that encompasses an EVM revert with JSON error
// code and a binary data blob.
type revertError struct {
	error
	reason string // revert reason hex encoded
}

// ErrorCode returns the JSON error code for a revert.
// See: https://github.com/ethereum/wiki/wiki/JSON-RPC-Error-Codes-Improvement-Proposal
func (e *revertError) ErrorCode() int {
	return 3
}

// ErrorData returns the hex encoded revert reason.
func (e *revertError) ErrorData() interface{} {
	return e.reason
}

// Call executes the given transaction on the state for the given block number.
//
// Additionally, the caller can specify a batch of contract for fields overriding.
//
// Note, this function doesn't make any changes in the state/blockchain and is
// useful to execute and retrieve values.
func (s *BlockChainAPI) Call(ctx context.Context, args TransactionArgs, blockNrOrHash jsonrpc.BlockNumberOrHash, overrides *StateOverride) (hexutil.Bytes, error) {
	result, err := DoCall(ctx, s.api, args, blockNrOrHash, overrides, rpcEVMTimeout, rpcGasCap)
	if err != nil {
		return nil, err
	}
	// If the result contains a revert reason, try to unpack and return it.
	if len(result.Revert()) > 0 {
		return nil, newRevertError(result)
	}
	return result.Return(), result.Err
}

func BlockByNumber(ctx context.Context, number jsonrpc.BlockNumber, n *API) (block.IBlock, error) {
	// Pending and latest both resolve to the current block
	number, err := n.gateNumber(kindBlock, number)
	if err != nil {
		return nil, err
	}
	resolvedNumber, err := normalizeBlockNumberForHistory(number, n.BlockChain())
	if err != nil {
		return nil, err
	}
	if resolvedNumber < jsonrpc.EarliestBlockNumber {
		return n.resolveForkchoiceTaggedBlock(resolvedNumber), nil
	}
	return n.BlockChain().GetBlockByNumber(uint256.NewInt(uint64(resolvedNumber)))
}

func BlockByNumberOrHash(ctx context.Context, blockNrOrHash jsonrpc.BlockNumberOrHash, api *API) (block.IBlock, error) {
	if blockNr, ok := blockNrOrHash.Number(); ok {
		if blockNr == jsonrpc.PendingBlockNumber {
			return api.BlockChain().CurrentBlock(), nil
		}
		return BlockByNumber(ctx, blockNr, api)
	}
	if hash, ok := blockNrOrHash.Hash(); ok {
		iblock, err := api.BlockChain().GetBlockByHash(types.Hash(hash))
		if err != nil {
			return nil, err
		}
		if iblock == nil {
			return nil, errors.New("header found, but block body is missing")
		}
		return iblock, nil
	}
	return nil, errors.New("invalid arguments; neither block nor hash specified")
}
func DoEstimateGas(ctx context.Context, n *API, args TransactionArgs, blockNrOrHash jsonrpc.BlockNumberOrHash, gasCap uint64) (hexutil.Uint64, error) {
	// Binary search the gas requirement, as it may be higher than the amount used
	var (
		lo  = params.TxGas - 1
		hi  uint64
		cap uint64
	)
	// Use zero address if sender unspecified.
	if args.From == nil {
		args.From = new(avmcommon.Address)
	}
	// Determine the highest gas limit can be used during the estimation.
	if args.Gas != nil && uint64(*args.Gas) >= params.TxGas {
		hi = uint64(*args.Gas)
	} else {
		// Retrieve the block to act as the gas ceiling
		iblock, err := BlockByNumberOrHash(ctx, blockNrOrHash, n)
		if err != nil {
			return 0, err
		}
		if iblock == nil {
			return 0, errors.New("block not found")
		}
		hi = iblock.GasLimit()
	}

	var feeCap *big.Int
	if args.GasPrice != nil && (args.MaxFeePerGas != nil || args.MaxPriorityFeePerGas != nil) {
		return 0, errors.New("both gasPrice and (maxFeePerGas or maxPriorityFeePerGas) specified")
	} else if args.GasPrice != nil {
		feeCap = args.GasPrice.ToInt()
	} else if args.MaxFeePerGas != nil {
		feeCap = args.MaxFeePerGas.ToInt()
	} else {
		feeCap = avmcommon.Big0
	}
	// Recap the highest gas limit with account's available balance.
	if feeCap.BitLen() != 0 {
		tx, err := n.db.BeginRo(ctx)
		if err != nil {
			return 0, err
		}
		defer tx.Rollback()
		statedb := n.State(tx, blockNrOrHash)
		if statedb == nil {
			if err := n.StateUnavailableError(tx, blockNrOrHash); err != nil {
				return 0, err
			}
			return 0, errors.New("cannot load stateDB")
		}
		balance := statedb.GetBalance(*avmtypes.ToastAddress(args.From)) // from
		if err := stateReadError(statedb); err != nil {
			return 0, err
		}

		// can't be nil
		available := new(big.Int).Set(balance.ToBig())
		if args.Value != nil {
			if args.Value.ToInt().Cmp(available) >= 0 {
				return 0, errors.New("insufficient funds for transfer")
			}
			available.Sub(available, args.Value.ToInt())
		}
		allowance := new(big.Int).Div(available, feeCap)

		// If the allowance is larger than maximum uint64, skip checking
		if allowance.IsUint64() && hi > allowance.Uint64() {
			transfer := args.Value
			if transfer == nil {
				transfer = new(hexutil.Big)
			}
			log.Warn("Gas estimation capped by limited funds", "original", hi, "balance", balance,
				"sent", transfer.ToInt(), "maxFeePerGas", feeCap, "fundable", allowance)
			hi = allowance.Uint64()
		}
	}
	eth := isEthereumChain(n.GetChainConfig())
	if eth && hi > fixedgas.MaxTxnGasLimit {
		iblock, err := BlockByNumberOrHash(ctx, blockNrOrHash, n)
		if err != nil {
			return 0, err
		}
		if iblock == nil {
			return 0, errors.New("block not found")
		}
		// EIP-7825: no transaction can have more; Amsterdam lifts the limit.
		if cfg := n.GetChainConfig(); cfg.IsOsaka(iblock.Time()) && !cfg.IsGlamsterdam(iblock.Time()) {
			hi = fixedgas.MaxTxnGasLimit
		}
	}
	// Recap the highest gas allowance with specified gascap.
	if gasCap != 0 && hi > gasCap {
		log.Warn("Caller gas above allowance, capping", "requested", hi, "cap", gasCap)
		hi = gasCap
	}
	cap = hi

	// Create a helper to check if a gas allowance results in an executable transaction
	executable := func(gas uint64) (bool, *internal.ExecutionResult, error) {
		args.Gas = (*hexutil.Uint64)(&gas)
		result, err := DoCall(ctx, n, args, blockNrOrHash, nil, 0, gasCap)
		if err != nil {
			// Below the intrinsic cost or the calldata floor (EIP-7623; under
			// Glamsterdam, EIP-7976 reports ErrFloorDataGas): raise the limit.
			if errors.Is(err, internal.ErrIntrinsicGas) || errors.Is(err, internal.ErrFloorDataGas) {
				return true, nil, nil
			}
			return true, nil, err // Bail out
		}
		return result.Failed(), result, nil
	}
	if eth {
		// A call that fails with everything fails with less. What one that
		// succeeds has used is the least it needs, below 21000 on Amsterdam.
		failed, result, err := executable(hi)
		if err != nil {
			return 0, err
		}
		if !failed {
			lo = result.UsedGas - 1
		} else {
			lo = hi // to the check of the highest allowance below
		}
	}
	// Execute the binary search and hone in on an executable gas limit
	for lo+1 < hi {
		mid := (hi + lo) / 2
		failed, _, err := executable(mid)

		// If the error is not nil(consensus error), it means the provided message
		// call or transaction will never be accepted no matter how much gas it is
		// assigened. Return the error directly, don't struggle any more.
		if err != nil {
			return 0, err
		}
		if failed {
			lo = mid
		} else {
			hi = mid
		}
	}
	// Reject the transaction as invalid if it still fails at the highest allowance
	if hi == cap {
		failed, result, err := executable(hi)
		if err != nil {
			return 0, err
		}
		if failed {
			if result != nil && !errors.Is(result.Err, vm2.ErrOutOfGas) {
				if len(result.Revert()) > 0 {
					return 0, newRevertError(result)
				}
				return 0, result.Err
			}
			// Otherwise, the specified gas cap is too low
			return 0, fmt.Errorf("gas required exceeds allowance (%d)", cap)
		}
	}
	return hexutil.Uint64(hi), nil
}

// EstimateGas returns an estimate of the amount of gas needed to execute the
// given transaction against the current pending block.
func (s *BlockChainAPI) EstimateGas(ctx context.Context, args TransactionArgs, blockNrOrHash *jsonrpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	bNrOrHash := jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.PendingBlockNumber)
	if blockNrOrHash != nil {
		bNrOrHash = *blockNrOrHash
	}
	return DoEstimateGas(ctx, s.api, args, bNrOrHash, rpcGasCap)
}

// GetBlockByNumber returns the requested canonical block.
//   - When blockNr is -1 the chain head is returned.
//   - When blockNr is -2 the pending chain head is returned.
//   - When fullTx is true all transactions in the block are returned, otherwise
//     only the transaction hash is returned.
func (s *BlockChainAPI) GetBlockByNumber(ctx context.Context, number jsonrpc.BlockNumber, fullTx bool) (map[string]interface{}, error) {
	block, err := s.getBlockByNumber(number)
	if block != nil && err == nil {
		response, err := RPCMarshalBlock(block, s.api.BlockChain(), s.api.GetChainConfig(), true, fullTx, s.overlayBlockHash(block))
		if err == nil && isEthereumChain(s.api.GetChainConfig()) {
			s.api.addEthereumBody(ctx, response, block)
		}
		if err == nil && number == jsonrpc.PendingBlockNumber {
			// Pending blocks need to nil out a few fields
			for _, field := range []string{"hash", "nonce", "miner"} {
				response[field] = nil
			}
		}
		return response, err
	}

	return nil, err
}

// GetBlockByHash returns the requested block by hash, with full or hash-only transactions.
func (s *BlockChainAPI) GetBlockByHash(ctx context.Context, hash avmcommon.Hash, fullTx bool) (map[string]interface{}, error) {
	block, err := s.getBlockByHash(avmtypes.ToastHash(hash))

	if block != nil {
		response, err := RPCMarshalBlock(block, s.api.BlockChain(), s.api.GetChainConfig(), true, fullTx, s.overlayBlockHash(block))
		if err == nil && isEthereumChain(s.api.GetChainConfig()) {
			s.api.addEthereumBody(ctx, response, block)
		}
		return response, err
	}
	// CP1 section 7: a hash below headersFrom is unknown, not an error.
	if err == nil {
		return nil, nil
	}
	if b, berr := s.api.snapshotBounds(); berr == nil && b.IsSnapshot() {
		if h, _ := s.api.BlockChain().GetHeaderByHash(avmtypes.ToastHash(hash)); h == nil {
			return nil, nil
		}
	}
	return nil, err
}

func (s *BlockChainAPI) MinedBlock(ctx context.Context, address types.Address) (*jsonrpc.Subscription, error) {
	notifier, supported := jsonrpc.NotifierFromContext(ctx)
	if !supported {
		return &jsonrpc.Subscription{}, jsonrpc.ErrNotificationsUnsupported
	}

	if is, err := IsDeposit(s.api.db, address); err != nil || !is {
		if err != nil {
			log.Errorf("IsDeposit(%s) failed, err= %v", address, err)
		}
		return &jsonrpc.Subscription{}, fmt.Errorf("unauthed address: %s", address)
	}

	rpcSub, err := notifier.CreateSubscription()
	if err != nil {
		return nil, fmt.Errorf("failed to create subscription: %w", err)
	}
	go pumpMinedBlocks(address, rpcSub.Err(), notifier.Closed(), func(data interface{}) error {
		return notifier.Notify(rpcSub.ID, data)
	})
	return rpcSub, nil
}

func (s *BlockChainAPI) SubmitSign(sign AggSign) error {
	info, err := DepositInfo(s.api.db, sign.Address)
	if err != nil {
		return err
	}
	if nil == info {
		return fmt.Errorf("unauthed address: %s", sign.Address)
	}
	sign.PublicKey.SetBytes(info.PublicKey.Bytes())
	select {
	case sigChannel <- sign:
	default:
		return errors.New("sign channel is full, please retry later")
	}
	return nil
}
