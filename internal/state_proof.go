// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// State inclusion proof helpers. Builds JMT / MPT Merkle proofs for
// a given (address, slot) at a specified state root so RPC callers
// (eth_getProof) and the bridge subsystem can verify account data
// against a header commitment without a trusted full node.

package internal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	libcommit "github.com/n42blockchain/N42/lib/commitment"
	committrie "github.com/n42blockchain/N42/lib/commitment/trie"
	"github.com/n42blockchain/N42/lib/ethmpt"
	"github.com/n42blockchain/N42/lib/jmt"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// StateProofBackend identifies the proof backend serving eth_getProof-style data.
type StateProofBackend string

const (
	StateProofBackendHashOnly    StateProofBackend = "hash-only"
	StateProofBackendJMT         StateProofBackend = "jmt"
	StateProofBackendEthereumMPT StateProofBackend = "ethereum-mpt"
	StateProofBackendQMDB        StateProofBackend = "qmdb"
)

// StateProofSemantics describes how closely the returned proof matches EIP-1186.
type StateProofSemantics string

const (
	StateProofSemanticsHashOnly         StateProofSemantics = "hash-only"
	StateProofSemanticsPartialEIP1186   StateProofSemantics = "partial-eip1186"
	StateProofSemanticsCanonicalEIP1186 StateProofSemantics = "canonical-eip1186"
)

// StorageHashSemantics describes how AccountResult.StorageHash is computed.
type StorageHashSemantics string

const (
	StorageHashSemanticsNone              StorageHashSemantics = "none"
	StorageHashSemanticsQueryTupleKeccak  StorageHashSemantics = "query-tuple-keccak"
	StorageHashSemanticsCanonicalTrieRoot StorageHashSemantics = "canonical-trie-root"
)

// StateProofDescriptor captures the semantics of the currently wired proof path.
// It intentionally distinguishes the proof root scheme from the block header's
// effective stateRoot scheme because the two can diverge on legacy/mainnet paths.
type StateProofDescriptor struct {
	Backend               StateProofBackend
	ProofRootScheme       state.RootScheme
	HeaderStateRootScheme state.RootScheme
	Semantics             StateProofSemantics
	StorageHash           StorageHashSemantics
	SupportsHistorical    bool
	// HistoricalMode details SupportsHistorical: "none", "recent-window"
	// (only the last RecentWindow heights are provable) or "full" (every
	// height from the earliest provable one). Empty for providers that do not
	// report it.
	HistoricalMode string
	// RecentWindow is the configured recent-heights proof window (blocks).
	RecentWindow uint64
}

// Historical proof modes reported in StateProofDescriptor.HistoricalMode.
const (
	StateProofHistoricalNone   = "none"
	StateProofHistoricalRecent = "recent-window"
	StateProofHistoricalFull   = "full"
	// StateProofHistoricalFullBroken: --state.qmdb-history is on but the
	// journal is broken from some height; see the provable ranges.
	StateProofHistoricalFullBroken = "full-broken"
)

// StateProofSegment is one inclusive range of provable heights.
type StateProofSegment struct {
	From uint64
	To   uint64
}

// StateProofRange is the inclusive height range a provider can prove right now.
// Segments lists the provable heights exactly when they are not contiguous
// (a broken history journal leaves a gap below the recent window); Earliest
// and Latest are the outer bounds.
type StateProofRange struct {
	Earliest uint64
	Latest   uint64
	Segments []StateProofSegment
	// HistoryBrokenFrom is set when the history journal is broken: heights
	// from it up to the recent window are not provable.
	HistoryBrokenFrom    uint64
	HasHistoryBrokenFrom bool
}

// StateProofRangeReporter is implemented by providers whose provable range
// depends on what the database holds (a recent undo window, a history journal).
type StateProofRangeReporter interface {
	ProvableRange(tx kv.Tx) (StateProofRange, error)
}

// StateProofUnavailableError is returned instead of a proof when the request
// cannot be served with a verifiable proof (height outside the provable range,
// unknown block). It is a JSON-RPC error carrying the provable range as data.
type StateProofUnavailableError struct {
	Requested    uint64
	HasRequested bool
	Earliest     uint64
	Latest       uint64
	HasRange     bool
	Segments     []StateProofSegment // set when the provable heights have gaps
	Reason       string
}

