//go:build n42el

// Copyright 2026 The N42 Authors
// This file is part of the N42 library.
//
// independent_forkchoice.go — the B+ block-gossip-first INDEPENDENT fork choice
// driver (#34). Where follower.go blindly pins the EL to the EL's own eth/68
// devp2p tip (unsafe under an adversarial EL peer set — no attestation-weight
// check), this driver runs caplin's real LMD-GHOST + Casper FFG fork choice over
// beacon blocks gathered from a DIVERSE beacon peer set, and drives the EL to the
// independently-chosen head:
//
//	checkpoint-sync anchor state  ──►  ForkChoiceStore (engine = the EL)
//	         │                              ▲
//	         ▼                              │ OnBlock(fullValidation) per block
//	   p2p + sentinel  ──► BeaconRpcP2P ──► block sync loop (req/resp, catchup+live)
//	                                        │
//	                              OnTick ── ┴── GetHead ─► drive EL forkChoiceUpdated
//
// OnBlock(fullValidation=true) runs the state transition + signature checks, so a
// block that is execution-valid but NOT attestation-canonical cannot move the
// head — that is the adversarial-environment guarantee follower.go lacks. Live
// gossip (sub-slot latency) is a later refinement; req/resp range sync already
// gives attestation-weighted head selection from many peers.

package cl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/spf13/afero"

	"github.com/n42blockchain/N42/internal/cl/beacon/beacon_router_configuration"
	"github.com/n42blockchain/N42/internal/cl/beacon/beaconevents"
	"github.com/n42blockchain/N42/internal/cl/beacon/synced_data"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/das"
	peerdasstate "github.com/n42blockchain/N42/internal/cl/das/state"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/depshim/nat"
	"github.com/n42blockchain/N42/internal/cl/gossip"
	clp2p "github.com/n42blockchain/N42/internal/cl/p2p"
	"github.com/n42blockchain/N42/internal/cl/persistence/blob_storage"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/checkpoint_sync"
	state2 "github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/execution_client"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/fork_graph"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/public_keys_registry"
	"github.com/n42blockchain/N42/internal/cl/pool"
	"github.com/n42blockchain/N42/internal/cl/rpc"
	clsentinel "github.com/n42blockchain/N42/internal/cl/sentinel"
	sentinelservice "github.com/n42blockchain/N42/internal/cl/sentinel/service"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2"
	"github.com/n42blockchain/N42/internal/cl/utils"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
	"github.com/n42blockchain/N42/internal/cl/validator/validator_params"
	"github.com/n42blockchain/N42/internal/p2p/enr"
	"github.com/n42blockchain/N42/lib/kv"
	p2plog "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/log"
)

const (
	// blockSyncInterval is how often the req/resp block sync loop polls peers for
	// new beacon blocks (catchup + live tip following).
	blockSyncInterval = 4 * time.Second
	// blockSyncChunk is the max beacon-blocks-by-range count per request.
	blockSyncChunk = 64

	// columnBlocks is for how many blocks one request asks the data columns.
	// It bounds an answer to a few megabytes.
	columnBlocks = 8
	// headDriveInterval2 is how often we recompute the fork-choice head and drive
	// the EL. One head re-eval per few seconds keeps the EL head live.
	headDriveInterval2 = 2 * time.Second
	// lmdSamplingThreshold enables probabilistic head sampling above this many
	// active validators (mainnet-scale), matching erigon's run.go.
	lmdSamplingThreshold = 20_000
)

