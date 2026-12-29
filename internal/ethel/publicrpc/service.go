// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Public (non-JWT) JSON-RPC service for eth-el — the Blockscout-facing endpoint.
// It reuses the shared internal/api handlers (eth/net/web3) and internal/tracers
// (debug_/trace_) over the eth-el datadir: block/tx/receipt/log reads go through
// the rawdb-backed ethelChain adapter, and state reads through API.State() wired
// to the eth-el per-mode reader (modestate). A capability gate (rpccaps) rejects
// methods the node's data mode cannot serve, so an unsupported call gets a clean
// "not available in mode X" instead of a wrong answer.
//
// This is the eth-el half of the two-mode Blockscout integration; the n42
// self-chain serves the same namespaces through internal/node.startRPC. See
// docs/integration/BLOCKSCOUT_V11_COMPATIBILITY.md.

package publicrpc

import (
	"context"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/datc"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/internal/ethel/rpccaps"
	"github.com/n42blockchain/N42/internal/ethel/snapshotreader"
	"github.com/n42blockchain/N42/internal/tracers"
	_ "github.com/n42blockchain/N42/internal/tracers/native" // callTracer, prestateTracer, ...
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	rpc "github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
)

// Config controls the public RPC listener.
type Config struct {
	Enabled bool
	Host    string
	Port    int
	// Mode is the data-availability mode this node serves (archive/full/m1/m0);
	// it selects both the state reader and the rpccaps gate.
	Mode rpccaps.Mode
	// HashedCanonical selects the reth-2.2 hashed-canonical state model
	// (HashedAccounts/HashedStorage, no PlainState). When set, latest-state reads
	// go through the hashed reader; historical reads are rejected until the
	// reverse-apply reader is wired. Mirrors the node's --hashed-canonical flag.
	HashedCanonical bool
	// Snapshot/Code are needed only for M1 (snapshot+hot) state reads; nil for
	// full/archive (which read PlainState or hashed) and M0 (not state-backed).
	Snapshot *snapshotreader.Segment
	Code     state.CodeSource
	// DATCDir, when set, is a DATC archive (the archive-plus tier) that serves
	// eth_getProof for every height below its head; DATCVerify says when its
	// proofs are checked against this node's headers first (datc.go).
	DATCDir    string
	DATCVerify DATCVerify
	// DATCHeaders is an optional headerc freezer directory: the stateRoots to
	// verify against for heights whose header this node does not hold.
	DATCHeaders string
	// Peers is the devp2p service: net_peerCount reports its peers and, with
	// Admin, admin_addPeer adds one. Admin is off by default because this
	// endpoint has no authentication.
	Peers PeerSet
	Admin bool
	// Testing is the service of the testing_ methods, nil (the default) for none.
	Testing interface{}
}

// PeerSet is the part of the devp2p service the public RPC uses.
type PeerSet interface {
	AddPeer(url string) error
	PeerCount() int
}

// NetPeersAPI serves net_peerCount from the devp2p service.
type NetPeersAPI struct{ peers PeerSet }

func (a NetPeersAPI) PeerCount() hexutil.Uint { return hexutil.Uint(a.peers.PeerCount()) }

// AdminAPI serves admin_addPeer.
type AdminAPI struct{ peers PeerSet }

func (a AdminAPI) AddPeer(url string) (bool, error) {
	if err := a.peers.AddPeer(url); err != nil {
		return false, err
	}
	return true, nil
}

// Service is the public RPC server lifecycle.
type Service struct {
	cfg      Config
	chainCfg *params.ChainConfig
	db       kv.RwDB
	rpc      *rpc.Server
	server   *http.Server
	listener net.Listener
	archive  *datc.Archive
	headers  *ethel.HeaderCompactReader
}

// Disabled returns an inert service (Start/Stop no-op) — used when construction
// fails or the feature is off, so the eth-el service registry never holds a nil.
func Disabled() *Service { return &Service{cfg: Config{Enabled: false}} }

// ParseMode maps a mode name ("archive"/"full"/"m1"/"m0") to the rpccaps.Mode
// used for state selection + the capability gate. Unknown → Archive (the most
// permissive, matching the recommended Blockscout backend).
func ParseMode(s string) rpccaps.Mode {
	switch s {
	case "full":
		return rpccaps.Full
	case "m1", "M1":
		return rpccaps.M1
	case "m0", "M0":
		return rpccaps.M0
	default:
		return rpccaps.Archive
	}
}

