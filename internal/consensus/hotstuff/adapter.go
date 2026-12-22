// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package hotstuff provides a HotStuff-2 BFT consensus engine adapter for N42.
//
// This file adapts the core HotStuff-2 state machine to the N42 consensus.Engine
// interface, bridging the BFT protocol with the block production pipeline.
//
// The HotStuff-2 engine operates as a backup consensus mechanism. It can be activated
// by setting consensus type to "hotstuff" in chain configuration.

package hotstuff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru"
	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// Header extra-data layout:
// [0..3]    = magic bytes "N42H" (4 bytes)
// [4..11]   = view number (8 bytes LE)
// [12..N)   = optional last committed QC (SSZ, variable length)
// [N..end]  = optional BLS seal signature (96 bytes)
//
// Backward compatibility:
//   - legacy headers may contain only magic+view
//   - legacy sealed headers may contain magic+view+seal
//   - older experiments may contain magic+view+QC
const (
	extraMagicLen      = 4
	extraViewLen       = 8
	extraMinLen        = extraMagicLen + extraViewLen
	inmemorySignatures = 4096
)

var extraMagic = [extraMagicLen]byte{'N', '4', '2', 'H'}

var ethELCompatLogOnce sync.Once

// ethELCompatEnabled is consensus configuration, never a process-local
// environment switch: every validator must apply identical reward semantics.
func ethELCompatEnabled(cfg *params.ChainConfig) bool {
	return cfg != nil && cfg.HotStuff != nil && cfg.HotStuff.EthELCompat
}

// RewardFunc computes and applies block rewards. Injected by node.go to avoid
// circular dependency between hotstuff and apos packages.
type RewardFunc func(chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, chain consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error)

// CommitteePool produces and verifies the per-block BLS committee evidence (the
// simulated 200K-voter / 512-committee multi-sig that carries over from the
// replay reseal). Implemented by *blspool.Pool; an interface here keeps the
// hotstuff package decoupled from blspool.
type CommitteePool interface {
	// VerifyCE re-derives the committee and checks the aggregate signature,
	// returning the number of covered signers.
	VerifyCE(ce *rawdb.ConsensusEvidence) (covered int, ok bool, err error)
	// BuildSimulatedCE deterministically rebuilds a block's committee evidence
	// from (blockNum, blockHash, receiptRoot). Used to re-derive a parent's CE
	// from the actual parent header for the ParentBeaconRoot link, instead of
	// trusting the by-number CE store (which a speculative same-height candidate
	// may have overwritten). Implemented by *blspool.Pool.
	BuildSimulatedCE(blockNum uint64, blockHash, receiptRoot types.Hash) (*rawdb.ConsensusEvidence, error)
}

// CEReader reads stored consensus evidence by block number (parent-CE lookup
// for the ParentBeaconRoot link). Backed by the chain DB; injected by node.go.
type CEReader interface {
	ReadConsensusEvidence(blockNum uint64) (*rawdb.ConsensusEvidence, error)
}

// HotStuff implements the consensus.Engine interface for HotStuff-2 BFT consensus.
type HotStuff struct {
	config      *params.HotStuffConfig
	chainConfig *params.ChainConfig

	ctx    context.Context
	cancel context.CancelFunc

	// BLS key management
	secretKey blscommon.SecretKey
	signer    types.Address
	lock      sync.RWMutex

	// dataDir is the node's datadir, where the AM50 failure marker lives
	// (am50_marker.go). Empty: no marker is checked or written.
	dataDir string

	// Caches
	signatures *lru.ARCCache
	// p1QCs holds profile-1 header CommitQC signatures already verified
	// (header_prewarm.go); nil disables it.
	p1QCs *lru.ARCCache

	// Core consensus engine (nil until Start() is called with validator set)
	engine       *ConsensusEngine
	epochManager *EpochManager

	// Output channel for consensus actions
	outputCh chan EngineOutput

	// Block reward function, injected to avoid import cycles.
	rewardFn RewardFunc

	// Live BLS committee evidence (optional). When both are set, Prepare stamps
	// each header's ParentBeaconRoot = parent CE's BeaconRoot and VerifyHeader
	// checks that link, continuing the resealed chain's BLS multi-sig.
	committeePool CommitteePool
	ceReader      CEReader

	// committedChain is this node's committed chain for the engine's
	// committed-head vote rule (committed_head_rule.go); kept here so an
	// engine built after SetCommittedChain still receives it.
	committedChain CommittedChainReader

	// Profile 1 (header_profile.go): the fixed genesis validator set and the
	// chain-bound H2-v4 identity the header QCs are checked against.
	p1Validators profile1Validators
	p1Identity   *H2V4ChainIdentity
	// p1GenesisTime is the genesis timestamp G of the profile-1 slot grid
	// (A17, AM27), resolved once from the stored genesis.
	p1GenesisTime    uint64
	p1GenesisTimeSet bool
	// p1Stamps keeps the timestamp the leader stamped per (view, parent), so a
	// rebuild for the same view and parent yields the identical header (F6).
	p1Stamps profile1Stamps
	// now is the clock of the profile-1 timestamp stamp (tests override it).
	now func() time.Time
}

// SetCommittedChain hands the engine this node's committed chain: no
// block-endorsing signature may conflict with its committed head. Call
// before the service starts. Nil disables the rule.
func (h *HotStuff) SetCommittedChain(r CommittedChainReader) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.committedChain = r
	if h.engine != nil {
		h.engine.SetCommittedChain(r)
	}
}

// SetCommitteeEvidence injects the live BLS committee pool and the consensus-
// evidence reader. With both set, the engine maintains the ParentBeaconRoot
// chain (EIP-4788) that commits to per-block committee evidence. Safe to leave
// unset — the engine then behaves exactly as before.
func (h *HotStuff) SetCommitteeEvidence(pool CommitteePool, ce CEReader) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.committeePool = pool
	h.ceReader = ce
}

// SetRewardFunc injects the block reward function (typically apos.doReward).
func (h *HotStuff) SetRewardFunc(fn RewardFunc) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.rewardFn = fn
}

// New creates a new HotStuff consensus engine.
func New(config *params.HotStuffConfig, chainConfig *params.ChainConfig) *HotStuff {
	ctx, cancel := context.WithCancel(context.Background())
	// NewARC only fails for invalid capacities. This adapter uses a fixed
	// positive constant, so there is no meaningful runtime recovery path here.
	signatures, _ := lru.NewARC(inmemorySignatures)
	p1QCs, _ := lru.NewARC(inmemoryP1QCs)

	conf := config
	if conf == nil {
		conf = &params.HotStuffConfig{
			BaseTimeout: 60000,
			MaxTimeout:  120000,
		}
	}

	return &HotStuff{
		config:      conf,
		chainConfig: chainConfig,
		ctx:         ctx,
		cancel:      cancel,
		signatures:  signatures,
		p1QCs:       p1QCs,
		outputCh:    make(chan EngineOutput, 1024),
	}
}

// Authorize injects a BLS private key and the corresponding address into the engine.
func (h *HotStuff) Authorize(signer types.Address, secretKey blscommon.SecretKey) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.signer = signer
	h.secretKey = secretKey
}

// SignerKey returns the authorized validator address and BLS key (zero and
// nil before Authorize). Frame sender attestations are signed with it.
func (h *HotStuff) SignerKey() (types.Address, blscommon.SecretKey) {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.signer, h.secretKey
}

// SetDataDir records the node's datadir, where the AM50 failure marker is
// checked (InitEngine, Service.Start) and written. Call before InitEngine.
func (h *HotStuff) SetDataDir(dir string) {
	h.lock.Lock()
	defer h.lock.Unlock()
	h.dataDir = dir
}

// DataDir returns the datadir set by SetDataDir.
func (h *HotStuff) DataDir() string {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.dataDir
}