// runIndependentForkChoice bootstraps and runs the B+ independent fork choice
// driver until the service context is cancelled. Started by Service.Start when a
// sentinel discovery port is configured (otherwise the lightweight follower runs).
func (s *Service) runIndependentForkChoice(networkConfig *clparams.NetworkConfig, beaconCfg *clparams.BeaconChainConfig, net clparams.NetworkType) {
	logger := p2plog.Root() // the network layer takes this library's type

	// 1. Weak-subjectivity anchor: the node's own last finalized state, else one
	//    from checkpoint sync.
	anchorState, err := s.anchorState(beaconCfg, checkpoint_sync.NewRemoteCheckpointSync(beaconCfg, net).GetLatestBeaconState)
	if err != nil {
		log.Error("Caplin independent fork choice: fetch anchor state failed", "err", err)
		return
	}

	ethClock := eth_clock.NewEthereumClock(anchorState.GenesisTime(), anchorState.GenesisValidatorsRoot(), beaconCfg)

	// 2. Fork-choice store.
	fc, err := newForkChoice(filepath.Join(s.cfg.DataDir, "forkgraph"), anchorState, beaconCfg, ethClock, s.engine, s.db)
	if err != nil {
		log.Error("Caplin independent fork choice: NewForkChoiceStore failed", "err", err)
		return
	}

	log.Info("Caplin independent fork choice: anchor loaded",
		"beaconSlot", anchorState.Slot(), "anchorRoot", fc.AnchorRoot())

	// 3. Beacon P2P: libp2p host + discv5, then the sentinel (req/resp server +
	//    peer mgmt) consumed in-process via the direct SentinelClient.
	// External IP advertisement (Docker/NAT): extip:<ip> | none.
	caplinNAT, err := nat.Parse(s.cfg.NAT)
	if err != nil {
		log.Error("Caplin independent fork choice: invalid NAT config", "nat", s.cfg.NAT, "err", err)
		return
	}
	// Append operator ENR bootnodes to the preset WITHOUT mutating the shared
	// network preset (clone struct + slice).
	if len(s.cfg.BootnodesENR) > 0 {
		nc := *networkConfig
		nc.BootNodes = append(append([]string{}, networkConfig.BootNodes...), s.cfg.BootnodesENR...)
		networkConfig = &nc
		log.Info("Caplin independent fork choice: added operator bootnodes", "count", len(s.cfg.BootnodesENR))
	}
	ipAddr := s.cfg.DiscoveryAddr
	if ipAddr == "" {
		ipAddr = "0.0.0.0"
	}
	maxPeers := s.cfg.MaxPeerCount
	if maxPeers == 0 {
		maxPeers = 64
	}
	if s.cfg.NoDiscovery {
		nc := *networkConfig
		nc.BootNodes, nc.StaticPeers = nil, nil
		networkConfig = &nc
	}
	p2pCfg := &clp2p.P2PConfig{
		NoDiscovery:   s.cfg.NoDiscovery,
		StaticPeer:    s.cfg.StaticPeer,
		NetworkConfig: networkConfig,
		BeaconConfig:  beaconCfg,
		IpAddr:        ipAddr,
		Port:          s.cfg.SentinelDiscoveryPort, // discv5 UDP
		TCPPort:       uint(s.cfg.SentinelPort),    // libp2p TCP (split from discovery)
		NAT:           caplinNAT,
		DataDir:       s.cfg.DataDir,
		TmpDir:        s.cfg.DataDir,
		MaxPeerCount:  maxPeers,
	}
	p2pManager, err := clp2p.NewP2Pmanager(s.ctx, p2pCfg, logger, ethClock)
	if err != nil {
		log.Error("Caplin independent fork choice: NewP2Pmanager failed", "err", err)
		return
	}

	forkDigest, err := ethClock.CurrentForkDigest()
	if err != nil {
		log.Error("Caplin independent fork choice: CurrentForkDigest failed", "err", err)
		return
	}
	anchorRoot := fc.AnchorRoot()
	initialStatus := &cltypes.Status{
		ForkDigest:     forkDigest,
		FinalizedRoot:  anchorRoot,
		FinalizedEpoch: fc.FinalizedCheckpoint().Epoch,
		HeadSlot:       anchorState.Slot(),
		HeadRoot:       anchorRoot,
	}
	plan, err := das.NewColumnPlan(p2pManager.LocalNode().Node().ID(), beaconCfg)
	if err != nil {
		log.Error("Caplin column plan failed", "err", err)
		return
	}
	sampler, err := das.NewSampler(plan, filepath.Join(s.cfg.DataDir, "columns"))
	if err != nil {
		log.Error("Caplin column storage failed", "err", err)
		return
	}
	custody := das.CustodyStatus{
		Plan: plan, Count: beaconCfg.CustodyRequirement, Anchor: anchorState.Slot(),
		Lowest: func() uint64 { return max(fc.LowestAvailableSlot(), sampler.EarliestSlot()) },
	}
	anchor := &anchorBlock{root: anchorRoot}
	sentinelClient, _, err := sentinelservice.StartSentinelService(
		s.ctx,
		&clsentinel.SentinelConfig{
			P2PConfig:    *p2pCfg,
			EnableBlocks: true,
		},
		anchor,
		blob_storage.NoopBlobStore{},
		&sentinelservice.ServerConfig{InitialStatus: initialStatus},
		ethClock,
		fc,
		sampler,
		custody,
		p2pManager,
		logger,
	)
	if err != nil {
		log.Error("Caplin independent fork choice: StartSentinelService failed", "err", err)
		return
	}

	p2pManager.LocalNode().Set(enr.WithEntry(networkConfig.CgcKey, custody.GetAdvertisedCgc()))
	beaconRpc := rpc.NewBeaconRpcP2P(s.ctx, sentinelClient, beaconCfg, ethClock, anchorState)
	if err := beaconRpc.SetStatus(anchorRoot, fc.FinalizedCheckpoint().Epoch, anchorRoot, anchorState.Slot()); err != nil {
		log.Warn("Caplin independent fork choice: SetStatus failed", "err", err)
	}

	log.Info("Caplin independent fork choice: sentinel started — running attestation-weighted head selection")

	// 4. Drive loops.
	go s.forkChoiceTickLoop(fc.OnTick)
	go s.pruneColumns(fc, sampler, beaconCfg)
	go s.ownAnchorLoop(fc)
	late, _ := lru.New[common.Hash, bool](64)
	gate := &columnGate{columnStore: fc, late: late, check: func(ctx context.Context, b *cltypes.SignedBeaconBlock, root common.Hash) error {
		return sampler.Check(ctx, beaconRpc, b, root)
	}, fetch: func(ctx context.Context, blocks []*cltypes.SignedBeaconBlock) {
		sampler.Prefetch(ctx, beaconRpc, blocks)
	}}
	importer := &blockImporter{store: gate, slotsPerEpoch: beaconCfg.SlotsPerEpoch, maxBytes: maxWalkBackBytes, byRoot: func(ctx context.Context, root common.Hash) ([]*cltypes.SignedExecutionPayloadEnvelope, error) {
		envs, _, err := beaconRpc.SendExecutionPayloadEnvelopesByRootReq(ctx, [][32]byte{root})
		return envs, err
	}, blocksByRoot: func(ctx context.Context, root common.Hash) ([]*cltypes.SignedBeaconBlock, error) {
		blocks, _, err := beaconRpc.SendBeaconBlocksByRootReq(ctx, [][32]byte{root})
		return blocks, err
	}}
	go gate.retry(s.ctx, importer.fetchEnvelope)
	if fc.AnchorSlot() > 0 { // genesis has no signed block
		go anchor.fetch(s.ctx, blockSyncInterval, importer.blocksByRoot, func(b *cltypes.SignedBeaconBlock) bool {
			st, err := fc.GetStateAtBlockRoot(anchorRoot, true)
			if err != nil || st == nil {
				return false
			}
			ok, err := eth2.VerifyBlockSignature(st, b)
			return err == nil && ok
		})
	}
	go s.blockSyncLoop(fc, importer, beaconRpc, ethClock)
	changed := make(chan struct{}, 1)
	if ps := p2pManager.Pubsub(); ps != nil {
		go s.gossipLoop(ps, gate, importer, ethClock, beaconCfg, changed)
	}
	s.headDriveLoop(fc, beaconCfg, &statusTeller{set: beaconRpc.SetStatus}, changed) // blocks until ctx done
}