func (e *StateProofUnavailableError) Error() string {
	var b strings.Builder
	b.WriteString("state proof unavailable")
	if e.HasRequested {
		fmt.Fprintf(&b, " for block %d", e.Requested)
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	if len(e.Segments) > 1 {
		b.WriteString(" (provable blocks:")
		for i, sg := range e.Segments {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, " %d..%d", sg.From, sg.To)
		}
		b.WriteString(")")
	} else if e.HasRange {
		fmt.Fprintf(&b, " (provable blocks: %d..%d)", e.Earliest, e.Latest)
	}
	return b.String()
}

// ErrorCode implements jsonrpc.Error (generic server error).
func (*StateProofUnavailableError) ErrorCode() int { return -32000 }

// ErrorData implements jsonrpc.DataError.
func (e *StateProofUnavailableError) ErrorData() interface{} {
	d := map[string]interface{}{"reason": e.Reason}
	if e.HasRequested {
		d["requestedBlock"] = hexutil.Uint64(e.Requested)
	}
	if e.HasRange {
		d["earliestProvableBlock"] = hexutil.Uint64(e.Earliest)
		d["latestProvableBlock"] = hexutil.Uint64(e.Latest)
	}
	if len(e.Segments) > 1 {
		d["provableRanges"] = segmentsJSON(e.Segments)
	}
	return d
}

func segmentsJSON(segs []StateProofSegment) [][2]hexutil.Uint64 {
	out := make([][2]hexutil.Uint64, len(segs))
	for i, sg := range segs {
		out[i] = [2]hexutil.Uint64{hexutil.Uint64(sg.From), hexutil.Uint64(sg.To)}
	}
	return out
}

// SegmentsJSON renders provable ranges as [[from, to], ...] (hex quantities).
func SegmentsJSON(segs []StateProofSegment) [][2]hexutil.Uint64 { return segmentsJSON(segs) }

// StateProofProvider isolates proof serving from RPC wiring so a future
// canonical Ethereum MPT backend can be plugged in without rewriting APIs.
type StateProofProvider interface {
	Descriptor() StateProofDescriptor
	AccountProof(tx kv.Tx, address types.Address, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]string, error)
	StorageProof(tx kv.Tx, address types.Address, slot types.Hash, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]string, error)
	StorageHash(tx kv.Tx, address types.Address, slots []types.Hash, values []*uint256.Int, blockNrOrHash jsonrpc.BlockNumberOrHash) (types.Hash, error)
}

// ErrCanonicalStateProofNotImplemented marks a fail-closed canonical MPT proof
// path that has been wired conceptually but not implemented yet.
var ErrCanonicalStateProofNotImplemented = errors.New("canonical Ethereum MPT state proof provider not implemented")

// ErrHistoricalMPTProofNotImplemented marks the remaining gap for canonical
// MPT proofs at explicit historical block numbers or hashes.
var ErrHistoricalMPTProofNotImplemented = errors.New("historical canonical Ethereum MPT state proof provider not implemented")

// DefaultStateProofDescriptor returns the fallback descriptor when no trie-backed
// proof provider is wired. This matches the existing hash-anchor placeholder path.
func DefaultStateProofDescriptor(headerScheme state.RootScheme) StateProofDescriptor {
	return StateProofDescriptor{
		Backend:               StateProofBackendHashOnly,
		ProofRootScheme:       state.RootSchemeUnknown,
		HeaderStateRootScheme: headerScheme,
		Semantics:             StateProofSemanticsHashOnly,
		StorageHash:           StorageHashSemanticsQueryTupleKeccak,
		SupportsHistorical:    false,
		HistoricalMode:        StateProofHistoricalNone,
	}
}