// InitEngine initializes the core consensus engine with the given validator set.
// Must be called after Authorize and before participating in consensus.
func (h *HotStuff) InitEngine(validators []ValidatorInfo, faultTolerance uint32) error {
	h.lock.Lock()
	defer h.lock.Unlock()

	// AM50 design lesson 1: a datadir holding the failure marker builds no
	// engine.
	if err := CheckRestoreFailureMarker(h.dataDir); err != nil {
		return err
	}
	if h.secretKey == nil {
		return errors.New("hotstuff: secret key not set, call Authorize first")
	}

	vs := NewValidatorSet(validators, faultTolerance)
	if h.chainConfig.IsProfile1() {
		if err := checkProfile1FaultTolerance(vs); err != nil {
			return fmt.Errorf("hotstuff: %w", err)
		}
	}
	myIndex := vs.FindByAddress(h.signer)
	// A signer absent from the genesis set is NOT a fatal error: it starts as a
	// pending observer that syncs and processes consensus messages (so its view
	// advances) but does not propose/vote/time out, until reconfig adds it at an
	// epoch boundary and its engine activates. This is what lets a brand-new
	// validator bootstrap — without it, InitEngine hard-failed and the node could
	// never join. Requires epochs enabled for the add to ever take effect.
	observer := myIndex < 0
	if observer {
		// Observer mode only makes sense with epochs enabled: without an epoch
		// boundary there is no reconfig activation, so an outsider signer could
		// never join. In that case fail fast (almost always a misconfigured
		// etherbase) instead of starting a permanently-silent node.
		if h.config == nil || h.config.EpochLength == 0 {
			return fmt.Errorf("hotstuff: signer %s not found in validator set (epochs disabled — cannot join via reconfig)", h.signer.Hex())
		}
		log.Warn("hotstuff: signer not in genesis validator set — starting as PENDING OBSERVER (joins via reconfig at an epoch boundary)",
			"signer", h.signer.Hex())
	}

	// Wire the chainspec's epochLength into the EpochManager. Previously this
	// always used NewEpochManager(vs) which hardcodes epochLength=0, leaving
	// epoch transitions (and therefore validator reconfiguration, which
	// activates at epoch boundaries) permanently dormant despite the chainspec
	// setting and the fully-built ReconfigurationManager. With epochLength>0,
	// ProposeAdd/RemoveValidator now take effect at the next boundary. A chain
	// starting from genesis has currentEpoch=0 correctly; a mid-chain restart
	// seeds currentEpoch from the recovered head view in RestoreState via
	// EpochManager.SeedCurrentEpoch, so historicalSets stay aligned.
	if h.config != nil && h.config.EpochLength > 0 {
		h.epochManager = NewEpochManagerWithLength(vs, h.config.EpochLength)
	} else {
		h.epochManager = NewEpochManager(vs)
	}
	if h.chainConfig.IsProfile1() {
		// Profile 1 runs on the genesis validator set (standard AM5).
		h.epochManager.SetFixedSet()
	}
	engineIndex := NonMemberIndex
	if !observer {
		engineIndex = ValidatorIndex(myIndex)
	}
	baseTimeout, maxTimeout := h.config.BaseTimeout, h.config.MaxTimeout
	if h.chainConfig.IsProfile1() {
		baseTimeout, maxTimeout = h.chainConfig.HotStuffTimeoutsMs()
		// The AM45 item 5 start record is logged by Service.Start once the
		// AM46 anchor is wired (wireProfile1ViewTimer).
	}
	h.engine = NewConsensusEngineWithEpochManager(
		engineIndex,
		h.secretKey,
		h.epochManager,
		baseTimeout,
		maxTimeout,
		h.outputCh,
	)
	h.engine.leaderTenure = h.effectiveTenure()
	if on, from := rotateOnTimeoutFor(h.chainConfig, h.config); on {
		h.engine.SetRotateOnTimeout(true, from)
		log.Info("HotStuff rotate-on-timeout ENABLED", "fromTCView", from, "tenure", h.engine.leaderTenure)
	}
	// Record own address so the engine can find itself in a new set at an epoch
	// boundary even while an observer (myIndex==NonMemberIndex can't index the set).
	h.engine.SetSelfAddress(h.signer)
	if h.chainConfig.IsProfile1() {
		// Profile-1 vote gates and certificate strictness (A13, A14, E13).
		h.engine.SetProfile1(vs)
	}
	if observer {
		h.engine.removed = true // inactive until reconfig adds it; still processes events
	}
	if h.committedChain != nil {
		h.engine.SetCommittedChain(h.committedChain)
	}

	if h.config.TwoPhaseVoteGate || h.chainConfig.IsProfile1() {
		h.engine.SetTwoPhaseVote(true)
		log.Info("HotStuff two-phase vote gate ENABLED (order-then-execute: R1 static, R2 import-gated)")
	}
	if block.VoteOnAvailability() && !h.chainConfig.IsProfile1() {
		h.engine.SetVoteOnAvailability(true)
		log.Warn("HotStuff vote on availability ENABLED (N42_VOTE_ON_AVAILABILITY=1, perf-only): frame blocks are voted on once every frame is held, without execution")
	}

	log.Info("HotStuff consensus engine initialized",
		"signer", h.signer, "index", myIndex,
		"validators", vs.Len(), "quorum", vs.QuorumSize())

	return nil
}

// effectiveTenure is the chainspec's leader tenure; a chainspec without one
// takes the process-wide N42_HOTSTUFF_LEADER_TENURE (perf-only, default 1),
// which every validator of a benchmark fleet must set alike. Profile 1 never
// reads the environment.
func (h *HotStuff) effectiveTenure() uint64 {
	if h.config.LeaderTenure > 0 || h.chainConfig.IsProfile1() {
		return max(h.config.LeaderTenure, 1)
	}
	return max(LeaderTenure(), 1)
}

// InitEngineFromConfig parses the genesis validator set from chain config and
// initializes the consensus engine. This is the production entry point called
// from node.go after Authorize.
func (h *HotStuff) InitEngineFromConfig() error {
	validators, err := validatorsFromConfig(h.config)
	if err != nil {
		return err
	}

	n := uint32(len(validators))
	if n < 4 {
		log.Warn("hotstuff: fewer than 4 validators — BFT safety guarantees are weakened", "count", n)
	}
	faultTolerance := (n - 1) / 3

	return h.InitEngine(validators, faultTolerance)
}

// validatorsFromConfig parses the genesis validator set of the chain config,
// in list order (= QC bitmap order = leader index).
func validatorsFromConfig(cfg *params.HotStuffConfig) ([]ValidatorInfo, error) {
	if cfg == nil || len(cfg.Validators) == 0 {
		return nil, fmt.Errorf("hotstuff: no validators configured in chain config")
	}

	validators := make([]ValidatorInfo, 0, len(cfg.Validators))
	for i, vc := range cfg.Validators {
		// Validate address format: must be 42-char 0x-prefixed hex.
		addrStr := strings.TrimSpace(vc.Address)
		if len(addrStr) != 42 || !strings.HasPrefix(addrStr, "0x") {
			return nil, fmt.Errorf("hotstuff: validator %d has malformed address: %q", i, vc.Address)
		}
		addr := types.HexToAddress(addrStr)
		if addr == (types.Address{}) {
			return nil, fmt.Errorf("hotstuff: validator %d has zero address", i)
		}

		blsHex := strings.TrimPrefix(vc.BLSKey, "0x")
		pubKeyBytes, err := hex.DecodeString(blsHex)
		if err != nil {
			return nil, fmt.Errorf("hotstuff: validator %d has invalid BLS key hex: %w", i, err)
		}
		if len(pubKeyBytes) != 48 {
			return nil, fmt.Errorf("hotstuff: validator %d BLS key wrong length: got %d, want 48", i, len(pubKeyBytes))
		}
		pubKey, err := bls.PublicKeyFromBytes(pubKeyBytes)
		if err != nil {
			return nil, fmt.Errorf("hotstuff: validator %d has invalid BLS public key: %w", i, err)
		}

		validators = append(validators, ValidatorInfo{
			Address:   addr,
			PublicKey: pubKey,
		})
	}
	return validators, nil
}