// New builds the service. db+engine+chainCfg are the eth-el node's handles.
func New(cfg Config, chainCfg *params.ChainConfig, engine consensus.Engine, db kv.RwDB, txspool common.ITxsPool) (*Service, error) {
	if chainCfg == nil {
		return nil, fmt.Errorf("publicrpc: nil chain config")
	}

	// Per-mode state reader for the post-state of block N (the block whose state
	// a query targets). Selects hashed vs plain vs snapshot per config.
	stateReader := func(tx kv.Tx, postStateBlock uint64) (state.StateReader, error) {
		return buildStateReader(cfg, tx, postStateBlock)
	}

	chain := newEthelChain(db, engine, chainCfg, stateReader)
	core := api.NewAPI(chain, db, engine, txspool, nil, chainCfg)
	core.SetStateReaderProvider(stateReader)

	gpo := conf.FullNodeGPO
	gpo.Default = big.NewInt(params.GWei / 1000) // the tip suggested over empty blocks, as geth
	core.SetGpo(api.NewOracle(chain, nil, chainCfg, gpo))

	srv := rpc.NewServer()

	// eth / web3 / net from the shared handlers. The n42 namespace remains
	// intentionally skipped; the shared in-process txpool supports Engine payload
	// construction and standard eth_sendRawTransaction.
	for _, a := range core.Apis() {
		switch a.Namespace {
		case "txpool":
			if txspool == nil {
				continue
			}
			fallthrough
		case "eth", "web3", "net":
			if err := srv.RegisterName(a.Namespace, a.Service); err != nil {
				return nil, fmt.Errorf("register %s: %w", a.Namespace, err)
			}
		}
	}
	if cfg.Peers != nil {
		// Replaces the shared handler's net_peerCount, which has no p2p here.
		if err := srv.RegisterName("net", NetPeersAPI{cfg.Peers}); err != nil {
			return nil, fmt.Errorf("register net: %w", err)
		}
		if cfg.Admin {
			if err := srv.RegisterName("admin", AdminAPI{cfg.Peers}); err != nil {
				return nil, fmt.Errorf("register admin: %w", err)
			}
		}
	}
	// debug_ (callTracer) + trace_ (Parity) from the tracer package, over the
	// same eth-el API (its StateAtBlock/StateAtTransaction reach the eth-el state
	// through chain.StateAt).
	for _, a := range tracers.APIs(core) {
		if err := srv.RegisterName(a.Namespace, a.Service); err != nil {
			return nil, fmt.Errorf("register %s: %w", a.Namespace, err)
		}
	}

	if err := srv.RegisterName("debug", api.NewRawAPI(core)); err != nil {
		return nil, fmt.Errorf("register debug: %w", err)
	}

	svc := &Service{cfg: cfg, chainCfg: chainCfg, db: db, rpc: srv}
	if cfg.Testing != nil {
		if err := srv.RegisterName("testing", cfg.Testing); err != nil {
			return nil, fmt.Errorf("register testing: %w", err)
		}
	}
	if err := srv.RegisterName("eth", api.NewEthereumSimulateAPI(core, headBlockNumber)); err != nil {
		return nil, fmt.Errorf("register eth: %w", err)
	}
	if err := srv.RegisterName("eth", CapabilitiesAPI{svc}); err != nil {
		return nil, fmt.Errorf("register eth: %w", err)
	}
	proofs := proofSources{trieSource{}}
	if cfg.DATCDir != "" {
		a, err := datc.OpenArchive(cfg.DATCDir, datc.ArchiveOptions{})
		if err != nil {
			return nil, fmt.Errorf("publicrpc: DATC archive: %w", err)
		}
		verify := cfg.DATCVerify
		if verify == "" {
			verify = DATCVerifyHeader
		}
		src := &datcSource{archive: a, verify: verify}
		if cfg.DATCHeaders != "" && verify != DATCVerifyOff {
			if src.headers, err = ethel.OpenHeaderCompact(cfg.DATCHeaders); err != nil {
				a.Close()
				return nil, fmt.Errorf("publicrpc: DATC headers: %w", err)
			}
			svc.headers = src.headers
		}
		proofs = proofSources{src, trieSource{}}
		core.SetHistoricalStateSource(src)
		svc.archive = a
		start, head := a.Range()
		log.Info("eth-el: eth_getProof served from the DATC archive", "dir", cfg.DATCDir, "blocks", fmt.Sprintf("[%d, %d)", start, head),
			"verify", verify, "headers", cfg.DATCHeaders)
	}
	core.SetProofSource(proofs)
	return svc, nil
}