// HeaderStateRootScheme reports the effective semantics of block header stateRoot
// values produced by this chain's current execution path.
func (bc *BlockChain) HeaderStateRootScheme() state.RootScheme {
	if bc == nil {
		return state.RootSchemeUnknown
	}
	// QMDB and persistent MPT have dedicated live-processing gates instead of
	// jmtForBlockProcessing. Report them before the legacy/JMT branch or a live
	// QMDB chain advertises QMDB proofs anchored to "legacy-keccak" headers.
	if bc.qmdbEnabled && bc.qmdbRootComputer != nil {
		return bc.qmdbRootComputer.RootScheme()
	}
	if bc.mptEnabled && bc.mptRootComputer != nil {
		return bc.mptRootComputer.RootScheme()
	}
	if bc.rootComputer == nil || !bc.jmtForBlockProcessing {
		return state.RootSchemeLegacyKeccak
	}
	if reporter, ok := bc.rootComputer.(state.RootSchemeReporter); ok {
		return reporter.RootScheme()
	}
	return state.RootSchemeUnknown
}

// SetStateProofProvider installs the active proof provider used by RPC APIs.
func (bc *BlockChain) SetStateProofProvider(provider StateProofProvider) {
	bc.stateProofProvider = provider
}

// StateProofProvider returns the active proof provider, if any.
func (bc *BlockChain) StateProofProvider() StateProofProvider {
	if bc == nil {
		return nil
	}
	return bc.stateProofProvider
}

// StateProofDescriptor reports the effective proof-serving semantics currently
// exposed by the node, including any divergence from header stateRoot semantics.
func (bc *BlockChain) StateProofDescriptor() StateProofDescriptor {
	headerScheme := bc.HeaderStateRootScheme()
	if bc == nil || bc.stateProofProvider == nil {
		return DefaultStateProofDescriptor(headerScheme)
	}
	desc := bc.stateProofProvider.Descriptor()
	desc.HeaderStateRootScheme = headerScheme
	return desc
}

// JMTStateProofProvider adapts the current JMT proof path behind the generic
// StateProofProvider interface.
type JMTStateProofProvider struct {
	commitment *commitment.JMTCommitment
}

// NewJMTStateProofProvider wraps a JMT commitment as a generic proof provider.
func NewJMTStateProofProvider(c *commitment.JMTCommitment) *JMTStateProofProvider {
	if c == nil {
		return nil
	}
	return &JMTStateProofProvider{commitment: c}
}

// Descriptor describes the semantics of the current JMT proof path.
func (*JMTStateProofProvider) Descriptor() StateProofDescriptor {
	return StateProofDescriptor{
		Backend:            StateProofBackendJMT,
		ProofRootScheme:    state.RootSchemeJMTBlake3,
		Semantics:          StateProofSemanticsPartialEIP1186,
		StorageHash:        StorageHashSemanticsQueryTupleKeccak,
		SupportsHistorical: true,
	}
}