// Engine returns the inner consensus state machine (may be nil if not initialized).
func (h *HotStuff) Engine() *ConsensusEngine {
	h.lock.RLock()
	defer h.lock.RUnlock()
	return h.engine
}

// Config returns the HotStuff configuration.
func (h *HotStuff) Config() *params.HotStuffConfig {
	return h.config
}

// EnableH2V4 selects the chain-bound cross-client signing profile. The core
// engine must already be initialized and the service must not yet be started.
func (h *HotStuff) EnableH2V4(identity H2V4ChainIdentity) error {
	h.lock.Lock()
	defer h.lock.Unlock()
	if h.engine == nil {
		return errors.New("hotstuff: consensus engine not initialized")
	}
	h.engine.EnableH2V4(identity)
	return nil
}

// IsCurrentLeader reports whether this node is the leader for the current view.
// The miner gates block production on this: only the current view's leader
// builds and broadcasts a block; followers import it via gossip. Without the
// gate every node produces and locally inserts its own block and the chain
// forks.
func (h *HotStuff) IsCurrentLeader() bool {
	if ce := h.Engine(); ce != nil {
		return ce.IsCurrentLeader()
	}
	return false
}

// OutputCh returns the channel for receiving consensus output actions.
func (h *HotStuff) OutputCh() <-chan EngineOutput {
	return h.outputCh
}

// ============================================================================
// consensus.EngineReader implementation
// ============================================================================

// Author extracts the signer address from the block header's extra data.
func (h *HotStuff) Author(iHeader block.IHeader) (types.Address, error) {
	header, ok := iHeader.(*block.Header)
	if !ok {
		return types.Address{}, errors.New("invalid header type: expected *block.Header")
	}

	// For HotStuff, the coinbase IS the block author (set during Prepare).
	return header.Coinbase, nil
}

// IsServiceTransaction returns false — HotStuff has no service transactions.
func (h *HotStuff) IsServiceTransaction(sender types.Address, syscall consensus.SystemCall) bool {
	return false
}

// Type returns the consensus engine type.
func (h *HotStuff) Type() params.ConsensusType {
	return params.HotStuffConsensus
}

// ============================================================================
// consensus.Engine implementation
// ============================================================================

// VerifyHeader checks whether a header conforms to the HotStuff consensus rules.
func (h *HotStuff) VerifyHeader(chain consensus.ChainHeaderReader, iHeader block.IHeader, seal bool) error {
	return h.verifyHeaderWithBatch(chain, iHeader, nil)
}

// verifyHeaderWithBatch is VerifyHeader with an optional in-batch parent index.
// A range import verifies all headers BEFORE any block is written, so a
// header's parent that is earlier in the same batch is not in the DB yet — a
// DB-only lookup returns ErrUnknownAncestor for every block past the stored
// prefix, and a 1024-block catch-up range degrades to one accepted block per
// attempt with a full unwind/replay each round (observed live: a laggard
// advancing exactly +1 block per 8s tick while re-executing everything).
func (h *HotStuff) verifyHeaderWithBatch(chain consensus.ChainHeaderReader, iHeader block.IHeader, batch map[types.Hash]*block.Header) error {
	header, ok := iHeader.(*block.Header)
	if !ok {
		return errors.New("invalid header type: expected *block.Header")
	}

	if header.Number == nil {
		return errors.New("header number is nil")
	}

	// Genesis block has no consensus fields to verify.
	if header.Number.IsZero() {
		return nil
	}

	// r97a stamps: the split of this verification (consensus.LastHeaderVerify,
	// logged on the import's "blockimport phases" line). Observation only.
	tAll := time.Now()
	sp := consensus.HeaderVerifySplit{Number: header.Number.Uint64()}
	defer func() {
		sp.All = time.Since(tAll)
		consensus.NoteHeaderVerify(sp)
	}()

	profile1 := h.chainConfig.IsProfile1()
	var headerView ViewNumber
	var qc *QuorumCertificate
	if !profile1 {
		var err error
		headerView, qc, _, err = decodeHeaderExtra(header.Extra)
		if err != nil {
			return err
		}
	}

	// Resolve the parent by the header's OWN ParentHash — not by number. A
	// by-number lookup returns the locally-canonical header, but under HotStuff-2
	// a view-change can leave competing same-height siblings and nodes may not
	// have converged on which one is canonical yet (CommitToCanonical is the
	// authority, and it can lag). Validating a child against the by-number parent
	// mis-rejects any block built on the non-canonical sibling. Headers are
	// stored keyed by (number, hash) for non-canonical blocks too, so the true
	// parent is retrievable regardless of local canonical choice.
	tParent := time.Now()
	var parentHeader *block.Header
	if batch != nil {
		parentHeader = batch[header.ParentHash] // in-batch parent (range import)
	}
	if parentHeader == nil {
		parent, perr := chain.GetHeaderByHash(header.ParentHash)
		if perr != nil || parent == nil {
			// Return ErrUnknownAncestor (not a generic error) so InsertChain
			// future-queues this block instead of rejecting it as bad. Direct-pushed
			// HotStuff blocks can arrive before their parent; they import once the
			// parent lands.
			return consensus.ErrUnknownAncestor
		}
		var pok bool
		parentHeader, pok = parent.(*block.Header)
		if !pok || parentHeader == nil {
			return consensus.ErrUnknownAncestor
		}
	}
	// Sanity: the referenced parent must sit exactly one height below.
	var wantParentNum uint256.Int
	wantParentNum.Sub(header.Number, uint256.NewInt(1))
	if parentHeader.Number == nil || parentHeader.Number.Cmp(&wantParentNum) != 0 {
		return fmt.Errorf("parent %x has height %v, want %v", header.ParentHash[:8], parentHeader.Number, &wantParentNum)
	}

	sp.Parent = time.Since(tParent)
	if profile1 {
		if err := h.checkProfile1Header(chain, header, parentHeader, batch); err != nil {
			return err
		}
	} else if header.Time <= parentHeader.Time {
		return errors.New("timestamp must be after parent")
	}

	// Execution consumes the header's own GasLimit (block gas pool), so an
	// unchecked header lets a bad leader mint arbitrarily large blocks.
	// This invariant holds for every honestly-produced AND replayed block.
	tGas := time.Now()
	usedLimit := header.GasLimit
	checkUsed := true
	if h.chainConfig != nil && chain != nil && h.chainConfig.IsDeferredExecution(header.Time) {
		// The header's GasUsed is the execution of the block it reports --
		// the parent at depth 1, the block DeferredDepthAt-1 levels above
		// the parent at depth k (P2a) -- bounded by that block's limit (the
		// limit may step between them). When that block cannot be resolved
		// here the bound is left to the import, which compares GasUsed with
		// this node's own execution of it exactly.
		hash := header.ParentHash
		for step := 0; step < block.DeferredDepthAt(header.Number.Uint64()); step++ {
			p, _ := chain.GetHeaderByHash(hash)
			ph, ok := p.(*block.Header)
			if p == nil || !ok || ph == nil {
				checkUsed = step == 0 // depth 1 with an unknown parent keeps the own-limit bound
				break
			}
			usedLimit = ph.GasLimit
			if ph.Number == nil || ph.Number.IsZero() {
				break
			}
			hash = ph.ParentHash
		}
	}
	sp.Gas = time.Since(tGas)
	if checkUsed && header.GasUsed > usedLimit {
		return fmt.Errorf("gasUsed %d exceeds gasLimit %d", header.GasUsed, usedLimit)
	}
	// EIP-1559 baseFee (B14) and the fixed gas limit (A23) are checked on
	// profile-1 chains (checkProfile1Gas). Legacy chains keep the old rule:
	// no re-derivation, because replay-v2 history copies baseFee across a
	// gap-filled timeline and does not re-derive.

	// MobileAnchor is a scheduled header fork, not an optional producer hint.
	// Enforce the RLP shape on both sides of the boundary so a validator started
	// without the mobile pipeline cannot silently produce nil-root blocks after
	// activation, and a pre-fork producer cannot change historical wire form.
	// The root is RLP element 24, behind the EIP-7843 slot number, so it is
	// gated on both forks (params.IsMobileRegistryRootInHeader).
	if cfg := chain.Config(); cfg != nil {
		active := cfg.IsMobileRegistryRootInHeader(header.Time)
		switch {
		case active && header.MobileRegistryRoot == nil:
			return fmt.Errorf("missing MobileRegistryRoot at block %s after MobileAnchor and Glamsterdam activation", header.Number)
		case !active && header.MobileRegistryRoot != nil:
			return fmt.Errorf("unexpected MobileRegistryRoot at block %s before MobileAnchor and Glamsterdam activation", header.Number)
		}
		if err := verifySlotNumber(cfg, header); err != nil {
			return err
		}
	}

	if qc != nil {
		if qc.View > headerView {
			return fmt.Errorf("QC view %d exceeds header view %d", qc.View, headerView)
		}

		if ce := h.Engine(); ce != nil {
			tQC := time.Now()
			vs := ce.ResolveQCValidatorSet(qc.View, len(qc.Signers))
			if vs != nil && !vs.IsEmpty() {
				vErr := ce.verifyQCAnyDomainWithSet(qc, vs)
				sp.QC, sp.QCCache = time.Since(tQC), "certcache"
				if vErr != nil {
					return fmt.Errorf("QC verification failed: %w", vErr)
				}
			}
		}
	}

	// EIP-4788 / committee-evidence link: when the engine maintains BLS committee
	// evidence, every header must commit to the parent's evidence through
	// ParentBeaconRoot = Blake3(parent CE). This transitively validates that the
	// producer used the same deterministic committee evidence we hold locally.
	h.lock.RLock()
	pool := h.committeePool
	h.lock.RUnlock()
	if pool != nil {
		tCE := time.Now()
		defer func() { sp.CE = time.Since(tCE) }()
		// Re-derive the parent's committee evidence from the ACTUAL parent header
		// (fetched above) rather than the by-number CE store, so the link is
		// immune to speculative same-height overwrites (see parentBeaconRootFromHeader).
		expected, cerr := parentBeaconRootFromHeader(pool, parentHeader)
		if cerr != nil {
			return fmt.Errorf("deriving parent committee evidence for block %s: %w", header.Number, cerr)
		}
		switch {
		case expected == nil && header.ParentBeaconRoot != nil && *header.ParentBeaconRoot != (types.Hash{}):
			return fmt.Errorf("unexpected ParentBeaconRoot at block %s (no parent evidence)", header.Number)
		case expected != nil && (header.ParentBeaconRoot == nil || *header.ParentBeaconRoot != *expected):
			return fmt.Errorf("ParentBeaconRoot mismatch at block %s: committee-evidence link broken", header.Number)
		}
	}

	return nil
}