// currentHead reads the canonical head number under a short read tx (0 if
// unavailable) — the gate's Latest/Historical scope reference.
func (s *Service) currentHead() uint64 {
	if s.db == nil {
		return 0
	}
	tx, err := s.db.BeginRo(context.Background())
	if err != nil {
		return 0
	}
	defer tx.Rollback()
	return headBlockNumber(tx)
}

// Name identifies the service in the eth-el service registry.
func (s *Service) Name() string { return "publicRPC" }

// Start binds the listener and serves. No-op when disabled.
func (s *Service) Start(_ context.Context) error {
	if !s.cfg.Enabled {
		log.Info("eth-el: public RPC disabled")
		return nil
	}
	handler := newCapabilityGate(s.cfg.Mode, s.currentHead, s.rpc)

	addr := net.JoinHostPort(s.cfg.Host, fmt.Sprintf("%d", s.cfg.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("publicrpc listen %s: %w", addr, err)
	}
	s.listener = listener
	s.server = &http.Server{
		Handler:      handler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	go func() {
		if err := s.server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Error("eth-el: public RPC listener exited", "err", err)
		}
	}()
	log.Info("eth-el: public RPC listening", "addr", addr, "mode", s.cfg.Mode.String())
	return nil
}

// Addr is the address the service listens on, nil before Start.
func (s *Service) Addr() net.Addr {
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

// Stop shuts the server down, then releases the DATC archive (its database
// closes only once no proof is in flight).
func (s *Service) Stop() error {
	var err error
	if s.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = s.server.Shutdown(ctx)
	}
	if s.archive != nil {
		s.archive.Close()
		s.archive = nil
	}
	if s.headers != nil {
		s.headers.Close()
		s.headers = nil
	}
	return err
}

// buildStateReader selects the modules/state reader for the post-state of
// postStateBlock. Hashed-canonical serves the tip through HashedStateReader and
// rejects historical (the reverse-apply reader is a follow-up); plain
// full/archive read PlainState(tx, postStateBlock+1); M1 reads the cold snapshot.
func buildStateReader(cfg Config, tx kv.Tx, postStateBlock uint64) (state.StateReader, error) {
	if tx == nil {
		return nil, fmt.Errorf("publicrpc: nil chaindata tx")
	}
	if cfg.HashedCanonical {
		head := headBlockNumber(tx)
		if postStateBlock >= head {
			r := state.NewHashedStateReader(tx)
			if cfg.Code != nil {
				r.SetCodeSource(cfg.Code)
			}
			return r, nil
		}
		// Historical: reconstruct via the history index + changesets over the tip
		// hashed base. Only Archive retains full history; Full keeps latest only.
		if cfg.Mode != rpccaps.Archive {
			return nil, fmt.Errorf("publicrpc: historical state (block %d < head %d) not available in %s mode", postStateBlock, head, cfg.Mode)
		}
		r := state.NewHashedHistoricalReader(tx, postStateBlock+1)
		if cfg.Code != nil {
			r.SetCodeSource(cfg.Code)
		}
		return r, nil
	}
	switch cfg.Mode {
	case rpccaps.Full, rpccaps.Archive:
		return state.NewPlainState(tx, postStateBlock+1), nil
	case rpccaps.M1:
		if cfg.Snapshot == nil {
			return nil, fmt.Errorf("publicrpc: M1 needs a snapshot segment")
		}
		return snapshotreader.NewStateReader(cfg.Snapshot, cfg.Code), nil
	default:
		return nil, fmt.Errorf("publicrpc: mode %s is not state-backed", cfg.Mode)
	}
}

// headBlockNumber reads the current canonical head number from the eth-el DB.
func headBlockNumber(tx kv.Tx) uint64 {
	if n := rawdb.ReadCurrentBlockNumber(tx); n != nil {
		return *n
	}
	if hash := rawdb.ReadHeadBlockHash(tx); hash != (types.Hash{}) {
		if n := rawdb.ReadHeaderNumber(tx, hash); n != nil {
			return *n
		}
	}
	// eldevp2p advances the chain without writing either of the above, so on
	// those datadirs both lookups miss and eth_blockNumber would report 0 for a
	// node that is fully caught up — including to the weekly runbook's own
	// external check. Fall back to the marker eldevp2p does write.
	if n, ok := ethel.ReadHeadMarker(tx); ok {
		return n
	}
	return 0
}
