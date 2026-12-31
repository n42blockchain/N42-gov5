// Package sync includes all chain-synchronization logic for the N42 node,
// including gossip-sub blocks, txs, and other p2p messages, as well as
// the ability to process and respond to block requests by peers.
package sync

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/pkg/errors"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/sync/v11"
	"github.com/n42blockchain/N42/log"
)

const (
	rangeLimit       = 1024
	seenBlockSize    = 1000
	badBlockSize     = 1000
	maxRequestBlocks = 1024

	syncMetricsInterval          = 10 * time.Second
	maintainPeerStatusesInterval = 2 * time.Minute
	resyncInterval               = 1 * time.Minute

	enableFullSSZDataLogging = false

	// ttfbTimeout is the maximum time to wait for the first byte of a request response.
	ttfbTimeout = 10 * time.Second
	// respTimeout is the maximum time for complete response transfer.
	respTimeout = 20 * time.Second
)

var (
	errWrongMessage = errors.New("wrong pubsub message")
	errNilMessage   = errors.New("nil pubsub message")

	newBadBlockCache = func() (*lru.Cache[types.Hash, bool], error) {
		return lru.New[types.Hash, bool](badBlockSize)
	}
	newSeenBlockCache = func() (*lru.Cache[types.Hash, *block.Block], error) {
		return lru.New[types.Hash, *block.Block](seenBlockSize)
	}
	newFetchMissCache = func() (*lru.Cache[fetchMissKey, fetchMiss], error) {
		return lru.New[fetchMissKey, fetchMiss](fetchMissLimitSize)
	}
)

// fetchMissKey is a hash and whether the fetch may take the block without an import.
type fetchMissKey struct {
	hash types.Hash
	take bool
}

// fetchMiss is the last fetch-on-miss of a hash and its limit of the header
// view.
type fetchMiss struct {
	at      time.Time
	maxView uint64
}

// fetchMissLimitSize bounds the fetch-on-miss rate-limit cache; a few hundred
// distinct in-flight hashes is far beyond anything a healthy or even wedged
// node produces per interval.
const fetchMissLimitSize = 512

// fetchMissInterval is the minimum spacing between full peer fan-outs for the
// SAME block hash. The consensus engine re-requests a missing proposal on
// every event that touches it (deferring votes, view retries — several times
// a second), and a wedged node repeated that fan-out 1.5 million times over a
// few hours: every peer served (and Info-logged) each copy, so ONE stuck
// validator turned into sustained multi-MB/s log writes on ALL seven nodes.
// One fan-out per interval preserves liveness (the fetch still happens,
// retries still happen) while capping the damage.
const fetchMissInterval = 2 * time.Second

// validationFn is a functional type for p2p validation options.
type validationFn func(ctx context.Context) (pubsub.ValidationResult, error)

// config holds dependencies for the sync service.
// TxPool is the interface for adding remote transactions received via gossip.
type TxPool interface {
	AddRemotes(txs []*transaction.Transaction) []error
	// GetTx (S32, N42_BLOCK_DECODE_REUSE_POOL): returns the pool's own
	// object for hash, or nil on a miss. Used by the block-push receive
	// path to reuse an already-decoded, sender-cached transaction instead
	// of decoding the pushed block's copy fresh.
	GetTx(hash types.Hash) *transaction.Transaction
}

type config struct {
	p2p                 p2p.P2P
	chain               common.IBlockChain
	initialSync         Checker
	earliestBlock       func() uint64       // returns earliest available block, 0 = all available
	overrideGenesisHash *types.Hash         // if set, use this for fork digest instead of actual genesis hash
	txPool              TxPool              // transaction pool for gossiped txs (nil disables)
	txGossipEnabled     bool                // enable GossipSub transaction subscription
	serveState          bool                // WithStateServing
	blockImportNotifier BlockImportNotifier // notified after gossip block import (HotStuff); read by importNotifier
	blockNamer          BlockNamer          // names blocks where there is no notifier; read by the method of this name
}

// consensusSide is what SetBlockImportNotifier or SetBlockNamer connected.
type consensusSide struct {
	notifier BlockImportNotifier
	namer    BlockNamer
}

// importNotifier returns the consensus service, nil if there is none. The service may be
// connected while requests are already being served.
func (s *Service) importNotifier() BlockImportNotifier {
	if c := s.consensus.Load(); c != nil {
		return c.notifier
	}
	return s.cfg.blockImportNotifier
}

// blockNamer returns what names the blocks where there is no consensus service, or nil.
func (s *Service) blockNamer() BlockNamer {
	if c := s.consensus.Load(); c != nil {
		return c.namer
	}
	return s.cfg.blockNamer
}