// VerifyHeaders verifies a batch of headers concurrently.
func (h *HotStuff) VerifyHeaders(chain consensus.ChainHeaderReader, headers []block.IHeader, seals []bool) (chan<- struct{}, <-chan error) {
	abort := make(chan struct{})
	results := make(chan error, len(headers))

	// Index the batch by hash so a header can resolve a parent that precedes
	// it in the SAME batch (none of the batch is in the DB yet during a range
	// import) — see verifyHeaderWithBatch.
	batch := make(map[types.Hash]*block.Header, len(headers))
	for _, ih := range headers {
		if hd, ok := ih.(*block.Header); ok && hd != nil {
			batch[hd.Hash()] = hd
		}
	}

	go func() {
		defer close(results)
		for _, header := range headers {
			select {
			case <-abort:
				return
			default:
			}
			err := h.verifyHeaderWithBatch(chain, header, batch)
			select {
			case results <- err:
			case <-abort:
				return
			}
		}
	}()

	return abort, results
}

// VerifyUncles always returns nil — HotStuff has no uncle blocks.
func (h *HotStuff) VerifyUncles(chain consensus.ConsensusChainReader, b block.IBlock) error {
	return nil
}

// Prepare initializes the consensus fields of a block header.
func (h *HotStuff) Prepare(chain consensus.ChainHeaderReader, iHeader block.IHeader) error {
	header, ok := iHeader.(*block.Header)
	if !ok {
		return errors.New("invalid header type: expected *block.Header")
	}

	h.lock.RLock()
	signer := h.signer
	h.lock.RUnlock()

	// Set the coinbase to the signer.
	header.Coinbase = signer

	profile1 := h.chainConfig.IsProfile1()
	if profile1 {
		// A23: every header carries hotstuff.gasLimit, no step toward a
		// local gas ceiling. B3: the constant fields are zero.
		if h.chainConfig.HotStuff != nil {
			header.GasLimit = h.chainConfig.HotStuff.GasLimit
		}
		header.UncleHash = types.Hash{}
		header.MixDigest = types.Hash{}
		header.Nonce = block.BlockNonce{}
	}

	// Difficulty is 0: HotStuff orders blocks by view number and chooses the
	// canonical chain by commit authority (CommitToCanonical), never by total
	// difficulty. Zero matches the post-merge/PoS convention (EIP-3675: a non-PoW
	// block carries difficulty=0 alongside nonce=0 and ommersHash=EmptyUncleHash),
	// lets ForkChoice.ReorgNeeded fall through to its height-based virtual-TD path,
	// lets the compact header codec omit the field entirely, and ensures the block
	// round-trips through the Engine API exactly as it does in the Rust/reth
	// client. A non-zero placeholder was a vestige of Clique-style in-turn/no-turn
	// difficulty that BFT consensus does not use.
	header.Difficulty = uint256.NewInt(0)

	// Encode view number in extra-data.
	var view ViewNumber
	var committedQC *QuorumCertificate
	// rememberStamp: the B4 stamp is fixed per (view, parent) only when the
	// block is built in the view it is proposed in. A speculative build runs
	// during the previous view, before the A17 wait, so its clock reading is
	// not the proposal time and must not pin the rebuild after the wait.
	rememberStamp := true
	if ce := h.Engine(); ce != nil {
		view = ce.CurrentView()
		if h.signJournalRule() {
			// The header's view must be the view the block is proposed in
			// (B2 binds the coinbase to that view's leader, and the seal and
			// push gates judge the block by it), including for a speculative
			// build that runs during the previous view.
			cur := view
			view = ce.BuildView()
			rememberStamp = view == cur
		}
		lastCommittedQC := ce.LastCommittedQC()
		if !isEmptyHeaderQC(&lastCommittedQC) {
			committedQC = &lastCommittedQC
		}
	}

	extra, err := buildHeaderExtra(view, committedQC)
	if err != nil {
		return err
	}
	header.Extra = extra

	// EIP-4788 link: commit this block to the parent's consensus evidence via
	// ParentBeaconRoot = Blake3(parent CE). Mirrors the replay resealer so a node
	// producing block N+1 on a resealed chain continues the BLS multi-sig chain
	// byte-identically. No-op until SetCommitteeEvidence is wired.
	// Set timestamp (skip for genesis; genesis carries no parent evidence).
	if header.Number.IsZero() {
		return nil
	}
	// Resolve the parent by the header's ParentHash (set by the miner before
	// Prepare), mirroring VerifyHeader — the leader may be extending a block
	// that is not yet locally canonical (commit lag), and the timestamp + PBR
	// must derive from the block actually extended.
	parent, perr := chain.GetHeaderByHash(header.ParentHash)
	var parentHeader *block.Header
	if parent != nil {
		if ph, ok := parent.(*block.Header); ok && ph != nil {
			parentHeader = ph
		}
	}
	if parentHeader == nil {
		// With committee evidence wired, every non-genesis header must carry
		// ParentBeaconRoot = Blake3(parent CE), and only the parent header can
		// supply it. A build whose parent this node cannot resolve (round 35zo:
		// an own block still unwritten and invisible to the lookup) would leave
		// the field zero, be rejected by every follower, and then sit in the
		// store as a same-height sibling that a later leader converges on and
		// re-proposes after a restart (round 35zq). Refuse to build it instead;
		// the miner drops the attempt and the next trigger rebuilds.
		h.lock.RLock()
		wired := h.committeePool != nil
		h.lock.RUnlock()
		if wired {
			return fmt.Errorf("prepare: parent %x of block %s is not resolvable, cannot link committee evidence: %v",
				header.ParentHash[:8], header.Number, perr)
		}
	}
	if parentHeader != nil && profile1 {
		// A17/B4 (AM27): the start of the proposal's slot on the genesis
		// grid, fixed per (view, parent).
		header.Time = h.profile1Stamp(chain, view, parentHeader, header.Time, rememberStamp)
	} else if parentHeader != nil {
		period := h.config.Period
		if period == 0 {
			period = 3 // default 3 second blocks
		}
		// Deterministic block time: parent time + period, with NO now-floor.
		// A now-floor makes the timestamp (and thus the block hash) change on
		// every build attempt; a leader triggered several times for the same
		// parent/view would then produce DIFFERENT blocks (multi-produce) and
		// followers could never agree which one to import. Determinism makes the
		// leader produce exactly one block per height — taskLoop dedups repeat
		// builds by sealHash, and propose/push/import all reference one block.
		header.Time = parentHeader.Time + period
	}
	if parentHeader != nil {
		// EIP-4788 committee-evidence link: stamp ParentBeaconRoot from the
		// actual parent header via deterministic CE re-derivation, matching
		// exactly what VerifyHeader recomputes. No-op until the committee pool
		// is wired (SetCommitteeEvidence). Profile 1 links it too (B5, the
		// pool is mandatory there under A19).
		h.lock.RLock()
		pool := h.committeePool
		h.lock.RUnlock()
		if pbr, perr := parentBeaconRootFromHeader(pool, parentHeader); perr != nil {
			return perr
		} else if pbr != nil {
			header.ParentBeaconRoot = pbr
		}
	}
	// Cancun headers carry a parent beacon root. Without committee evidence
	// there is none to link, and a nil field both skips EIP-4788 and leaves
	// the header unrepresentable over the Engine API (newPayloadV3+ requires
	// the root); a zero root is what genesis and every Engine API client
	// write in that case, and VerifyHeader already accepts it.
	if header.ParentBeaconRoot == nil && h.chainConfig != nil && h.chainConfig.IsCancunAt(header.Number.Uint64(), header.Time) {
		header.ParentBeaconRoot = new(types.Hash)
	}

	return nil
}