// newForkChoice opens a fork choice store at the anchor. States and payload
// envelopes go to dir, which is cleared first: they belong to this anchor. Blobs
// and columns are left out for the block-only path.
func newForkChoice(dir string, anchorState *state2.CachingBeaconState, beaconCfg *clparams.BeaconChainConfig, ethClock eth_clock.EthereumClock, engine execution_client.ExecutionEngine, db kv.RwDB) (*forkchoice.ForkChoiceStore, error) {
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	emitters := beaconevents.NewEventEmitter()
	syncedData := synced_data.NewSyncedDataManager(beaconCfg, true)
	forkGraph := fork_graph.NewForkGraphDisk(anchorState, syncedData, afero.NewBasePathFs(afero.NewOsFs(), dir), beacon_router_configuration.RouterConfiguration{}, emitters)
	doLMD := len(anchorState.GetActiveValidatorsIndices(anchorState.Slot()/beaconCfg.SlotsPerEpoch)) >= lmdSamplingThreshold
	fc, err := forkchoice.NewForkChoiceStore(
		ethClock, anchorState, engine, pool.NewOperationsPool(beaconCfg), forkGraph, emitters, syncedData,
		blob_storage.NoopBlobStore{}, public_keys_registry.NewInMemoryPublicKeysRegistry(), validator_params.NewValidatorParams(), doLMD, db)
	if err != nil {
		return nil, err
	}
	// Votes count from the first block after the anchor on, also while catching up:
	// the head has to follow them as soon as the tip is reached.
	fc.SetSynced(true)
	// PeerDAS is not used by block-only fork choice; a noop satisfies the
	// metadata/status reads sentinel.Identity makes via GetPeerDas().
	fc.InitPeerDas(das.NewNoopPeerDas(peerdasstate.NoopPeerDasState{}))
	return fc, nil
}

