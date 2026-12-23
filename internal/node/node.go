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
// Node: top-level N42 process orchestrator. Creates and wires the
// database, consensus engine (apoa / apos / hotstuff), miner, txpool,
// P2P, JSON-RPC, MCP, ZK prover, deferred executor, gRPC KV server and
// distributed messaging / compute services, then manages the full
// lifecycle via Start and Stop. Also owns graceful shutdown ordering
// across subsystems.

package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"math/big"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gofrs/flock"
	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/peer"
	pkgerrors "github.com/pkg/errors"
	"github.com/urfave/cli/v2"
	"go.uber.org/zap"
	"golang.org/x/sync/semaphore"

	gverkle "github.com/ethereum/go-verkle"
	"github.com/n42blockchain/N42/accounts"
	"github.com/n42blockchain/N42/accounts/external"
	"github.com/n42blockchain/N42/accounts/keystore"
	"github.com/n42blockchain/N42/cmd/evmsdk"
	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/contracts/deposit"
	"github.com/n42blockchain/N42/contracts/deposit/nftstake"
	"github.com/n42blockchain/N42/contracts/deposit/testnet"
	"github.com/n42blockchain/N42/contracts/deposit/token"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/ai/attestation"
	"github.com/n42blockchain/N42/internal/ai/coord"
	"github.com/n42blockchain/N42/internal/ai/governance"
	"github.com/n42blockchain/N42/internal/ai/training"
	"github.com/n42blockchain/N42/internal/ai/wallet"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/internal/api/consensusrest"
	"github.com/n42blockchain/N42/internal/api/graphql"
	"github.com/n42blockchain/N42/internal/blockhashindex"
	"github.com/n42blockchain/N42/internal/blspool"
	"github.com/n42blockchain/N42/internal/bridge"
	"github.com/n42blockchain/N42/internal/bundler"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/apoa"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/cs"
	ddngateway "github.com/n42blockchain/N42/internal/ddn/gateway"
	ddnreceipt "github.com/n42blockchain/N42/internal/ddn/receipt"
	"github.com/n42blockchain/N42/internal/debug"
	"github.com/n42blockchain/N42/internal/deferred"
	ethdevp2p "github.com/n42blockchain/N42/internal/devp2p"
	"github.com/n42blockchain/N42/internal/distributed/compute/inference"
	dwasm "github.com/n42blockchain/N42/internal/distributed/compute/wasm"
	dcoprocessor "github.com/n42blockchain/N42/internal/distributed/coprocessor"
	dmessaging "github.com/n42blockchain/N42/internal/distributed/messaging"
	dnotify "github.com/n42blockchain/N42/internal/distributed/notify"
	dstorage "github.com/n42blockchain/N42/internal/distributed/storage"
	dstorageEd2k "github.com/n42blockchain/N42/internal/distributed/storage/ed2k"
	dtorrent "github.com/n42blockchain/N42/internal/distributed/storage/torrent"
	"github.com/n42blockchain/N42/internal/exex"
	"github.com/n42blockchain/N42/internal/exex/extensions"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/internal/frame/attest"
	framestore "github.com/n42blockchain/N42/internal/frame/store"
	"github.com/n42blockchain/N42/internal/ingest"
	"github.com/n42blockchain/N42/internal/mcp"
	nodeMetrics "github.com/n42blockchain/N42/internal/metrics"
	"github.com/n42blockchain/N42/internal/miner"
	"github.com/n42blockchain/N42/internal/mobileverify"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/internal/peerdas"
	"github.com/n42blockchain/N42/internal/snapshot"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/internal/stateless"
	n42sync "github.com/n42blockchain/N42/internal/sync"
	"github.com/n42blockchain/N42/internal/sync/backfill"
	"github.com/n42blockchain/N42/internal/sync/checkpoint"
	initialsync "github.com/n42blockchain/N42/internal/sync/initialsync"
	"github.com/n42blockchain/N42/internal/sync/snapsync"
	"github.com/n42blockchain/N42/internal/sync/torrentsync"
	"github.com/n42blockchain/N42/internal/synclegacy"
	"github.com/n42blockchain/N42/internal/tracers"
	"github.com/n42blockchain/N42/internal/tracing"
	"github.com/n42blockchain/N42/internal/txgen"
	"github.com/n42blockchain/N42/internal/txindexer"
	"github.com/n42blockchain/N42/internal/txlookup"
	"github.com/n42blockchain/N42/internal/txspool"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/zkprover"
	"github.com/n42blockchain/N42/internal/zkverifier"
	"github.com/n42blockchain/N42/lib/bmt"
	bmtstore "github.com/n42blockchain/N42/lib/bmt/store"
	"github.com/n42blockchain/N42/lib/common/cmp"
	"github.com/n42blockchain/N42/lib/common/datadir"
	"github.com/n42blockchain/N42/lib/gointerfaces/remote"
	"github.com/n42blockchain/N42/lib/jmt"
	jmtstore "github.com/n42blockchain/N42/lib/jmt/store"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/layered"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/kv/remotedbserver"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	log3 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/lthash"
	libmetrics "github.com/n42blockchain/N42/lib/metrics"
	libverkle "github.com/n42blockchain/N42/lib/verkle"
	verklestore "github.com/n42blockchain/N42/lib/verkle/store"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rawdb/ancientera"
	"github.com/n42blockchain/N42/modules/rawdb/freezer"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	statesnapshot "github.com/n42blockchain/N42/modules/state/snapshot"
	"github.com/n42blockchain/N42/params"
	"google.golang.org/grpc"
)

// The miner lets a restarted HotStuff leader re-send the block it is bound
// to in its start view (AM42 item 1).
var _ hotstuff.HeldBlockRepusher = (*miner.Miner)(nil)

const datadirJWTKey = "jwtsecret" // Path within the datadir to the node's jwt secret

type Node struct {
	cliCtx       *cli.Context
	ctx          context.Context
	cancel       context.CancelFunc
	config       *conf.Config
	profile      params.ProfileDescriptor
	runtimePlan  auxiliaryRuntimePlan
	genesisBlock block.IBlock
	etherbase    types.Address

	lock          sync.RWMutex  // Protects the variadic fields (e.g. gas price and etherbase)
	startStopLock sync.Mutex    // Start/Stop are protected by an additional lock
	state         int           // Tracks state of node lifecycle
	shutDown      chan struct{} // Channel to wait for termination notifications
	dirLock       *flock.Flock  // prevents concurrent use of instance directory

	miner           *miner.Miner
	blockChain      common.IBlockChain
	engine          consensus.Engine
	db              kv.RwDB
	txspool         common.ITxsPool
	depositContract *deposit.Deposit
	p2p             p2p.P2P
	devp2pServer    *ethdevp2p.Server
	sync            *n42sync.Service
	is              *initialsync.Service
	checkpointSync  *checkpoint.Service
	snapSync        *snapsync.Service
	accman          *accounts.Manager

	api                *api.API
	rpcAPIs            []jsonrpc.API
	engineStateAdapter *api.EngineStateAdapter // ETH EL mode only

	http              *httpServer
	ipc               *ipcServer
	ws                *httpServer
	httpAuth          *httpServer
	wsAuth            *httpServer
	inprocHandler     *jsonrpc.Server
	rateLimiter       *jsonrpc.RateLimiter
	pruner            *Pruner
	historyBackfiller *internal.HistoryBackfiller
	// historyGapBackfiller restores deferred catch-up history
	// (--sync.defer-history). Always started: a gap left by an earlier run
	// must complete even when the flag is now off.
	historyGapBackfiller *internal.HistoryGapBackfiller
	historyExpirer       *HistoryExpirer
	snapshotMgr          *snapshot.Manager

	p2pGenesisHash     types.Hash               // genesis hash used for P2P fork digest
	exexManager        *exex.Manager            // Execution Extensions manager
	hotstuffJournalDB  kv.RwDB                  // separate vote journal store (nil unless enabled, perf-only)
	hotstuffService    *hotstuff.Service        // HotStuff BFT consensus service (nil if not using HotStuff)
	hotstuffFollower   *hotstuff.DecideFollower // commit follower of a profile-1 non-validator (nil otherwise)
	frameDB            kv.RwDB                  // frame store (nil unless N42_FRAME_DB)
	bundlerService     *bundler.BundlerService  // ERC-4337 bundler service (nil if disabled)
	peerdasService     *peerdas.Service         // PeerDAS (EIP-7594) data availability service (nil if disabled)
	ddnSigner          *ddnreceipt.Signer
	ddnGateway         *ddngateway.Gateway
	mcpServer          *mcp.Server                 // MCP (Model Context Protocol) server for AI agents (nil if disabled)
	deferredPipeline   *deferred.Pipeline          // Deferred execution pipeline (nil if disabled)
	grpcServer         *grpc.Server                // gRPC KV server for RPCDaemon (nil if disabled)
	coprocessorService *dcoprocessor.Service       // ZK coprocessor (nil if disabled)
	messagingService   *dmessaging.Service         // Decentralized messaging (nil if disabled)
	txIndexer          *txindexer.Indexer          // Live tx-hash lookup tiers (nil when the MDBX table owns them)
	txLookupRepair     <-chan struct{}             // Closed when the startup TxLookup repair ends
	eraStore           *ancientera.Store           // Read-only sealed history (nil when no era dir present)
	storageBridge      *dstorage.Bridge            // IPFS/Filecoin storage bridge (nil if disabled)
	storageResolver    *dstorage.UniversalResolver // Multi-protocol content resolver (nil if disabled)
	notifyService      *dnotify.Service            // Push notifications (nil if disabled)
	web3Gateway        *api.Web3Gateway            // web3:// protocol gateway (nil if disabled)
	backfillService    *backfill.Service           // Background history backfill (nil if disabled)
	walletService      *wallet.Service             // AI agent wallet (nil if disabled)
	agentRegistry      *coord.AgentRegistry        // AI agent discovery & coordination (nil if disabled)

	// AI safety infrastructure
	dataGovernance     *governance.Committee           // Data governance (nil if disabled)
	trainingProver     *training.TrainingProver        // ZK training verification (nil if disabled)
	attestationService *attestation.AttestationService // Inference attestation (nil if disabled)
	inferenceExecutor  *inference.WazeroExecutor       // AI inference WASM executor (nil if disabled)

	mobilePacketService *mobileverify.PacketService       // mobile attestation packet distribution (nil if disabled)
	mobileRegistry      *mobileverify.Registry            // mobile BLS registry (nil if disabled)
	mobileCohort        *mobileverify.CohortCoordinator   // block-height cross-node cohort cert merge (nil if disabled)
	mobileCohortHook    *mobileverify.AsyncHeightHook     // runs the cohort's commit-height hook off the commit path (nil if disabled)
	mobileCohortRelay   *mobileverify.CohortRelay         // gossip wiring for the cohort merge protocol (nil if disabled)
	mobileCertStore     *mobileverify.CertStore           // attestation certificates (nil if disabled)
	mobileHTTPServer    *mobileverify.HTTPServer          // phone-facing HTTP surface (nil if disabled)
	mobileTorrentClient *dtorrent.Client                  // swarm seeding client for packets (nil if disabled)
	mobileRegService    *mobileverify.RegistrationService // registration gossip replication (nil if disabled)
	mobileCommitter     *mobileverify.EpochCommitter      // epoch accumulator committer (nil if disabled)
	mobileAlarms        *mobileverify.AlarmBuffer         // divergence alarm ring (nil if disabled)

	zkProverService *zkprover.Service    // ZK prover gRPC client (nil if disabled)
	zkVerifier      *zkverifier.Verifier // ZK proof verifier (nil if disabled)

	// Cross-chain bridge (ZK proof + Hyperlane multi-chain)
	bridgeRouter    *bridge.ZKRouter        // Multi-chain bridge router (nil if disabled)
	bridgePublisher *bridge.BridgePublisher // N42→ETH state root publisher (nil if disabled)
	bridgeCancel    context.CancelFunc      // Cancels bridge goroutines on shutdown

	keyDir     string // key store directory
	keyDirTemp bool   // If true, key directory will be removed by Stop

	tracingShutdown func(context.Context) error // flushes and stops the OTel tracer provider

	// Stateless validation mode (validates blocks via JMT witnesses, no full state DB)
	statelessMode      bool
	statelessValidator *stateless.Validator // nil unless statelessMode is enabled

	// OtterSync (BitTorrent-based chain sync via EraE segments)
	torrentsyncService *torrentsync.Service

	// Ingest server for stress testing
	ingestServer *ingest.Server

	// Development tools
	txGenerator *txgen.Generator // Transaction generator for testing
}

type configuredGenesis struct {
	genesis              *conf.Genesis
	chainConfig          *params.ChainConfig
	genesisHash          *types.Hash
	isPrivate            bool
	requiresExplicitInit bool
}

// resolveStoredChainConfig picks the chain config a started datadir runs:
// the compiled chainspec for a built-in chain, the stored copy otherwise.
// A stored config that declares an N42 profile is authoritative whatever
// --chain names: no built-in chain is a Profile-1 source (AM39), so a
// built-in name on such a datadir is refused instead of swapping in the
// compiled config, which would skip the Profile-1 start checks. The refusal
// does not depend on the datadir network manifest, which may be missing.
func resolveStoredChainConfig(chainName string, stored *params.ChainConfig, configured configuredGenesis) (*params.ChainConfig, error) {
	if stored == nil {
		return nil, nil
	}
	if stored.N42Profile != 0 && !configured.isPrivate {
		chainID := "<nil>"
		if stored.ChainID != nil {
			chainID = stored.ChainID.String()
		}
		return nil, fmt.Errorf("%w: datadir genesis declares n42Profile %d (chain id %s), requested built-in chain %q; a Profile-1 datadir runs only from its stored config, start it with --chain private",
			ErrDatadirNetworkMismatch, stored.N42Profile, chainID, chainName)
	}
	if configured.chainConfig != nil && !configured.isPrivate {
		return configured.chainConfig, nil
	}
	return stored, nil
}

type auxiliaryRuntimePlan struct {
	startMCPServer     bool
	startWeb3Gateway   bool
	startIngestServer  bool
	startAIRuntime     bool
	startDistributed   bool
	startBridgeRuntime bool
	startTxGenerator   bool
	disabledByProfile  []string
}

type rpcExposurePlan struct {
	registerBundlerAPI       bool
	registerSnapshotAPI      bool
	registerWitnessAPI       bool
	registerZKProofAPI       bool
	registerOtterscanAPI     bool
	registerHotStuffAdminAPI bool
}

type consensusRuntimePlan struct {
	bindAPOSBlockChain       bool
	startHotStuffService     bool
	registerHotStuffAdminAPI bool
}

type consensusSignerMode string

const (
	consensusSignerModeNone        consensusSignerMode = "none"
	consensusSignerModeWallet      consensusSignerMode = "wallet"
	consensusSignerModeHotStuffBLS consensusSignerMode = "hotstuff-bls"
)

type consensusSignerPlan struct {
	mode consensusSignerMode
}

func (g configuredGenesis) canonicalHash() (types.Hash, bool) {
	if g.genesisHash == nil {
		return types.Hash{}, false
	}
	return *g.genesisHash, true
}

func resolveHotStuffEngine(engine consensus.Engine) (*hotstuff.HotStuff, bool) {
	hs, ok := engine.(*hotstuff.HotStuff)
	return hs, ok
}

func resolveBridgeValidatorSet(engine consensus.Engine) *hotstuff.ValidatorSet {
	hs, ok := resolveHotStuffEngine(engine)
	if !ok {
		return nil
	}
	if hs.Engine() == nil {
		// A node without a validator key runs no consensus engine; on
		// profile 1 the set is fixed by the chain config.
		return hs.Profile1ValidatorSet()
	}
	return hs.Engine().CurrentValidatorSet()
}

// buildCohortAuth returns the reporter-authentication hooks for the cohort
// relay: a signer using this node's validator BLS key and a verifier that
// accepts an announcement only if its reporter is a current validator and the
// signature verifies against that validator's registered public key. On a
// non-HotStuff engine it returns nil,nil,nil — the relay runs unauthenticated,
// which is correct only for single-node / legacy chains that do not gossip
// cohort announcements. On a HotStuff engine (a real gossiping fleet) a missing
// etherbase or BLS key returns a non-nil error instead of silently disabling
// authentication: running a cohort participant with verify==nil is fail-OPEN
// and re-opens the reporter-spoofing/censorship vector Layer 1 closes, so the
// caller fails closed (fatal on a mining node). A non-mining node without a
// key whose validator set is known without a consensus engine (profile 1)
// gets a nil signer and a working verifier: verify-only. The validator set is
// read fresh on every verification so epoch rotations are honoured.
// cohortPublisher is the gossip layer the cohort relay uses: none when the
// cohort topics are not gossip topics (Profile 1, G2/AM34), so the relay
// neither subscribes to nor publishes on them.
func cohortPublisher(pub p2p.P2P) mobileverify.PacketPublisher {
	if pub == nil || !p2p.IsGossipTopic(p2p.MobileCohortIndexTopicFormat) {
		return nil
	}
	return pub
}

func (n *Node) buildCohortAuth() (mobileverify.CohortSigner, mobileverify.CohortVerifier, error) {
	if _, ok := resolveHotStuffEngine(n.engine); !ok {
		return nil, nil, nil
	}
	var signer mobileverify.CohortSigner
	etherbase, err := n.Etherbase()
	if err != nil {
		err = fmt.Errorf("cohort auth: etherbase unavailable: %w", err)
	} else if blsKey, kerr := hotstuff.LoadBLSKeyFromDir(n.keyDir, etherbase); kerr != nil {
		err = fmt.Errorf("cohort auth: BLS key unavailable for %s: %w", etherbase, kerr)
	} else {
		signer = func(msg []byte) []byte { return blsKey.Sign(msg).Marshal() }
	}
	if err != nil {
		if n.config.NodeCfg.Miner || resolveBridgeValidatorSet(n.engine) == nil {
			return nil, nil, err
		}
		// A node that does not mine has no validator key to sign with, but
		// verifying needs none: with the validator set known (profile 1) it
		// still authenticates every reporter instead of running fail-open.
		log.Info("mobileverify: cohort reporter authentication verify-only (no local validator key)", "reason", err)
	}
	verifier := func(reporter types.Address, msg, sig []byte) bool {
		vs := resolveBridgeValidatorSet(n.engine)
		if vs == nil {
			return false
		}
		idx := vs.FindByAddress(reporter)
		if idx < 0 {
			return false // reporter is not a current validator
		}
		pk, perr := vs.GetPublicKey(hotstuff.ValidatorIndex(idx))
		if perr != nil {
			return false
		}
		return hotstuff.VerifyBLSSignature(sig, pk, msg)
	}
	return signer, verifier, nil
}

func hasRegisteredNamespace(apis []jsonrpc.API, namespace string) bool {
	for _, api := range apis {
		if api.Namespace == namespace {
			return true
		}
	}
	return false
}

func appendModuleIfMissing(modules []string, module string) []string {
	for _, existing := range modules {
		if existing == module {
			return modules
		}
	}
	return append(modules, module)
}

func resolveHTTPModules(httpAPI string, apis []jsonrpc.API, consensusPlan consensusRuntimePlan) []string {
	modules := utils.SplitAndTrim(httpAPI)
	if consensusPlan.registerHotStuffAdminAPI && hasRegisteredNamespace(apis, "hotstuff") {
		modules = appendModuleIfMissing(modules, "hotstuff")
	}
	return modules
}

func authorizeWalletConsensusEngine(
	engine consensus.Engine,
	signer types.Address,
	signFn func(accounts.Account, string, []byte) ([]byte, error),
) bool {
	if poa, ok := engine.(*apoa.Apoa); ok {
		poa.Authorize(signer, signFn)
		return true
	}
	if pos, ok := engine.(*apos.APos); ok {
		pos.Authorize(signer, signFn)
		return true
	}
	return false
}

func resolveAuxiliaryRuntimePlan(cfg *conf.Config, profile params.ProfileDescriptor) auxiliaryRuntimePlan {
	var plan auxiliaryRuntimePlan
	if cfg == nil {
		return plan
	}

	addRuntime := func(name string, configured, supported bool) bool {
		if configured && !supported {
			plan.disabledByProfile = append(plan.disabledByProfile, name)
		}
		return configured && supported
	}

	aiConfigured := cfg.AICfg.Wallet.Enabled ||
		cfg.AICfg.Coord.Enabled ||
		cfg.AICfg.Governance.Enabled ||
		cfg.AICfg.Training.Enabled ||
		cfg.AICfg.Attestation.Enabled ||
		cfg.AICfg.Inference.Enabled
	distributedConfigured := cfg.AICfg.DDN.Enabled || cfg.CoprocessorCfg.Enabled ||
		cfg.MessagingCfg.Enabled ||
		cfg.StorageCfg.Enabled ||
		cfg.NotifyCfg.Enabled

	plan.startMCPServer = addRuntime("mcp", cfg.MCPCfg.Enabled, profile.SupportsMCPRuntime())
	plan.startWeb3Gateway = addRuntime("web3_gateway", cfg.Web3GatewayCfg.Enabled, profile.SupportsWeb3GatewayRuntime())
	plan.startIngestServer = addRuntime("ingest", cfg.IngestCfg.Enabled, profile.SupportsDeveloperRuntime())
	plan.startAIRuntime = addRuntime("ai", aiConfigured, profile.SupportsAIRuntime())
	plan.startDistributed = addRuntime("distributed", distributedConfigured, profile.SupportsDistributedRuntime())
	plan.startBridgeRuntime = addRuntime("bridge", cfg.BridgeCfg.Enabled, profile.SupportsBridgeRuntime())
	plan.startTxGenerator = addRuntime("tx_generator", cfg.DevCfg.TxGenEnabled, profile.SupportsDeveloperRuntime())
	return plan
}

func (p auxiliaryRuntimePlan) logProfileDisabled(profile params.ProfileDescriptor) {
	for _, runtime := range p.disabledByProfile {
		log.Warn("Auxiliary runtime disabled for execution profile", "runtime", runtime, "profile", profile.String())
	}
}

func resolveRPCExposurePlan(cfg *conf.Config, profile params.ProfileDescriptor, bundlerEnabled, hotstuffEnabled bool) rpcExposurePlan {
	plan := rpcExposurePlan{
		registerBundlerAPI:       bundlerEnabled,
		registerWitnessAPI:       true,
		registerZKProofAPI:       profile.SupportsZKProofAPI(),
		registerOtterscanAPI:     true,
		registerHotStuffAdminAPI: hotstuffEnabled,
	}
	if cfg != nil {
		plan.registerSnapshotAPI = cfg.SnapshotCfg.Enable
	}
	return plan
}

func resolveConsensusRuntimePlan(engine consensus.Engine) consensusRuntimePlan {
	var plan consensusRuntimePlan
	switch e := engine.(type) {
	case *apos.APos:
		plan.bindAPOSBlockChain = true
	case *hotstuff.HotStuff:
		plan.registerHotStuffAdminAPI = true
		plan.startHotStuffService = e.Engine() != nil
	}
	return plan
}

func resolveConsensusSignerPlan(engine consensus.Engine) consensusSignerPlan {
	switch engine.(type) {
	case *apoa.Apoa, *apos.APos:
		return consensusSignerPlan{mode: consensusSignerModeWallet}
	case *hotstuff.HotStuff:
		return consensusSignerPlan{mode: consensusSignerModeHotStuffBLS}
	default:
		return consensusSignerPlan{mode: consensusSignerModeNone}
	}
}

func resolveDepositContract(ctx context.Context, bc common.IBlockChain, db kv.RwDB, chainCfg *params.ChainConfig) (*deposit.Deposit, error) {
	if chainCfg == nil || chainCfg.Apos == nil {
		return nil, nil
	}

	depositContracts := make(map[types.Address]deposit.DepositContract)
	entries := []struct {
		addr     string
		name     string
		contract deposit.DepositContract
	}{
		{chainCfg.Apos.DepositContract, "DepositContract", new(token.Contract)},
		{chainCfg.Apos.DepositNFTContract, "DepositNFTContract", new(nftstake.Contract)},
		{chainCfg.Apos.DepositFUJIContract, "DepositFUJIContract", new(testnet.Contract)},
	}
	for _, e := range entries {
		if e.addr == "" {
			continue
		}
		var addr types.Address
		if !addr.DecodeString(e.addr) {
			return nil, fmt.Errorf("cannot decode %s address: %s", e.name, e.addr)
		}
		depositContracts[addr] = e.contract
	}
	return deposit.NewDeposit(ctx, bc, db, depositContracts), nil
}

const (
	initializingState = iota
	runningState
	closedState
)