// Finalize runs any post-transaction state modifications (e.g. block rewards).
// HotStuff delegates reward logic to the APoS reward module so that validators
// receive the same epoch-based rewards regardless of which consensus engine is active.
// finalizeTrace (N42_FINALIZE_TRACE=1) logs what an empty block reads and the
// root each side computes -- round 26's build-versus-verify diagnostic.
var finalizeTrace = os.Getenv("N42_FINALIZE_TRACE") == "1"

func (h *HotStuff) Finalize(chain consensus.ChainHeaderReader, iHeader block.IHeader, ibs *state.IntraBlockState, txs []*transaction.Transaction, uncles []block.IHeader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
	header, ok := iHeader.(*block.Header)
	if !ok {
		return nil, nil, errors.New("invalid header type: expected *block.Header")
	}

	var rewards []*block.Reward
	var unpayMap map[types.Address]*uint256.Int

	if ethELCompatEnabled(h.chainConfig) {
		ethELCompatLogOnce.Do(func() {
			log.Warn("ETH-EL compatibility era enabled: native block rewards are disabled")
		})
	} else {
		if h.rewardFn == nil {
			return nil, nil, errors.New("hotstuff: reward function not set; call SetRewardFunc before block production")
		}
		n42Chain, ok := chain.(consensus.N42ChainHeaderReader)
		if !ok {
			return nil, nil, errors.New("hotstuff reward path requires n42 chain reward reader")
		}
		var err error
		rewards, unpayMap, err = h.rewardFn(h.chainConfig, ibs, header, n42Chain)
		if err != nil {
			return nil, nil, err
		}
	}

	// Dev-chain fixed block reward (chainspec hotstuff.devBlockReward): credit
	// the coinbase so replay-seeded dev meshes — where no staking deposits
	// exist and the APoS module pays nothing — have funded validator accounts
	// (the txgen faucet loop needs a non-zero source). Consensus-relevant:
	// runs identically on the build and the verify path, so the state root
	// carries it and all nodes must share the chainspec. Zero = disabled.
	if !ethELCompatEnabled(h.chainConfig) && h.chainConfig.HotStuff != nil && h.chainConfig.HotStuff.DevBlockReward.Positive() {
		amount := h.chainConfig.HotStuff.DevBlockReward.Amount()
		ibs.AddBalance(header.Coinbase, amount)
		rewards = append(rewards, &block.Reward{Address: header.Coinbase, Amount: amount})
		// Chain-level dev faucet: validator addresses on BLS-resealed chains
		// have no secp keys, so only a dedicated dev account can sign txs.
		if fa := h.chainConfig.HotStuff.DevFaucetAddress; fa != nil && *fa != (types.Address{}) {
			famount := h.chainConfig.HotStuff.DevBlockReward.Amount()
			ibs.AddBalance(*fa, famount)
			rewards = append(rewards, &block.Reward{Address: *fa, Amount: famount})
		}
	}

	// Build-vs-verify split on the state root. On the BUILD path (miner →
	// FinalizeAndAssemble) header.Root is still zero: set it from the locally
	// computed root. On the VERIFY path (importing a proposer's block) it
	// carries the proposer's root: COMPARE and reject on mismatch. The old
	// unconditional overwrite silently discarded the proposer's root on
	// import, so no state-root check existed anywhere in the pipeline
	// (BlockValidator.ValidateState's root check is disabled for legacy
	// replay reasons) — validator QMDB trees could drift apart indefinitely,
	// surfacing only as nonce anomalies under load and as startup
	// marker/tree-root mismatches.
	if finalizeTrace {
		var fa types.Address
		if h.chainConfig.HotStuff != nil && h.chainConfig.HotStuff.DevFaucetAddress != nil {
			fa = *h.chainConfig.HotStuff.DevFaucetAddress
		}
		accts, stor := ibs.DirtySetSizes()
		log.Warn("finalize trace", "number", header.Number.Uint64(), "verify", header.Root != (types.Hash{}),
			"coinbase", header.Coinbase, "coinbaseBal", ibs.GetBalance(header.Coinbase).Hex(),
			"faucetBal", ibs.GetBalance(fa).Hex(), "txs", len(txs), "dirtyAccts", accts, "dirtySlots", stor)
	}
	ibs.ApplyUnchangedAccountRule(h.chainConfig, header.Time)
	localRoot := ibs.IntermediateRoot()
	if finalizeTrace {
		log.Warn("finalize trace root", "number", header.Number.Uint64(), "verify", header.Root != (types.Hash{}),
			"proposer", header.Root, "local", localRoot)
		// The exact leaves the root was computed from, for a small block:
		// diffing this line between the proposer and a rejecting follower
		// names the account or slot the two sides disagree on.
		if accts, stor := ibs.LastRootDirtySet(); len(accts) <= 16 {
			for _, addr := range sortedAddrs(accts) {
				enc := "<removed>"
				if a := accts[addr]; a != nil {
					enc = fmt.Sprintf("%x", a.MarshalV2())
				}
				var slots []string
				for key, v := range stor[addr] {
					slots = append(slots, fmt.Sprintf("%x=%s", key[:4], v.Hex()))
				}
				sort.Strings(slots)
				log.Warn("finalize trace leaf", "number", header.Number.Uint64(), "verify", header.Root != (types.Hash{}),
					"addr", addr.Hex(), "account", enc, "slots", strings.Join(slots, ","))
			}
		}
	}
	if h.chainConfig.IsDeferredExecution(header.Time) {
		// The header's Root is the parent's executed root (checked against
		// this node's stored result before execution); this block's own
		// root was just computed and is read by the caller from
		// ibs.LastIntermediateRoot to be stored for the next header.
		return rewards, unpayMap, nil
	}
	if header.Root != (types.Hash{}) && header.Root != localRoot {
		return nil, nil, fmt.Errorf("state root mismatch at block %d: proposer %x, locally computed %x",
			header.Number.Uint64(), header.Root[:8], localRoot[:8])
	}
	header.Root = localRoot
	return rewards, unpayMap, nil
}