// Walk the column directory off the sync and fork choice paths, once per
// finalized block. Use its actual slot, including across skipped slots.
func (s *Service) pruneColumns(fc *forkchoice.ForkChoiceStore, sampler *das.Sampler, cfg *clparams.BeaconChainConfig) {
	ticker := time.NewTicker(blockSyncInterval)
	defer ticker.Stop()
	var last uint64
	for {
		if h, ok := fc.GetHeader(fc.FinalizedCheckpoint().Root); ok && h.Slot > last {
			if err := sampler.PruneFinalized(s.ctx, h.Slot, cfg); err != nil {
				log.Warn("Caplin column pruning failed", "err", err)
			} else {
				last = h.Slot
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// forkChoiceTickLoop advances the fork-choice clock (slot boundaries, proposer
// boost reset, etc.).
func (s *Service) forkChoiceTickLoop(tick func(uint64)) {
	// Slots start at whole Unix seconds, independent of process start time.
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-timer.C:
			now := time.Now()
			tick(uint64(now.Unix()))
			timer.Reset(time.Until(now.Truncate(time.Second).Add(time.Second)))
		}
	}
}

type rangeClient interface {
	SendBeaconBlocksByRangeReq(context.Context, uint64, uint64) ([]*cltypes.SignedBeaconBlock, string, error)
	SendExecutionPayloadEnvelopesByRangeReq(context.Context, uint64, uint64) ([]*cltypes.SignedExecutionPayloadEnvelope, string, error)
}

// blockSyncLoop pulls beacon blocks by range from the peer set (req/resp) and
// feeds them into fork choice with full validation. It handles both catchup
// (anchor → tip) and live following (new slots) by always requesting up to the
// current clock slot. Blocks arrive from many peers, not a single trusted source.
func (s *Service) blockSyncLoop(fc *forkchoice.ForkChoiceStore, importer *blockImporter, beaconRpc rangeClient, ethClock eth_clock.EthereumClock) {
	nextSlot := fc.AnchorSlot() + 1
	var probe uint64
	ticker := time.NewTicker(blockSyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			curSlot := ethClock.GetCurrentSlot()
			// Gossip may have advanced finality while range sync was waiting.
			if finalized, ok := fc.GetHeader(fc.FinalizedCheckpoint().Root); ok {
				nextSlot = max(nextSlot, finalized.Slot+1)
			}
			for nextSlot <= curSlot {
				// Empty replies prove nothing. Probe one later range next tick,
				// but retry from the last accepted block on failure or at the tip.
				start := max(nextSlot, probe)
				probe = 0
				if start > curSlot {
					start = nextSlot
				}
				count := uint64(blockSyncChunk)
				if remaining := curSlot - start + 1; remaining < count {
					count = remaining
				}
				blocks, _, err := beaconRpc.SendBeaconBlocksByRangeReq(s.ctx, start, count)
				if err != nil {
					log.Trace("Caplin independent fork choice: block range req failed", "from", start, "err", err)
					break // try again next tick (peers may not have them yet)
				}
				if len(blocks) == 0 {
					if count <= curSlot-start {
						probe = start + count
					}
					break
				}
				envelopes := rangeEnvelopes(blocks, func() ([]*cltypes.SignedExecutionPayloadEnvelope, error) {
					envs, _, err := beaconRpc.SendExecutionPayloadEnvelopesByRangeReq(s.ctx, start, count)
					return envs, err
				})
				fetch := func([]*cltypes.SignedBeaconBlock) {}
				if gate, ok := importer.store.(*columnGate); ok {
					fetch = func(blocks []*cltypes.SignedBeaconBlock) { gate.fetch(s.ctx, blocks) }
				}
				next := applyBlockRange(start, count, blocks, fetch, func(blk *cltypes.SignedBeaconBlock) error {
					return importer.importBranch(s.ctx, blk, envelopes)
				})
				if next == start {
					break // retry the same range next tick
				}
				nextSlot = next
			}
		}
	}
}

// Advance only through a block actually accepted from the requested range. Of an
// answer only the slots asked for count, in ascending order. fetch gets
// columnBlocks of them at a time, before they are applied.
func applyBlockRange(nextSlot, count uint64, blocks []*cltypes.SignedBeaconBlock, fetch func([]*cltypes.SignedBeaconBlock), apply func(*cltypes.SignedBeaconBlock) error) uint64 {
	var asked []*cltypes.SignedBeaconBlock
	low := nextSlot
	for _, blk := range blocks {
		if blk != nil && blk.Block.Slot >= low && blk.Block.Slot-nextSlot < count {
			asked, low = append(asked, blk), blk.Block.Slot+1
		}
	}
	next := nextSlot
	for part := range slices.Chunk(asked, columnBlocks) {
		before := next
		fetch(part)
		for _, blk := range part {
			if err := apply(blk); err != nil {
				log.Trace("Caplin independent fork choice: OnBlock rejected", "slot", blk.Block.Slot, "err", err)
				continue
			}
			next = blk.Block.Slot + 1
		}
		if next == before {
			break // the rest builds on these
		}
	}
	return next
}

// gossipLoop listens to the beacon_block topic and, from Gloas on, to the
// execution_payload topic. This gives sub-slot head latency (a freshly proposed
// block reaches OnBlock within the slot it was gossiped, vs the ~4s req/resp
// poll) on top of blockSyncLoop, which remains the reliable backstop. Topic names
// carry the fork digest, so a change of it (a fork, a new blob limit) moves the
// subscriptions.
func (s *Service) gossipLoop(ps *pubsub.PubSub, envelopes envelopeStore, importer *blockImporter, ethClock eth_clock.EthereumClock, beaconCfg *clparams.BeaconChainConfig, changed chan<- struct{}) {
	// Coalesce notifications while the engine is busy. The reader always resolves
	// the latest head from fork choice.
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	for s.ctx.Err() == nil {
		epoch := ethClock.GetCurrentEpoch()
		version := beaconCfg.GetCurrentStateVersion(epoch)
		digest, err := ethClock.ComputeForkDigest(epoch)
		if err != nil {
			log.Warn("Caplin independent fork choice: gossip fork digest failed", "err", err)
			return
		}
		ctx, cancel := context.WithCancel(s.ctx)
		var wg sync.WaitGroup
		wg.Go(func() {
			s.gossipTopic(ctx, ps, digest, gossip.TopicNameBeaconBlock, blockValidator(ethClock, beaconCfg, version, importer.store), func(msg *pubsub.Message) {
				blk, ok := msg.ValidatorData.(*cltypes.SignedBeaconBlock)
				if !ok {
					return
				}
				if err := importer.importBranch(ctx, blk, nil); err != nil {
					log.Trace("Caplin independent fork choice: gossip OnBlock rejected", "slot", blk.Block.Slot, "err", err)
					return
				}
				notify()
			})
		})
		if version >= clparams.GloasVersion {
			wg.Go(func() {
				// Taken in by the validator: only a payload that fork choice took is passed on.
				s.gossipTopic(ctx, ps, digest, gossip.TopicNameExecutionPayload, envelopeValidator(envelopes, beaconCfg, version), func(*pubsub.Message) { notify() })
			})
		}
		waitForkChange(ctx, ethClock, digest)
		cancel()
		wg.Wait()
	}
}

// waitForkChange returns when the clock's fork digest is no longer digest.
func waitForkChange(ctx context.Context, ethClock eth_clock.EthereumClock, digest common.Bytes4) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if now, err := ethClock.CurrentForkDigest(); err == nil && now != digest {
				return
			}
		}
	}
}