// SetBlockImportNotifier sets the notifier dynamically (used when HotStuff
// service is created after the sync service).
func (s *Service) SetBlockImportNotifier(n BlockImportNotifier) {
	s.consensus.Store(&consensusSide{notifier: n})
	if n == nil {
		s.unnamed.Store(nil)
		return
	}
	s.startUnnamedGate(n)
}

// SetBlockNamer has a node without a consensus service order the execution of
// blocks by the names n gives. As a syncanchor.Verifier n checks a range against
// its certificates, and as an ExecutedBlockCommitter it commits what a catch-up
// executed of it. It has no effect where a service is set. Unlike that service,
// n starts no height-based catch-up, and is told of an executed block only as an
// AppliedBlockListener.
func (s *Service) SetBlockNamer(n BlockNamer) {
	if s.importNotifier() != nil {
		return
	}
	s.consensus.Store(&consensusSide{namer: n})
	s.startUnnamedGate(n)
	if _, commits := n.(ExecutedBlockCommitter); s.profile1Chain() && (s.anchorVerifier() == nil || !commits) {
		log.Error("ALARM sync: ranges are not checked against their certificates, or not committed: a needed connection is missing",
			"checked", s.anchorVerifier() != nil, "committed", commits)
	}
}

// Service is responsible for handling all runtime p2p related operations as the
// main entry point for network messages.
type Service struct {
	// consensus replaces the notifier and the namer of cfg once one is set.
	consensus atomic.Pointer[consensusSide]
	// statusKick: a catchUpOnStatus kicker is running (rpc_status.go).
	statusKick atomic.Bool
	// catchUpPrefetch: the window fetched ahead of the import (catchup_prefetch.go).
	catchUpPrefetch catchUpPrefetcher
	// catchUpWindowCut: the height above the full window below its target
	// that the current catch-up round's last response imported, 0 if none
	// (owner goroutine only, rpc_catchup.go).
	catchUpWindowCut uint64
	// catchUpOwnHead: a peer answered the last range request with the own head
	// alone; catchUpRefused: one refused it that has not
	// shown that it stands at our head. catchUpHeadPeers holds the peers
	// that sent the own head in this round. Owner goroutine only.
	catchUpOwnHead   bool
	catchUpRefused   bool
	catchUpHeadPeers map[peer.ID]struct{}
	// catchUpFailedAt: the start height at which a peer's failure was last
	// booked in this round.
	catchUpFailedAt map[peer.ID]uint64
	// commitsRefused: the current catch-up ends since a commit conflicts with
	// the committed chain, or commits fail for too many blocks
	// (range_commit.go; owner goroutine only).
	commitsRefused bool

	// deferredPending: pushed blocks whose deferred-execution check must run
	// again once their parent is applied (keyed by parent hash).
	deferredMu       sync.Mutex
	deferredPending  map[types.Hash][]block.IBlock
	deferredAttempts map[types.Hash]int

	// catchUpRunner replaces one catch-up pass in tests (nil in production);
	// it reports whether a pass ran.
	catchUpRunner func(target uint64) bool

	// p1Verdicts: results of the deferred check on a profile-1 chain
	// (profile1_vote_check.go).
	p1Verdicts profile1Verdicts

	// unnamed is the gate for blocks without a name (unnamed_gate.go); nil
	// where the gate is not in use.
	unnamed atomic.Pointer[unnamedGate]

	// pushInflight: blocks the direct-push handler has decoded and is
	// importing. The gossip copy of the same block is ignored on its header
	// before the full decode (every block arrived twice, and the second copy
	// was decoded, re-validated under validateBlockLock and re-imported).
	pushInflight sync.Map

	// gossipMembers are the members a refused block doesn't charge
	// (gossip_block_gate.go).
	gossipMembers gossipMembers
	gossipSeals   gossipSeals
	bodyWork      bodyWork    // body_work.go
	fetches       bodyFetches // body_fetch.go
	hashAnswers   hashAnswers // hash_answers.go
	pushReads     pushReads
	hashSends     pushReads    // answers by hash on other chains
	gaveWay       gaveWay      // gave_way.go
	passedBlocks  passedBlocks // passed_blocks.go
	bodies        bodyAccount  // body_account.go

	// stateSync serves the QMDB state-sync protocols (rpc_v11.go).
	stateSync     *v11.Server
	stateSyncOnce sync.Once

	cfg    *config
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // tracks background goroutines (RunEveryWithWG)

	subHandler  *subTopicHandler
	rateLimiter *limiter

	seenBlockCache *lru.Cache[types.Hash, *block.Block]
	// fetchAligning holds the hashes a fetch-on-miss response is importing
	// (FetchBlockByHash): other peers' copies of the same block are dropped.
	fetchAligning sync.Map
	// storedWalks holds the walks back from stored blocks that run or wait
	// (walkKey); storedWalk lets one run at a time.
	storedWalks   sync.Map
	storedWalk    sync.Mutex
	seenBlockLock sync.RWMutex
	badBlockLock  sync.RWMutex
	badBlockCache *lru.Cache[types.Hash, bool]
	refusedAgain  atomic.Uint64 // the chain's RefusedBlocksAgain at the last look

	// fetch-on-miss per-hash rate limit (see fetchMissInterval).
	fetchMissLock  sync.Mutex
	fetchMissCache *lru.Cache[fetchMissKey, fetchMiss]

	validateBlockLock sync.RWMutex

	// CommitQC-driven catch-up requests are coalesced to the highest target.
	// New commits can arrive while a range import is running; dropping those
	// targets leaves a restarted node permanently a few blocks farther behind
	// after every round.
	catchUpInProgress atomic.Bool
	catchUpTarget     atomic.Uint64

	// Grace period for a lag-exactly-1 catch-up (N42_HOTSTUFF_CATCHUP_GRACE_MS).
	// In steady-state depth-1 deferred execution the head is normally one block
	// behind the QC'd height while the matching proposal is already arriving on
	// the normal path, so an immediate pull is usually wasted work. When armed,
	// catchUpGraceTarget holds the most recent deferred target and
	// catchUpGraceTimer ensures only one grace timer runs at a time.
	catchUpGraceTarget atomic.Uint64
	catchUpGraceTimer  atomic.Bool

	// Hashes authenticated by a CommitQC whose body/header had not arrived when
	// consensus requested catch-up. Any block ingress path promotes the hash to
	// a numeric range target as soon as the body becomes available.
	committedTargetLock sync.Mutex
	committedTargets    map[types.Hash]struct{}
	observedBlockNumber map[types.Hash]uint64
	// refusedForView holds blocks refused for their header view (rule 5e): a
	// CommitQC for one of them fetches it by hash, although its number is known.
	refusedForView map[types.Hash]struct{}

	// verifiedCommitTarget is the highest block number named by a verified
	// CommitQC that consensus handed to catch-up (CatchUpTo/CatchUpToHash).
	// It is the proven half of the production gate (catchup_gate.go).
	verifiedCommitTarget atomic.Uint64
	// claimQuorum is the f+1 the consensus layer last passed to
	// HeightBehindQuorum; catch-up peer ordering reuses it (catchup_peers.go).
	claimQuorum atomic.Int32
	// anchors is the S1 anchor book: authenticated hashes, the parent-link
	// skeleton and the held unanchored tail (anchor_book.go).
	anchors anchorBook
	// commitQCAnchorOverride replaces the commit_qc/1 network exchange
	// (request + strict QC verification) in tests; nil in production.
	commitQCAnchorOverride commitQCAnchorFn
	// tipCommitQCOverride replaces the commit_qc/1 highest-QC exchange
	// (RequestTipCommitQCs) in tests; nil in production.
	tipCommitQCOverride func(ctx context.Context, pid peer.ID) (*v11.CommitQCReply, error)
	// catchUpBook remembers per-peer catch-up failures, back-off and latency.
	catchUpBook catchUpPeerBook
	// syncModes is the S5 Live/Range mode machine and rangeEnd the highest
	// height the sync importer owns in Range (sync_mode.go). Used only with
	// N42_SYNC_PIPELINE=1.
	syncModes syncModeMachine
	rangeEnd  atomic.Uint64
	// passiveFetch / passiveImporting: rate limit and in-flight set of the
	// authority-free parent fetch of pushed and gossiped blocks
	// (passive_parent_fetch.go).
	passiveFetch     passiveFetchLimiter
	passiveImporting sync.Map
}