// FinalizeAndAssemble runs finalization and assembles the final block.
func (h *HotStuff) FinalizeAndAssemble(chain consensus.ChainHeaderReader, iHeader block.IHeader, ibs *state.IntraBlockState, txs []*transaction.Transaction, uncles []block.IHeader, receipts []*block.Receipt) (block.IBlock, []*block.Reward, map[types.Address]*uint256.Int, error) {
	header, ok := iHeader.(*block.Header)
	if !ok {
		return nil, nil, nil, errors.New("invalid header type: expected *block.Header")
	}

	rewards, balanceChanges, err := h.Finalize(chain, iHeader, ibs, txs, uncles)
	if err != nil {
		return nil, nil, nil, err
	}

	// Fork-mandated header fields, mirroring replay-v2's resealed shape so a
	// live block N+1 continues the chain with the same wire form. This also
	// keeps the header's RLP optional chain CONTINUOUS: with the committee
	// pool wired, Prepare sets ParentBeaconRoot (optional #20), and a nil
	// *Hash before it (WithdrawalsHash, #17) encodes as an empty string that
	// cannot decode back into types.Hash — block push/fetch transport then
	// rejects every produced block ("input string too short", found by the
	// 7-node smoke after enabling committeePool).
	if cfg := chain.Config(); cfg != nil {
		num := header.Number.Uint64()
		if cfg.IsShanghaiAt(num, header.Time) && header.WithdrawalsHash == nil {
			// N42 repurposes the withdrawals slot as the rewards commitment
			// (same derivation as replay-v2).
			rh := hash.DeriveSha(block.Rewards(rewards))
			header.WithdrawalsHash = &rh
		}
		if cfg.IsCancunAt(num, header.Time) {
			if header.BlobGasUsed == nil {
				z := uint64(0)
				header.BlobGasUsed = &z
			}
			if header.ExcessBlobGas == nil {
				z := uint64(0)
				header.ExcessBlobGas = &z
			}
		}
		if cfg.IsPrague(header.Time) && header.RequestsHash == nil {
			// The EIP-7685 hash of no requests, sha256("") = 0xe3b0c442...b855,
			// as on Ethereum. The miner stamps the hash of the block's own
			// requests before it gets here (on profile 1 the parent's
			// executed requests hash, a deferred field: AM25).
			rq := types.Hash(sha256.Sum256(nil))
			header.RequestsHash = &rq
		}
		if cfg.IsGlamsterdam(header.Time) && header.SlotNumber == nil {
			// EIP-7843 header element 23; see NativeSlotNumber.
			slot := NativeSlotNumber(header)
			header.SlotNumber = &slot
		}
	}

	// Assemble the block with computed TxHash and ReceiptHash.
	b := block.NewBlockFromReceipt(header, txs, nil, receipts, rewards)
	return b, rewards, balanceChanges, nil
}

// AssembleWithoutExecution assembles a frame block a leader proposes
// without executing it (P2a, deferred depth k > 1): the header already
// carries its parent link, the lagged execution fields and the frame
// transactions root; this sets the fork-mandated fields FinalizeAndAssemble
// sets and builds the frame body. The rewards commitment is the empty one:
// rewards are applied when the block executes, behind consensus, and the
// slot is not checked on import. Refused on a profile-1 chain.
func (h *HotStuff) AssembleWithoutExecution(chain consensus.ChainHeaderReader, header *block.Header, frameHashes []types.Hash, frameData [][]byte) (block.IBlock, error) {
	if h.chainConfig.IsProfile1() {
		return nil, errors.New("assemble: a profile-1 block is never built without execution")
	}
	if header == nil || header.Number == nil {
		return nil, errors.New("assemble: header without a number")
	}
	if cfg := chain.Config(); cfg != nil {
		num := header.Number.Uint64()
		if cfg.IsShanghaiAt(num, header.Time) && header.WithdrawalsHash == nil {
			rh := hash.DeriveSha(block.Rewards(nil))
			header.WithdrawalsHash = &rh
		}
		if cfg.IsCancunAt(num, header.Time) {
			if header.BlobGasUsed == nil {
				z := uint64(0)
				header.BlobGasUsed = &z
			}
			if header.ExcessBlobGas == nil {
				z := uint64(0)
				header.ExcessBlobGas = &z
			}
		}
		if cfg.IsPrague(header.Time) && header.RequestsHash == nil {
			// The EIP-7685 hash of no requests, as in FinalizeAndAssemble.
			rq := types.Hash(sha256.Sum256(nil))
			header.RequestsHash = &rq
		}
		if cfg.IsGlamsterdam(header.Time) && header.SlotNumber == nil {
			slot := NativeSlotNumber(header)
			header.SlotNumber = &slot
		}
	}
	b := block.NewLaggedBlock(header, frameHashes, frameData)
	if b.TxHash() != block.BodyTxRoot(b.Body().(*block.Body), b.Time()) {
		return nil, errors.New("assemble: block transactions root does not follow its body")
	}
	return b, nil
}

// NotifyBlockAvailable tells the engine this node holds every frame of a
// block it sealed without executing (P2a): with vote on availability the
// leader's own Round-2 gate is then met, as a follower's is by its check.
func (h *HotStuff) NotifyBlockAvailable(hash, parent types.Hash) {
	if h.chainConfig.IsProfile1() {
		return
	}
	if ce := h.Engine(); ce != nil {
		if err := ce.ProcessEvent(ConsensusEvent{Type: EventBlockChecked, Hash: hash, ParentHash: parent}); err != nil {
			log.Debug("hotstuff: own block availability ignored", "err", err)
		}
	}
}