// Check the proposer before forwarding a block or fetching missing ancestors.
func blockValidator(ethClock eth_clock.EthereumClock, beaconCfg *clparams.BeaconChainConfig, version clparams.StateVersion, store importStore) pubsub.ValidatorEx {
	return func(_ context.Context, _ peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		decoded, err := utils.DecompressSnappy(msg.Data, true)
		if err != nil {
			return pubsub.ValidationReject
		}
		blk := cltypes.NewSignedBeaconBlock(beaconCfg, version)
		if err := blk.DecodeSSZ(decoded, int(version)); err != nil {
			return pubsub.ValidationReject
		}
		// Allow one slot of clock disparity; anything further ahead is spam or a
		// clock attack — ignore (do not propagate, do not penalize: it may become
		// valid once our clock catches up).
		if blk.Block.Slot > ethClock.GetCurrentSlot()+1 {
			return pubsub.ValidationIgnore
		}
		if valid, available := store.VerifyGossipProposer(blk); !available {
			return pubsub.ValidationIgnore
		} else if !valid {
			return pubsub.ValidationReject
		}
		msg.ValidatorData = blk
		return pubsub.ValidationAccept
	}
}

// gossipTopic listens to one topic of the fork digest until ctx ends.
func (s *Service) gossipTopic(ctx context.Context, ps *pubsub.PubSub, digest common.Bytes4, name string, validator pubsub.ValidatorEx, handle func(*pubsub.Message)) {
	// /eth2/[fork_digest]/[name]/ssz_snappy
	topicName := fmt.Sprintf("/eth2/%x/%s/%s", digest, name, gossip.SSZSnappyCodec)

	// Register a topic validator BEFORE subscribing. Without one, libp2p pubsub
	// relays every received message to mesh peers before our handler runs —
	// amplifying spam / invalid messages to the network even though fork choice
	// would reject them locally.
	if err := ps.RegisterTopicValidator(topicName, validator); err != nil {
		log.Warn("Caplin independent fork choice: gossip RegisterTopicValidator failed", "topic", topicName, "err", err)
		return
	}
	defer func() { _ = ps.UnregisterTopicValidator(topicName) }()

	topic, err := ps.Join(topicName)
	if err != nil {
		log.Warn("Caplin independent fork choice: gossip Join failed", "topic", topicName, "err", err)
		return
	}
	defer func() { _ = topic.Close() }()
	sub, err := topic.Subscribe()
	if err != nil {
		log.Warn("Caplin independent fork choice: gossip Subscribe failed", "topic", topicName, "err", err)
		return
	}
	defer sub.Cancel()
	log.Info("Caplin independent fork choice: subscribed to gossip", "topic", topicName)

	for {
		msg, err := sub.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Trace("Caplin independent fork choice: gossip Next failed", "err", err)
			continue
		}
		handle(msg) // only Accept-ed messages reach the subscription
	}
}