// NewService initializes new regular sync service.
func NewService(ctx context.Context, opts ...Option) (*Service, error) {
	ctx, cancel := context.WithCancel(ctx)
	r := &Service{
		ctx:    ctx,
		cancel: cancel,
		cfg:    &config{},
	}

	for _, opt := range opts {
		if err := opt(r); err != nil {
			cancel()
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}

	r.subHandler = newSubTopicHandler()
	r.rateLimiter = newRateLimiter(r.cfg.p2p)
	r.committedTargets = make(map[types.Hash]struct{})
	r.observedBlockNumber = make(map[types.Hash]uint64)
	if err := r.initCaches(); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to initialize sync caches: %w", err)
	}

	if r.profile1Chain() {
		r.bodies.size = r.longestBody()
	}
	if n := r.importNotifier(); n != nil {
		r.startUnnamedGate(n)
	}

	r.registerRPCHandlers()

	digest, err := r.currentForkDigest()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to retrieve current fork digest: %w", err)
	}
	r.registerSubscribers(digest)
	//go r.forkWatcher()

	return r, nil
}

// RegisterHandlers registers P2P connection/disconnection handlers.
// MUST be called BEFORE p2p.Start() to avoid the race condition where
// static peers connect before handlers are registered.
func (s *Service) RegisterHandlers() {
	s.cfg.p2p.AddConnectionHandler(s.reValidatePeer, s.sendGoodbye)
	s.cfg.p2p.AddDisconnectionHandler(func(_ context.Context, p peer.ID) error {
		if nextValidTime, err := s.cfg.p2p.Peers().NextValidTime(p); err == nil && time.Now().After(nextValidTime) {
			s.cfg.p2p.Peers().SetNextValidTime(p, time.Now().Add(10*time.Minute))
		}
		return nil
	})
	s.cfg.p2p.AddPingMethod(s.sendPingRequest)
	log.Info("Sync P2P handlers registered")
}