// Seal generates a new sealing request for the given block.
// In HotStuff, "sealing" means the leader has produced a block ready for consensus.
func (h *HotStuff) Seal(chain consensus.ChainHeaderReader, b block.IBlock, results chan<- block.IBlock, stop <-chan struct{}) error {
	header, ok := b.Header().(*block.Header)
	if !ok {
		return errors.New("invalid header type: expected *block.Header")
	}

	h.lock.RLock()
	sk := h.secretKey
	h.lock.RUnlock()

	if sk == nil {
		return errors.New("hotstuff: secret key not set")
	}
	// AM50: once the restore latch is set this node signs nothing, and a
	// restore mark keeps it from producing.
	if ce := h.Engine(); ce != nil {
		if err := ce.RestoreLatched(); err != nil {
			return fmt.Errorf("hotstuff: not sealing: %w", err)
		}
		if reason := ce.RestoreProductionRefused(); reason != "" {
			return fmt.Errorf("hotstuff: not sealing: %s", reason)
		}
	}
	// Sign the seal hash with BLS.
	sealDigest := h.SealHash(b.Header())
	sig := sk.Sign(sealDigest[:])

	// Copy header before mutating Extra to avoid corrupting the original block's header.
	sealedHeader := block.CopyHeader(header)
	// Fill the reserved trailing seal area in place (buildHeaderExtra reserved
	// extraSealLen bytes) rather than appending, so SealHash strips the SAME
	// region before and after sealing and resultLoop's pendingTasks lookup
	// (keyed by SealHash) matches. Appending would grow Extra past the reserve
	// and desync the unsealed vs sealed SealHash for QC-bearing blocks.
	sigBytes := sig.Marshal()
	if len(sealedHeader.Extra) >= extraSealLen {
		copy(sealedHeader.Extra[len(sealedHeader.Extra)-extraSealLen:], sigBytes)
	} else {
		sealedHeader.Extra = append(sealedHeader.Extra, sigBytes...)
	}
	sealedHeader.ResetHashCache()

	// Profile 1: no seal for a view this member may not vote in, nor a
	// second block for a view it already committed to another block in.
	// Judged on the sealed hash, so the same block sealed again (a
	// deterministic rebuild after a restart) is still allowed.
	if view, refused := h.productionRefusedFor(sealedHeader, "seal", false); refused {
		return fmt.Errorf("hotstuff: not sealing a block for view %d this member may not produce in", view)
	}

	// Self-check the extra we are about to sign for: every follower decodes
	// it, and one malformed QC in the header (round 35zzg: "snap_ssz:
	// length overflow" on an empty chained block, one in ~50k) is a BAD
	// BLOCK on all of them. Refuse to seal it here instead, and keep the
	// bytes so the next occurrence can be read.
	if _, _, _, derr := decodeHeaderExtra(sealedHeader.Extra); derr != nil {
		log.Error("hotstuff: refusing to seal a header whose extra-data does not decode",
			"number", sealedHeader.Number, "err", derr, "extra", hex.EncodeToString(sealedHeader.Extra))
		return fmt.Errorf("seal: header extra-data does not decode: %w", derr)
	}

	sealed := b.WithSeal(sealedHeader)
	// AM38 item 6: record the header view of this node's own sealed block,
	// so onBlockReady can refuse to propose it once the lock reaches it,
	// and its parent, so onBlockReady's extends check is never blind.
	if h.chainConfig.IsProfile1() {
		if ce := h.Engine(); ce != nil {
			if view, _, _, derr := decodeProfile1Extra(sealedHeader.Extra); derr == nil {
				ce.noteProfile1Header(sealedHeader.Hash(), view, sealedHeader.ParentHash)
			}
		}
	}

	// Deliver the sealed block to the miner's resultLoop. The Proposal is NOT
	// started here — it is started from resultLoop via NotifyBlockSealed, AFTER
	// resultLoop has written and direct-pushed THIS exact sealed block. That makes
	// the proposed (hence committed) block byte-for-byte the one followers receive
	// and import, so import-gated voting and CommitToCanonical can find it.
	// Proposing here (potentially from a seal that resultLoop's HasBlock check
	// skips) would propose a different block than the one actually pushed.
	go func() {
		select {
		case results <- sealed:
		case <-stop:
		}
	}()

	return nil
}

// productionRefusedFor reports whether the engine refuses production of the
// sealed header for the view its extra-data names (ProductionRefusedForBlock),
// counting the refusal under stage. With reserve (the push gate) an allowed
// block's view is also reserved in the journal (ReserveSealedBlock) before
// it leaves the node. A header whose view does not decode is refused.
func (h *HotStuff) productionRefusedFor(header block.IHeader, stage string, reserve bool) (ViewNumber, bool) {
	if !h.signJournalRule() {
		return 0, false
	}
	ce := h.Engine()
	if ce == nil || header == nil {
		return 0, false
	}
	view, err := ExtractViewFromExtra(header.(*block.Header).Extra)
	if err != nil {
		// An own sealed block whose view does not decode cannot be reserved,
		// so it is refused instead of leaving the node unjournalled.
		noteProductionRefused(0, "view_undecodable", stage)
		return 0, true
	}
	var reason string
	if reserve {
		reason = ce.ReserveSealedBlock(view, header.Hash())
	} else {
		reason = ce.ProductionRefusedForBlock(view, header.Hash())
	}
	if reason == "" {
		return view, false
	}
	noteProductionRefused(view, reason, stage)
	return view, true
}

// SealedPushRefused implements the miner's push gate: on profile 1 a sealed
// block is neither written nor pushed nor proposed once this member may not
// vote in the view its header names (it timed out in that view, or abstains
// under AM43, between Seal and the push), or once it committed to or released
// another block for that view. An allowed block's view and hash are journalled
// here, before the miner writes or pushes it.
func (h *HotStuff) SealedPushRefused(header block.IHeader) bool {
	if _, ok := header.(*block.Header); !ok {
		return false
	}
	_, refused := h.productionRefusedFor(header, "push", true)
	return refused
}

// ReproposalPushRefused implements the miner's kept-sibling push gate: sealed
// passed SealedPushRefused (its view is reserved for it) and was then
// suppressed before it was written or pushed, in favour of kept, the first
// block sealed on the same parent. On profile 1 the reservation for sealed's
// view moves to kept (RedirectSealReservation), journalled, before kept is
// re-pushed and proposed in that view; true means kept must not be.
func (h *HotStuff) ReproposalPushRefused(sealed block.IHeader, kept types.Hash) bool {
	if !h.signJournalRule() {
		return false
	}
	ce := h.Engine()
	hdr, ok := sealed.(*block.Header)
	if ce == nil || !ok {
		return false
	}
	view, err := ExtractViewFromExtra(hdr.Extra)
	if err != nil {
		noteProductionRefused(0, "view_undecodable", "repropose")
		return true
	}
	if reason := ce.RedirectSealReservation(view, hdr.Hash(), kept); reason != "" {
		noteProductionRefused(view, reason, "repropose")
		return true
	}
	return false
}

// NotifyBlockPersisted records a fresh local block only after WriteBlockWithState
// succeeds. The miner does not invoke it for body-only or sibling re-proposals.
// Besides enabling build-ahead, the parent evidence lets onBlockReady reject a
// seal whose requested parent became stale while it was being built.
func (h *HotStuff) NotifyBlockPersisted(hash, txHash, parentHash types.Hash) {
	if ce := h.Engine(); ce != nil {
		if err := ce.ProcessEvent(ConsensusEvent{
			Type: EventBlockImported, Hash: hash, TxRootHash: txHash, ParentHash: parentHash,
		}); err != nil {
			log.Debug("hotstuff: persisted block event ignored", "err", err)
		}
	}
}

// NotifyBlockSealed feeds a just-sealed-and-pushed block into the consensus
// engine to start a Proposal. The miner's resultLoop calls this immediately
// after it persists and direct-pushes the sealed block, so the proposed block is
// exactly the one followers receive (see Seal).
func (h *HotStuff) NotifyBlockSealed(hash types.Hash, txHash types.Hash) {
	if ce := h.Engine(); ce != nil {
		if err := ce.ProcessEvent(ConsensusEvent{
			Type:       EventBlockReady,
			Hash:       hash,
			TxRootHash: txHash, // Baby Raptr: DA commitment
		}); err != nil {
			log.Debug("hotstuff: seal block event ignored", "err", err)
		}
	}
}

// WaitForCommitVoteJournal implements the miner's commitVoteJournalWaiter
// interface (push_order.go, S19/6co): it lets the leader's own write path
// delay the start of WriteBlockWithState for hash until this node's own
// journalCommitVote for hash has succeeded, or timeout elapses, or the view
// is abandoned first. Called from the miner's resultLoop goroutine, never
// from the engine's own -- WaitForCommitVoteJournal itself takes only the
// engine's separate writeLatchMu leaf lock, never e.mu, so this never blocks
// anything the consensus hot path is doing. A no-op (returns immediately)
// when N42_LEADER_WRITE_AFTER_JOURNAL is unset or the engine is unavailable.
func (h *HotStuff) WaitForCommitVoteJournal(hash types.Hash, timeout time.Duration) (time.Duration, string) {
	if ce := h.Engine(); ce != nil {
		return ce.WaitForCommitVoteJournal(hash, timeout)
	}
	return 0, "off"
}

// SealHash returns the hash of a block prior to it being sealed.
func (h *HotStuff) SealHash(iHeader block.IHeader) types.Hash {
	header, ok := iHeader.(*block.Header)
	if !ok {
		return types.Hash{}
	}
	return sealHash(header)
}

// CalcDifficulty always returns 0 for HotStuff: block ordering is by view number
// and canonicalization is by commit authority, not total difficulty. Zero is the
// post-merge/PoS convention, keeps headers consistent with their zero ommers, and
// preserves Engine API compatibility with the Rust/reth client.
func (h *HotStuff) CalcDifficulty(chain consensus.ChainHeaderReader, time uint64, parent block.IHeader) *uint256.Int {
	return uint256.NewInt(0)
}