func NewNode(cliCtx *cli.Context, cfg *conf.Config) (*Node, error) {
	ctx, cancel := context.WithCancel(cliCtx.Context)
	success := false

	// Track resources that need cleanup on failure.
	var chainKv kv.RwDB
	// Attached to the Node once it exists, so shutdown can stop its sealer.
	var nodeTxIndexer *txindexer.Indexer
	// Closed when the startup TxLookup repair ends; shutdown waits on it.
	var nodeTxLookupRepairDone <-chan struct{}
	// Read-only sealed-history store, attached for shutdown cleanup.
	var nodeEraStore *ancientera.Store
	var dirLockNode Node // tracks dirLock for cleanup

	defer func() {
		if !success {
			cancel()
			if dirLockNode.dirLock != nil {
				dirLockNode.dirLock.Unlock()
			}
			if chainKv != nil {
				chainKv.Close()
			}
		}
	}()

	var (
		genesisBlock    block.IBlock
		node            Node
		engine          consensus.Engine
		depositContract *deposit.Deposit
		genesisHash     types.Hash
		genesisConfig   *conf.Genesis
		chainConfig     *params.ChainConfig
		profile         params.ProfileDescriptor
		err             error
	)

	profile, err = params.ResolveExecutionProfile(cfg.NodeCfg.Profile)
	if err != nil {
		return nil, err
	}
	cfg.NodeCfg.Profile = profile.String()

	configuredGenesis, err := resolveConfiguredGenesis(cfg, profile)
	if err != nil {
		return nil, err
	}
	if err := params.RefuseBuiltInProfile1(cfg.NodeCfg.Chain, configuredGenesis.chainConfig); err != nil {
		return nil, err
	}

	// Apply storage tier configuration before opening any databases.
	if cfg.StorageTierCfg.Enabled {
		dirs := datadir.New(cfg.NodeCfg.DataDir)
		if err := applyStorageTier(&cfg.StorageTierCfg, &dirs); err != nil {
			return nil, fmt.Errorf("storage tier: %w", err)
		}
	}

	chainKv, err = OpenDatabase(ctx, cfg, nil, kv.ChainDB.String())
	if err != nil {
		return nil, err
	}
	frameKv, err := openFrameStoreDB(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if frameKv != nil {
		rawdb.SetFrameStore(frameKv)
		if frameLogEnabled() {
			// N42_FRAME_LOG=1: frame data goes to an append-only log in
			// <datadir>/framelog; the frame store keeps its index.
			keep := 0
			if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("N42_FRAME_LOG_KEEP_SEGMENTS"))); err == nil && n > 0 {
				keep = n
				log.Warn("!!! FRAME LOG RETENTION ON (BENCH ONLY) !!! N42_FRAME_LOG_KEEP_SEGMENTS: older segments are "+
					"deleted; this node cannot serve or re-read older blocks", "keepSegments", n)
			}
			dir := filepath.Join(cfg.NodeCfg.DataDir, "framelog")
			if _, err := rawdb.OpenFrameLog(dir, keep); err != nil {
				rawdb.SetFrameStore(nil)
				frameKv.Close()
				return nil, fmt.Errorf("opening the frame log: %w", err)
			}
			log.Info("Frame log open (N42_FRAME_LOG)", "path", dir)
		}
		defer func() {
			if !success {
				rawdb.CloseFrameLog()
				rawdb.SetFrameStore(nil)
				frameKv.Close()
			}
		}()
	}

	if err := chainKv.View(ctx, func(tx kv.Tx) error {
		// Chains converted with --virtual-td carry a DatabaseInfo marker instead
		// of per-block all-zero TD rows; ReadTd then synthesizes TD 0 for known
		// headers (and keeps nil => ErrUnknownAncestor for unknown ones).
		rawdb.SetupVirtualTdFromDB(tx)
		genesisHash, err = rawdb.ReadCanonicalHash(tx, 0)
		if genesisHash == (types.Hash{}) && err != nil {
			return internal.ErrGenesisNoConfig
		}
		if genesisHash == (types.Hash{}) {
			// No genesis stored yet; caller will write it below.
			return nil
		}

		chainConfig, err = rawdb.ReadChainConfig(tx, genesisHash)
		if err != nil {
			return err
		}

		if genesisBlock, err = rawdb.ReadBlockByHash(tx, genesisHash); genesisBlock == nil {
			return fmt.Errorf("genesisBlock is missing err:%w", err)
		}

		return nil
	}); err != nil {
		return nil, err
	}

	// Built-in chains: the COMPILED chainspec is authoritative (erigon model) —
	// parameter and fork-schedule upgrades ship with the binary, and every node
	// of the network runs the same build. The stored copy remains authoritative
	// only for private/unknown chains (it is the sole record of their config).
	// Preferring the stored copy for built-ins silently froze every chainspec
	// change made after a datadir was seeded — observed live: a hotstuff
	// parameter added to the spec parsed correctly but never took effect,
	// because the copy written at seeding time kept winning on every start.
	if chainConfig, err = resolveStoredChainConfig(cfg.NodeCfg.Chain, chainConfig, configuredGenesis); err != nil {
		return nil, err
	}

	// Acquire the instance directory lock.
	if err := node.openDataDir(cfg); err != nil {
		return nil, err
	}
	dirLockNode.dirLock = node.dirLock // track for cleanup on error

	if genesisHash == (types.Hash{}) {
		if err := ValidateDataDirNetworkBinding(cfg, configuredGenesis.chainConfig, configuredGenesis.genesisHash); err != nil {
			return nil, err
		}
		if configuredGenesis.requiresExplicitInit {
			return nil, explicitInitRequiredError(cfg.NodeCfg.Chain, cfg.NodeCfg.DataDir)
		}

		genesisConfig = configuredGenesis.genesis
		chainConfig = configuredGenesis.chainConfig
		if !configuredGenesis.isPrivate {
			genesisHash = *configuredGenesis.genesisHash
		}
		if err := chainKv.Update(ctx, func(tx kv.RwTx) error {
			var writeErr error
			genesisBlock, writeErr = WriteGenesisBlock(tx, genesisConfig)
			if writeErr != nil {
				return writeErr
			}
			if configuredGenesis.isPrivate {
				genesisHash = genesisBlock.Hash()
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if err := PersistDataDirNetworkBinding(cfg, chainConfig, genesisHash); err != nil {
			return nil, err
		}
		if profile.IsEthereumEL() && genesisConfig != nil {
			ethGenesisHash, hashErr := internal.EthereumCompatibleGenesisHash(genesisConfig)
			if hashErr != nil {
				return nil, hashErr
			}
			if err := PersistEthereumGenesisHash(cfg.NodeCfg.DataDir, ethGenesisHash); err != nil {
				return nil, err
			}
		}
	} else {
		if err := ensureDataDirNetworkBinding(cfg, chainConfig, genesisHash); err != nil {
			return nil, err
		}
	}

	// Enforce StateScheme immutability: once written to the DB, it cannot change.
	if chainConfig != nil && chainConfig.StateScheme != "" {
		wantScheme := configuredGenesis.chainConfig.StateScheme
		if wantScheme == "" {
			wantScheme = "legacy-keccak"
		}
		if chainConfig.StateScheme != wantScheme {
			return nil, fmt.Errorf("state scheme mismatch: db has %q, config wants %q — "+
				"changing the state commitment algorithm after genesis is not allowed",
				chainConfig.StateScheme, wantScheme)
		}
	}

	// Enforce StateScheme immutability: once written to the DB, it cannot change.
	if chainConfig != nil && chainConfig.StateScheme != "" {
		wantScheme := configuredGenesis.chainConfig.StateScheme
		if wantScheme == "" {
			wantScheme = "legacy-keccak"
		}
		if chainConfig.StateScheme != wantScheme {
			return nil, fmt.Errorf("state scheme mismatch: db has %q, config wants %q — "+
				"changing the state commitment algorithm after genesis is not allowed",
				chainConfig.StateScheme, wantScheme)
		}
	}

	// Update ChainConfig on every startup for non-private chains.
	if !configuredGenesis.isPrivate {
		if err := chainKv.Update(ctx, func(tx kv.RwTx) error {
			genesisHash = *configuredGenesis.genesisHash
			genesisConfig = configuredGenesis.genesis
			if genesisConfig != nil {
				return WriteChainConfig(tx, genesisHash, genesisConfig)
			}
			if err := rawdb.WriteChainConfig(tx, genesisHash, configuredGenesis.chainConfig); err != nil {
				log.Error("failed to write chain config", "err", err)
				return err
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	cfg.ChainCfg = chainConfig

	// A chain that names an N42 profile is re-checked against it on every
	// start, from the stored config (standard P4: fail closed).
	if chainConfig != nil && chainConfig.N42Profile != 0 {
		if err := chainConfig.ValidateProfile1(); err != nil {
			return nil, fmt.Errorf("profile-1 chain config refused: %w", err)
		}
		if err := checkProfile1GenesisDigest(chainConfig, genesisBlock); err != nil {
			return nil, fmt.Errorf("profile-1 genesis refused: %w", err)
		}
		if err := enforceProfile1Startup(cliCtx, cfg, chainConfig, os.Environ()); err != nil {
			return nil, err
		}
		applyProfile1Limits(chainConfig)
	}
	// Fault-injection hooks exist only in a -tags testhooks build and never
	// on chain 1144; a release Profile-1 start refuses an injector (AM41).
	if err := checkTestHooksStartup(chainConfig, os.Environ()); err != nil {
		return nil, err
	}

	// Use the hardcoded genesis hash for P2P fork digest when a known chain is
	// configured. The actual genesis block hash may differ due to Header struct
	// evolution (e.g., added blob gas fields), but the chain data is identical.
	// This ensures fork digest compatibility with peers running older versions.
	p2pGenesisHash := genesisBlock.Hash()
	if canonicalHash, ok := configuredGenesis.canonicalHash(); ok {
		p2pGenesisHash = canonicalHash
	}
	// An explicit operator override wins over both the computed and the hardcoded
	// hash. Required to sync a deployed network whose on-wire genesis differs from
	// this binary's constant (see --p2p.genesis-override).
	if ov := strings.TrimSpace(cfg.P2PCfg.GenesisHashOverride); ov != "" {
		overrideHash := types.HexToHash(ov)
		log.Warn("Overriding P2P genesis hash for fork digest",
			"override", overrideHash.Hex(),
			"configured", p2pGenesisHash.Hex())
		p2pGenesisHash = overrideHash
	}
	p2p, err := p2p.NewService(ctx, p2pGenesisHash, cfg.P2PCfg, cfg.NodeCfg)
	if err != nil {
		return nil, err
	}

	engine, err = resolveConsensusEngine(cfg, profile, chainKv)
	if err != nil {
		return nil, err
	}

	bc, err := internal.NewBlockChain(ctx, genesisBlock, engine, chainKv, p2p, cfg.ChainCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create blockchain: %w", err)
	}

	// Initialize cross-block EVM code analysis cache (AIP-107 equivalent).
	// Caches codeBitmap() results across blocks, avoiding O(n) re-analysis
	// for contracts already seen. ~2x EVM execution speedup.
	vm2.GlobalCodeAnalysisCache = vm2.NewCodeAnalysisCache(8192)

	// Enable parallel EVM execution, state prefetching, and ancient DB if configured.
	if realBC, ok := bc.(*internal.BlockChain); ok {
		if cfg.NodeCfg.SyncDeferHistory {
			realBC.SetCatchUpDeferHistory(true)
			log.Info("deferred catch-up history enabled (--sync.defer-history): anchor-enforced range catch-up " +
				"stages changesets and backfills history after the head; historical state is refused until then")
		}
		if cfg.NodeCfg.ParallelEVM {
			// EXPERIMENTAL. Off by default; only reachable via the config key,
			// cmd/n42 exposes no CLI flag for it.
			//
			// This warning used to assert that internal/parallel does NOT
			// consult the SELFDESTRUCT/CREATE2 storage-wipe set, so an
			// intra-block read of a slot on an account destroyed earlier in the
			// same block returned a stale pre-destruct value. That defect was
			// fixed and the warning was not updated. The wipe shadow-read is
			// present on all three sides: ParallelStateWriter.CreateContract
			// records a FieldStorageWipe marker (IntraBlockState calls it on
			// every SELFDESTRUCT, recreate-after-destruct and fresh CREATE),
			// ParallelStateReader.ReadAccountStorage shadows stale pre-wipe
			// slots with the version comparison, parallel_processor.go applies
			// the wipes on merge, and internal/parallel/wipe_shadow_test.go
			// pins the ordering cases. docs/ethel/erigon-borrow-audit.md
			// records the same conclusion.
			//
			// That defect being closed was never an assessment of the rest of
			// the path, and on 2026-09-02 the rest of the path was measured:
			// an A-B-A on the 7-node bench fleet (sequential / Block-STM /
			// sequential, one binary, the flag the only variable) HALTED THE
			// CHAIN on the middle leg. Six of seven nodes rejected the same two
			// blocks and the measurement window produced zero blocks, while
			// both sequential legs ran clean at ~36,500 TPS with zero bad
			// blocks and agreed with each other to 0.5% on execution cost.
			//
			// The failure is not a state root mismatch and not a storage-wipe
			// case:
			//
			//   could not apply tx 0 from block 13618674: insufficient funds
			//   for gas * price + value: address 0x8AD4..a6Db have 0 want
			//   210000000000001
			//
			// ELEVEN OF THE TWELVE rejections were on tx 0 -- the block's FIRST
			// transaction -- so no earlier transaction of the same block could
			// have credited the sender, and the balance must come from the
			// parent state. The cause is one level lower: ProcessParallel hands
			// every Block-STM worker the SAME state reader, noting only that it
			// "must be safe for concurrent reads". It is not. That reader is a
			// PlainStateReader over an MdbxTx, and MdbxTx.GetOne takes a
			// per-bucket cached cursor out of an unsynchronised map and calls
			// SeekExact on it, so every worker shares one MDBX cursor. The race
			// detector confirms it -- see TestGetOneIsNotConcurrencySafe in
			// lib/kv/mdbx, and docs/QS_TPS_BENCHMARK.md for the round.
			//
			// So this is not "unaudited", it is "known to diverge under load",
			// and the fix is not in internal/parallel: a parallel executor
			// needs a reader per worker, or reads serialised.
			log.Warn("ParallelEVM ENABLED: each Block-STM worker now owns its read transaction and reads the live QMDB tree under its lock (the 2026-09-02 halt was a shared MDBX cursor, 3709ca6a); UNMEASURED under load until a round says otherwise -- do not enable on a chain whose blocks matter",
				"workers", internal.ParallelWorkers())
			realBC.SetParallelEVM(true)
		}
		if cfg.NodeCfg.Prefetch {
			// Same defect as ParallelEVM above, in a feature that is not marked
			// experimental: StatePrefetcher.Prefetch runs NumCPU/2 goroutines
			// against the SAME state reader the executor is using, and that
			// reader is a PlainStateReader over one kv.Tx whose GetOne shares a
			// cached MDBX cursor. See internal/prefetcher.go for the analysis
			// and lib/kv/mdbx TestGetOneIsNotConcurrencySafe for the proof.
			//
			// Refuse outright when there is no shared cache to warm. Prefetch's
			// whole benefit path is that its reads populate the ShardedCache
			// the executor then reads through, and evmRecord wraps the reader
			// in a CachedStateReader only when layered.ExtractCache returns
			// non-nil -- which happens solely for a *layered.LayeredDB.
			// LayeredDBCfg.Enable defaults false, so on a normal datadir the
			// workers race the executor's cursor to fill a cache that does not
			// exist. A warning is the wrong response to a flag that can only
			// cost and never pay: fail fast, the way the mobileverify guard
			// does, and say which config key would make it coherent.
			if err := checkPrefetchHasCache(layered.ExtractCache(chainKv)); err != nil {
				return nil, err
			}
			log.Warn("Prefetch ENABLED — its I/O workers share one state reader with the executor, which races on a single MDBX cursor (see internal/prefetcher.go). Not safe on a chain whose blocks matter")
			realBC.SetPrefetch(true)
			// Enable predictive slot prefetching alongside standard prefetching.
			realBC.SetPrefetchPredictor(internal.NewPrefetchPredictor(64))
		}
		// Transaction-lookup index for the newest blocks. Attached only if it
		// actually comes up: a chain with no indexer keeps writing the MDBX
		// table, whereas a chain that stopped writing it and has no working
		// indexer would leave its transactions findable nowhere.
		ix := txindexer.New(ctx, realBC, chainKv, filepath.Join(cfg.NodeCfg.DataDir, "txindex"))
		if ix.Start() {
			realBC.SetTxIndexer(ix)
			nodeTxIndexer = ix
		}
		// After the tail tier is up: blocks it answers for are left alone.
		if cur := realBC.CurrentBlock(); cur != nil {
			nodeTxLookupRepairDone = startTxLookupRepair(ctx, chainKv, cur.Number64().Uint64(), cfg.NodeCfg.TxLookupRepairOff)
		}
		// Era store (sealed ancient history, read-only). Auto-detected at
		// <datadir>/ancient-era; produced offline by the seal pipeline —
		// the node never writes it. Sealed ranges are served through the
		// rawdb fallback; damaged optional files degrade to pruned.
		if eraDir := ancientera.DefaultDir(cfg.NodeCfg.DataDir); ancientera.Exists(eraDir) {
			eraStore, health, err := ancientera.OpenStore(eraDir)
			if err != nil {
				return nil, fmt.Errorf("open era store %s: %w", eraDir, err)
			}
			for _, d := range health.Degraded {
				log.Warn("era store: optional range degraded to pruned", "range", d)
			}
			for _, g := range health.ChainGaps {
				log.Error("era store: CRITICAL chain-class damage — restore this era from a peer", "range", g)
			}
			// Cross-check the manifest anchor written by the seal pipeline.
			if err := chainKv.View(ctx, func(tx kv.Tx) error {
				anchor, aerr := tx.GetOne(modules.DatabaseInfo, []byte("eraManifestBlake3"))
				if aerr != nil || len(anchor) != 32 {
					return nil // no anchor recorded — informational only
				}
				mh, merr := ancientera.ManifestHash(eraDir)
				if merr == nil && !bytes.Equal(anchor, mh[:]) {
					log.Warn("era store: manifest differs from the anchored hash (rebuilt or edited manifest)")
				}
				return nil
			}); err != nil {
				return nil, err
			}
			rawdb.SetAncientStore(eraStore)
			nodeEraStore = eraStore
			log.Info("era store attached", "dir", eraDir,
				"sealedEnd", health.SealedEnd, "sealed", health.Sealed,
				"pruned", health.Pruned, "degraded", len(health.Degraded))
		}
		if cfg.NodeCfg.AncientDB {
			ancientBase := cfg.NodeCfg.DataDir
			if cfg.StorageTierCfg.Enabled && cfg.StorageTierCfg.ColdPath != "" {
				ancientBase = cfg.StorageTierCfg.ColdPath
			}
			ancientPath := filepath.Join(ancientBase, "ancient")
			threshold := cfg.NodeCfg.AncientFreezeThreshold
			f, err := freezer.New(ancientPath, threshold)
			if err != nil {
				log.Warn("Failed to open ancient DB, continuing without freezer", "err", err)
			} else {
				realBC.SetFreezer(f)
				// Start background freeze goroutine.
				f.StartFreeze(ctx, func() uint64 {
					cur := realBC.CurrentBlock()
					if cur == nil {
						return 0
					}
					return blockNumberOrZero(cur)
				}, func(start, count uint64) (*freezer.FreezeData, error) {
					var data *freezer.FreezeData
					err := chainKv.View(ctx, func(tx kv.Tx) error {
						var e error
						data, e = rawdb.CollectFreezeData(tx, start, count)
						return e
					})
					return data, err
				}, func(start, count uint64) error {
					return chainKv.Update(ctx, func(tx kv.RwTx) error {
						return rawdb.CleanupFrozenData(tx, start, count)
					})
				})
			}
		}
	}

	// Create and attach the Execution Extensions (ExEx) manager.
	exexMgr := exex.NewManager(0)
	exexMgr.Register(&extensions.LogExtension{})
	if realBC, ok := bc.(*internal.BlockChain); ok {
		realBC.SetExExManager(exexMgr)
	}

	// Initialize state commitment tree based on ChainConfig.StateScheme.
	// Falls back to NodeConfig.JMTCommitment for backward compatibility.
	stateScheme := state.DefaultScheme(chainConfig.StateScheme)
	if stateScheme == state.RootSchemeLegacyKeccak && cfg.NodeCfg.JMTCommitment {
		stateScheme = state.RootSchemeJMTBlake3 // backward compat
	}
	if cfg.NodeCfg.QMDBHistory && stateScheme != state.RootSchemeQMDB {
		return nil, fmt.Errorf("--state.qmdb-history requires a QMDB chain (state scheme is %s)", stateScheme)
	}

	if realBC, ok := bc.(*internal.BlockChain); ok {
		switch stateScheme {
		case state.RootSchemeJMTBlake3:
			// --- JMT initialization (existing production code) ---
			var jmtRoot jmt.Hash
			var jmtVersion uint64
			if rtx, err := chainKv.BeginRo(ctx); err == nil {
				jmtRoot, _ = jmtstore.ReadJMTRoot(rtx)
				jmtVersion, _ = jmtstore.ReadJMTVersion(rtx)
				rtx.Rollback()
			}
			pooledStore := jmtstore.NewPooledDBStore(ctx, chainKv, modules.JMTNode)
			var tree *jmt.Tree
			if jmtRoot == jmt.EmptyHash {
				tree = jmt.New(pooledStore)
			} else {
				tree = jmt.NewFromRoot(pooledStore, jmtRoot)
			}
			tree.SetVersion(jmtVersion)
			jmtCommit := commitment.NewJMTCommitment(tree)
			realBC.SetJMTCommitment(jmtCommit)
			realBC.SetJMTStoreRefresh(pooledStore.RefreshTx)

			// LtHash runs alongside JMT.
			ltDigest := e_initLtHash(ctx, chainKv)
			ltCommit := commitment.NewLtHashCommitment(ltDigest)
			realBC.SetLtHashCommitment(ltCommit)

			jmtRC := commitment.NewJMTRootComputer(jmtCommit)
			ltAwareRC := commitment.NewLtHashAwareRootComputer(jmtRC, ltCommit)
			realBC.SetRootComputer(ltAwareRC)

			if cfg.NodeCfg.Chain == "private" {
				realBC.EnableJMTForBlockProcessing()
			}
			log.Info("State commitment: JMT-Blake3",
				"root", fmt.Sprintf("%x", jmtRoot[:8]),
				"version", jmtVersion,
			)

		case state.RootSchemeBMTBlake3:
			// --- BMT initialization (content-addressed Binary Merkle Tree) ---
			var bmtRoot bmt.Hash
			if rtx, err := chainKv.BeginRo(ctx); err == nil {
				bmtRoot, _ = bmtstore.ReadBMTRoot(rtx)
				rtx.Rollback()
			}
			// BMT uses content-addressed storage — MDBXStore tx is set per-block in writeBlockWithState.
			bmtNodeStore := bmtstore.NewMDBXStore(nil, bmtstore.BMTNodeTable)
			_ = bmtNodeStore // store reference kept via commitment
			var tree *bmt.Tree
			if bmtRoot == bmt.EmptyHash {
				tree = bmt.New(bmt.NewMemStore()) // in-memory until tx available
			} else {
				tree = bmt.NewFromRoot(bmt.NewMemStore(), bmtRoot)
			}
			bmtCommit := commitment.NewBMTCommitment(tree)
			realBC.SetBMTCommitment(bmtCommit)
			bmtRC := commitment.NewBMTRootComputer(bmtCommit)
			realBC.SetRootComputer(bmtRC)

			log.Info("State commitment: BMT-Blake3",
				"root", fmt.Sprintf("%x", bmtRoot[:8]),
			)

		case state.RootSchemeVerkle:
			// --- Verkle initialization (experimental, IPA/Banderwagon) ---
			// Read persisted version for crash recovery logging.
			var verkleVersion uint64
			if rtx, err := chainKv.BeginRo(ctx); err == nil {
				verkleVersion, _ = verklestore.ReadVerkleVersion(rtx)
				rtx.Rollback()
			}
			// In-memory tree; per-block FlushTo writes to MDBX in writeBlockWithState.
			verkleRoot := gverkle.New()
			verkleStore := libverkle.NewMemStore()
			verkleCommit := commitment.NewVerkleCommitment(verkleRoot, verkleStore)
			realBC.SetVerkleCommitment(verkleCommit)
			verkleRC := commitment.NewVerkleRootComputer(verkleCommit)
			realBC.SetRootComputer(verkleRC)

			log.Info("State commitment: Verkle (IPA/Banderwagon, experimental)",
				"persisted_block", verkleVersion,
			)

		case state.RootSchemeEthereumMPT:
			// --- MPT initialization (standard Ethereum HexPatriciaHashed) ---
			mptRC := commitment.NewPersistentMPTRootComputer()
			var mptRoot types.Hash
			var mptBlock uint64
			if rtx, err := chainKv.BeginRo(ctx); err == nil {
				mptRoot, err = commitment.ReadMPTRoot(rtx)
				if err != nil {
					log.Warn("Failed to read MPT root", "err", err)
				}
				// Restore HPH trie state from checkpoint (Erigon SeekCommitment pattern).
				if blockNum, trieState, err := commitment.ReadMPTTrieState(rtx); err == nil && len(trieState) > 0 {
					if err := mptRC.RestoreTrieState(trieState); err != nil {
						log.Warn("Failed to restore MPT trie state, will rebuild", "block", blockNum, "err", err)
					} else {
						mptBlock = blockNum
					}
				}
				rtx.Rollback()
			}
			realBC.SetMPTRootComputer(mptRC)
			realBC.SetRootComputer(mptRC)
			log.Info("State commitment: Ethereum-MPT (HexPatriciaHashed)",
				"root", fmt.Sprintf("%x", mptRoot[:8]),
				"checkpoint", mptBlock,
			)

		case state.RootSchemeQMDB:
			// QMDB live block production: reload the twig forest from the
			// persisted positional log (history-dependent root, so we replay the
			// exact slot layout, not a key-set rebuild), then drive it as the
			// block-processing root computer — writeBlockWithState flushes the
			// entry log per block. The in-RAM key->slot index is used because the
			// per-block evmRecord tx is read-only (cannot back the index with
			// MDBX on the live path). Also serve QMDB-native eth_getProof.
			// Wire the cold/leaf getters BEFORE LoadFrom: the rebuild faults
			// frozen leaves and cold entries through them. A failed reload can
			// leave a partially populated twig slice, so it is not an empty-tree
			// fallback: using it can panic in Root(), and an actually empty tree
			// would not reproduce this history-dependent root. Fail closed and
			// require repair/reseed instead -- after retrying on a fresh
			// computer and read view: rounds 35g-35j lost a node at every
			// fleet start to "twig metadata inconsistent" part way through the
			// scan, and the same store loaded whole on the next start ten
			// minutes later, so the first failure is a transient read, not
			// the disk.
			var qmdbRC *commitment.QMDBRootComputer
			var loadErr error
			// Round 35z2 (2026-09-08): all three attempts failed on three
			// different twigs (172644, 179292, 185698 of 219511) and the fourth
			// start, ten minutes later, loaded whole -- six attempts with a
			// longer pause ride out a longer burst of whatever the transient is.
			for attempt := 1; attempt <= 6; attempt++ {
				qmdbRC = commitment.NewQMDBRootComputer()
				rtx, err := chainKv.BeginRo(ctx)
				if err != nil {
					return nil, fmt.Errorf("open QMDB forest reload view: %w", err)
				}
				qmdbRC.SetCold(rtx)
				loadErr = qmdbRC.LoadFrom(rtx)
				rtx.Rollback()
				// rtx is dead from here; detach so nothing faults through it (the
				// first block's execution re-points at a live tx).
				qmdbRC.SetCold(nil)
				if loadErr == nil {
					break
				}
				log.Error("QMDB forest reload failed at startup", "attempt", attempt, "err", loadErr)
				time.Sleep(5 * time.Second)
			}
			if loadErr != nil {
				return nil, fmt.Errorf("reload QMDB forest: %w", loadErr)
			}
			qmdbRC.EnableUndoRecording()
			realBC.SetQMDBRootComputer(qmdbRC)
			realBC.SetCatchUpPipeline(cfg.NodeCfg.CatchUpPipeline)
			realBC.SetCatchUpPipelineBatch(cfg.NodeCfg.CatchUpPipelineBatch)
			realBC.SetCatchUpCoalesceCommit(cfg.NodeCfg.CatchUpCoalesceCommit)
			undoWindow := internal.SetQMDBUndoWindow(cfg.NodeCfg.QMDBUndoWindow)
			proofProvider := internal.NewQMDBStateProofProvider(realBC.Config())
			if cfg.NodeCfg.QMDBHistory {
				// Validated (or seeded) in BlockChain.Start, after the
				// startup repairs settle the applied head.
				realBC.EnableQMDBHistory(cfg.NodeCfg.QMDBHistoryReseed)
				proofProvider.EnableHistory()
				log.Info("QMDB full-history journal requested (--state.qmdb-history)", "undoWindow", undoWindow)
			} else if undoWindow != internal.DefaultQMDBUndoWindow {
				log.Info("QMDB undo window", "blocks", undoWindow)
			}
			realBC.SetStateProofProvider(proofProvider)
			log.Info("State commitment: QMDB (twig forest, live block production)",
				"root", fmt.Sprintf("%x", qmdbRC.Root()))
			if commitment.QMDBStateReadMode() == commitment.QMDBReadOn {
				// N42_STATE_READ_QMDB=1: EVERY head-state account read -- the
				// miner's build, the txpool, RPC, the history fallback -- goes
				// to the tree, not only block execution. Round 26's first
				// attempt switched execution alone and the miner built on a
				// table the previous leg had frozen: state-root mismatch on
				// the first block, seven nodes wedged.
				modules.SetLatestAccountSource(commitment.NewQMDBLatestAccountSource(qmdbRC, chainKv))
				log.Info("head-state account reads served from the QMDB tree (N42_STATE_READ_QMDB=1): miner, txpool and RPC included")
			}
			if commitment.QMDBOnlyAccountWrites() {
				// N42_STATE_WRITE_QMDB_ONLY=1: stop maintaining the plain
				// `Account` table. Only sound once reads no longer touch it.
				if !modules.LatestAccountSourceInstalled() {
					return nil, fmt.Errorf("N42_STATE_WRITE_QMDB_ONLY=1 requires N42_STATE_READ_QMDB=1: the plain Account table stops being written, so reads must not depend on it")
				}
				modules.SetPlainAccountWriteSkipped(true)
				// Record the head at the FIRST enablement so a repair can later
				// rebuild exactly the rows the table missed: every address in an
				// AccountChangeSet from this block on, re-read from the tree.
				var frozenAt uint64
				if err := chainKv.Update(ctx, func(tx kv.RwTx) error {
					if v, err := tx.GetOne(modules.QMDBMeta, commitment.QMDBAccountFrozenAtKey); err == nil && len(v) == 8 {
						frozenAt = binary.BigEndian.Uint64(v)
						return nil
					}
					frozenAt = bc.CurrentBlock().Number64().Uint64() + 1
					var buf [8]byte
					binary.BigEndian.PutUint64(buf[:], frozenAt)
					return tx.Put(modules.QMDBMeta, commitment.QMDBAccountFrozenAtKey, buf[:])
				}); err != nil {
					return nil, fmt.Errorf("record the Account table freeze: %w", err)
				}
				log.Warn("QMDB-only account persistence: the plain Account table is frozen; snap-sync serving and state dumps read a stale table (measurement lever, docs/QS_BLOCK_TIME_BUDGET.md round 26)",
					"frozenAt", frozenAt)
			}

		case state.RootSchemeLegacyKeccak:
			log.Info("State commitment: Legacy-Keccak (no tree)")

		default:
			return nil, fmt.Errorf("unsupported state scheme: %s", stateScheme)
		}
	}
	if commitment.QMDBOnlyAccountWrites() && !modules.PlainAccountWriteSkipped() {
		return nil, fmt.Errorf("N42_STATE_WRITE_QMDB_ONLY=1 needs a chain committing with QMDB (state scheme %s does not)", stateScheme)
	}

	// Initialize ZK proving if configured.
	var zkProverSvc *zkprover.Service
	var zkVerify *zkverifier.Verifier
	if cfg.NodeCfg.ZKProving || cfg.ZKProverCfg.Enabled {
		if realBC, ok := bc.(*internal.BlockChain); ok {
			realBC.SetZKProving(true, cfg.ZKProverCfg.RequireProof)
		}
		zkVerify = zkverifier.NewVerifier()
		if cfg.ZKProverCfg.RequireProof && !zkVerify.CryptographicReady() {
			return nil, fmt.Errorf("zkprover: require_proof cannot be enabled before cryptographic verification is ready")
		}
		if cfg.ZKProverCfg.Enabled && !cfg.ZKProverCfg.VerifyOnly {
			var err error
			zkProverSvc, err = zkprover.NewService(&cfg.ZKProverCfg)
			if err != nil {
				log.Warn("Failed to create ZK prover service", "err", err)
			} else {
				// Inject SP1 prover client.
				sp1Client := zkprover.NewSP1ProverClient(
					cfg.ZKProverCfg.ProverAddr,
					cfg.ZKProverCfg.GuestBinary,
					cfg.ZKProverCfg.SP1CLIPath,
				)
				zkProverSvc.SetProverClient(sp1Client)
				log.Info("ZK prover service configured",
					"addr", cfg.ZKProverCfg.ProverAddr,
					"guest", cfg.ZKProverCfg.GuestBinary,
					"simulate", cfg.ZKProverCfg.ProverAddr == "",
				)
			}
		}
	}

	// Initialize snapshot acceleration tree if configured.
	if cfg.SnapshotAccelCfg.Enable {
		if realBC, ok := bc.(*internal.BlockChain); ok {
			cache := layered.ExtractCache(chainKv)
			if cache != nil {
				cur := realBC.CurrentBlock()
				if cur == nil {
					return nil, fmt.Errorf("snapshot acceleration requires current block")
				}
				curBlockNumber := blockNumberOrZero(cur)
				tree := statesnapshot.NewTree(cache, curBlockNumber, cur.Hash(), cfg.SnapshotAccelCfg.MaxDiffLayers)

				// Enable persistence if configured.
				if cfg.SnapshotAccelCfg.Persist {
					tree.SetDB(chainKv)

					// Check if flat snapshot generation is complete.
					if tx, err := chainKv.BeginRo(ctx); err == nil {
						complete, _ := rawdb.IsSnapshotGenComplete(tx)
						tx.Rollback()
						if complete {
							tree.SetGenReady(true)
							log.Info("Snapshot flat tables ready for reads")
						} else {
							// Start background generation.
							gen := statesnapshot.NewGenerator(chainKv, cur.Hash(), curBlockNumber)
							go func() {
								gen.Run(ctx)
								// Only mark ready if generation actually completed
								// (not cancelled or failed mid-way).
								if ctx.Err() == nil {
									if rtx, err := chainKv.BeginRo(context.Background()); err == nil {
										complete, _ := rawdb.IsSnapshotGenComplete(rtx)
										rtx.Rollback()
										if complete {
											tree.SetGenReady(true)
										}
									}
								}
							}()
						}
					}

					// Load journal for crash recovery.
					if tx, err := chainKv.BeginRo(ctx); err == nil {
						if err := statesnapshot.LoadJournal(tx, tree); err != nil {
							log.Warn("Failed to load snapshot journal", "err", err)
						}
						tx.Rollback()
					}
				}

				realBC.SetSnapshotTree(tree)
			}
		}
	}

	depositContract, err = resolveDepositContract(ctx, bc, chainKv, cfg.ChainCfg)
	if err != nil {
		return nil, err
	}

	// The pool used to read a package-level default that nothing could reach,
	// so its capacity was fixed at roughly 6,000 transactions regardless of
	// configuration -- smaller than one block above a ~126M gas ceiling, and
	// therefore an invisible ceiling on throughput.
	poolCfg := cfg.TxPoolCfg
	if fixed := poolCfg.Sanitize(); len(fixed) > 0 {
		log.Warn("Transaction pool config had unusable values, defaults applied", "fields", fixed)
	}
	pool, err := txspool.NewTxsPoolWithConfig(ctx, bc, depositContract, txspool.FromConf(poolCfg))
	if err != nil {
		return nil, fmt.Errorf("failed to create transaction pool: %w", err)
	}
	log.Info("Transaction pool configured",
		"globalSlots", poolCfg.GlobalSlots, "globalQueue", poolCfg.GlobalQueue,
		"accountSlots", poolCfg.AccountSlots, "accountQueue", poolCfg.AccountQueue,
		"lifetime", poolCfg.Lifetime)

	// Block import reuses the pool's already-recovered senders instead of
	// re-deriving every signature (see SenderHintSource).
	if realBC, ok := bc.(*internal.BlockChain); ok {
		realBC.SetSenderHintSource(pool)
	}

	// HotStuff catches up through CommitQC targets and fetch-on-miss; the
	// round-robin downloader would chase unverified peer Status claims.
	_, hotStuffChain := resolveHotStuffEngine(engine)
	is := initialsync.NewService(ctx, &initialsync.Config{
		Chain:             bc,
		P2P:               p2p,
		ConsensusOwnsSync: hotStuffChain && !synclegacy.InitialSync.On(),
	})

	snapSyncSvc := snapsync.NewService(ctx, &snapsync.Config{
		P2P:      p2p,
		Chain:    bc,
		DB:       chainKv,
		SnapSync: &cfg.SnapSyncCfg,
	})

	checkpointSvc := checkpoint.NewService(&checkpoint.Config{
		Checkpoint: &cfg.CheckpointCfg,
		P2P:        p2p,
		Chain:      bc,
		DB:         chainKv,
	})

	// Peers older than the RLP block wire format send protobuf. Reconstructing
	// from protobuf drops any header field types_pb has no slot for, which
	// changes the block hash, so it is only allowed on chains that never carry
	// one. See sync.AllowLegacyProtoBlocks.
	n42sync.AllowLegacyProtoBlocks(chainConfig)
	// Flag a block cap raised above the 64 MiB network standard (Rust peers refuse it).
	encoder.WarnIfBlockCapNonStandard()

	syncOpts := []n42sync.Option{
		n42sync.WithP2P(p2p),
		n42sync.WithChainService(bc),
		n42sync.WithInitialSync(is),
	}
	// Keep the sync/status-handshake genesis hash consistent with the P2P fork
	// digest (p2pGenesisHash already folds in the chain constant and any
	// --p2p.genesis-override). Advertising two different hashes would cause peers
	// to reject us with a wrong-network goodbye.
	syncOpts = append(syncOpts, n42sync.WithOverrideGenesisHash(p2pGenesisHash))
	if cfg.P2PCfg.TxGossipEnabled && pool != nil {
		syncOpts = append(syncOpts, n42sync.WithTxPool(pool))
	}
	syncServer, err := n42sync.NewService(ctx, syncOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create sync service: %w", err)
	}

	miner := miner.NewMiner(ctx, cfg, bc, engine, pool, nil)

	// Wire ZK prover service to the miner so it can submit proof requests
	// after producing blocks.
	if zkProverSvc != nil {
		miner.SetZKProverService(zkProverSvc)
	}

	keyDir, isEphem, err := getKeyStoreDir(&cfg.NodeCfg)
	if err != nil {
		return nil, err
	}
	// Creates an empty AccountManager with no backends. Callers (e.g. cmd/n42)
	// are required to add the backends later on.
	accman := accounts.NewManager(&accounts.Config{InsecureUnlockAllowed: cfg.NodeCfg.InsecureUnlockAllowed})

	var engineStateAdapter *api.EngineStateAdapter
	if profile.IsEthereumEL() {
		var adapterFreezer *freezer.Freezer
		if realBC, ok := bc.(*internal.BlockChain); ok {
			if f, ok := realBC.Freezer().(*freezer.Freezer); ok {
				adapterFreezer = f
			}
		}
		engineStateAdapter = api.NewEngineStateAdapter(chainKv, adapterFreezer, cfg.ChainCfg, engine)

		// Wire CS warm tier if configured (--cs-warm-dir).
		// On error opening warm, log a warning and continue with
		// live-freezer-only — Reorg still works, just without the
		// disk-savings benefit. Failing the node startup over a
		// missing/corrupt warm tier would be over-strict; warm is
		// an optional optimization, the live freezer is canonical.
		if dir := cfg.NodeCfg.CSWarmDir; dir != "" {
			warm, err := cs.Open(dir)
			if err != nil {
				log.Warn("CS warm tier disabled: failed to open warm dir",
					"dir", dir, "err", err)
			} else {
				var src cs.Source = warm
				if adapterFreezer != nil {
					// Tiered: warm first (hot path), full freezer as fallback.
					src = cs.NewTieredSource(warm, cs.NewFreezerSource(adapterFreezer))
				}
				engineStateAdapter.WithCSSource(src)
				m := warm.Meta()
				log.Info("CS warm tier enabled",
					"dir", dir, "base_block", m.BaseBlock,
					"head_block", m.HeadBlock, "keep_blocks", m.KeepBlocks)
			}
		}
	}

	node = Node{
		cliCtx:          cliCtx,
		ctx:             ctx,
		cancel:          cancel,
		config:          cfg,
		profile:         profile,
		runtimePlan:     resolveAuxiliaryRuntimePlan(cfg, profile),
		miner:           miner,
		genesisBlock:    genesisBlock,
		blockChain:      bc,
		txIndexer:       nodeTxIndexer,
		txLookupRepair:  nodeTxLookupRepairDone,
		eraStore:        nodeEraStore,
		db:              chainKv,
		frameDB:         frameKv,
		shutDown:        make(chan struct{}),
		txspool:         pool,
		engine:          engine,
		depositContract: depositContract,

		exexManager:     exexMgr,
		zkProverService: zkProverSvc,
		zkVerifier:      zkVerify,
		inprocHandler:   jsonrpc.NewServer(),
		http:            newHTTPServer(),
		ws:              newHTTPServer(),
		wsAuth:          newHTTPServer(),
		httpAuth:        newHTTPServer(),
		ipc:             newIPCServer(&cfg.NodeCfg),
		etherbase:       types.HexToAddress(cfg.Miner.Etherbase),

		accman:             accman,
		keyDir:             keyDir,
		keyDirTemp:         isEphem,
		engineStateAdapter: engineStateAdapter,

		p2pGenesisHash: p2pGenesisHash,
		p2p:            p2p,
		sync:           syncServer,
		is:             is,
		checkpointSync: checkpointSvc,
		snapSync:       snapSyncSvc,
	}

	if err = setAccountManagerBackends(&node, &cfg.NodeCfg); err != nil {
		log.Errorf("Failed to set account manager backends: %v", err)
	}

	// Wire the live BLS committee-evidence pool on every HotStuff node, not
	// only on miners: an importing node must check each header's
	// ParentBeaconRoot link and record the per-block evidence exactly as a
	// validator does. No-op unless the pool is enabled (always on profile 1).
	if hs, ok := resolveHotStuffEngine(engine); ok {
		if err = node.wireCommitteePool(hs); err != nil {
			return nil, err
		}
	}

	gpoParams := cfg.GPO
	if gpoParams.Default == nil {
		gpoParams.Default = cfg.Miner.GasPrice
	}

	// Print beautiful startup banner
	actualGenesisHash := genesisBlock.Hash()
	expectedGenesisHash, hasExpectedGenesis := configuredGenesis.canonicalHash()

	// Get chain info from description
	chainName := cfg.NodeCfg.Chain
	if chainName == "" {
		chainName = "mainnet"
	}
	consensusName := cfg.ChainCfg.Consensus.DisplayName()

	// Print the pretty banner with system info
	currentBlockNumber := uint64(0)
	if currentBlock := bc.CurrentBlock(); currentBlock != nil {
		currentBlockNumber = blockNumberOrZero(currentBlock)
	}
	log.PrintBanner(
		params.VersionWithMeta,
		fmt.Sprintf("%s (ID: %s)", chainName, cfg.ChainCfg.ChainID.String()),
		consensusName,
		actualGenesisHash.String(),
		currentBlockNumber,
		fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
		runtime.Version(),
		runtime.NumCPU(),
		cfg.NodeCfg.DataDir,
	)

	// Check genesis hash mismatch
	if hasExpectedGenesis && actualGenesisHash != expectedGenesisHash {
		log.PrintErrorBox("Genesis Hash Mismatch", []string{
			fmt.Sprintf("Expected: %s", expectedGenesisHash.String()[:20]+"..."),
			fmt.Sprintf("Actual:   %s", actualGenesisHash.String()[:20]+"..."),
		})
	}

	// Initialize OpenTelemetry tracing if configured.
	tracingShutdown, err := tracing.Init(tracing.Config{
		Enable:     cfg.TracingCfg.Enable,
		Endpoint:   cfg.TracingCfg.Endpoint,
		SampleRate: cfg.TracingCfg.SampleRate,
	})
	if err != nil {
		log.Warn("Failed to initialize tracing, continuing without it", "err", err)
		tracingShutdown = func(context.Context) error { return nil }
	}
	node.tracingShutdown = tracingShutdown

	// Stateless validation mode: validate blocks via Merkle proof witnesses only.
	if cfg.NodeCfg.StatelessEnabled {
		node.statelessMode = true
		node.statelessValidator = stateless.NewValidator(cfg.ChainCfg)
		log.Info("Stateless validation mode enabled — blocks will be verified via JMT witnesses",
			"codeCacheSize", 4096)
	}

	node.api = api.NewAPI(bc, chainKv, engine, pool, node.AccountManager(), cfg.ChainCfg)
	node.api.SetRPCMaxGasPrice(cfg.NodeCfg.RPCMaxGasPrice)
	node.api.SetRPCMaxFilters(cfg.NodeCfg.RPCMaxFilters)
	node.api.SetGpo(api.NewOracle(bc, miner, cfg.ChainCfg, gpoParams))
	node.api.SetP2P(&p2pAdminAdapter{svc: p2p, node: &node})
	node.api.SetMiner(&minerAdminAdapter{m: miner})

	// Optional cold tx-hash → block index (txlookup RecSplit segments). Lets
	// eth_getTransactionByHash resolve historical txs that have aged out of the
	// MDBX TxLookup table. Opt-in via N42_TXINDEX_DIR (built by cmd/txindex-rebuild);
	// off by default so default nodes are unchanged.
	if dir := os.Getenv("N42_TXINDEX_DIR"); dir != "" {
		if svc, err := txlookup.NewService(dir); err != nil {
			log.Warn("txindex cold lookup: open failed", "dir", dir, "err", err)
		} else {
			node.api.SetTxIndexService(svc)
			log.Info("txindex cold tx-hash lookup enabled", "dir", dir, "segments", svc.SegmentCount())
		}
	}
	// Optional cold blockHash → number index (blockhashindex RecSplit segments).
	// Lets getBlockByHash & friends resolve historical block hashes that have aged
	// out of the MDBX HeaderNumber table. Opt-in via N42_BLOCKHASH_DIR (built by
	// cmd/blockhash-rebuild); off by default.
	if dir := os.Getenv("N42_BLOCKHASH_DIR"); dir != "" {
		if svc, err := blockhashindex.NewService(dir); err != nil {
			log.Warn("blockhash cold lookup: open failed", "dir", dir, "err", err)
		} else {
			node.api.SetBlockHashIndex(svc)
			log.Info("blockhash cold lookup enabled", "dir", dir, "segments", svc.SegmentCount())
		}
	}

	// Create ERC-4337 bundler service if enabled.
	if cfg.BundlerCfg.Enabled {
		bundleInterval := time.Duration(cfg.BundlerCfg.BundleIntervalSec) * time.Second
		if bundleInterval <= 0 {
			bundleInterval = 12 * time.Second // default
		}
		bundlerCfg := &bundler.Config{
			Enabled:        true,
			MaxPoolSize:    cfg.BundlerCfg.MaxPoolSize,
			MaxBundleSize:  cfg.BundlerCfg.MaxBundleSize,
			BundleInterval: bundleInterval,
		}
		chainID, err := bundlerChainID(cfg.ChainCfg)
		if err != nil {
			return nil, err
		}
		node.bundlerService = bundler.NewBundlerService(bundlerCfg, chainID)
	}

	// Create PeerDAS service if enabled.
	if cfg.PeerDASCfg.IsEnabled() {
		peerID := node.p2p.PeerID()
		nodeIDBytes := []byte(peerID)
		peerdasCfg := peerdas.Config{
			Enable:          true,
			CustodyCount:    cfg.PeerDASCfg.CustodyCount,
			SamplingEnabled: cfg.PeerDASCfg.SamplingEnabled,
			SampleCount:     cfg.PeerDASCfg.SampleCount,
		}
		node.peerdasService = peerdas.NewService(peerdasCfg, nodeIDBytes, node.db)
		node.peerdasService.SetBlockProvider(&peerdasBlockProvider{node: &node})
	}

	success = true
	chainKv = nil // prevent deferred cleanup from closing the DB now owned by node
	return &node, nil
}

func (n *Node) Profile() params.ProfileDescriptor {
	return n.profile
}

func resolveConfiguredGenesis(cfg *conf.Config, profile params.ProfileDescriptor) (configuredGenesis, error) {
	chainName := strings.TrimSpace(cfg.NodeCfg.Chain)
	if !profile.SupportsConfiguredChain(chainName) {
		return configuredGenesis{}, fmt.Errorf("execution profile %q does not support chain %q", profile.String(), chainName)
	}
	if chainName == "private" {
		genesis := devnetGenesisBlock(cfg)
		if profile.IsEthereumEL() {
			genesis = ethDevGenesisBlock(cfg)
		}
		return configuredGenesis{
			genesis:     genesis,
			chainConfig: genesis.Config,
			isPrivate:   true,
		}, nil
	}

	genesisHash := params.GenesisHashByChainName(chainName)
	if genesisHash == nil {
		return configuredGenesis{}, fmt.Errorf("unknown chain: %s", chainName)
	}
	chainConfig := params.ChainConfigByChainName(chainName)
	if chainConfig == nil {
		return configuredGenesis{}, fmt.Errorf("unknown chain config: %s", chainName)
	}
	genesis := internal.GenesisByChainName(chainName)

	return configuredGenesis{
		genesis:              genesis,
		chainConfig:          chainConfig,
		genesisHash:          genesisHash,
		requiresExplicitInit: genesis == nil,
	}, nil
}

func resolveConsensusEngine(cfg *conf.Config, profile params.ProfileDescriptor, chainKv kv.RwDB) (consensus.Engine, error) {
	if cfg == nil || cfg.ChainCfg == nil {
		return nil, errors.New("missing chain config")
	}
	if !profile.SupportsConsensus(cfg.ChainCfg.Consensus) {
		return nil, fmt.Errorf("execution profile %q does not support consensus %q", profile.String(), cfg.ChainCfg.Consensus)
	}
	if cfg.ChainCfg.Consensus == params.EtHashConsensus && isPublicEthereumChain(cfg.NodeCfg.Chain) {
		return nil, publicEthereumPresetUnavailableError(cfg.NodeCfg.Chain)
	}

	if engine, ok := resolveSharedConsensusEngine(cfg.ChainCfg, chainKv); ok {
		return engine, nil
	}
	return resolveN42ConsensusEngine(cfg, chainKv)
}

func isPublicEthereumChain(chain string) bool {
	switch strings.TrimSpace(chain) {
	case "eth-mainnet", "eth-sepolia", "eth-holesky":
		return true
	default:
		return false
	}
}

func explicitInitRequiredError(chain, dataDir string) error {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		dataDir = "<datadir>"
	}
	return fmt.Errorf(
		"chain %q requires explicit genesis initialization in a dedicated datadir; run `n42 init --profile eth --chain %s --data.dir %s <genesis.json>` first",
		chain,
		chain,
		dataDir,
	)
}

func publicEthereumPresetUnavailableError(chain string) error {
	return fmt.Errorf(
		"public Ethereum preset %q is bound to canonical MPT/genesis/forks, but live Ethereum consensus/sync is not wired in this binary yet; use `--profile eth --chain private` for Hive/EEST or a different datadir with preinitialized data",
		chain,
	)
}

func resolveSharedConsensusEngine(chainCfg *params.ChainConfig, chainKv kv.RwDB) (consensus.Engine, bool) {
	if chainCfg == nil {
		return nil, false
	}
	switch chainCfg.Consensus {
	case params.CliqueConsensus:
		return apoa.New(chainCfg.Clique, chainKv), true
	case params.Faker:
		return apos.NewFaker(), true
	default:
		return nil, false
	}
}

func resolveN42ConsensusEngine(cfg *conf.Config, chainKv kv.RwDB) (consensus.Engine, error) {
	if cfg == nil || cfg.ChainCfg == nil {
		return nil, errors.New("missing chain config")
	}
	switch cfg.ChainCfg.Consensus {
	case params.AposConsensu:
		apos.SetHardForkAllocDir(cfg.NodeCfg.DataDir)
		return apos.New(cfg.ChainCfg.Apos, chainKv, cfg.ChainCfg), nil
	case params.HotStuffConsensus:
		hs := hotstuff.New(cfg.ChainCfg.HotStuff, cfg.ChainCfg)
		// AM50: the datadir holds the restore-failure marker, which refuses
		// the engine build (InitEngine) and the service start.
		hs.SetDataDir(cfg.NodeCfg.DataDir)
		// Every node executes blocks, so the reward function (B6) belongs to
		// the engine from construction, not to the mining path: a node
		// without a validator key would otherwise refuse every block.
		hs.SetRewardFunc(hotStuffRewardFunc)
		return hs, nil
	default:
		return nil, fmt.Errorf("invalid engine name %s", cfg.ChainCfg.Consensus)
	}
}

// hotStuffRewardFunc is the HotStuff block reward function: it delegates to
// the APoS reward logic.
func hotStuffRewardFunc(chainCfg *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, chain consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
	return apos.DoReward(chainCfg, ibs, header, chain)
}

func bundlerChainID(chainCfg *params.ChainConfig) (uint64, error) {
	if chainCfg == nil || chainCfg.ChainID == nil {
		return 0, errors.New("bundler requires chain ID")
	}
	return chainCfg.ChainID.Uint64(), nil
}

func (n *Node) authorizeMiningEngine(etherbase types.Address) error {
	switch resolveConsensusSignerPlan(n.engine).mode {
	case consensusSignerModeWallet:
		wallet, findErr := n.accman.Find(accounts.Account{Address: etherbase})
		if wallet == nil || findErr != nil {
			log.Error("Etherbase account unavailable locally", "err", findErr)
			return fmt.Errorf("signer missing: %v", findErr)
		}
		if authorizeWalletConsensusEngine(n.engine, etherbase, wallet.SignData) {
			return nil
		}
	case consensusSignerModeHotStuffBLS:
		hs, ok := resolveHotStuffEngine(n.engine)
		if !ok {
			return errors.New("hotstuff engine unavailable")
		}
		blsKey, blsErr := hotstuff.LoadBLSKeyFromDir(n.keyDir, etherbase)
		if blsErr != nil {
			log.Error("HotStuff BLS key unavailable", "err", blsErr)
			return fmt.Errorf("hotstuff BLS key missing for %s: %v", etherbase, blsErr)
		}
		hs.Authorize(etherbase, blsKey)

		// The reward function is set at engine construction
		// (resolveN42ConsensusEngine) so non-mining nodes execute blocks too.
		if err := hs.InitEngineFromConfig(); err != nil {
			return fmt.Errorf("hotstuff engine init failed: %w", err)
		}
		// The live BLS committee-evidence pool is wired at node construction
		// (NewNode) for every node, not only for miners.
	}
	return nil
}

// startHotStuffDecideFollower makes a profile-1 node that runs no consensus
// engine (no validator key) follow the committed chain: without it the node
// imports and executes every block but its canonical head, moved only by a
// HotStuff commit, never leaves genesis. No-op on other chains and engines.
// setValidatorConnectionAllowlist turns on the Profile-1 validator
// connection allowlist (internal/p2p/allowlist.go): the consensus members,
// the --p2p.allow-peers relays and followers, and (added by the p2p layer)
// the static peers and relay node. It runs before the p2p service starts.
// A non-empty list needs a fixed peer id (--p2p.static-id or
// --p2p.priv-key): a regenerated id would cut this validator off every
// other member's list. The node's own peer id is printed for the
// operator's record.
func (n *Node) setValidatorConnectionAllowlist(members []peer.ID, indexes map[peer.ID]int) error {
	extra, err := p2p.ParsePeerIDs(n.config.P2PCfg.AllowPeers)
	if err != nil {
		return fmt.Errorf("configure p2p allow-peers: %w", err)
	}
	al, ok := n.p2p.(interface {
		SetConnectionAllowlist(members []peer.ID, labels map[peer.ID]string, extra []peer.ID)
	})
	if !ok {
		return errors.New("p2p layer has no connection allowlist")
	}
	fixedBy := p2pIdentityFixedBy(n.config.P2PCfg)
	if (len(members) > 0 || len(extra) > 0) && fixedBy == "" {
		return errors.New("connection allowlist configured but the p2p identity is not fixed: " +
			"set --p2p.static-id (or --p2p.priv-key) so this validator keeps the peer id the other members list")
	}
	labels := make(map[peer.ID]string, len(members))
	for k, id := range members {
		if i, ok := indexes[id]; ok {
			labels[id] = fmt.Sprintf("validator %d", i)
		} else {
			labels[id] = fmt.Sprintf("member entry %d", k)
		}
	}
	if pid, ok := n.p2p.(interface{ PeerID() peer.ID }); ok {
		if fixedBy == "" {
			fixedBy = "none (regenerated at every start)"
		}
		log.Info("p2p: this validator's peer id (record it in the other members' lists)",
			"peerID", pid.PeerID().String(), "fixedBy", fixedBy)
	}
	al.SetConnectionAllowlist(members, labels, extra)
	return nil
}

// p2pIdentityFixedBy names what keeps this node's p2p identity across
// restarts, "" when nothing does. --p2p.priv-key wins over --p2p.static-id,
// as in the key loader (internal/p2p/utils.go privKey).
func p2pIdentityFixedBy(cfg *conf.P2PConfig) string {
	switch {
	case cfg.PrivateKey != "":
		return "--p2p.priv-key"
	case cfg.StaticPeerID:
		return "--p2p.static-id"
	}
	return ""
}

func (n *Node) startHotStuffDecideFollower() error {
	hs, ok := resolveHotStuffEngine(n.engine)
	if !ok || hs.Engine() != nil || !n.config.ChainCfg.IsProfile1() || n.p2p == nil {
		return nil
	}
	realBC, ok := n.blockChain.(*internal.BlockChain)
	if !ok {
		return errors.New("hotstuff decide follower: concrete blockchain unavailable")
	}
	if n.config.ChainCfg.ChainID == nil || !n.config.ChainCfg.ChainID.IsUint64() {
		return errors.New("hotstuff decide follower requires a uint64 chain ID")
	}
	identity := hotstuff.H2V4ChainIdentity{ChainID: n.config.ChainCfg.ChainID.Uint64(), GenesisHash: n.p2pGenesisHash}
	f, err := hotstuff.NewDecideFollower(hs, realBC, n.p2p, identity)
	if err != nil {
		return err
	}
	if n.sync != nil {
		// A follower that is behind (restart, or a join from a snapshot)
		// range-syncs up to the blocks its verified Decides name.
		f.SetCatchUp(n.sync.CatchUpToHash)
		// On a quiet chain no Decide arrives to tell a follower that starts
		// behind (a snapshot join) where the tip is: poll peers for their
		// highest commit QC, which the follower verifies before acting.
		f.SetTipPoll(n.sync.RequestTipCommitQCs, n.sync.CatchUpToCommitted)
	}
	if err := f.Start(); err != nil {
		return err
	}
	n.hotstuffFollower = f
	return nil
}

// wireCommitteePool constructs the simulated BLS committee pool from config and
// injects it into the HotStuff engine (ParentBeaconRoot link + VerifyHeader) and
// the blockchain (per-block evidence write), so live block production keeps the
// BLS multi-sig that the replay reseal stamped onto historical blocks. The seed
// and sizes must match the resealer's for byte-identical continuation. No-op
// when the pool is not configured/enabled.
func (n *Node) wireCommitteePool(hs *hotstuff.HotStuff) error {
	hsCfg := n.config.ChainCfg.HotStuff
	if !n.config.ChainCfg.HotStuffCommitteePoolEnabled() {
		return nil
	}
	cp := hsCfg.CommitteePool
	seedBytes, err := hex.DecodeString(strings.TrimPrefix(cp.SeedHex, "0x"))
	if err != nil || len(seedBytes) != 32 {
		return fmt.Errorf("hotstuff committee pool: seedHex must be 32-byte hex (got %d bytes): %v", len(seedBytes), err)
	}
	var seed [32]byte
	copy(seed[:], seedBytes)
	pool, err := blspool.NewSimulatedPool(blspool.PoolConfig{
		Seed:          seed,
		PoolSize:      cp.PoolSize,
		CommitteeSize: cp.CommitteeSize,
		RampBlocks:    cp.RampBlocks,
		AllowHandover: cp.AllowHandover,
	})
	if err != nil {
		return fmt.Errorf("hotstuff committee pool: %w", err)
	}

	// Persist validator hand-overs to the chain DB, and load any recorded at a
	// previous run so the committee state survives restart.
	pool.SetPersistHook(func(slot int, pubkey []byte) error {
		return n.db.Update(context.Background(), func(tx kv.RwTx) error {
			return rawdb.WriteCommitteeRegistration(tx, slot, pubkey)
		})
	})
	if err := n.db.View(context.Background(), func(tx kv.Tx) error {
		regs, rerr := rawdb.ReadCommitteeRegistrations(tx)
		if rerr != nil {
			return rerr
		}
		return pool.LoadRegistrations(regs)
	}); err != nil {
		return fmt.Errorf("hotstuff committee pool: load registrations: %w", err)
	}

	realBC, ok := n.blockChain.(*internal.BlockChain)
	if !ok {
		return errors.New("hotstuff committee pool: concrete blockchain unavailable")
	}
	realBC.SetCommitteePool(pool)
	hs.SetCommitteeEvidence(pool, realBC)
	log.Info("HotStuff live BLS committee pool wired",
		"poolSize", cp.PoolSize, "committee", cp.CommitteeSize,
		"rampBlocks", cp.RampBlocks, "handover", cp.AllowHandover, "replaced", pool.ReplacedCount())
	return nil
}

// startStoredNextBlock is Node.Start's CP1 next-block step: a node installed
// from a bundle that carried next-block.rlp holds block P+1 stored but
// unexecuted. It is executed here, before sync and consensus start, so no
// peer has to hold P+1; the bundle's anchor QC certified P+1, so the insert
// is authorized. On failure the stored block is removed and the node goes
// on: a peer supplies P+1 the normal way. It reports whether P+1 executed.
func startStoredNextBlock(ctx context.Context, chain any, db kv.RwDB) bool {
	ins, ok := chain.(snapshotjoin.AuthorizedInserter)
	if !ok || db == nil {
		return false
	}
	done, _ := snapshotjoin.InsertStoredNextBlock(ctx, ins, db, nil)
	return done
}

func (n *Node) Start() error {
	n.startStopLock.Lock()
	defer n.startStopLock.Unlock()

	// A scheduled MobileAnchor fork makes MobileRegistryRoot mandatory in
	// HotStuff headers. Fail before starting any service if this node can become
	// leader but has no registry/root provider; otherwise it would appear healthy
	// until its turn, then repeatedly propose headers every follower rejects.
	if n.config.NodeCfg.Miner && n.config.ChainCfg != nil &&
		n.config.ChainCfg.HasMobileAnchor() && !n.config.MobileVerifyCfg.Enabled {
		return errors.New("mobileverify must be enabled on a mining node when MobileAnchorTime is configured")
	}

	n.lock.Lock()
	switch n.state {
	case runningState:
		n.lock.Unlock()
		return ErrNodeRunning
	case closedState:
		n.lock.Unlock()
		return ErrNodeStopped
	}
	n.state = runningState
	n.lock.Unlock()

	log.PrintStartupProgress(1, 6, "Blockchain")
	if err := n.blockChain.Start(); err != nil {
		log.Errorf("failed setup blockChain service, err: %v", err)
		return err
	}

	// Start ExEx manager after blockchain is running.
	if n.exexManager != nil {
		n.exexManager.Start(n.ctx)
	}

	// CP1 next-block: before sync and consensus start.
	startStoredNextBlock(n.ctx, n.blockChain, n.db)

	// Mobile attestation packet pipeline: wired before the miner starts (the
	// sink is the worker's read-log capture switch), and on non-miner nodes
	// too — every IDC node subscribes and caches the fleet's packets.
	if err := n.startMobileVerify(); err != nil {
		return err
	}

	// Distributed runtime (coprocessor, messaging, etc.) must be constructed
	// before the JSON-RPC API list is assembled below, or a namespace like
	// coprocessor_* — gated on n.coprocessorService != nil — is silently
	// dropped from n.rpcAPIs even though the service itself started fine (it
	// used to run near the end of Start(), well after rpcAPIs was already
	// built and startRPC() had resolved the HTTP module list). Nothing in
	// startDistributedRuntime depends on the miner/consensus/RPC setup that
	// follows — it only reads n.config and (for messaging) the already-ready
	// n.p2p, exactly like startMobileVerify just above.
	n.startDistributedRuntime()
	n.startDDNRuntime()

	if n.config.NodeCfg.Miner {
		eb, err := n.Etherbase()
		if err != nil {
			log.Error("Cannot start mining without etherbase", "err", err)
			return fmt.Errorf("etherbase missing: %v", err)
		}

		// In dev mode, auto-unlock the etherbase account for signing.
		if n.config.NodeCfg.Chain == "private" {
			password := ""
			if n.config.NodeCfg.PasswordFile != "" {
				if data, readErr := os.ReadFile(n.config.NodeCfg.PasswordFile); readErr == nil {
					password = strings.TrimSpace(string(data))
				}
			}
			for _, backend := range n.accman.Backends(keystore.KeyStoreType) {
				if ks, ok := backend.(*keystore.KeyStore); ok {
					if unlockErr := ks.Unlock(accounts.Account{Address: eb}, password); unlockErr != nil {
						log.Warn("Failed to auto-unlock etherbase in dev mode", "err", unlockErr)
					} else {
						log.Info("Auto-unlocked etherbase for dev mode", "address", eb)
					}
				}
			}
		}

		if err := n.authorizeMiningEngine(eb); err != nil {
			return err
		}

		n.miner.SetCoinbase(eb)
		if s := n.localFrameSigner(eb); s != nil {
			n.miner.SetLocalFrameSigner(s)
		}
		n.miner.Start()
	}

	consensusPlan := resolveConsensusRuntimePlan(n.engine)

	if consensusPlan.bindAPOSBlockChain {
		pos := n.engine.(*apos.APos)
		pos.SetBlockChain(n.blockChain)
	}

	if consensusPlan.startHotStuffService {
		hs, ok := resolveHotStuffEngine(n.engine)
		if !ok {
			return errors.New("hotstuff engine unavailable")
		}
		// Format gossip topic with fork digest (genesis hash prefix).
		forkDigest := utils.ToBytes4(n.p2pGenesisHash[:])
		gossipTopic := fmt.Sprintf(p2p.HotStuffConsensusTopicFormat, forkDigest)
		rpcTopic := p2p.RPCHotStuffDirectTopicV1
		// Committed-head vote rule: no block-endorsing signature may
		// conflict with this node's committed head, read from the chain
		// database's HotStuffCommittedHead marker.
		hs.SetCommittedChain(hotstuff.NewDBCommittedChain(context.Background(), n.db))
		svc := hotstuff.NewService(hs, newHotstuffP2PAdapterFor(n.p2p, n.config.ChainCfg), n.db, gossipTopic, rpcTopic)
		hotstuff.DefaultEquivocationStore.SetJSONLPath(filepath.Join(n.config.NodeCfg.DataDir, "equivocations.jsonl"))
		if hs.Config().InteropV4 || n.config.ChainCfg.IsProfile1() {
			if n.config.ChainCfg == nil || n.config.ChainCfg.ChainID == nil || !n.config.ChainCfg.ChainID.IsUint64() {
				return errors.New("hotstuff H2-v4 requires a uint64 chain ID")
			}
			identity := hotstuff.H2V4ChainIdentity{
				ChainID: n.config.ChainCfg.ChainID.Uint64(), GenesisHash: n.p2pGenesisHash,
			}
			if err := hs.EnableH2V4(identity); err != nil {
				return fmt.Errorf("enable hotstuff H2-v4: %w", err)
			}
			svc.SetH2V4Identity(identity)
		}
		if err := svc.ConfigureVoteStore(filepath.Join(n.config.NodeCfg.DataDir, "hotstuff-votes"),
			n.p2pGenesisHash, os.Getenv("N42_SEPARATE_VOTE_DB") == "1"); err != nil {
			return fmt.Errorf("configure hotstuff vote store: %w", err)
		}
		if err := n.attachVoteJournal(svc); err != nil {
			return err
		}
		if f := n.config.NodeCfg.ConsensusVoteFloor; f != nil {
			if err := svc.SetOperatorVoteFloor(*f); err != nil {
				return fmt.Errorf("configure hotstuff vote floor: %w", err)
			}
		}
		members, memberIndexes, err := hotstuff.ParseMemberPeerList(n.config.NodeCfg.ConsensusMemberPeers)
		if err != nil {
			return fmt.Errorf("configure consensus member gate: %w", err)
		}
		svc.SetMemberGate(hotstuff.MemberGateConfig{
			Members:   members,
			Indexes:   memberIndexes,
			PeerRate:  n.config.NodeCfg.ConsensusPeerRate,
			PeerBurst: n.config.NodeCfg.ConsensusPeerBurst,
			Deny:      n.config.NodeCfg.ConsensusNonMemberDeny,
		})
		if n.config.ChainCfg.IsProfile1() {
			if err := n.setValidatorConnectionAllowlist(members, memberIndexes); err != nil {
				return err
			}
		}
		svc.SetBlockProducer(n.miner)
		// Committed-block vote floor: the engine never votes for, or locally
		// commits, a block that conflicts with what this node has committed,
		// whatever its (possibly reset) round state says.
		hs.SetCommittedChain(hotstuff.NewDBCommittedChain(n.ctx, n.db))
		if realBC, ok := n.blockChain.(*internal.BlockChain); ok && block.LagMode() {
			// Perf-only (params.CheckPerfOnlyEnv refuses N42_DEFERRED_DEPTH and
			// N42_FRAME_BLOCKS on production chains). Blocks held but not
			// executed yet are not refetched or reported as unexecuted commits.
			svc.SetAvailabilityProbe(realBC.HasAvailableBlock)
			// The last lagged write may become durable after the service
			// stopped: finish the commits deferred on it.
			realBC.SetLagDrainedHook(svc.FlushPendingCommits)
			if internal.FrameBlocksEnabled() {
				// Deferred depth k > 1 with frame blocks: the leader builds
				// without executing and may propose height N once it has
				// executed N-k.
				svc.SetLagGate(realBC.LagReady)
				log.Warn("Deferred execution depth above 1 (bench rule; every node must run the same N42_DEFERRED_DEPTH, N42_DEFERRED_DEPTH_PREV and N42_DEFERRED_DEPTH_FROM)",
					"depth", block.DeferredDepth(), "prev", block.DeferredDepthPrev(), "from", block.DeferredDepthFrom(), "voteOnAvailability", block.VoteOnAvailability())
				logPerfSwitches()
			}
		}
		if err := svc.Start(); err != nil {
			// A consensus service that failed to start (topic-join / gossip
			// registration error) leaves the node unable to vote or propose,
			// yet it would otherwise report "All services started" and appear
			// healthy while silently withholding participation — losing >f such
			// nodes halts BFT liveness. Fail Start instead of wiring a dead svc.
			return fmt.Errorf("hotstuff service failed to start: %w", err)
		}
		n.hotstuffService = svc

		// Wire sync layer → HotStuff: notify engine when blocks are imported, and
		// let the engine fetch a proposed block by hash when it's missing locally
		// (fetch-on-miss).
		n.sync.SetBlockImportNotifier(svc)
		svc.SetBlockFetcher(n.sync)

		// Early-vote path: the blockchain notifies consensus the moment a
		// block's execution and validation succeed, so the vote round overlaps
		// the block's persistence (deduplicated against the post-import notify
		// above).
		if realBC, ok := n.blockChain.(*internal.BlockChain); ok {
			realBC.SetExecutedHook(svc.NotifyBlockExecuted)
			// Unwind notice (v1.4 item 1): a branch switch that reverts
			// applied blocks drops their import marks, so a re-proposal of
			// one waits for a new durable import (AM35, profile 1).
			realBC.SetUnwoundHook(svc.NotifyBlocksUnwound)
			// P2a (perf-only, deferred depth above 1): the lag executor's
			// results and imports resume a waiting leader view.
			realBC.SetLagImportedHook(svc.NotifyBlockImported)
			realBC.SetLagResultHook(svc.NotifyLagResultReady)
			if err := realBC.StartE1Server(n.ctx); err != nil {
				log.Error("E=1 result server not started", "err", err)
			}
			if realBC.E1Light() {
				log.Warn("E=1 light node: execution results come from the executor (bench rule)")
			}
		}
	} else if err := n.startHotStuffDecideFollower(); err != nil {
		return err
	}

	log.PrintStartupProgress(2, 6, "JSON-RPC services")

	n.rpcAPIs = append(n.rpcAPIs, n.engine.APIs(n.blockChain)...)
	n.rpcAPIs = append(n.rpcAPIs, n.api.Apis()...)
	n.rpcAPIs = append(n.rpcAPIs, jsonrpc.API{
		Namespace: "admin",
		Service:   api.NewAdminAPI(n.api),
	})
	engineAPIs := api.EngineAPIs(n.api)
	// ETH EL mode: wire state adapter into Engine API for persistent execution.
	if n.profile.IsEthereumEL() {
		if adapter := n.engineStateAdapter; adapter != nil {
			for i := range engineAPIs {
				switch svc := engineAPIs[i].Service.(type) {
				case *api.EngineAPIV1:
					svc.SetStateAdapter(adapter)
				case *api.EngineAPIBlob:
					svc.SetStateAdapter(adapter)
				case *api.EngineAPIv4:
					svc.SetStateAdapter(adapter)
				}
			}
		}
	}
	n.rpcAPIs = append(n.rpcAPIs, engineAPIs...)
	n.rpcAPIs = append(n.rpcAPIs, tracers.APIs(n.api)...)
	n.rpcAPIs = append(n.rpcAPIs, debug.APIs()...)

	// Register MEV bundle submission API.
	n.rpcAPIs = append(n.rpcAPIs, jsonrpc.API{
		Namespace: "eth",
		Service:   api.NewMevAPI(n.miner),
	})

	rpcPlan := resolveRPCExposurePlan(n.config, n.profile, n.bundlerService != nil, consensusPlan.registerHotStuffAdminAPI)

	// Register bundler RPC and start service.
	if rpcPlan.registerBundlerAPI {
		n.rpcAPIs = append(n.rpcAPIs, jsonrpc.API{
			Namespace: "eth",
			Service:   api.NewBundlerAPI(n.bundlerService),
		})
		n.bundlerService.Start(n.ctx)
	}

	if rpcPlan.registerSnapshotAPI {
		n.rpcAPIs = append(n.rpcAPIs, jsonrpc.API{
			Namespace: "debug",
			Service:   api.NewSnapshotAPI(n.db),
		})
	}

	if rpcPlan.registerWitnessAPI {
		n.rpcAPIs = append(n.rpcAPIs, jsonrpc.API{
			Namespace: "eth",
			Service:   api.NewWitnessAPI(n.api),
		})
	}

	if rpcPlan.registerZKProofAPI {
		n.rpcAPIs = append(n.rpcAPIs, api.NewZKProofAPI(n.api).APIs()...)
	}

	if rpcPlan.registerOtterscanAPI {
		n.rpcAPIs = append(n.rpcAPIs, api.OtterscanApis(n.api)...)
	}

	// mobileverify_* namespace: read-only queries over the attestation
	// pipeline (its own namespace by design — never consensus input).
	if n.mobileRegistry != nil {
		mvAPI := mobileverify.NewAPI(n.mobileRegistry, n.mobileCertStore, n.mobileCohort, n.mobileAlarms)
		mvAPI.SetAnchorReader(func(count int) []mobileverify.AnchorView {
			var out []mobileverify.AnchorView
			_ = n.db.View(context.Background(), func(tx kv.Tx) error {
				recs, err := rawdb.RecentMobileAnchors(tx, count)
				if err != nil {
					return err
				}
				for _, r := range recs {
					out = append(out, mobileverify.AnchorView{
						Epoch: r.Epoch, Root: r.Root.Hex(), HeadBlock: r.HeadBlock, TimeMs: r.TimeMs,
					})
				}
				return nil
			})
			return out
		})
		n.rpcAPIs = append(n.rpcAPIs, jsonrpc.API{
			Namespace: "mobileverify",
			Service:   mvAPI,
		})
	}

	// coprocessor_* namespace: submit/claim tasks, register providers, query
	// status, file challenges. The engine (tiered verify, marketplace,
	// slashing) was constructed but had no external surface before this.
	if n.coprocessorService != nil {
		n.rpcAPIs = append(n.rpcAPIs, jsonrpc.API{
			Namespace:     "coprocessor",
			Service:       dcoprocessor.NewAPI(n.coprocessorService),
			Authenticated: true,
		})
	}

	if rpcPlan.registerHotStuffAdminAPI {
		hs, ok := resolveHotStuffEngine(n.engine)
		if !ok {
			return errors.New("hotstuff engine unavailable")
		}
		n.rpcAPIs = append(n.rpcAPIs, jsonrpc.API{
			Namespace:     "admin",
			Service:       api.NewHotStuffReconfigAPI(func() *hotstuff.HotStuff { return hs }),
			Authenticated: true,
		})
	}

	// Bridge runtime registers bridge_* RPC APIs, so it must run BEFORE the RPC
	// server snapshots n.rpcAPIs (same dead-registration class fixed for
	// coprocessor). All its dependencies — blockChain, engine validator set,
	// etherbase, zkprover — are ready by here. Off by default (BridgeCfg.Enabled).
	n.startBridgeRuntime()

	if err := n.startRPC(); err != nil {
		log.Error("failed start jsonrpc service", zap.Error(err))
		return err
	}

	// Register sync handlers BEFORE P2P starts connecting peers.
	// This prevents the race where static peers connect before
	// the Status RPC handler is registered.
	n.sync.RegisterHandlers()

	log.PrintStartupProgress(3, 6, "P2P networking")
	n.p2p.Start()
	if err := n.startEthereumDevP2P(); err != nil {
		return err
	}

	log.PrintStartupProgress(4, 6, "Sync service")
	n.sync.Start()

	log.PrintStartupProgress(5, 6, "Metrics")
	n.SetupMetrics(n.config.MetricsCfg)

	log.PrintStartupProgress(6, 6, "Deposit contract")
	if n.depositContract != nil {
		n.depositContract.Start()
	}

	// Import available EraE segments before starting P2P sync.
	// This allows nodes to bootstrap from pre-computed chain data
	// distributed via BitTorrent, skipping re-execution of historical blocks.
	if n.config.TorrentSyncCfg.Enabled {
		eraDir := filepath.Join(n.config.NodeCfg.DataDir, "era")
		os.MkdirAll(eraDir, 0700)
		svc := torrentsync.NewService(&n.config.TorrentSyncCfg, n.db, eraDir)
		n.torrentsyncService = svc

		log.Info("OtterSync: importing available EraE segments", "dir", eraDir)
		if err := svc.Import(n.ctx); err != nil {
			log.Warn("OtterSync import failed, continuing with P2P sync", "err", err)
		}
	}

	// Start sync pipeline: checkpoint sync (optional) -> snap sync -> initial sync.
	// Checkpoint sync validates a trusted block and sets it as the snap sync pivot.
	// Snap sync downloads state at the pivot. Initial sync replays remaining blocks.
	utils.SafeGo("node/sync-startup", func() {
		if n.checkpointSync != nil {
			pivot, err := n.checkpointSync.Start(n.ctx)
			if err != nil {
				log.Error("Checkpoint sync failed", "err", err)
			} else if pivot > 0 {
				log.Info("Checkpoint sync completed, snap sync will use checkpoint pivot", "pivot", pivot)
			}
		}
		n.snapSync.Start()
		n.is.Start()

		// Start background history backfill after snap sync pivot is established.
		backfillCfg := backfill.DefaultConfig()
		if backfillCfg.Enabled {
			currentBlock := n.blockChain.CurrentBlock().Number64().Uint64()
			n.backfillService = backfill.New(n.db, n.p2p, n.blockChain, backfillCfg)
			n.backfillService.Start(currentBlock)
		}
	})

	// Start snapshot acceleration cache warmer if enabled.
	if n.config.SnapshotAccelCfg.Enable && n.config.SnapshotAccelCfg.WarmupOnStart {
		if cache := layered.ExtractCache(n.db); cache != nil {
			warmer := statesnapshot.NewWarmer(n.db, cache, n.config.SnapshotAccelCfg.WarmupAccounts)
			utils.SafeGo("snapshot-accel/warmup", func() {
				if err := warmer.Warm(n.ctx); err != nil {
					log.Warn("Snapshot acceleration warmup failed", "err", err)
				}
			})
		}
	}

	// Warm up overlay state cache from recent Account table entries.
	// Eliminates cold-cache penalty after node restart.
	if cache := layered.ExtractCache(n.db); cache != nil {
		utils.SafeGo("overlay-cache/warmup", func() {
			if err := state.WarmupOverlayCache(n.ctx, n.db, cache, 64); err != nil {
				log.Warn("Overlay cache warmup failed", "err", err)
			}
		})
	}

	// Start snapshot manager if enabled
	if n.config.SnapshotCfg.Enable {
		bp := &nodeBlockProvider{node: n}
		n.snapshotMgr = snapshot.NewManager(n.config.SnapshotCfg, n.db, bp)
		n.snapshotMgr.Start()
	}

	// History index off the commit path: skipped inline in the state writer and
	// rebuilt from the changesets behind the head. Measured inline it costs
	// 130 ms of its own phase plus 266 ms of mdbx_txn_commit paying for the
	// pages its scattered rows dirty. Whether moving it off the block's
	// critical section keeps that saving -- or the backfiller gives it back
	// competing for the same MDBX write lock -- is what this mode measures.
	if realBC, ok := n.blockChain.(*internal.BlockChain); ok {
		n.historyGapBackfiller = internal.NewHistoryGapBackfiller(n.db, realBC.CatchUpHistoryDeferralActive)
		n.historyGapBackfiller.SetRate(float64(n.config.NodeCfg.SyncHistoryBackfillRate))
		n.historyGapBackfiller.Start()
	}

	if state.HistoryIndexDeferred() {
		log.Warn("history index DEFERRED — rebuilt off the commit path from changesets; " +
			"historical queries are refused until the backfill marker reaches the snapshot head")
		n.historyBackfiller = internal.NewHistoryBackfiller(n.db,
			func() uint64 {
				if bc := n.blockChain; bc != nil {
					if cur := bc.CurrentBlock(); cur != nil {
						return cur.Number64().Uint64()
					}
				}
				return 0
			}, 256, historyBackfillInterval())
		n.historyBackfiller.Start()
	}

	// A database pruned in an earlier run (in any mode now) cannot answer
	// state queries below the persisted horizon: publish it before serving.
	if err := n.db.View(context.Background(), func(tx kv.Tx) error {
		pb, ok, err := rawdb.ReadStatePrunedBelow(tx)
		if err == nil && ok {
			rawdb.SetStatePrunedBelow(pb)
			log.Info("historical state below the prune horizon is refused", "prunedBelow", pb)
		}
		return err
	}); err != nil {
		log.Warn("reading the state prune horizon failed", "err", err)
	}

	// Start pruner if enabled
	if n.config.PruneCfg.IsEnabled() {
		hp := &nodeHealthProvider{node: n}
		var snap SnapshotBoundary
		if n.snapshotMgr != nil {
			snap = n.snapshotMgr
		}
		n.pruner = NewPruner(n.db, n.config.PruneCfg, hp, snap)
		n.pruner.Start()
	}

	// Start history expirer if enabled (EIP-4444 style)
	if n.config.HistoryExpiryCfg.IsEnabled() {
		hp := &nodeHealthProvider{node: n}
		n.historyExpirer = NewHistoryExpirer(n.db, n.config.HistoryExpiryCfg, hp)
		n.historyExpirer.Start()
		// Wire earliest-block gate into the sync service so that P2P range
		// requests for expired blocks are rejected.
		expirerEarliest := n.historyExpirer.EarliestBlock
		n.sync.SetEarliestBlock(func() uint64 {
			e := expirerEarliest()
			if a := rawdb.AncientEarliestExecBlock(); a > e {
				e = a
			}
			return e
		})
	} else if n.eraStore != nil {
		// Era-only gate: pruned/degraded exec eras answer range requests
		// with a typed "before earliest available" error instead of a
		// garbage short read.
		n.sync.SetEarliestBlock(rawdb.AncientEarliestExecBlock)
	}

	// Start PeerDAS service if enabled
	if n.peerdasService != nil {
		if err := n.peerdasService.Start(n.ctx); err != nil {
			log.Warn("PeerDAS service failed to start", "err", err)
		}
	}

	n.runtimePlan.logProfileDisabled(n.profile)
	n.startMCPServer()

	// Start gRPC KV server for RPCDaemon if configured.
	if addr := n.config.NodeCfg.PrivateAPIAddr; addr != "" {
		lis, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("failed to listen on private API addr %s: %w", addr, err)
		}
		grpcSrv := grpc.NewServer()
		kvServer := remotedbserver.NewKvServer(n.ctx, n.db, nil, nil, nil, log3.New())
		remote.RegisterKVServer(grpcSrv, kvServer)
		go func() {
			log.Info("gRPC KV server started for RPCDaemon", "addr", addr)
			if err := grpcSrv.Serve(lis); err != nil {
				log.Error("gRPC KV server error", "err", err)
			}
		}()
		n.grpcServer = grpcSrv
	}

	// Start deferred execution pipeline if configured.
	if n.config.DeferredExec.Enabled {
		deferredCfg := deferred.PipelineConfig{
			Execution: deferred.Config{
				QueueSize: n.config.DeferredExec.QueueSize,
				Workers:   n.config.DeferredExec.Workers,
			},
		}
		execFn := deferred.NewEVMExecuteFunc(n.db, n.blockChain)
		commitFn := deferred.NewCommitFunc()
		n.deferredPipeline = deferred.NewPipeline(deferredCfg, execFn, commitFn)
		n.deferredPipeline.Start(n.ctx)
		log.Info("Deferred execution pipeline enabled",
			"queueSize", n.config.DeferredExec.QueueSize,
			"workers", n.config.DeferredExec.Workers,
		)
	}

	// Start ZK prover service if configured.
	if n.zkProverService != nil {
		n.zkProverService.Start()
	}

	n.startAIRuntime()
	n.startWeb3Gateway()
	n.startIngestServer()
	// startBridgeRuntime moved above startRPC so its bridge_* APIs register.

	if n.runtimePlan.startTxGenerator {
		n.startTxGenerator()
	}

	log.PrintSuccess("All services started")

	return nil
}

// startTxGenerator initializes and starts the transaction generator for development testing.
func (n *Node) startTxGenerator() {
	if !n.runtimePlan.startTxGenerator {
		return
	}
	txgenConfig := &txgen.Config{
		Enabled:        n.config.DevCfg.TxGenEnabled,
		MaxTxsPerBlock: n.config.DevCfg.TxGenMaxPerBlock,
		Interval:       n.config.DevCfg.TxGenInterval,
		GasPrice:       uint64(n.config.DevCfg.TxGenGasPrice),
		GasLimit:       21000,
		Value:          1000,
		// 0.1 ETH per test account: enough for millions of 1000-wei transfers,
		// and small enough that a coinbase living off hotstuff.devBlockReward
		// (1 ETH/block, one leader turn in 7) can fund all ten accounts within
		// its first few reward blocks instead of tens of minutes.
		FaucetAmount: 100000000000000000,
		CoinbaseKey:  n.config.DevCfg.TxGenKey,
	}

	chainID, _ := uint256.FromBig(n.config.ChainCfg.ChainID)

	// Use etherbase (coinbase) as the faucet source
	coinbase := n.etherbase

	n.txGenerator = txgen.New(n.ctx, txgenConfig, n.txspool, chainID, coinbase, n.accman)
	// Test accounts spend only after their funding landed in a block.
	n.txGenerator.SetBalanceReader(txspool.StateClient(n.ctx, n.db).GetBalance)

	n.txGenerator.FundAccounts()
	n.txGenerator.Start()
}

func (n *Node) startMCPServer() {
	if !n.runtimePlan.startMCPServer {
		return
	}
	mcpBackend := &mcpNodeBackend{node: n}
	n.mcpServer = mcp.NewServer(mcpBackend, n.config.MCPCfg.AllowedTools)
	if n.ddnGateway != nil {
		ddngateway.RegisterMCPTools(n.mcpServer, n.ddnGateway)
	}
	host := n.config.MCPCfg.Host
	if host == "" {
		host = "127.0.0.1"
	}
	addr := fmt.Sprintf("%s:%d", host, n.config.MCPCfg.Port)
	if err := n.mcpServer.Start(addr); err != nil {
		log.Error("MCP server failed to start", "err", err)
	}
}

func (n *Node) startWeb3Gateway() {
	if !n.runtimePlan.startWeb3Gateway {
		return
	}
	n.web3Gateway = api.NewWeb3Gateway(n.api, &n.config.Web3GatewayCfg)
	if err := n.web3Gateway.Start(); err != nil {
		log.Error("web3:// gateway failed to start", "err", err)
	}
}

func (n *Node) startIngestServer() {
	if !n.runtimePlan.startIngestServer {
		return
	}
	ingestPool := &ingestPoolAdapter{pool: n.txspool}
	n.ingestServer = ingest.NewServer(
		n.config.IngestCfg.Addr,
		ingestPool,
		n.config.IngestCfg.SoftTarget,
		n.config.IngestCfg.HardCap,
	)
	if n.config.IngestCfg.HintOnly {
		// Recovery across three quarters of this node's CPU budget, as the
		// import's own sender recovery sizes itself; the endpoint is fed
		// ahead of the block, so it competes with nothing on the critical
		// path except itself.
		workers := runtime.GOMAXPROCS(0)
		if workers > 2 {
			workers -= workers / 4
		}
		// The import verifies with the signer of the block's fork rules
		// (MakeSignerWithTimestamp), and the sender cache is keyed by that
		// signer: recover into the same one, following the chain head.
		cfg := n.blockChain.Config()
		bc := n.blockChain
		n.ingestServer.EnableHintOnly(func() transaction.Signer {
			h := bc.CurrentBlock()
			if h == nil || h.Number64() == nil {
				return transaction.LatestSignerForChainID(cfg.ChainID)
			}
			return transaction.MakeSignerWithTimestamp(cfg, h.Number64().ToBig(), h.Time())
		}, workers)
	}
	n.enableFrameIngest()
	if err := n.ingestServer.Start(); err != nil {
		log.Error("Ingest server failed to start", "err", err)
	} else {
		log.Info("Ingest server enabled", "addr", n.config.IngestCfg.Addr, "hintOnly", n.config.IngestCfg.HintOnly)
	}
}

// enableFrameIngest turns on the gateway-signed frame path of the ingest
// listener when N42_FRAME_GATEWAYS lists at least one gateway address
// (docs/QS_MULTI_MILLION_DESIGN.md, P1a/P1b). Frames land in the frame store,
// which the chain resolves frame-referenced bodies from and, with
// N42_FRAME_BLOCKS=1, the leader fills blocks from. Frames never enter the
// transaction pool.
func (n *Node) enableFrameIngest() {
	gateways, err := ingest.GatewaysFromEnv()
	if err != nil {
		log.Error("Frame ingest disabled: bad gateway list", "env", ingest.EnvFrameGateways, "err", err)
		return
	}
	// Frames signed by a current validator (leaders' local frames of pool
	// transactions) are admitted beside the gateways'.
	isValidator := n.frameValidatorCheck()
	if len(gateways) == 0 && (!internal.FrameBlocksEnabled() || isValidator == nil) {
		return
	}
	st := framestore.NewFromEnv()
	realBC, _ := n.blockChain.(*internal.BlockChain)
	var lookup func(types.Hash) ([]byte, bool)
	if realBC != nil {
		// FRQ1 pulls are served from the Frames table once a block has
		// taken a frame out of the store.
		lookup = func(h types.Hash) ([]byte, bool) {
			var raw []byte
			_ = realBC.ChainDB.View(context.Background(), func(tx kv.Tx) error {
				v, err := rawdb.ReadFrame(tx, h)
				if err == nil && len(v) > 0 {
					raw = append([]byte(nil), v...)
				}
				return err
			})
			return raw, raw != nil
		}
	}
	if err := n.ingestServer.EnableFrames(ingest.FrameConfig{
		Gateways:    gateways,
		IsValidator: isValidator,
		Store:       st,
		Lookup:      lookup,
	}); err != nil {
		log.Error("Frame ingest disabled", "err", err)
		return
	}
	if realBC != nil {
		// Every node resolves frame-referenced bodies from this store;
		// N42_FRAME_BLOCKS=1 additionally makes it the leader's block source.
		realBC.SetFrameStore(st)
		srv := n.ingestServer
		if peers := ingest.PullPeersFromEnv(); len(peers) > 0 {
			realBC.SetFramePuller(func(ctx context.Context, hashes []types.Hash) map[types.Hash][]byte {
				return srv.PullFrames(ctx, peers, hashes)
			})
		}
		log.Info("Frame blocks", "produce", internal.FrameBlocksEnabled(), "pullPeers", len(ingest.PullPeersFromEnv()))
		// Sender recovery at admission (P2a): every admitted frame's senders
		// are recovered in the background under the signer of the block
		// after the current head and cached with the frame.
		cfg := realBC.Config()
		rec := frame.NewSenderRecoverer(st, func() transaction.Signer {
			cur := realBC.CurrentBlock()
			if cur == nil || cur.Header() == nil {
				return nil
			}
			h, ok := cur.Header().(*block.Header)
			if !ok || h == nil || h.Number == nil {
				return nil
			}
			next := new(big.Int).Add(h.Number.ToBig(), big.NewInt(1))
			return transaction.MakeSignerWithTimestamp(cfg, next, h.Time+1)
		}, frame.RecoverWorkersFromEnv())
		if pool := n.frameAttestPool(st, realBC); pool != nil {
			rec.SetSource(pool)
			realBC.SetFrameSenderSource(pool)
		}
		if frame.PerfS2TrustSenders() {
			// perf/g5-s2 (RULE-BREAKING): sender lists carried by frames
			// of the explicit gateway allowlist are cached as is, with no
			// recovery. The validator set is never trusted this way.
			rec.SetTrustedGateways(gateways)
			log.Warn("PERF S2: trusting frame sender lists", "gateways", len(gateways), "auditEvery", frame.PerfS2AuditEvery())
		}
		rec.Start(n.ctx)
		log.Info("Frame sender recovery at admission", "workers", frame.RecoverWorkersFromEnv())
		if after := frame.LocalAfterFromEnv(); after > 0 {
			// N42_FRAME_LOCAL_AFTER_MS: frames still without senders that
			// long after admission are recovered here, in the background.
			frame.NewLocalAger(rec, after, frame.LocalWorkersFromEnv()).Start(n.ctx)
			log.Info("Frame local recovery by age", "afterMs", after.Milliseconds(), "workers", frame.LocalWorkersFromEnv())
		}
		if k, grace, workers := frame.HeadHedgeFromEnv(); k > 0 {
			// N42_FRAME_HEAD_HEDGE: the first k unready frames of every
			// gateway are recovered here once grace old.
			hedge := frame.NewHeadHedge(rec, k, grace, workers)
			hedge.SetSkip(realBC.FrameInFlight)
			hedge.Start(n.ctx)
			log.Info("Frame head hedge", "k", k, "graceMs", grace.Milliseconds(), "workers", workers)
		}
	}
}

// frameAttestPool starts frame sender attestation (P8b,
// N42_FRAME_ATTEST=1) on a HotStuff node: this node attests the frames
// whose committee it is on, pushes the attestations to the other
// validators' ingest listeners, and takes the senders of every other frame
// from f+1 matching attestations. Nil when off.
func (n *Node) frameAttestPool(st *framestore.Store, bc *internal.BlockChain) *attest.Pool {
	if !attest.Enabled() {
		return nil
	}
	hs, ok := resolveHotStuffEngine(n.engine)
	if !ok {
		log.Warn("Frame attestation off: not a HotStuff node")
		return nil
	}
	// The validator view is rebuilt only when the engine's set changes.
	var (
		vmu    sync.Mutex
		lastVS *hotstuff.ValidatorSet
		lastV  *attest.Validators
	)
	build := func(vs *hotstuff.ValidatorSet) *attest.Validators {
		v := &attest.Validators{Sorted: attest.SortAddresses(vs.Addresses()), F: int(vs.FaultTolerance())}
		v.Verify = func(a types.Address, msg, sig []byte) bool {
			i := vs.FindByAddress(a)
			if i < 0 {
				return false
			}
			pk, err := vs.GetPublicKey(hotstuff.ValidatorIndex(i))
			return err == nil && hotstuff.VerifyBLSSignature(sig, pk, msg)
		}
		return v
	}
	// N42_ATTEST_VALIDATORS_CACHE: the set is read from the engine's
	// published pointer (no engine lock; the same set the locked read
	// returns, see EpochManager.PublishedValidatorSet) and the view built
	// from it is cached in an atomic pair (no closure lock).
	type vsView struct {
		vs *hotstuff.ValidatorSet
		v  *attest.Validators
	}
	var cached atomic.Pointer[vsView]
	validators := func() *attest.Validators {
		eng := hs.Engine()
		if eng == nil {
			return nil
		}
		if attest.ValidatorsCacheOn() {
			vs := eng.PublishedValidatorSet()
			if vs == nil || vs.IsEmpty() {
				return nil
			}
			if c := cached.Load(); c != nil && c.vs == vs {
				return c.v
			}
			v := build(vs)
			cached.Store(&vsView{vs: vs, v: v})
			return v
		}
		vs := eng.CurrentValidatorSet()
		if vs == nil || vs.IsEmpty() {
			return nil
		}
		vmu.Lock()
		defer vmu.Unlock()
		if vs == lastVS {
			return lastV
		}
		v := build(vs)
		lastVS, lastV = vs, v
		return v
	}
	self := func() types.Address {
		a, key := hs.SignerKey()
		if key == nil {
			return types.Address{}
		}
		return a
	}
	sign := func(msg []byte) ([]byte, error) {
		_, key := hs.SignerKey()
		if key == nil {
			return nil, errors.New("no validator key")
		}
		return key.Sign(msg).Marshal(), nil
	}
	cfg := bc.Config()
	signer := func() transaction.Signer {
		cur := bc.CurrentBlock()
		if cur == nil || cur.Header() == nil {
			return nil
		}
		h, ok := cur.Header().(*block.Header)
		if !ok || h == nil || h.Number == nil {
			return nil
		}
		next := new(big.Int).Add(h.Number.ToBig(), big.NewInt(1))
		return transaction.MakeSignerWithTimestamp(cfg, next, h.Time+1)
	}
	peers := attest.PeersFromEnv(ingest.PullPeersFromEnv(), n.config.IngestCfg.Addr)
	pusher := attest.NewPusher(peers)
	pusher.Start(n.ctx)
	flush := 20 * time.Millisecond
	if v, err := strconv.Atoi(os.Getenv(attest.EnvFlushMs)); err == nil && v > 0 {
		flush = time.Duration(v) * time.Millisecond
	}
	testK := attest.TestCommitteeFromEnv()
	if testK > 0 {
		f := -1
		if v := validators(); v != nil {
			f = v.F
		}
		log.Warn("!!! N42_ATTEST_COMMITTEE IS SET (TEST ONLY) !!! frame attestation committee size and quorum are overridden; "+
			"a quorum below f+1 lets k colluding committee members forge frame senders",
			"k", testK, "f", f, "reduced", f >= 0 && testK < f+1)
	}
	pool := attest.NewPool(attest.Config{
		Validators: validators, Self: self, Sign: sign, Signer: signer, Store: st,
		CommitteeSize: attest.CommitteeSizeFromEnv(), TestCommittee: testK, Send: pusher.Send, FlushEvery: flush,
	})
	pool.Start(n.ctx)
	n.ingestServer.SetAttestHandler(pool.HandleWire)
	// Per-build stamp: which seat covers the frame a build is held on.
	frame.SetSeatFunc(pool.Seat)
	log.Info("Frame sender attestation", "committee", attest.CommitteeSizeFromEnv(), "testCommittee", testK, "peers", peers, "flush", flush)
	return pool
}

// frameValidatorCheck returns the frame admission check for the current
// HotStuff validator set, read at call time so epoch changes apply, or nil
// when the engine is not HotStuff.
func (n *Node) frameValidatorCheck() func(types.Address) bool {
	hs, ok := resolveHotStuffEngine(n.engine)
	if !ok {
		return nil
	}
	return func(a types.Address) bool {
		eng := hs.Engine()
		if eng == nil {
			return false
		}
		vs := eng.CurrentValidatorSet()
		return vs != nil && vs.FindByAddress(a) >= 0
	}
}

// localFrameSigner returns the key this node frames its pool transactions
// under when it leads a frame block (N42_FRAME_BLOCKS=1), or nil.
//
// The etherbase account's own secp256k1 key is used when the keystore has
// it unlocked: its address is the validator address, which every follower
// admits. A HotStuff validator signs consensus messages with BLS only and
// has no secp256k1 key for its address; it uses a key derived from its BLS
// secret (frame.DeriveLocalKey). That address is not the validator address,
// so followers admit those frames only when N42_FRAME_GATEWAYS lists it;
// the address is logged here.
func (n *Node) localFrameSigner(etherbase types.Address) *frame.Signer {
	if !internal.FrameBlocksEnabled() {
		return nil
	}
	acct := accounts.Account{Address: etherbase}
	for _, backend := range n.accman.Backends(keystore.KeyStoreType) {
		ks, ok := backend.(*keystore.KeyStore)
		if !ok {
			continue
		}
		if _, err := ks.SignHash(acct, make([]byte, 32)); err != nil {
			continue
		}
		log.Info("Local frame signer", "address", etherbase, "source", "etherbase keystore")
		return &frame.Signer{Address: etherbase, SignHash: func(h []byte) ([]byte, error) { return ks.SignHash(acct, h) }}
	}
	if _, ok := resolveHotStuffEngine(n.engine); ok {
		blsKey, err := hotstuff.LoadBLSKeyFromDir(n.keyDir, etherbase)
		if err != nil {
			log.Warn("Local frames off: no validator key", "err", err)
			return nil
		}
		key, err := frame.DeriveLocalKey(blsKey.Marshal())
		if err != nil {
			log.Warn("Local frames off", "err", err)
			return nil
		}
		s := frame.KeySigner(key)
		log.Info("Local frame signer", "address", s.Address, "source", "derived from the BLS key", "validator", etherbase,
			"note", "followers admit it only if "+ingest.EnvFrameGateways+" lists it")
		return s
	}
	log.Warn("Local frames off: etherbase key locked and no HotStuff BLS key; pool transactions are not mined in frame blocks")
	return nil
}

func (n *Node) startAIRuntime() {
	if !n.runtimePlan.startAIRuntime {
		return
	}
	if n.config.AICfg.Wallet.Enabled {
		n.walletService = wallet.NewService(n.config.AICfg.Wallet.MaxSessionKeys, n.config.AICfg.Wallet.PaymasterEnabled)
		log.Info("AI wallet service enabled",
			"maxSessionKeys", n.config.AICfg.Wallet.MaxSessionKeys,
			"paymaster", n.config.AICfg.Wallet.PaymasterEnabled,
		)
	}
	if n.config.AICfg.Governance.Enabled {
		reg := governance.NewDatasetRegistry(n.config.AICfg.Governance.MaxDatasets)
		n.dataGovernance = governance.NewCommittee(governance.CommitteeConfig{
			Quorum:    n.config.AICfg.Governance.CommitteeQuorum,
			Threshold: n.config.AICfg.Governance.CommitteeThreshold,
		}, reg)
		log.Info("AI data governance enabled",
			"quorum", n.config.AICfg.Governance.CommitteeQuorum,
			"threshold", n.config.AICfg.Governance.CommitteeThreshold,
		)
	}
	if n.config.AICfg.Training.Enabled {
		var gov training.DatasetGovernance
		if n.dataGovernance != nil {
			gov = n.dataGovernance
		}
		n.trainingProver = training.NewTrainingProver(gov)
		log.Info("ZK training verification enabled")
	}
	if n.config.AICfg.Attestation.Enabled {
		ttl := time.Duration(n.config.AICfg.Attestation.TTLSec) * time.Second
		n.attestationService = attestation.NewAttestationService(
			nil, nil, ttl, n.config.AICfg.Attestation.MaxItems,
		)
		log.Info("ZK inference attestation enabled",
			"ttl", n.config.AICfg.Attestation.TTLSec,
		)
	}
	if n.config.AICfg.Coord.Enabled {
		maxAgents := n.config.AICfg.Coord.MaxAgentsPerNode
		if maxAgents <= 0 {
			maxAgents = 10000
		}
		n.agentRegistry = coord.NewAgentRegistry(maxAgents)
		log.Info("AI agent coordination enabled",
			"maxAgents", maxAgents,
		)
	}
	if n.config.AICfg.Inference.Enabled {
		n.startAIInference()
	}
}

// startAIInference wires the AI inference precompile (0x0301) to a real WASM
// execution backend: ModelRegistry (metadata) + a keccak256 in-memory CAS
// (input/output blobs) + WazeroExecutor (genuine wazero-backed execution,
// see internal/distributed/compute/wasm/wazero_runtime.go) + InferenceService
// (opML request lifecycle) + PrecompileBackend (the vm.InferenceBackend
// adapter). Before this wiring, vm.SetInferenceBackend was called only from
// a unit test — every requestInference call in a real chain hit
// errAIInferenceNoBackend regardless of chain config activation.
//
// The model registry starts empty: there is no admin RPC yet to register a
// model's WASM bytecode at runtime (a follow-up), so until one is registered,
// requestInference correctly fails with "model not registered" instead of
// "no backend" — an accurate, not a misleading, error.
func (n *Node) startAIInference() {
	models := inference.NewModelRegistry()
	cas := inference.NewMemCAS()
	executor := inference.NewWazeroExecutor(n.ctx, inference.WazeroExecutorConfig{
		FuncName:  n.config.AICfg.Inference.FuncName,
		FuelLimit: n.config.AICfg.Inference.FuelLimit,
	})
	svc := inference.NewInferenceService(models)
	svc.SetExecutor(executor)
	backend := inference.NewPrecompileBackend(svc, cas.Load, cas.Store)

	vm2.SetInferenceBackend(backend)
	n.inferenceExecutor = executor
	log.Info("AI inference precompile backend enabled",
		"address", vm2.AIInferenceAddress.Hex(),
		"funcName", n.config.AICfg.Inference.FuncName,
		"fuelLimit", n.config.AICfg.Inference.FuelLimit,
	)
}

// mobileSelfIdentity returns a stable per-node identity for CohortCoordinator's
// cross-node cert/index announcements. Prefers Etherbase (the same identity
// every other N42 subsystem uses), since it needs no new derivation and
// stays consistent if the operator inspects logs/metrics across subsystems.
// Falls back to a hash of this node's libp2p peer ID for a pure follower
// with no configured account/keystore — startMobileVerify explicitly runs
// on non-miner nodes too, so Etherbase() erroring here must not be fatal.
// The value is never used for anything security-critical (only as a
// dedup/reporter tag in the cohort-merge gossip protocol), so an unstable
// fallback across restarts is a non-issue: it only ever needs to be stable
// for the lifetime of one run.
func (n *Node) mobileSelfIdentity() types.Address {
	if eb, err := n.Etherbase(); err == nil {
		return eb
	}
	if n.p2p != nil {
		h := crypto.Keccak256([]byte(n.p2p.PeerID().String()))
		var addr types.Address
		copy(addr[:], h[:20])
		return addr
	}
	return types.Address{}
}

// startMobileVerify assembles the mobile attestation packet pipeline
// (docs/mobile-attestation-design.md §4-5a): a rolling-window cache of
// encoded StreamPackets, a gossip service distributing them across the
// IDC fleet, and — when this node mines — the worker sink that produces
// a packet for every block this node seals. Disabled by default;
// consensus paths are untouched either way.
func (n *Node) startMobileVerify() error {
	if !n.config.MobileVerifyCfg.Enabled {
		return nil
	}
	cache := mobileverify.NewPacketCache(n.config.MobileVerifyCfg.PacketWindow)
	topic := fmt.Sprintf(p2p.MobilePacketTopicFormat, utils.ToBytes4(n.p2pGenesisHash[:]))
	if n.p2p != nil {
		topic += n.p2p.Encoding().ProtocolSuffix()
	}
	svc := mobileverify.NewPacketService(cache, n.p2p, topic)
	if n.config.ChainCfg.IsProfile1() {
		// AM36: forward a packet only after it decodes and self-certifies.
		svc.EnableGossipValidation()
	}
	svc.SetHeadNumber(func() uint64 {
		if head := n.blockChain.CurrentBlock(); head != nil && head.Number64() != nil {
			return head.Number64().Uint64()
		}
		return 0
	})

	// Swarm distribution (design §5b target form): seed cached packets on
	// the BitTorrent bridge when both this pipeline and the torrent client
	// are enabled. Reuses the same bridge/client as eth-el cold-segment
	// distribution. Seeding is best-effort; failure never blocks the cache
	// or gossip. Wired before Start so the receive loop seeds inbound too.
	if n.config.MobileVerifyCfg.TorrentEnabled && n.config.TorrentDistCfg.Enabled {
		client, err := dtorrent.NewClient(&n.config.TorrentDistCfg)
		if err != nil {
			log.Error("mobileverify: torrent client init failed", "err", err)
		} else {
			client.Start()
			n.mobileTorrentClient = client
			bridge := dtorrent.NewBridge(client)
			svc.SetSeeder(&torrentPacketSeeder{bridge: bridge, pieceSize: n.config.TorrentDistCfg.PieceSize},
				int(n.config.MobileVerifyCfg.PacketWindow))
			log.Info("mobileverify: swarm seeding enabled")
		}
	}

	if n.p2p != nil {
		if err := svc.Start(); err != nil {
			// On a mining node with a scheduled MobileAnchor fork, a failed
			// mobileverify start means the registry/root provider below is never
			// wired, so post-fork the leader would stamp a nil MobileRegistryRoot
			// that every follower rejects. That is the exact state the pre-start
			// guard exists to prevent — make it fatal here too, not a log line.
			if n.config.NodeCfg.Miner && n.config.ChainCfg != nil && n.config.ChainCfg.HasMobileAnchor() {
				return fmt.Errorf("mobileverify packet service failed to start on a MobileAnchor mining node: %w", err)
			}
			log.Error("mobileverify: packet service failed to start", "err", err)
			return nil
		}
	}
	n.mobilePacketService = svc

	if n.miner != nil {
		n.miner.SetMobilePacketSink(func(pkt *evmsdk.StreamPacket, blockNumber uint64) {
			if err := svc.PublishLocal(pkt, blockNumber); err != nil {
				log.Warn("mobileverify: packet publish failed", "number", blockNumber, "err", err)
			}
		})
	}

	// Receipt intake: registry + collection windows + certificate store
	// (design §3, §5c, §6). The header lookup pins receipts to blocks this
	// node actually has — no allocation for arbitrary hashes.
	n.mobileRegistry = mobileverify.NewRegistry()
	n.mobileCertStore = mobileverify.NewCertStore(n.config.MobileVerifyCfg.CertBlocks)

	// Phase 6c (n42 native chain): supply the committed accumulator root the
	// leader stamps into the header when the MobileAnchor fork is active.
	// Dormant while MobileAnchorTime is nil (eth-el, and any n42 chainspec that
	// has not activated it) — the stamp only happens under IsMobileAnchor.
	if n.miner != nil {
		reg := n.mobileRegistry
		n.miner.SetMobileAnchorRoot(func() *types.Hash {
			root := reg.Root()
			return &root
		})
	}
	lookup := func(hash types.Hash) (uint64, bool) {
		var number uint64
		var ok bool
		_ = n.db.View(context.Background(), func(tx kv.Tx) error {
			if num := rawdb.ReadHeaderNumber(tx, hash); num != nil {
				number, ok = *num, true
			}
			return nil
		})
		return number, ok
	}
	// Block-height-coordinated cross-node cohort merge (replaces the earlier
	// per-node wall-clock WindowManager): at up to hundreds of IDC nodes, a
	// phone submitting to "any one node" meant every block could produce as
	// many small, unrelated certs as nodes that happened to receive a
	// submission — routing fragmentation, not the receipts-root divergence
	// the alarm pipeline exists to catch. CohortCoordinator merges every
	// node's cohort into one certificate per genuine outcome, using block
	// height (not each node's own clock) as the coordination primitive.
	n.mobileCohort = mobileverify.NewCohortCoordinator(
		n.mobileRegistry, lookup, n.mobileCertStore,
		n.mobileSelfIdentity(), mobileverify.DefaultCohortConfig(),
	)

	// Divergence alarms (design §6): a genuine post-merge multi-root outcome
	// lands in a bounded ring exposed via the status/RPC surface.
	n.mobileAlarms = mobileverify.NewAlarmBuffer(256)
	n.mobileCohort.SetDivergenceSink(n.mobileAlarms.Record)

	// Height is the shared clock every node's CohortCoordinator advances on
	// — wired generically through BlockChain so this package stays decoupled
	// from mobileverify (see SetOnBlockCommitted's doc comment).
	if realBC, ok := n.blockChain.(*internal.BlockChain); ok {
		// Off the commit path: the hook runs on the HotStuff output loop,
		// and a cohort cascade does gossip and certificate work.
		n.mobileCohortHook = mobileverify.NewAsyncHeightHook(n.mobileCohort.OnBlockCommitted)
		realBC.SetOnBlockCommitted(n.mobileCohortHook.Notify)
	}

	// Cross-node cohort-merge gossip: index announcements (pre-aggregation
	// conflict exclusion) and cert announcements (the disjoint per-node
	// certs actually being merged). Both topics are cheap, best-effort
	// traffic — same lightweight scoring as the packet/registration topics.
	digest := utils.ToBytes4(n.p2pGenesisHash[:])
	cohortIndexTopic := fmt.Sprintf(p2p.MobileCohortIndexTopicFormat, digest)
	cohortRevealTopic := fmt.Sprintf(p2p.MobileCohortRevealTopicFormat, digest)
	cohortCertTopic := fmt.Sprintf(p2p.MobileCohortCertTopicFormat, digest)
	if n.p2p != nil {
		cohortIndexTopic += n.p2p.Encoding().ProtocolSuffix()
		cohortRevealTopic += n.p2p.Encoding().ProtocolSuffix()
		cohortCertTopic += n.p2p.Encoding().ProtocolSuffix()
	}
	// Layer 2C: raise the reconciliation ban threshold to f+1 distinct
	// authenticated reporters, so a single malicious validator can no longer
	// manufacture a ban. Derived DYNAMICALLY at each reconcile from the live
	// validator set: startMobileVerify runs during node startup, before the
	// HotStuff validator set is populated, so a one-shot read here would be nil
	// (or an empty set) and leave the threshold stuck at the floor of 2 instead
	// of f+1 on a larger fleet. The closure re-reads the set each time and falls
	// back to the safe default (2) off HotStuff or before the set exists.
	n.mobileCohort.SetBanThresholdFn(func() int {
		if vs := resolveBridgeValidatorSet(n.engine); vs != nil {
			return int(vs.FaultTolerance()) + 1
		}
		return 2
	})
	// Layer 2B: log reporters caught committing to a device index without a
	// valid proof-of-possession reveal (replay/fabrication attempts). These
	// are attributable to an authenticated validator and never counted toward
	// a ban — surfacing them is the accountability hook.
	n.mobileCohort.SetMisbehaviorSink(func(r mobileverify.MisbehaviorReport) {
		log.Warn("mobileverify: cohort reporter failed proof-of-possession reveal",
			"block", r.BlockNumber, "reporter", r.Reporter)
	})
	cohortSign, cohortVerify, authErr := n.buildCohortAuth()
	if authErr != nil {
		// Fail closed on a cohort participant: a mining node that gossips
		// announcements without authentication lets any peer spoof reporters and
		// manufacture bans (Layer 1's exact threat). Refuse to start rather than
		// run fail-open. Non-mining/legacy nodes fall through to a Warn.
		if n.config.NodeCfg.Miner {
			return fmt.Errorf("mobileverify: cohort reporter authentication unavailable on a mining node: %w", authErr)
		}
		log.Warn("mobileverify: cohort reporter authentication disabled", "err", authErr)
	}
	cohortRelay := mobileverify.NewCohortRelayWithAuth(n.mobileCohort, cohortPublisher(n.p2p), n.mobileRegistry, cohortIndexTopic, cohortRevealTopic, cohortCertTopic, cohortSign, cohortVerify)
	if n.p2p != nil {
		if err := cohortRelay.Start(); err != nil {
			log.Error("mobileverify: cohort relay failed to start", "err", err)
		}
	}
	n.mobileCohortRelay = cohortRelay

	// Registration replication (design §3): gossip new registrations across
	// the fleet so every node holds the same pending batch by epoch commit.
	regTopic := fmt.Sprintf(p2p.MobileRegistrationTopicFormat, utils.ToBytes4(n.p2pGenesisHash[:]))
	if n.p2p != nil {
		regTopic += n.p2p.Encoding().ProtocolSuffix()
	}
	regSvc := mobileverify.NewRegistrationService(n.mobileRegistry, n.p2p, regTopic)
	if n.config.ChainCfg.IsProfile1() {
		// AM36: forward an announcement only after it decodes.
		regSvc.EnableGossipValidation()
	}
	if n.p2p != nil {
		if err := regSvc.Start(); err != nil {
			log.Error("mobileverify: registration replication failed to start", "err", err)
		}
	}
	n.mobileRegService = regSvc

	// Epoch committer (design §3): periodically folds pending into the
	// committed accumulator and advances the on-chain-anchorable root. Each
	// commit persists the root to the anchor log (design §3.3) — a durable,
	// cross-checkable record; the state-root-committed anchor is the deferred
	// consensus-path step.
	n.mobileCommitter = mobileverify.NewEpochCommitter(n.mobileRegistry,
		time.Duration(n.config.MobileVerifyCfg.CollectWindowSec)*time.Second)
	// Continue the durable epoch sequence across restarts. The registry member
	// snapshot still needs its own persistence path (reported by the audit), but
	// a restart must at least not overwrite anchor records starting again at 1.
	var mobileEpoch uint64
	if err := n.db.View(context.Background(), func(tx kv.Tx) error {
		recent, err := rawdb.RecentMobileAnchors(tx, 1)
		if err != nil {
			return err
		}
		if len(recent) == 1 {
			mobileEpoch = recent[0].Epoch
		}
		return nil
	}); err != nil {
		log.Warn("mobileverify: failed to restore anchor epoch", "err", err)
	}
	n.mobileCommitter.SetOnCommit(func(root types.Hash, _ int) {
		mobileEpoch++
		var head uint64
		if cur := n.blockChain.CurrentBlock(); cur != nil {
			head = cur.Number64().Uint64()
		}
		if err := n.db.Update(context.Background(), func(tx kv.RwTx) error {
			return rawdb.WriteMobileAnchor(tx, rawdb.MobileAnchorRecord{
				Epoch: mobileEpoch, Root: root, HeadBlock: head, TimeMs: mobileverify.NowMs(),
			})
		}); err != nil {
			log.Warn("mobileverify: anchor persist failed", "epoch", mobileEpoch, "err", err)
		}
	})
	n.mobileCommitter.Start()

	// Phone-facing HTTP surface — its own listener, never the RPC ports.
	if addr := n.config.MobileVerifyCfg.HTTPAddr; addr != "" {
		httpSrv := mobileverify.NewHTTPServer(addr, n.mobileRegistry, svc, n.mobileCohort, n.mobileCertStore)
		httpSrv.SetAlarms(n.mobileAlarms)
		httpSrv.SetHead(func() (uint64, types.Hash, bool) {
			head := n.blockChain.CurrentBlock()
			if head == nil || head.Number64() == nil {
				return 0, types.Hash{}, false
			}
			return head.Number64().Uint64(), head.Hash(), true
		})
		// Sybil gate (design §7 item 2): registration proof-of-work. A device
		// attestor (Play Integrity / DeviceCheck adapter) can be wired here
		// once an operator supplies one; the HTTP gate is already in place.
		httpSrv.SetRegisterPoWBits(n.config.MobileVerifyCfg.RegisterPoWBits)
		if err := httpSrv.Start(); err != nil {
			log.Error("mobileverify: http server failed to start", "err", err)
		} else {
			n.mobileHTTPServer = httpSrv
		}
	}

	log.Info("Mobile attestation pipeline enabled",
		"window", n.config.MobileVerifyCfg.PacketWindow, "topic", topic,
		"producer", n.miner != nil, "http", n.config.MobileVerifyCfg.HTTPAddr)
	return nil
}

func (n *Node) startDistributedRuntime() {
	if !n.runtimePlan.startDistributed {
		return
	}
	if n.config.CoprocessorCfg.Enabled {
		svc, err := dcoprocessor.NewService(&n.config.CoprocessorCfg)
		if err != nil {
			log.Error("Failed to create coprocessor service", "err", err)
		} else {
			n.coprocessorService = svc
			svc.Start()
			log.Info("ZK coprocessor service enabled",
				"tier", n.config.CoprocessorCfg.DefaultVerificationTier,
				"marketplace", n.config.CoprocessorCfg.EnableMarketplace,
			)
			n.startCoprocessorProvider(svc)
		}
	}
	// Log compute engine availability (engines are started on-demand by coprocessor).
	cc := &n.config.ComputeCfg
	if cc.WASMEnabled || cc.BatchEnabled || cc.InferenceEnabled {
		log.Info("Distributed compute engines configured",
			"wasm", cc.WASMEnabled,
			"batch", cc.BatchEnabled,
			"inference", cc.InferenceEnabled,
		)
	}
	if n.config.MessagingCfg.Enabled {
		n.messagingService = dmessaging.NewService(&n.config.MessagingCfg)
		n.messagingService.Start()

		// Wire P2P relay if enabled and P2P layer is available.
		relayOnProfile1 := n.config.MessagingCfg.P2PRelayEnabled && n.config.ChainCfg.IsProfile1()
		if relayOnProfile1 {
			// The /n42/msg/shard topics are not G2 topics: a Profile-1 node
			// does not subscribe to them (AM34 item 4), so it cannot relay.
			log.Warn("Messaging P2P relay is not available on a Profile-1 chain; running local-only")
		}
		if n.config.MessagingCfg.P2PRelayEnabled && n.p2p != nil && !relayOnProfile1 {
			relay := dmessaging.NewRelay(&n.config.MessagingCfg, n.messagingService, n.p2p, nil)
			if err := relay.Start(); err != nil {
				log.Error("Failed to start messaging relay", "err", err)
			} else {
				n.messagingService.SetRelay(relay)
			}
		}

		log.Info("Messaging service enabled",
			"relay", n.config.MessagingCfg.P2PRelayEnabled,
			"encryption", n.config.MessagingCfg.EncryptionEnabled,
			"rln", n.config.MessagingCfg.RLNEnabled,
			"persistence", n.config.MessagingCfg.PersistenceEnabled,
			"groups", n.config.MessagingCfg.GroupsEnabled,
			"stream", n.config.MessagingCfg.StreamServerEnabled,
			"did", n.config.MessagingCfg.DIDEnabled,
		)
	}
	if n.config.StorageCfg.Enabled {
		n.storageBridge = dstorage.NewBridge(&n.config.StorageCfg)
		n.storageBridge.Start()

		// Build UniversalResolver with all available backends.
		contentBridge := dstorage.NewContentBridge(n.storageBridge.IPFSClient(), false)
		ed2kBridge := dstorageEd2k.NewBridge()
		// CAS callback reads from MDBX ContentStore table; nil if not available.
		var casGet func([32]byte) ([]byte, error)
		if n.db != nil {
			casGet = func(hash [32]byte) ([]byte, error) {
				rtx, err := n.db.BeginRo(context.Background())
				if err != nil {
					return nil, err
				}
				defer rtx.Rollback()
				return rtx.GetOne(modules.ContentStore, hash[:])
			}
		}
		n.storageResolver = dstorage.NewUniversalResolver(
			n.storageBridge,
			nil, // torrent bridge (requires running client, optional)
			ed2kBridge,
			contentBridge,
			casGet,
		)
		log.Info("Storage bridge + universal resolver enabled")
	}
	if n.config.NotifyCfg.Enabled {
		n.notifyService = dnotify.NewService(&n.config.NotifyCfg)
		n.notifyService.Start()
		log.Info("Push notification service enabled")
	}
}

// startCoprocessorProvider opts this node in as a resident compute provider
// (CoprocessorCfg.ProviderEnabled): register the configured identity with
// stake and WASM capability, then serve claimable tasks with the built-in
// wazero engine. The serve loop lives under the coprocessor service's
// lifecycle, so Stop() tears it down and closes the engine.
func (n *Node) startCoprocessorProvider(svc *dcoprocessor.Service) {
	cfg := &n.config.CoprocessorCfg
	if !cfg.ProviderEnabled {
		return
	}
	if !types.IsHexAddress(cfg.ProviderAddress) {
		log.Error("Coprocessor provider disabled: invalid provider_address", "addr", cfg.ProviderAddress)
		return
	}
	addr := types.HexToAddress(cfg.ProviderAddress)
	if err := svc.RegisterProvider(addr, cfg.ProviderStakeWei, []dcoprocessor.Capability{dcoprocessor.CapWASM}); err != nil {
		log.Error("Coprocessor provider disabled: registration failed", "err", err)
		return
	}
	engine := dwasm.NewEngine(dwasm.NewWazeroRuntime(context.Background()), 64, cfg.TaskTimeoutSec, 1.0)
	prov := dcoprocessor.NewReferenceProvider(svc, addr, engine, cfg.ProviderEntryPoint)
	svc.AttachProvider(prov, time.Duration(cfg.ProviderPollSec)*time.Second, cfg.ProviderGasLimit, func() {
		_ = engine.Close(context.Background())
	})
}

func (n *Node) startBridgeRuntime() {
	if !n.runtimePlan.startBridgeRuntime {
		return
	}
	bridgeCtx, bridgeCancel := context.WithCancel(n.ctx)
	n.bridgeCancel = bridgeCancel
	bcfg := &n.config.BridgeCfg

	var sp1Client *zkprover.SP1ProverClient
	if bcfg.SP1Endpoint != "" || bcfg.SP1GuestBinary != "" {
		sp1Client = zkprover.NewSP1ProverClient(bcfg.SP1Endpoint, bcfg.SP1GuestBinary, "")
	}
	headerProver := bridge.NewHeaderChainProver(sp1Client)

	var submitter bridge.ProofSubmitter
	if bcfg.EthRPCEndpoint != "" && bcfg.VerifierAddress != "" {
		var err error
		submitter, err = bridge.NewETHSubmitter(
			bcfg.EthRPCEndpoint,
			types.HexToAddress(bcfg.VerifierAddress),
			n.etherbase)
		if err != nil {
			log.Warn("Bridge ETH submitter creation failed", "err", err)
		}
	}

	pubCfg := &bridge.PublisherConfig{
		BatchSize:    bcfg.PublisherBatchSize,
		PollInterval: bcfg.PublisherPollInterval,
		StartBlock:   bcfg.PublisherStartBlock,
	}
	n.bridgePublisher = bridge.NewBridgePublisher(n.blockChain, resolveBridgeValidatorSet(n.engine), headerProver, submitter, pubCfg)
	go func() {
		if err := n.bridgePublisher.Run(bridgeCtx); err != nil && err != context.Canceled {
			log.Warn("Bridge publisher stopped", "err", err)
		}
	}()

	var hyperlane bridge.HyperlaneDispatcher
	if bcfg.HyperlaneEnabled && bcfg.HyperlaneMailbox != "" {
		var err error
		hyperlane, err = bridge.NewHyperlaneMailboxBinding(
			fmt.Sprintf("http://127.0.0.1:%s", n.config.NodeCfg.HTTPPort),
			types.HexToAddress(bcfg.HyperlaneMailbox),
			bcfg.HyperlaneN42Domain,
			n.etherbase)
		if err != nil {
			log.Warn("Hyperlane dispatcher creation failed", "err", err)
		}
	}

	var ethLC *bridge.EthLightClient
	if bcfg.EthLightClientEnabled && bcfg.EthBeaconEndpoint != "" {
		blsVerifier := &bridge.BLSVerifierImpl{}
		lcCfg := &bridge.EthLightClientConfig{}
		var err error
		ethLC, err = bridge.NewEthLightClient(lcCfg, blsVerifier)
		if err != nil {
			log.Warn("ETH light client creation failed (need bootstrap data)", "err", err)
		} else {
			fetcher := bridge.NewBeaconFetcher(bcfg.EthBeaconEndpoint, ethLC, 12*time.Second)
			go func() {
				if err := fetcher.Run(bridgeCtx); err != nil && err != context.Canceled {
					log.Warn("Beacon fetcher stopped", "err", err)
				}
			}()
		}
	}

	var stateProver bridge.StateProverFunc
	if realBC, ok := n.blockChain.(*internal.BlockChain); ok {
		if jmtCommit := realBC.JMTCommitment(); jmtCommit != nil {
			tree := jmtCommit.Tree()
			stateProver = func(key []byte) (*bridge.StateInclusionProof, error) {
				current := n.blockChain.CurrentBlock()
				if current == nil {
					return nil, fmt.Errorf("no current block")
				}
				stateRoot := types.Hash(current.StateRoot())
				return bridge.ProveStateInclusion(tree, stateRoot, key)
			}
		}
	}

	n.bridgeRouter = bridge.NewZKRouter(
		n.bridgePublisher, hyperlane, ethLC, stateProver, nil)

	bridgeAPI := api.NewBridgeAPI(n.bridgeRouter)
	n.rpcAPIs = append(n.rpcAPIs, bridgeAPI.APIs()...)

	log.Info("Cross-chain bridge enabled",
		"ethRPC", bcfg.EthRPCEndpoint,
		"hyperlane", bcfg.HyperlaneEnabled)
}

// getAPIs return two sets of APIs, both the ones that do not require
// authentication, and the complete set
func (n *Node) getAPIs() (unauthenticated, all []jsonrpc.API) {
	for _, api := range n.rpcAPIs {
		if !api.Authenticated {
			unauthenticated = append(unauthenticated, api)
		}
	}
	return unauthenticated, n.rpcAPIs
}

func (n *Node) startInProc() error {
	for _, api := range n.rpcAPIs {
		if err := n.inprocHandler.RegisterName(api.Namespace, api.Service); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) stopInProc() {
	n.inprocHandler.Stop()
}

func (n *Node) openDataDir(cfg *conf.Config) error {
	if cfg.NodeCfg.DataDir == "" {
		return nil // ephemeral
	}

	if err := os.MkdirAll(cfg.NodeCfg.DataDir, 0700); err != nil {
		return err
	}
	// Lock the instance directory to prevent concurrent use by another instance as well as
	// accidental use of the instance directory as a database.
	n.dirLock = flock.New(filepath.Join(cfg.NodeCfg.DataDir, "LOCK"))

	if locked, err := n.dirLock.TryLock(); err != nil {
		return err
	} else if !locked {
		return ErrDatadirUsed
	}
	return nil
}

func (n *Node) closeDataDir() {
	// Release instance directory lock.
	if n.dirLock != nil && n.dirLock.Locked() {
		n.dirLock.Unlock()
		n.dirLock = nil
	}
}

// obtainJWTSecret loads the jwt-secret, either from the provided config,
// or from the default location. If neither of those are present, it generates
// a new secret and stores to the default location.
func (n *Node) obtainJWTSecret(cliParam string) ([]byte, error) {
	fileName := cliParam
	if len(fileName) == 0 {
		// no path provided, use default
		fileName = path.Join(n.config.NodeCfg.DataDir, datadirJWTKey)
	}
	// try reading from file
	if data, err := os.ReadFile(fileName); err == nil {
		jwtSecret, err := hexutil.Decode(strings.TrimSpace(string(data)))
		if err != nil {
			return nil, pkgerrors.Wrap(err, fmt.Sprintf("failed to decode hex (%s) string", strings.TrimSpace(string(data))))
		}
		if len(jwtSecret) == 32 {
			log.Info("Loaded JWT secret file", "path", fileName, "crc32", fmt.Sprintf("%#x", crc32.ChecksumIEEE(jwtSecret)))
			return jwtSecret, nil
		}
		log.Error("Invalid JWT secret", "path", fileName, "length", len(jwtSecret))
		return nil, errors.New("invalid JWT secret")
	}
	// Need to generate one
	jwtSecret := make([]byte, 32)
	if _, err := rand.Read(jwtSecret); err != nil {
		return nil, fmt.Errorf("failed to generate JWT secret: %w", err)
	}

	if err := os.WriteFile(fileName, []byte(hexutil.Encode(jwtSecret)), 0600); err != nil {
		return nil, err
	}
	log.Info("Generated JWT secret", "path", fileName)
	return jwtSecret, nil
}

func (n *Node) startRPC() error {
	openAPIs, allAPIs := n.getAPIs()

	if err := n.startInProc(); err != nil {
		return err
	}

	// IPC endpoint: constructed at NewNode but never started, so --ipcpath was a
	// silent no-op (clients hitting <datadir>/n42.ipc got connection refused).
	// Serve the full API set over the local socket; empty IPCPath disables it.
	if n.config.NodeCfg.IPCPath != "" {
		if err := n.ipc.start(n.rpcAPIs); err != nil {
			log.Warn("IPC endpoint failed to start", "err", err)
		}
	}

	// Create rate limiter if configured
	var rl *jsonrpc.RateLimiter
	if n.config.NodeCfg.HTTPRateLimit > 0 {
		burst := n.config.NodeCfg.HTTPRateLimitBurst
		if burst <= 0 {
			burst = n.config.NodeCfg.HTTPRateLimit * 2
		}
		cfg := jsonrpc.DefaultRateLimitConfig()
		cfg.RequestsPerSecond = n.config.NodeCfg.HTTPRateLimit
		cfg.BurstSize = burst
		rl = jsonrpc.NewRateLimiter(cfg)
		n.rateLimiter = rl
		log.Info("RPC rate limiting enabled", "rps", n.config.NodeCfg.HTTPRateLimit, "burst", burst)
	}

	// Set health provider on all HTTP servers
	hp := &nodeHealthProvider{node: n}
	n.http.healthProvider = hp
	n.httpAuth.healthProvider = hp

	if n.config.NodeCfg.HTTP {
		httpModules := resolveHTTPModules(n.config.NodeCfg.HTTPApi, n.rpcAPIs, resolveConsensusRuntimePlan(n.engine))
		config := httpConfig{
			CorsAllowedOrigins: utils.SplitAndTrim(n.config.NodeCfg.HTTPCors),
			Vhosts:             []string{"*"},
			Modules:            httpModules,
			prefix:             "",
			rateLimiter:        rl,
		}
		port, _ := strconv.Atoi(n.config.NodeCfg.HTTPPort)
		if err := n.http.setListenAddr(n.config.NodeCfg.HTTPHost, port); err != nil {
			return err
		}
		// Public HTTP must only ever see unauthenticated APIs. Passing the full
		// set here made the API Authenticated flag a no-op for this endpoint:
		// the JWT-only namespaces (engine, coprocessor, hotstuff admin) were
		// servable to anyone who put them in --http.api.
		if err := n.http.enableRPC(openAPIs, config); err != nil {
			return err
		}
		if err := n.http.start(); err != nil {
			return err
		}

		// GraphQL API
		if n.config.NodeCfg.GraphQL.Enabled {
			gqlHandler := graphql.New(n.api)
			endpoint := n.config.NodeCfg.GraphQL.EffectiveEndpoint()
			n.http.mux.Handle(endpoint, gqlHandler)
			log.Info("GraphQL endpoint enabled", "endpoint", endpoint)
		}

		// Consensus REST + explorer page, on the same HTTP port, enabled when
		// "n42" is present in --http.api (alongside the n42_* JSON-RPC methods).
		// Pool config (for committee/verify routes) comes from N42_BLS_POOL_* env.
		for _, m := range httpModules {
			if m == "n42" {
				restSrv := consensusrest.NewServer(n.db, consensusrest.ConfigFromEnv())
				n.http.mux.Handle("/n42/consensus/v1/", restSrv.Handler())
				n.http.mux.Handle("/n42/explorer", consensusrest.ExplorerHandler())
				log.Info("Consensus REST + explorer enabled", "rest", "/n42/consensus/v1/", "explorer", "/n42/explorer")
				break
			}
		}
	}

	// Configure WebSocket.
	if n.config.NodeCfg.WS {
		port, _ := strconv.Atoi(n.config.NodeCfg.WSPort)
		if err := n.ws.setListenAddr(n.config.NodeCfg.WSHost, port); err != nil {
			return err
		}
		config := wsConfig{
			Modules:     utils.SplitAndTrim(n.config.NodeCfg.WSApi),
			Origins:     utils.SplitAndTrim(n.config.NodeCfg.WSOrigins),
			prefix:      "",
			jwtSecret:   []byte{},
			rateLimiter: n.rateLimiter, // share the HTTP per-IP limiter; bounds WS upgrades
		}
		if err := n.ws.enableWS(openAPIs, config); err != nil {
			return err
		}
		if err := n.ws.start(); err != nil {
			return err
		}
	}

	// Configure authenticated API
	if len(openAPIs) != len(allAPIs) && n.config.NodeCfg.AuthRPC {
		jwtSecret, err := n.obtainJWTSecret(n.config.NodeCfg.JWTSecret)
		if err != nil {
			return err
		}
		config := httpConfig{
			CorsAllowedOrigins: utils.SplitAndTrim(n.config.NodeCfg.HTTPCors),
			Vhosts:             []string{"*"},
			Modules:            authenticatedModules(allAPIs),
			prefix:             "",
			jwtSecret:          jwtSecret,
		}

		if err := n.httpAuth.setListenAddr(n.config.NodeCfg.AuthAddr, n.config.NodeCfg.AuthPort); err != nil {
			return err
		}
		if err := n.httpAuth.enableRPC(n.rpcAPIs, config); err != nil {
			return err
		}
		if err := n.httpAuth.start(); err != nil {
			return err
		}
	}

	return nil
}

func (n *Node) stopRPC() {
	n.http.stop()
	n.httpAuth.stop()
	n.ws.stop()
	n.ipc.stop()
	n.stopInProc()
	if n.rateLimiter != nil {
		n.rateLimiter.Stop()
	}
}

// InstanceDir retrieves the instance directory used by the protocol stack.
func (n *Node) InstanceDir() string {
	return n.config.NodeCfg.DataDir
}

func (n *Node) Close() error {
	n.startStopLock.Lock()
	defer n.startStopLock.Unlock()

	n.lock.Lock()
	state := n.state
	n.lock.Unlock()
	switch state {
	case initializingState:
		// The node was never started.
		return n.doClose(nil)
	case runningState:
		// The node was started, release resources acquired by Start().
		var errs []error
		if err := n.stopServices(); err != nil {
			errs = append(errs, err...)
		}
		return n.doClose(errs)
	case closedState:
		return ErrNodeStopped
	default:
		return fmt.Errorf("node is in unknown state %d", state)
	}
}

// namedCloser pairs a human-readable service name with its shutdown function.
// A nil return from closer indicates the service stopped without error.
type namedCloser struct {
	name   string
	closer func() error
}

// stopServices terminates running services, RPC and p2p networking.
// It is the inverse of Start. Services are stopped in dependency order:
// consumers first, then infrastructure layers (blockchain, P2P) last.
func (n *Node) stopServices() []error {
	// Cancel the node context first so all background goroutines receive
	// the shutdown signal before we begin stopping services sequentially.
	if n.cancel != nil {
		n.cancel()
	}

	var errs []error

	services := []namedCloser{
		// 1. RPC services (depends on everything, stop first)
		{"RPC services", func() error { n.stopRPC(); return nil }},
		// 2a. gRPC KV server
		{"gRPC KV server", func() error {
			if n.grpcServer != nil {
				n.grpcServer.GracefulStop()
			}
			return nil
		}},
		// 2b. web3:// gateway
		{"web3 gateway", func() error {
			if n.web3Gateway != nil {
				n.web3Gateway.Stop()
			}
			return nil
		}},
		// 2c. AI services
		{"AI wallet", func() error {
			n.walletService = nil
			return nil
		}},
		{"AI safety + coord", func() error {
			n.attestationService = nil
			n.trainingProver = nil
			n.dataGovernance = nil
			n.agentRegistry = nil
			return nil
		}},
		{"AI inference", func() error {
			if n.inferenceExecutor != nil {
				if err := n.inferenceExecutor.Close(context.Background()); err != nil {
					log.Warn("AI inference executor close failed", "err", err)
				}
				n.inferenceExecutor = nil
			}
			return nil
		}},
		{"Mobile attestation", func() error {
			if n.mobileHTTPServer != nil {
				n.mobileHTTPServer.Stop()
				n.mobileHTTPServer = nil
			}
			if n.mobileRegService != nil {
				n.mobileRegService.Stop()
				n.mobileRegService = nil
			}
			if n.mobileCommitter != nil {
				n.mobileCommitter.Stop() // final commit drains pending
				n.mobileCommitter = nil
			}
			// The hook first: its callback cascades the cohort, which
			// gossips through the relay. Stop waits at most 5 s.
			if n.mobileCohortHook != nil {
				n.mobileCohortHook.Stop()
				n.mobileCohortHook = nil
			}
			if n.mobileCohortRelay != nil {
				n.mobileCohortRelay.Stop()
				n.mobileCohortRelay = nil
			}
			if n.mobileCohort != nil {
				n.mobileCohort.Stop()
				n.mobileCohort = nil
			}
			if n.mobilePacketService != nil {
				n.mobilePacketService.Stop()
				n.mobilePacketService = nil
			}
			if n.mobileTorrentClient != nil {
				n.mobileTorrentClient.Stop()
				n.mobileTorrentClient = nil
			}
			return nil
		}},
		// 2d. Cross-chain bridge
		{"Bridge", func() error {
			if n.bridgeCancel != nil {
				n.bridgeCancel()
			}
			if n.bridgeRouter != nil {
				n.bridgeRouter.Close()
				n.bridgeRouter = nil
			}
			n.bridgePublisher = nil
			return nil
		}},
		// 2e. Distributed infrastructure
		{"Distributed services", func() error {
			if n.ddnGateway != nil {
				n.ddnGateway.Stop()
			}
			if n.ddnSigner != nil {
				n.ddnSigner.Close()
			}
			// The repair reads through the tail tier's resolver and writes
			// the table: let it stop (the context is cancelled) first.
			if n.txLookupRepair != nil {
				<-n.txLookupRepair
			}
			// Before the database closes: the sealer may be mid-write.
			if n.txIndexer != nil {
				n.txIndexer.Stop()
			}
			// NOTE: the era store is closed in its own late phase (after
			// Sync/P2P) — RPC and range-serving goroutines read it until
			// those services stop.
			if n.notifyService != nil {
				n.notifyService.Stop()
			}
			if n.messagingService != nil {
				n.messagingService.Stop()
			}
			n.storageResolver = nil
			if n.storageBridge != nil {
				n.storageBridge.Stop()
			}
			if n.coprocessorService != nil {
				n.coprocessorService.Stop()
			}
			return nil
		}},
		// 2e. OtterSync (stateless — just nil the reference)
		{"OtterSync", func() error {
			n.torrentsyncService = nil
			return nil
		}},
		// 2c. Deferred execution pipeline
		{"Deferred execution", func() error {
			if n.deferredPipeline != nil {
				n.deferredPipeline.Stop()
			}
			return nil
		}},
		// 2. Snapshot manager
		{"Snapshot manager", func() error {
			if n.snapshotMgr != nil {
				n.snapshotMgr.Stop()
			}
			return nil
		}},
		// 3. Pruner
		{"Pruner", func() error {
			if n.pruner != nil {
				n.pruner.Stop()
			}
			return nil
		}},
		// 3a. History backfiller — stopped before the DB closes; it holds no
		// state of its own, and a partial batch is simply rebuilt from the
		// marker, so an abrupt stop costs one batch of work and nothing else.
		{"History backfiller", func() error {
			if n.historyBackfiller != nil {
				n.historyBackfiller.Stop()
			}
			if n.historyGapBackfiller != nil {
				n.historyGapBackfiller.Stop()
			}
			return nil
		}},
		// 3b. History expirer
		{"History expirer", func() error {
			if n.historyExpirer != nil {
				n.historyExpirer.Stop()
			}
			return nil
		}},
		// 3c. Ingest server
		{"Ingest server", func() error {
			if n.ingestServer != nil {
				n.ingestServer.Stop()
			}
			return nil
		}},
		// 3d. Transaction generator
		{"Transaction generator", func() error {
			if n.txGenerator != nil {
				n.txGenerator.Stop()
			}
			return nil
		}},
		// 3d. Bundler service
		{"Bundler service", func() error {
			if n.bundlerService != nil {
				n.bundlerService.Stop()
			}
			return nil
		}},
		// 3e. PeerDAS service
		{"PeerDAS service", func() error {
			if n.peerdasService != nil {
				return n.peerdasService.Stop()
			}
			return nil
		}},
		// 3f. MCP server
		{"MCP server", func() error {
			if n.mcpServer != nil {
				return n.mcpServer.Stop()
			}
			return nil
		}},
		{"ZK prover", func() error {
			if n.zkProverService != nil {
				n.zkProverService.Stop()
			}
			return nil
		}},
		// 4. Miner
		{"Miner", func() error { n.miner.Close(); return nil }},
		// 4b. Backfill service (stop before sync services)
		{"Backfill sync", func() error {
			if n.backfillService != nil {
				n.backfillService.Stop()
			}
			return nil
		}},
		// 5. Checkpoint sync + Snap sync + Initial sync
		// Note: checkpointSync relies on node context cancellation (done above).
		{"Checkpoint sync", func() error {
			// Cancellation owns checkpoint shutdown; keep the pointer immutable
			// while the sync-startup goroutine observes it.
			return nil
		}},
		{"Snap sync", func() error { return n.snapSync.Stop() }},
		{"Initial sync", func() error { return n.is.Stop() }},
		// 6. Sync service (depends on P2P + blockchain, must stop before blockchain closes)
		{"Sync service", func() error { return n.sync.Stop() }},
		// 7. Transaction pool
		{"Transaction pool", func() error { return n.txspool.Stop() }},
		// 8. Deposit contract
		{"Deposit contract", func() error {
			if n.depositContract != nil {
				return n.depositContract.Stop()
			}
			return nil
		}},
		// 8b. HotStuff consensus service
		{"HotStuff service", func() error {
			if n.hotstuffService != nil {
				n.hotstuffService.Stop()
			}
			if n.hotstuffJournalDB != nil {
				n.hotstuffJournalDB.Close()
			}
			if n.hotstuffFollower != nil {
				n.hotstuffFollower.Stop()
			}
			return nil
		}},
		// 9. Consensus engine
		{"Consensus engine", func() error { return n.engine.Close() }},
		// 10. ExEx manager (stop extensions before blockchain closes)
		{"ExEx manager", func() error {
			if n.exexManager != nil {
				n.exexManager.Stop()
			}
			return nil
		}},
		// 10b. Snapshot journal (persist diff layers before blockchain closes)
		{"Snapshot journal", func() error {
			if realBC, ok := n.blockChain.(*internal.BlockChain); ok {
				if tree := realBC.SnapshotTree(); tree != nil {
					if err := tree.SaveJournal(); err != nil {
						log.Warn("Failed to save snapshot journal", "err", err)
					}
				}
			}
			return nil
		}},
		// 10c. Verkle tree flush (persist nodes before blockchain closes)
		{"Verkle flush", func() error {
			realBC, ok := n.blockChain.(*internal.BlockChain)
			if !ok {
				return nil
			}
			vc := realBC.VerkleCommitment()
			if vc == nil {
				return nil
			}
			nodes, bytes, err := vc.Flush()
			if err != nil {
				log.Warn("Failed to flush Verkle tree", "err", err)
			} else if nodes > 0 {
				log.Info("Verkle tree flushed on shutdown", "nodes", nodes, "bytes", bytes)
			}
			return nil
		}},
		// 10d. Release references to stateless helpers (no goroutines to stop)
		{"ZK verifier + stateless", func() error {
			n.zkVerifier = nil
			n.statelessValidator = nil
			return nil
		}},
		// 11. Blockchain (flush and close DB, after all consumers stopped)
		{"Blockchain", func() error { return n.blockChain.Close() }},
		// 11. OpenTelemetry tracing (flush remaining spans before network goes down)
		{"Tracing", func() error {
			if n.tracingShutdown != nil {
				return n.tracingShutdown(context.Background())
			}
			return nil
		}},
		// 12. P2P networking (transport layer, last to go)
		{"Ethereum devp2p", func() error {
			if n.devp2pServer != nil {
				n.devp2pServer.Stop()
				n.devp2pServer = nil
			}
			return nil
		}},
		{"P2P network", func() error { return n.p2p.Stop() }},
		// Era store LAST among readers' dependencies: sync/P2P/RPC serve
		// ancient reads until stopped; closing earlier would turn their
		// in-flight reads into spurious errors.
		{"Era store", func() error {
			if n.eraStore != nil {
				rawdb.SetAncientStore(nil)
				n.eraStore.Close()
				n.eraStore = nil
			}
			return nil
		}},
	}

	for i, svc := range services {
		log.PrintShutdownStep(i+1, len(services), svc.name)
		if err := svc.closer(); err != nil {
			errs = append(errs, err)
			log.PrintSubItem(fmt.Sprintf("%s stopped with error: %v", svc.name, err))
		}
	}
	if commitment.QMDBStateReadMode() == commitment.QMDBReadVerify {
		accounts, storage, compared := commitment.QMDBVerifyTotals()
		log.Info("qmdb verify final", "compared", compared, "accountMismatch", accounts, "storageMismatch", storage)
	}

	return errs
}

// doClose releases resources acquired by New(), collecting errors.
func (n *Node) doClose(errs []error) error {
	// Close databases. This needs the lock because it needs to
	// synchronize with OpenDatabase*.
	n.lock.Lock()
	n.state = closedState
	if n.db != nil {
		n.db.Close()
	}
	if n.frameDB != nil {
		rawdb.CloseFrameLog()
		rawdb.SetFrameStore(nil)
		n.frameDB.Close()
	}
	n.lock.Unlock()

	if err := n.accman.Close(); err != nil {
		errs = append(errs, err)
	}
	if n.keyDirTemp {
		if err := os.RemoveAll(n.keyDir); err != nil {
			errs = append(errs, err)
		}
	}

	// Release instance directory lock.
	n.closeDataDir()

	// Unblock n.Wait.
	close(n.shutDown)

	return errors.Join(errs...)
}

func (n *Node) Wait() {
	<-n.shutDown
}

// AccountManager retrieves the account manager used by the protocol stack.
func (n *Node) AccountManager() *accounts.Manager {
	return n.accman
}

// BlockChain returns the blockchain instance managed by this node.
func (n *Node) BlockChain() common.IBlockChain {
	return n.blockChain
}

func (n *Node) Database() kv.RwDB {
	return n.db
}

// getKeyStoreDir retrieves the key directory and will create
// and ephemeral one if necessary.
func getKeyStoreDir(conf *conf.NodeConfig) (string, bool, error) {
	keydir, err := conf.KeyDirConfig()
	if err != nil {
		return "", false, err
	}
	isEphemeral := false
	if keydir == "" {
		// There is no datadir.
		keydir, err = os.MkdirTemp("", "go-ethereum-keystore")
		isEphemeral = true
	}

	if err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(keydir, 0700); err != nil {
		return "", false, err
	}

	return keydir, isEphemeral, nil
}

func setAccountManagerBackends(stack *Node, conf *conf.NodeConfig) error {
	am := stack.AccountManager()
	keydir := stack.KeyStoreDir()
	scryptN := keystore.StandardScryptN
	scryptP := keystore.StandardScryptP
	if conf.UseLightweightKDF {
		scryptN = keystore.LightScryptN
		scryptP = keystore.LightScryptP
	}

	// Use EITHER external signer OR local signers to avoid duplicate accounts
	// and race conditions between the two backends.
	if conf.ExternalSigner != "" {
		log.Info("Using external signer", "endpoint", conf.ExternalSigner)
		extBackend, err := external.NewExternalBackend(conf.ExternalSigner)
		if err != nil {
			return fmt.Errorf("external signer at %s: %w", conf.ExternalSigner, err)
		}
		am.AddBackend(extBackend)
	} else {
		am.AddBackend(keystore.NewKeyStore(keydir, scryptN, scryptP))
	}

	return nil
}

// KeyStoreDir retrieves the key directory
func (n *Node) KeyStoreDir() string {
	return n.keyDir
}

func (n *Node) SetupMetrics(config conf.MetricsConfig) {
	if !config.Enable {
		return
	}

	// Register Go runtime and system-level metrics.
	nodeMetrics.RegisterSystemMetrics()

	// Attach lib/metrics' default Set to the registry this endpoint serves.
	// Without this the whole storage-layer family -- db_pgops{phase=...},
	// kvcache, txpool, layered, disk, mem -- is updated on every MDBX commit
	// (MdbxTx.Commit calls CollectMetrics unconditionally) and readable from
	// nowhere: lib/metrics.Setup is the only thing that registers that Set and
	// it has no callers. Registering here keeps one endpoint and one port
	// rather than starting the second HTTP server Setup would.
	prometheus.RegisterCollector(libmetrics.DefaultSet())

	if config.HTTP != "" {
		address := net.JoinHostPort(config.HTTP, strconv.Itoa(config.Port))
		log.Info("Enabling stand-alone metrics HTTP endpoint", "address", address)
		prometheus.Setup(address, log.Root())
	} else if config.Port != 0 {
		log.Warn("--metrics.port specified without --metrics.addr, metrics server will not start.")
	}
}

func (s *Node) Etherbase() (eb types.Address, err error) {
	s.lock.RLock()
	etherbase := s.etherbase
	s.lock.RUnlock()

	if etherbase != (types.Address{}) {
		return etherbase, nil
	}
	if wallets := s.AccountManager().Wallets(); len(wallets) > 0 {
		if accounts := wallets[0].Accounts(); len(accounts) > 0 {
			etherbase := accounts[0].Address

			s.lock.Lock()
			s.etherbase = etherbase
			s.lock.Unlock()

			log.Info("Etherbase automatically configured", "address", etherbase)
			return etherbase, nil
		}
	}
	return types.Address{}, errors.New("etherbase must be explicitly specified")
}

func OpenDatabase(ctx context.Context, cfg *conf.Config, logger log2.Logger, name string) (kv.RwDB, error) {
	if cfg.NodeCfg.DataDir == "" {
		return memdb.New(""), nil
	}

	if logger == nil {
		logger = log2.New()
	}

	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg

	// If layered DB is enabled, split into state + history databases.
	if cfg.LayeredDBCfg.Enable {
		return openLayeredDatabase(ctx, cfg, logger, name)
	}

	// Use hot-tier path for chaindata when storage tiering is enabled.
	baseDir := cfg.NodeCfg.DataDir
	if cfg.StorageTierCfg.Enabled && cfg.StorageTierCfg.HotPath != "" {
		baseDir = cfg.StorageTierCfg.HotPath
	}
	dbPath := filepath.Join(baseDir, name)
	log.Info("Opening database", "name", name, "path", dbPath)

	roTxsLimiter := semaphore.NewWeighted(int64(cmp.Max(32, runtime.GOMAXPROCS(-1)*8)))

	chainOpts := mdbx.NewMDBX(logger).
		WriteMergeThreshold(4 * 8192).
		Path(dbPath).Label(kv.ChainDB).
		DBVerbosity(kv.DBVerbosityLvl(2)).RoTxsLimiter(roTxsLimiter).
		MapSize(mdbxMapSizeOr(8 * datasize.TB)).
		GrowthStep(chaindataGrowthStep(dbPath))
	if gb := mdbxDirtyGB(); gb > 0 {
		chainOpts = chainOpts.DirtySpace(gb * uint64(datasize.GB))
	}
	chainOpts = mdbxSyncModeOr(chainOpts, logger)
	chainKv, err := chainOpts.Open(ctx)
	if err != nil {
		return nil, err
	}

	if err = chainKv.Update(ctx, func(tx kv.RwTx) error {
		return params.SetN42Version(tx, params.VersionKeyCreated)
	}); err != nil {
		return nil, err
	}
	return chainKv, nil
}

// frameStoreEnabled is N42_FRAME_DB=1: frames go to their own MDBX store
// (<datadir>/frames) instead of the chaindata Frames table
// (docs/QS_MULTI_MILLION_DESIGN.md P11). Frames already in the Frames
// table stay readable there.
func frameStoreEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("N42_FRAME_DB"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// frameLogEnabled is N42_FRAME_LOG=1 (with N42_FRAME_DB=1): frame data is
// appended to a log beside the frame store (rawdb/frame_log.go).
func frameLogEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("N42_FRAME_LOG"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// openFrameStoreDB opens the frame store when enabled (nil otherwise), with
// the chain database's map size and durability mode.
func openFrameStoreDB(ctx context.Context, cfg *conf.Config) (kv.RwDB, error) {
	if !frameStoreEnabled() || cfg.NodeCfg.DataDir == "" {
		return nil, nil
	}
	logger := log2.New()
	path := filepath.Join(cfg.NodeCfg.DataDir, "frames")
	log.Info("Opening the frame store (N42_FRAME_DB)", "path", path)
	opts := mdbx.NewMDBX(logger).WriteMergeThreshold(4 * 8192).Path(path).Label(kv.ChainDB).
		WithTableCfg(func(c kv.TableCfg) kv.TableCfg { return rawdb.FrameLogIndexTables(rawdb.FrameStoreTables(c)) }).
		MapSize(frameMapSize())
	if n := rawdb.FramePruneBatches(); n > 0 {
		log.Warn("!!! FRAME STORE PRUNING ON (BENCH ONLY) !!! N42_FRAME_DB_PRUNE_BATCHES: frames older than "+
			"the last writes are deleted; this node cannot serve or re-read older blocks", "keep", n)
	}
	// BENCH ONLY: N42_FRAME_DB_SYNC=safe-nosync drops the frame store's
	// per-commit fsync while the chain database stays durable. A crash can
	// then leave a durable block whose frames were lost, which the node must
	// fetch from its peers again. It exists to measure how much of the frame
	// write is the fsync when seven nodes share one disk.
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("N42_FRAME_DB_SYNC"))); v == "safe-nosync" {
		log.Warn("!!! FRAME STORE DURABILITY REDUCED (BENCH ONLY) !!! N42_FRAME_DB_SYNC=safe-nosync: " +
			"a crash can lose frames of blocks that are already durable")
		return opts.SafeNoSync().Open(ctx)
	} else if v != "" && v != "durable" {
		log.Warn("ignoring unknown N42_FRAME_DB_SYNC value", "value", v)
	}
	return mdbxSyncModeOr(opts, logger).Open(ctx)
}

// frameMapSize is the frame store's map size: N42_FRAME_DB_MAPSIZE_GB when
// set (a pruned bench store on a small disk must fail with MAP_FULL rather
// than fill it), else the chain database's.
func frameMapSize() datasize.ByteSize {
	if gb, err := strconv.ParseUint(strings.TrimSpace(os.Getenv("N42_FRAME_DB_MAPSIZE_GB")), 10, 64); err == nil && gb > 0 {
		return datasize.ByteSize(gb) * datasize.GB
	}
	return mdbxMapSizeOr(8 * datasize.TB)
}

// attachVoteJournal opens the separate vote journal store (perf-only,
// hotstuff.SeparateVoteJournalEnabled) and hands it to svc. The store is
// sticky: a datadir that has one keeps using it without the switch, since it
// may hold votes the chain database does not. A profile-1 datadir must not
// have one.
func (n *Node) attachVoteJournal(svc *hotstuff.Service) error {
	if n.config.NodeCfg.DataDir == "" {
		return nil
	}
	path := filepath.Join(n.config.NodeCfg.DataDir, "hotstuff-journal")
	_, statErr := os.Stat(path)
	if statErr != nil && !os.IsNotExist(statErr) {
		return fmt.Errorf("hotstuff vote journal: %w", statErr)
	}
	present, enabled := statErr == nil, hotstuff.SeparateVoteJournalEnabled()
	if !present && !enabled {
		return nil
	}
	if n.config.ChainCfg.IsProfile1() {
		return fmt.Errorf("hotstuff: %s is a perf-only vote journal; a profile-1 node does not start with one", path)
	}
	jdb, err := openVoteJournalDB(n.ctx, path)
	if err != nil {
		return fmt.Errorf("open hotstuff vote journal: %w", err)
	}
	n.hotstuffJournalDB = jdb
	svc.SetVoteJournalDB(jdb)
	log.Info("hotstuff: votes journalled in a separate store", "path", path, "enabled", enabled, "present", present)
	return nil
}

// openVoteJournalDB opens the separate HotStuff vote journal store: one
// table, a few hundred bytes, with the chain database's durability mode.
func openVoteJournalDB(ctx context.Context, path string) (kv.RwDB, error) {
	logger := log2.New()
	opts := mdbx.NewMDBX(logger).Path(path).Label(kv.ConsensusDB).
		WithTableCfg(hotstuff.VoteJournalTables).
		MapSize(64 * datasize.MB).GrowthStep(4 * datasize.MB)
	return mdbxSyncModeOr(opts, logger).Open(ctx)
}

// mdbxSyncModeOr applies a non-default MDBX durability mode when
// N42_MDBX_SYNC is set. Unset — the default, and what every deployment gets
// unless someone opts out on purpose — leaves mdbx.Durable: every block's
// commit is fsynced, so a power cut costs nothing.
//
// The commit is the single largest cost on a loaded node (mdbx_txn_commit_ex
// was 26% of cgo time at 5.2k tx/s), and part of that is the fsync. This exists
// so that share can be measured on real data rather than argued from a
// microbenchmark, and so an operator who has decided the tradeoff is worth it
// can take it. It is deliberately an environment variable and not a config
// field: it weakens a durability guarantee and should have to be typed out.
//
//	safe-nosync — skip the per-commit fsync; the kernel owns writeback. Crash
//	              or power loss rolls the DB back to the last checkpoint,
//	              losing recent commits but not integrity. A validator that
//	              loses blocks this way re-syncs them from its peers.
//
// A profile-1 chain refuses the variable unless it reads "durable"
// (params.Profile1ForbiddenEnv, AM35): its commit votes certify durably
// written blocks, so the opt-out never reaches this function there.
func mdbxSyncModeOr(opts mdbx.MdbxOpts, logger log2.Logger) mdbx.MdbxOpts {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("N42_MDBX_SYNC"))); v {
	case "", "durable":
		return opts
	case "safe-nosync":
		logger.Warn("MDBX durability reduced by N42_MDBX_SYNC=safe-nosync — " +
			"per-commit fsync disabled; a crash or power loss can roll the chaindata " +
			"back several blocks, which the node must then re-sync from peers")
		return opts.SafeNoSync()
	default:
		logger.Warn("ignoring unknown N42_MDBX_SYNC value, staying durable", "value", v)
		return opts
	}
}

// checkPrefetchHasCache rejects --prefetch when there is no shared state cache
// for it to populate.
//
// Prefetch's entire benefit path is that its I/O workers warm the ShardedCache
// the executor subsequently reads through. evmRecord wraps the block's reader
// in a CachedStateReader only when layered.ExtractCache returns non-nil, and
// that happens solely for a *layered.LayeredDB; LayeredDBCfg.Enable defaults
// false and no CLI flag sets it. So on a normal datadir the prefetch workers
// race the executor's single MDBX cursor to fill a cache that does not exist:
// all of the halt risk, none of the benefit. A log warning is the wrong
// response to a flag that can only cost, so this fails fast the way the
// mobileverify guard does and names the config key that would make it coherent.
//
// Passing a non-nil cache does NOT make prefetch safe -- the shared-cursor race
// in internal/prefetcher.go is unfixed and its warning still fires. This guard
// only removes the case where the race buys nothing at all.
func checkPrefetchHasCache(cache *layered.ShardedCache) error {
	if cache != nil {
		return nil
	}
	return errors.New("prefetch is enabled but there is no shared state cache to populate: " +
		"its reads reach the executor only through the ShardedCache of a layered DB, and " +
		"layered_db.enable is false, so prefetch would race the executor's MDBX cursor " +
		"(see internal/prefetcher.go) for no benefit. Enable layered_db.enable, or turn prefetch off")
}

// mdbxDirtyGB returns an override in GB for the ChainDB's dirty-page limit,
// from N42_MDBX_DIRTY_GB, or 0 to leave MDBX's computed default alone.
//
// Why this exists. computeDirtySpace gives the ChainDB min(TotalMemory/42,
// 1 GB), so a 136 GB box gets 1 GB and would otherwise have had 3.24 GB. When a
// block's dirty set crosses that limit MDBX spills pages mid-transaction, and
// the cost lands in whichever write phase is running rather than in the commit:
// measured on the qs fleet, 5% of blocks ran chgset at 1021 ms against 191 ms
// for the rest while writing only 1.06x the bytes, which is ~42 ms a block
// averaged over the workload and about 7% of the write path. It is also the
// single largest source of run-to-run variance on that rig -- large enough that
// four rounds could not measure a 100 ms treatment through it.
//
// An env var rather than a config field, matching N42_MDBX_MAPSIZE_GB above, so
// a round can A/B the limit without a rebuild. Raising it costs resident memory
// in the worst case (a transaction may hold that many dirty pages before
// spilling), so it is not raised by default here: the default stays whatever
// MDBX computes until a round says what the right value is.
func mdbxDirtyGB() uint64 {
	if v := os.Getenv("N42_MDBX_DIRTY_GB"); v != "" {
		if gb, err := strconv.ParseUint(v, 10, 64); err == nil && gb > 0 {
			return gb
		}
	}
	return 0
}

// Chaindata growth step bounds (see chaindataGrowthStep).
const (
	minChaindataGrowth = 128 * datasize.MB
	maxChaindataGrowth = mdbx.DefaultGrowthStep // 2 GiB
)

// chaindataGrowthStep is the MDBX growth step for the chaindata at dir: an
// eighth of the existing data file, clamped to [128 MiB, 2 GiB], or
// N42_MDBX_GROWTH_MB. The fixed 2 GiB step made a fresh or small datadir
// look up to 2 GiB larger than its data (MDBX allocates the file a step at a
// time): 2.0 GiB for 470 MiB of data after a 609-block catch-up. The step is
// geometry only, chosen at every open; the on-disk format is unchanged, and
// a large database keeps the 2 GiB step.
func chaindataGrowthStep(dir string) datasize.ByteSize {
	if v := os.Getenv("N42_MDBX_GROWTH_MB"); v != "" {
		if mb, err := strconv.ParseUint(v, 10, 64); err == nil && mb > 0 {
			return datasize.ByteSize(mb) * datasize.MB
		}
	}
	var size datasize.ByteSize
	if st, err := os.Stat(filepath.Join(dir, "mdbx.dat")); err == nil && st.Size() > 0 {
		size = datasize.ByteSize(st.Size())
	}
	return growthStepFor(size)
}

func growthStepFor(size datasize.ByteSize) datasize.ByteSize {
	step := size / 8
	step -= step % datasize.MB
	return min(max(step, minChaindataGrowth), maxChaindataGrowth)
}

// mdbxMapSizeOr returns sz, or an override from N42_MDBX_MAPSIZE_GB when set.
// Running several local nodes on Windows, each reserving an 8 TB map, exhausts
// the system page file (mdbx_env_open: "paging file is too small"); this lets a
// local test harness shrink the per-node reservation.
func mdbxMapSizeOr(sz datasize.ByteSize) datasize.ByteSize {
	if v := os.Getenv("N42_MDBX_MAPSIZE_GB"); v != "" {
		if gb, err := strconv.ParseUint(v, 10, 64); err == nil && gb > 0 {
			return datasize.ByteSize(gb) * datasize.GB
		}
	}
	return sz
}

// openLayeredDatabase creates a LayeredDB with separate state and history
// MDBX instances. The state DB is smaller and faster (holds only current
// state), while the history DB handles append-heavy changeset/index data.
func openLayeredDatabase(ctx context.Context, cfg *conf.Config, logger log2.Logger, name string) (kv.RwDB, error) {
	if err := cfg.LayeredDBCfg.Validate(); err != nil {
		return nil, fmt.Errorf("layered DB config: %w", err)
	}

	stateDBPath := cfg.LayeredDBCfg.StateDBPath
	if stateDBPath == "" {
		stateBase := cfg.NodeCfg.DataDir
		if cfg.StorageTierCfg.Enabled && cfg.StorageTierCfg.HotPath != "" {
			stateBase = cfg.StorageTierCfg.HotPath
		}
		stateDBPath = filepath.Join(stateBase, name+"-state")
	}
	historyDBPath := cfg.LayeredDBCfg.HistoryDBPath
	if historyDBPath == "" {
		histBase := cfg.NodeCfg.DataDir
		if cfg.StorageTierCfg.Enabled && cfg.StorageTierCfg.ColdPath != "" {
			histBase = cfg.StorageTierCfg.ColdPath
		}
		historyDBPath = filepath.Join(histBase, name+"-history")
	}

	log.Info("Opening layered database",
		"stateDB", stateDBPath,
		"historyDB", historyDBPath,
		"cacheShards", cfg.LayeredDBCfg.CacheShards,
		"cacheCapacity", cfg.LayeredDBCfg.CacheCapacity,
	)

	roTxsLimiter := semaphore.NewWeighted(int64(cmp.Max(32, runtime.GOMAXPROCS(-1)*8)))

	// State DB: smaller MapSize, optimized for random read/write.
	stateKv, err := mdbx.NewMDBX(logger).
		WriteMergeThreshold(4 * 8192).
		Path(stateDBPath).Label(kv.ChainDB).
		DBVerbosity(kv.DBVerbosityLvl(2)).RoTxsLimiter(roTxsLimiter).
		MapSize(2 * datasize.TB).
		Open(ctx)
	if err != nil {
		return nil, fmt.Errorf("open state DB: %w", err)
	}

	// History DB: larger MapSize, optimized for sequential append.
	historyKv, err := mdbx.NewMDBX(logger).
		WriteMergeThreshold(4 * 8192).
		Path(historyDBPath).Label(kv.ChainDB).
		DBVerbosity(kv.DBVerbosityLvl(2)).RoTxsLimiter(roTxsLimiter).
		MapSize(8 * datasize.TB).
		Open(ctx)
	if err != nil {
		stateKv.Close()
		return nil, fmt.Errorf("open history DB: %w", err)
	}

	db := layered.NewLayeredDB(stateKv, historyKv, &cfg.LayeredDBCfg)

	if err = db.Update(ctx, func(tx kv.RwTx) error {
		return params.SetN42Version(tx, params.VersionKeyCreated)
	}); err != nil {
		db.Close()
		return nil, err
	}

	return db, nil
}

func WriteGenesisBlock(db kv.RwTx, genesis *conf.Genesis) (*block.Block, error) {
	if genesis == nil {
		return nil, internal.ErrGenesisNoConfig
	}

	g := &internal.GenesisBlock{
		Hash:          "",
		GenesisConfig: genesis,
	}
	log.Info("Initializing genesis block...")
	genBlock, _, err := g.Write(db)
	if err != nil {
		return nil, err
	}
	return genBlock, nil
}

// e_initLtHash reads or creates the LtHash lattice state digest.
func e_initLtHash(ctx context.Context, db kv.RwDB) *lthash.Digest {
	var ltDigest *lthash.Digest
	if rtx, err := db.BeginRo(ctx); err == nil {
		ltDigest, _ = lthash.ReadLtHashDigest(rtx, modules.LtHashDigest)
		rtx.Rollback()
	}
	if ltDigest == nil {
		ltDigest = lthash.New()
	}
	return ltDigest
}

func WriteChainConfig(db kv.RwTx, genesisHash types.Hash, genesis *conf.Genesis) error {
	if err := rawdb.WriteChainConfig(db, genesisHash, genesis.Config); err != nil {
		log.Error("failed to write chain config", "err", err)
		return err
	}
	return nil
}

func SplitTagsFlag(tagsFlag string) map[string]string {
	tags := strings.Split(tagsFlag, ",")
	tagsMap := map[string]string{}

	for _, t := range tags {
		if t != "" {
			kv := strings.Split(t, "=")

			if len(kv) == 2 {
				tagsMap[kv[0]] = kv[1]
			}
		}
	}

	return tagsMap
}

func (n *Node) Miner() common.IMiner {
	return n.miner
}

func (n *Node) Engine() consensus.Engine {
	return n.engine
}

func (n *Node) ChainDb() kv.RwDB {
	return n.db
}

// historyBackfillInterval is how often the deferred history backfiller folds
// the changesets behind the head into the index: N42_HISTORY_INDEX_INTERVAL
// (a Go duration), default 2 s. Each fold rewrites the index chunk of every
// account touched since the last one, so a full block's ~23k hot accounts
// cost ~25 MB of payload and ~106 MB of dirty pages under the single MDBX
// writer per fold; at one fold per block that writer was busy enough late
// in a leg that block writes waited up to 2.4 s to begin (round 35zzi).
// Folding every N seconds rewrites each chunk once for all the blocks in
// between.
func historyBackfillInterval() time.Duration {
	if v := os.Getenv("N42_HISTORY_INDEX_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		log.Warn("N42_HISTORY_INDEX_INTERVAL ignored (not a positive duration)", "value", v)
	}
	return 2 * time.Second
}