// AccountProof returns JMT proof nodes for the given account.
func (p *JMTStateProofProvider) AccountProof(tx kv.Tx, address types.Address, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]string, error) {
	if p == nil || p.commitment == nil {
		return nil, nil
	}
	tree, err := p.resolveProofTree(tx, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	var proof *jmt.Proof
	if tree != nil {
		proof, err = tree.GetProof(commitment.AccountKeyHash(address))
	} else {
		proof, err = p.commitment.GetAccountProof(address)
	}
	if err != nil {
		return nil, err
	}
	return encodeJMTProofNodes(proof), nil
}

// StorageProof returns JMT proof nodes for the given storage slot.
func (p *JMTStateProofProvider) StorageProof(tx kv.Tx, address types.Address, slot types.Hash, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]string, error) {
	if p == nil || p.commitment == nil {
		return nil, nil
	}
	tree, err := p.resolveProofTree(tx, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	var proof *jmt.Proof
	if tree != nil {
		proof, err = tree.GetProof(commitment.StorageKeyHash(address, slot))
	} else {
		proof, err = p.commitment.GetStorageProof(address, slot)
	}
	if err != nil {
		return nil, err
	}
	return encodeJMTProofNodes(proof), nil
}

// StorageHash returns the current non-canonical storageHash approximation used
// by the JMT proof path: keccak(query_slot || query_value) over the requested slots.
func (*JMTStateProofProvider) StorageHash(_ kv.Tx, _ types.Address, slots []types.Hash, values []*uint256.Int, _ jsonrpc.BlockNumberOrHash) (types.Hash, error) {
	if len(slots) != len(values) {
		return types.Hash{}, fmt.Errorf("storage hash input mismatch: %d slots, %d values", len(slots), len(values))
	}
	if len(slots) == 0 {
		return types.Hash{}, nil
	}
	data := make([]byte, 0, len(slots)*64)
	for i, slot := range slots {
		data = append(data, slot.Bytes()...)
		var word [32]byte
		if values[i] != nil {
			word = values[i].Bytes32()
		}
		data = append(data, word[:]...)
	}
	return crypto.Keccak256Hash(data), nil
}

func (p *JMTStateProofProvider) resolveProofTree(tx kv.Tx, blockNrOrHash jsonrpc.BlockNumberOrHash) (*jmt.Tree, error) {
	if p == nil || p.commitment == nil {
		return nil, nil
	}
	effectiveRoot, err := resolveJMTRoot(tx, p.commitment, blockNrOrHash)
	if err != nil || effectiveRoot == (types.Hash{}) || effectiveRoot == p.commitment.Root() {
		return nil, err
	}
	return p.commitment.SnapshotAt(effectiveRoot)
}

func encodeJMTProofNodes(proof *jmt.Proof) []string {
	if proof == nil {
		return nil
	}
	nodes := make([]string, len(proof.Path))
	for i, entry := range proof.Path {
		nodes[i] = hexutil.Encode(entry.NodeData)
	}
	return nodes
}

func resolveJMTRoot(tx kv.Tx, commit *commitment.JMTCommitment, blockNrOrHash jsonrpc.BlockNumberOrHash) (types.Hash, error) {
	if commit == nil {
		return types.Hash{}, nil
	}
	if blockNr, ok := blockNrOrHash.Number(); ok {
		switch blockNr {
		case jsonrpc.LatestBlockNumber, jsonrpc.PendingBlockNumber,
			jsonrpc.SafeBlockNumber, jsonrpc.FinalizedBlockNumber:
			return types.Hash{}, nil
		case jsonrpc.EarliestBlockNumber:
			return jmtRootAtHeight(tx, 0)
		}
		return jmtRootAtHeight(tx, uint64(blockNr))
	}
	if hash, ok := blockNrOrHash.Hash(); ok {
		header, err := rawdb.ReadHeaderByHash(tx, hash)
		if err != nil || header == nil {
			return types.Hash{}, err
		}
		return jmtRootAtHeight(tx, header.Number.Uint64())
	}
	return types.Hash{}, nil
}

func jmtRootAtHeight(tx kv.Tx, height uint64) (types.Hash, error) {
	// Read state root from block header — no separate VersionRoots table needed.
	h, err := rawdb.ReadCanonicalHash(tx, height)
	if err != nil {
		return types.Hash{}, err
	}
	header := rawdb.ReadHeader(tx, h, height)
	if header == nil {
		return types.Hash{}, fmt.Errorf("header not found at height %d", height)
	}
	return header.Root, nil
}

// EthereumMPTStateProofProvider generates canonical EIP-1186 Merkle proofs
// from the live HexPatriciaHashed MPT commitment.
type EthereumMPTStateProofProvider struct {
	mu           sync.Mutex
	rootComputer *commitment.MPTRootComputer
}

func NewEthereumMPTStateProofProvider(rootComputer ...*commitment.MPTRootComputer) *EthereumMPTStateProofProvider {
	var rc *commitment.MPTRootComputer
	if len(rootComputer) > 0 {
		rc = rootComputer[0]
	}
	return &EthereumMPTStateProofProvider{rootComputer: rc}
}

func (*EthereumMPTStateProofProvider) Descriptor() StateProofDescriptor {
	return StateProofDescriptor{
		Backend:            StateProofBackendEthereumMPT,
		ProofRootScheme:    state.RootSchemeEthereumMPT,
		Semantics:          StateProofSemanticsCanonicalEIP1186,
		StorageHash:        StorageHashSemanticsCanonicalTrieRoot,
		SupportsHistorical: true,
	}
}

// AccountProof generates a canonical Ethereum MPT proof for an account.
func (p *EthereumMPTStateProofProvider) AccountProof(tx kv.Tx, address types.Address, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]string, error) {
	res, err := p.proof(tx, address, nil, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	return encodeMPTProofNodes(res.accountProof), nil
}

// StorageProof generates a canonical MPT proof for a storage slot.
func (p *EthereumMPTStateProofProvider) StorageProof(tx kv.Tx, address types.Address, slot types.Hash, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]string, error) {
	res, err := p.proof(tx, address, []types.Hash{slot}, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	return encodeMPTProofNodes(res.storageProofs[slot]), nil
}

// StorageHash computes the canonical storage root for an account.
func (p *EthereumMPTStateProofProvider) StorageHash(tx kv.Tx, address types.Address, slots []types.Hash, _ []*uint256.Int, blockNrOrHash jsonrpc.BlockNumberOrHash) (types.Hash, error) {
	res, err := p.proof(tx, address, slots, blockNrOrHash)
	if err != nil {
		return types.Hash{}, err
	}
	return res.storageHash, nil
}

type ethereumMPTProof struct {
	accountProof  [][]byte
	storageHash   types.Hash
	storageProofs map[types.Hash][][]byte
}

func (p *EthereumMPTStateProofProvider) proof(tx kv.Tx, address types.Address, slots []types.Hash, blockNrOrHash jsonrpc.BlockNumberOrHash) (*ethereumMPTProof, error) {
	if p == nil || p.rootComputer == nil {
		return nil, ErrCanonicalStateProofNotImplemented
	}
	if tx == nil {
		return nil, errors.New("canonical Ethereum MPT state proof requires a database transaction")
	}
	target, err := resolveMPTProofTarget(tx, blockNrOrHash)
	if err != nil {
		return nil, err
	}

	// A Paris checkpoint is built in a separate trie. The live computer may
	// be empty after restart or stale after an import. Pin latest to this read tx.
	if commitment.ParisHistoryEnabled() && !target.historical {
		n := rawdb.ReadHeaderNumber(tx, rawdb.ReadHeadBlockHash(tx))
		if n == nil {
			return nil, errors.New("missing Paris head")
		}
		target = mptProofTarget{blockNum: *n, historical: true}
	}
	var checkpoint types.Hash
	rootComputer := p.rootComputer
	if target.historical {
		trieState, err := commitment.ReadHistoricalMPTTrieState(tx, target.blockNum)
		if err != nil {
			return nil, fmt.Errorf("%w: read MPT history for block %d: %v", ErrHistoricalMPTProofNotImplemented, target.blockNum, err)
		}
		if len(trieState) == 0 {
			return nil, fmt.Errorf("%w: missing MPT history for block %d; set N42_MPT_HISTORY_PROOFS=1 and rebuild this data dir", ErrHistoricalMPTProofNotImplemented, target.blockNum)
		}

		checkpoint, err = commitment.ReadHistoricalMPTRoot(tx, target.blockNum)
		if err != nil {
			return nil, err
		}
		header := rawdb.ReadHeaderByNumber(tx, target.blockNum)
		if header == nil || checkpoint == (types.Hash{}) || checkpoint != header.Root {
			return nil, errors.New("historical MPT root differs from canonical header")
		}
		if id, ok := blockNrOrHash.Hash(); ok && id != header.Hash() {
			return nil, errors.New("noncanonical MPT proof target")
		}

		// Zeth 证明 block N 时会请求 parent block N-1 的 pre-state proof。
		// 这里恢复对应高度的 trie，并用 StateAt 读取该高度的账户/storage。
		rootComputer = commitment.NewHistoricalMPTRootComputer(target.blockNum)
		rootComputer.SetReadTx(tx)
		rootComputer.SetStateReader(commitment.NewStateReaderMPTReader(state.NewPlainState(tx, target.blockNum+1)))
		if err := rootComputer.RestoreTrieState(trieState); err != nil {
			return nil, fmt.Errorf("restore historical MPT trie state for block %d: %w", target.blockNum, err)
		}
	} else {
		p.mu.Lock()
		defer p.mu.Unlock()

		rootComputer.SetReadTx(tx)
		rootComputer.SetStateReader(commitment.NewPlainStateMPTReader(tx))
	}

	updates := libcommit.NewUpdates(libcommit.ModeDirect, "", libcommit.KeyToHexNibbleHash)
	defer updates.Close()
	updates.TouchPlainKey(string(address[:]), nil, updates.TouchAccount)
	for _, slot := range slots {
		var key [52]byte
		copy(key[:20], address[:])
		copy(key[20:], slot[:])
		updates.TouchPlainKey(string(key[:]), nil, updates.TouchStorage)
	}

	witnessTrie, _, err := rootComputer.Trie().GenerateWitness(context.Background(), updates, nil, "eth-getProof")
	if err != nil {
		return nil, fmt.Errorf("generate MPT witness: %w", err)
	}
	if witnessTrie == nil {
		return nil, errors.New("generate MPT witness: empty witness trie")
	}

	hashedAddr, err := compactHashedKey(address[:])
	if err != nil {
		return nil, err
	}
	accountProof, err := witnessTrie.Prove(hashedAddr, 0, false)
	if err != nil {
		return nil, fmt.Errorf("prove account: %w", err)
	}

	storageHash := committrie.EmptyRoot
	accountNode, found := witnessTrie.GetAccount(hashedAddr)
	if found && accountNode != nil {
		storageHash = accountNode.Account.Root
	}

	if target.historical {
		leaf, err := ethmpt.VerifyAccountProof(checkpoint, address, accountProof)
		if err != nil {
			return nil, fmt.Errorf("verify historical account: %w", err)
		}
		if len(leaf) > 0 {
			account, err := ethmpt.DecodeStateAccount(leaf)
			if err != nil {
				return nil, err
			}
			if account.StorageRoot != storageHash {
				return nil, errors.New("inconsistent storage root")
			}
		} else if storageHash != committrie.EmptyRoot {
			return nil, errors.New("storage on absent account")
		}
	}
	storageProofs := make(map[types.Hash][][]byte, len(slots))
	if storageHash != committrie.EmptyRoot {
		for _, slot := range slots {
			slotHash := crypto.Keccak256(slot[:])
			proof, err := witnessTrie.ProveStorage(hashedAddr, slotHash)
			if err != nil {
				return nil, fmt.Errorf("prove storage slot %s: %w", slot, err)
			}
			if target.historical {
				if _, err := ethmpt.VerifyStorageProof(storageHash, slot, proof); err != nil {
					return nil, fmt.Errorf("verify historical storage: %w", err)
				}
			}
			storageProofs[slot] = proof
		}
	} else {
		for _, slot := range slots {
			storageProofs[slot] = nil
		}
	}

	return &ethereumMPTProof{
		accountProof:  accountProof,
		storageHash:   storageHash,
		storageProofs: storageProofs,
	}, nil
}

type mptProofTarget struct {
	blockNum   uint64
	historical bool
}

func resolveMPTProofTarget(tx kv.Tx, blockNrOrHash jsonrpc.BlockNumberOrHash) (mptProofTarget, error) {
	if blockNr, ok := blockNrOrHash.Number(); ok {
		switch blockNr {
		case jsonrpc.LatestBlockNumber, jsonrpc.PendingBlockNumber,
			jsonrpc.SafeBlockNumber, jsonrpc.FinalizedBlockNumber:
			return mptProofTarget{}, nil
		default:
			if blockNr < 0 {
				return mptProofTarget{}, fmt.Errorf("unsupported MPT proof block number %d", blockNr)
			}
			return mptProofTarget{blockNum: uint64(blockNr), historical: true}, nil
		}
	}
	if hash, ok := blockNrOrHash.Hash(); ok {
		header, err := rawdb.ReadHeaderByHash(tx, hash)
		if err != nil {
			return mptProofTarget{}, err
		}
		if header == nil {
			return mptProofTarget{}, fmt.Errorf("header not found for MPT proof block hash %s", hash)
		}
		return mptProofTarget{blockNum: header.Number.Uint64(), historical: true}, nil
	}
	return mptProofTarget{}, nil
}

func compactHashedKey(plainKey []byte) ([]byte, error) {
	return libcommit.CompactKey(libcommit.KeyToHexNibbleHash(plainKey))
}

func encodeMPTProofNodes(proof [][]byte) []string {
	nodes := make([]string, len(proof))
	for i, node := range proof {
		nodes[i] = hexutil.Encode(node)
	}
	return nodes
}