// APIs returns the RPC APIs provided by the HotStuff consensus engine.
func (h *HotStuff) APIs(chain consensus.ConsensusChainReader) []jsonrpc.API {
	return []jsonrpc.API{
		{
			Namespace: "hotstuff",
			Service:   &API{hotstuff: h},
		},
	}
}

// Close terminates any background threads.
func (h *HotStuff) Close() error {
	h.cancel()
	return nil
}

// ============================================================================
// Helpers
// ============================================================================

// sealHash computes the hash used for sealing by stripping the BLS seal
// (trailing 96 bytes) from Extra before hashing. This ensures the seal hash
// is stable regardless of whether the signature has been appended.
func sealHash(header *block.Header) types.Hash {
	cpy := *header
	if len(cpy.Extra) > extraSealLen {
		cpy.Extra = cpy.Extra[:len(cpy.Extra)-extraSealLen]
	}
	// The struct copy also copied the cached hash. After stripping the seal from
	// Extra we MUST clear it so Hash() recomputes over the stripped header —
	// otherwise a sealed header (whose hash is already cached) returns its full
	// hash here, while an unsealed header recomputes the stripped hash. The miner
	// keys pendingTasks by SealHash(unsealed) but resultLoop looks it up by
	// SealHash(sealed); the mismatch yields "Block found but no relative pending
	// task" and the produced block is dropped, stalling the chain height.
	cpy.ResetHashCache()
	return cpy.Hash()
}

// parentBeaconRootFromHeader derives the ParentBeaconRoot a block must carry
// given the specific parent header it extends: Blake3 of the parent's committee
// evidence, rebuilt deterministically from (parentNum, parentHash,
// parentReceiptRoot) via the committee pool. Returns nil for a genesis parent
// (block 1 carries no parent evidence).
//
// This binds the ParentBeaconRoot link to the block actually being extended,
// NOT to whatever the by-number ConsensusEvidence store happens to hold. Under
// HotStuff-2 a height can be speculatively imported more than once (view-change
// re-production / competing same-height proposals), each overwriting the
// by-number CE row; reading that row would make the link depend on import order
// rather than on the committed/extended block. Because CE is a pure function of
// (num, hash, receiptRoot), re-deriving from the parent header always matches
// the parent the producer actually built on — and never a losing same-height
// candidate.
func parentBeaconRootFromHeader(pool CommitteePool, parentHeader *block.Header) (*types.Hash, error) {
	if pool == nil || parentHeader == nil || parentHeader.Number == nil || parentHeader.Number.IsZero() {
		return nil, nil
	}
	ce, err := pool.BuildSimulatedCE(parentHeader.Number.Uint64(), parentHeader.Hash(), parentHeader.ReceiptHash)
	if err != nil {
		return nil, err
	}
	if ce == nil {
		return nil, nil
	}
	root := ce.BeaconRoot()
	return &root, nil
}

// ExtractViewFromExtra extracts the view number from header extra-data.
func ExtractViewFromExtra(extra []byte) (ViewNumber, error) {
	if len(extra) < extraMinLen {
		return 0, fmt.Errorf("extra-data too short: %d", len(extra))
	}
	var magic [extraMagicLen]byte
	copy(magic[:], extra[:extraMagicLen])
	if magic != extraMagic {
		return 0, fmt.Errorf("invalid magic: expected N42H")
	}
	return binary.LittleEndian.Uint64(extra[extraMagicLen:extraMinLen]), nil
}

// API provides the hotstuff RPC API.
type API struct {
	hotstuff *HotStuff
}

// GetCurrentView returns the current consensus view number.
func (api *API) GetCurrentView() ViewNumber {
	if ce := api.hotstuff.Engine(); ce != nil {
		return ce.CurrentView()
	}
	return 0
}

// GetCurrentPhase returns the current consensus phase.
func (api *API) GetCurrentPhase() string {
	if ce := api.hotstuff.Engine(); ce != nil {
		return ce.CurrentPhase().String()
	}
	return "uninitialized"
}

// GetValidatorCount returns the number of validators.
func (api *API) GetValidatorCount() uint32 {
	if ce := api.hotstuff.Engine(); ce != nil {
		return ce.ValidatorCount()
	}
	return 0
}

// GetConsecutiveTimeouts returns the current consecutive timeout count.
func (api *API) GetConsecutiveTimeouts() uint32 {
	if ce := api.hotstuff.Engine(); ce != nil {
		return ce.ConsecutiveTimeouts()
	}
	return 0
}

// IsCurrentLeader returns whether this node is the current view leader.
func (api *API) IsCurrentLeader() bool {
	if ce := api.hotstuff.Engine(); ce != nil {
		return ce.IsCurrentLeader()
	}
	return false
}

// Compile-time interface checks.
var (
	_ consensus.Engine       = (*HotStuff)(nil)
	_ consensus.EngineReader = (*HotStuff)(nil)
)

// sortedAddrs lists the keys of m in address order (deterministic trace).
func sortedAddrs(m map[types.Address]*account.StateAccount) []types.Address {
	out := make([]types.Address, 0, len(m))
	for a := range m {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i][:], out[j][:]) < 0 })
	return out
}

// NativeSlotNumber is the EIP-7843 slot number of a native-chain block: its
// block number. EIP-7843 takes the slot from the consensus layer; a HotStuff
// chain has views, not slots, and a view is not recoverable from the header
// alone by an Ethereum client (it sits inside Extra). The block number is the
// one monotonic index every member derives from the header itself, and it is
// what the Rust client puts in the Engine API payload and its sealed header
// (n42-rs crates/n42/h2-el-rpc/src/engine.rs, h2-consensus header_profile.rs).
func NativeSlotNumber(header *block.Header) uint64 {
	return header.Number.Uint64()
}

// verifySlotNumber enforces the EIP-7843 header field on the native chain:
// present from Glamsterdam (gov5's Amsterdam fork) on and equal to the block
// number, absent before. The same fork moves MobileRegistryRoot to element 24.
func verifySlotNumber(cfg *params.ChainConfig, header *block.Header) error {
	active := cfg.IsGlamsterdam(header.Time)
	switch {
	case active && header.SlotNumber == nil:
		return fmt.Errorf("missing SlotNumber at block %s after Glamsterdam activation", header.Number)
	case active && *header.SlotNumber != NativeSlotNumber(header):
		return fmt.Errorf("SlotNumber %d at block %s, want the block number", *header.SlotNumber, header.Number)
	case !active && header.SlotNumber != nil:
		return fmt.Errorf("unexpected SlotNumber %d at block %s before Glamsterdam activation", *header.SlotNumber, header.Number)
	}
	return nil
}

// profile1TimerRecord is the AM45 item 5 start record of a profile-1
// chain: the genesis timers, I, and the effective timers (AM46 values),
// plus, when I > 0, viewTimerAnchor (AM46 item 3, AM46a item 4):
// "slot-margin" when the anchor is wired (the AM46a rule, max(entry +
// timeout(c), anchor + m(c))), "entry" when it could not be (timers then
// run from entry). A log value only.
func profile1TimerRecord(c *params.ChainConfig, anchored bool) []interface{} {
	base, maxT := c.HotStuffTimeoutsMs()
	rec := []interface{}{
		"genesisBaseTimeoutMs", c.HotStuff.BaseTimeoutMs,
		"genesisMaxTimeoutMs", c.HotStuff.MaxTimeoutMs,
		"blockIntervalMs", c.HotStuff.BlockIntervalMs,
		"baseTimeoutMs", base, "maxTimeoutMs", maxT,
	}
	if c.HotStuff.BlockIntervalMs > 0 {
		anchor := "entry"
		if anchored {
			anchor = "slot-margin"
		}
		rec = append(rec, "viewTimerAnchor", anchor)
	}
	return rec
}