// headResolver is the slice of ForkChoiceStore the head-drive loop reads. It
// exists so the adversarial-environment guarantee — that the EL head is sourced
// ENTIRELY from the attestation-weighted fork choice and NEVER from the EL's own
// devp2p tip — is unit-testable with a fake (see independent_forkchoice_test.go).
type headResolver interface {
	GetHead(*state2.CachingBeaconState) (common.Hash, uint64, error)
	GetEth1Hash(common.Hash) common.Hash
	GetFinalizedExecutionHash(common.Hash) common.Hash
	FinalizedCheckpoint() solid.Checkpoint
}

// resolveHeadExec computes the execution (finalized, head) block hashes to drive
// the EL to. Both are sourced from the fork choice r: head = the execution hash
// of the LMD-GHOST + FFG head block; finalized = the finalized checkpoint's
// execution hash. The EL's own tip is never consulted — that is precisely what
// makes this adversarial-safe vs follower.go. ok=false means the head's
// execution payload is not known yet (skip this round, do not drive the EL).
func resolveHeadExec(r headResolver, beaconCfg *clparams.BeaconChainConfig) (finalizedExec, headExec common.Hash, version clparams.StateVersion, ok bool, err error) {
	headRoot, headSlot, err := r.GetHead(nil)
	if err != nil {
		return common.Hash{}, common.Hash{}, 0, false, err
	}
	headExec = r.GetEth1Hash(headRoot)
	if headExec == (common.Hash{}) {
		return common.Hash{}, common.Hash{}, 0, false, nil
	}
	// finalized = the finalized checkpoint's execution hash. When the finalized
	// payload is not yet known (cold start, before the finalized block is in the
	// fork graph) we leave it ZERO — the Engine API reads a zero finalized hash
	// as "no finalized block", which is safe. We must NEVER fall back to head
	// here: asserting the (still-reorg-able) head as finalized would invite the
	// EL to irreversibly commit/prune state on a block fork choice may abandon.
	finalizedExec = r.GetFinalizedExecutionHash(r.FinalizedCheckpoint().Root)
	version = beaconCfg.GetCurrentStateVersion(headSlot / beaconCfg.SlotsPerEpoch)
	return finalizedExec, headExec, version, true, nil
}