// Start begins periodic sync maintenance tasks. Call AFTER p2p.Start().
func (s *Service) Start() {
	// AM42: blocks the chain's future queue inserts reach consensus too.
	if h, ok := s.cfg.chain.(interface{ SetFutureInsertHook(func(block.IBlock)) }); ok {
		h.SetFutureInsertHook(s.onFutureInserted)
	}
	if PipelineOn() {
		// S5 handover: the chain's future queue leaves Range-owned heights
		// to the sync importer.
		if g, ok := s.cfg.chain.(interface{ SetFutureInsertGate(func(uint64) bool) }); ok {
			g.SetFutureInsertGate(s.syncOwnsHeight)
		}
	}
	s.maintainPeerStatuses()
	s.resyncIfBehind()
	s.broadcastTxs()

	// Update sync metrics.
	s.wg.Add(1)
	utils.RunEveryWithWG(s.ctx, syncMetricsInterval, s.updateMetrics, &s.wg)

	// HotStuff height-based catch-up: a node that committed a view but failed to
	// import the block (or produced a startup fork) lags in HEIGHT while its VIEW
	// stays in sync, so the view-gap OutputSyncRequired never fires and, worse,
	// import-gated voting then withholds its vote and stalls quorum for everyone.
	// Poll height against peers and pull the converged chain by range. No-op on
	// classic chains (catchUpTick is gated on the HotStuff block import notifier).
	s.wg.Add(1)
	utils.RunEveryWithWG(s.ctx, catchUpInterval, s.catchUpTick, &s.wg)
}

// Stop the regular sync service.
func (s *Service) Stop() error {
	// Cancel context first so all RunEveryWithWG goroutines begin exiting.
	s.cancel()
	// Wait for all background goroutines to finish.
	s.wg.Wait()

	// Removing RPC Stream handlers.
	for _, p := range s.cfg.p2p.Host().Mux().Protocols() {
		s.cfg.p2p.Host().RemoveStreamHandler(protocol.ID(p))
	}
	// Deregister Topic Subscribers.
	for _, t := range s.cfg.p2p.PubSub().GetTopics() {
		s.unSubscribeFromTopic(t)
	}
	if s.rateLimiter != nil {
		s.rateLimiter.free()
	}
	return nil
}

// Status of the currently running regular sync service.
func (s *Service) Status() error {
	// If our HighestBlockNumber lower than our peers are reporting then we might be out of sync.
	currentBlock, err := requireCurrentBlockNumber(s.cfg.chain, "current block number unavailable")
	if err != nil {
		return err
	}
	if currentBlock.Uint64()+1 < s.cfg.p2p.Peers().HighestBlockNumber().Uint64() {
		return errors.New("out of sync")
	}
	return nil
}

// initCaches initializes LRU caches used to deduplicate incoming blocks
// and track bad blocks to prevent spam amplification.
func (s *Service) initCaches() error {
	var err error
	s.badBlockCache, err = newBadBlockCache()
	if err != nil {
		return fmt.Errorf("create bad block cache: %w", err)
	}
	s.seenBlockCache, err = newSeenBlockCache()
	if err != nil {
		return fmt.Errorf("create seen block cache: %w", err)
	}
	s.fetchMissCache, err = newFetchMissCache()
	if err != nil {
		return fmt.Errorf("create fetch-miss cache: %w", err)
	}
	return nil
}

// SetEarliestBlock sets the function that returns the earliest available block
// number. P2P range requests for blocks before this number are rejected.
// This must be called before Start.
func (s *Service) SetEarliestBlock(fn func() uint64) {
	s.cfg.earliestBlock = fn
}

// Checker defines an interface for verifying whether a node is currently
// synchronizing its chain with the rest of the peers in the network.
type Checker interface {
	Syncing() bool
	Synced() bool
	Status() error
	Resync() error
}