// statusTeller tells peers our head and finality as they move. Peers drop a node
// whose status stays far behind.
type statusTeller struct {
	set       func(finalizedRoot common.Hash, finalizedEpoch uint64, headRoot common.Hash, headSlot uint64) error
	finalized solid.Checkpoint
	head      common.Hash
}

func (s *statusTeller) tell(r headResolver) error {
	head, slot, err := r.GetHead(nil)
	if err != nil {
		return err
	}
	finalized := r.FinalizedCheckpoint()
	if head == s.head && finalized == s.finalized {
		return nil
	}
	if err := s.set(finalized.Root, finalized.Epoch, head, slot); err != nil {
		return err // told again at the next round
	}
	s.head, s.finalized = head, finalized
	log.Info("Caplin independent fork choice: new head",
		"slot", slot, "headRoot", head.Hex(), "finalizedEpoch", finalized.Epoch, "finalizedRoot", finalized.Root.Hex())
	return nil
}

// headDriveLoop recomputes the fork-choice head and drives the EL's Engine API
// forkChoiceUpdated to the INDEPENDENTLY chosen head (replacing follower.go's
// blind EL-tip following). Blocks until the service context is cancelled.
func (s *Service) headDriveLoop(fc *forkchoice.ForkChoiceStore, beaconCfg *clparams.BeaconChainConfig, status *statusTeller, changed <-chan struct{}) {
	ticker := time.NewTicker(headDriveInterval2)
	defer ticker.Stop()
	var last fcuPointers
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		case <-changed:
		}
		if err := status.tell(fc); err != nil {
			log.Trace("Caplin independent fork choice: status not told", "err", err)
		}
		finalizedExec, headExec, version, ok, err := resolveHeadExec(fc, beaconCfg)
		if err != nil {
			log.Trace("Caplin independent fork choice: GetHead failed", "err", err)
			continue
		}
		if !ok {
			continue // head's execution payload not yet known
		}
		next := fcuPointers{finalized: finalizedExec, head: headExec}
		if next == last {
			continue
		}
		if _, err := s.engine.ForkChoiceUpdate(s.ctx, finalizedExec, finalizedExec, headExec, nil, version); err != nil {
			log.Warn("Caplin independent fork choice: forkChoiceUpdated failed", "head", headExec, "err", err)
			continue
		}
		last = next
		log.Info("Caplin independent fork choice: drove EL to attestation-weighted head",
			"headExec", headExec, "finalizedExec", finalizedExec)
	}
}
