// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Phase 7.1 end-to-end backend wiring test (Task B). Validates that
// the in-process eladapter.Backend → ethELBackend → api.EngineAPIv4 +
// EngineStateAdapter chain produces correct behaviour against a real
// (but empty) chaindata + freezer, without spinning up the engineAPI
// HTTP listener or JWT layer.
//
// This is the integration counterpart to backend_test.go (which uses
// a mock provider): here we build a real executionProvider over memdb
// + ethel.NewEthReplayEngine + a fresh freezer, exercise every Phase
// 7.1 method through the public Backend surface, and verify that
// errors / nil results / status mapping flow exactly as documented.

//go:build n42el

package main

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	depcommon "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/eladapter"
	"github.com/n42blockchain/N42/internal/cl/phase1/execution_client"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/lib/kv"
	mdbxkv "github.com/n42blockchain/N42/lib/kv/mdbx"
	liblog "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rawdb/freezer"
	"github.com/n42blockchain/N42/params"
)

// realExecProvider wires a memdb + ethel.NewEthReplayEngine + a fresh
// freezer to satisfy ethELBackend's executionProvider interface. We
// hand-build the parts ethel.Node would otherwise own so the test
// doesn't spin up the full service tree.
type realExecProvider struct {
	rw       kv.RwDB
	chainCfg *params.ChainConfig
	engine   consensus.Engine
	frz      *freezer.Freezer
}

func (p *realExecProvider) DB() kv.RoDB                      { return p.rw }
func (p *realExecProvider) RwDB() kv.RwDB                    { return p.rw }
func (p *realExecProvider) ChainConfig() *params.ChainConfig { return p.chainCfg }
func (p *realExecProvider) Engine() consensus.Engine         { return p.engine }
func (p *realExecProvider) OutFreezer() *freezer.Freezer     { return p.frz }

func newRealExecProvider(t *testing.T) *realExecProvider {
	t.Helper()
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() {
		kv.ChaindataTablesCfg = prevTables
	})

	dir := t.TempDir()
	chainCfg := params.EthereumMainnetChainConfig

	logger := liblog.New("module", "phase7-test")
	rw, err := mdbxkv.NewMDBX(logger).
		Label(kv.ChainDB).
		Path(filepath.Join(dir, "chaindata")).
		PageSize(4096).
		MapSize(1 * datasize.GB).
		WithTableCfg(ethel.ChainTableCfg).
		Open(context.Background())
	if err != nil {
		t.Fatalf("open mdbx: %v", err)
	}
	t.Cleanup(func() { rw.Close() })

	frz, err := freezer.New(filepath.Join(dir, "freezer"), 0)
	if err != nil {
		t.Fatalf("open freezer: %v", err)
	}
	t.Cleanup(func() { frz.Close() })

	return &realExecProvider{
		rw:       rw,
		chainCfg: chainCfg,
		engine:   ethel.NewEthReplayEngine(chainCfg),
		frz:      frz,
	}
}

func TestPhase71_BackendInProcess_InitAPIsSucceeds(t *testing.T) {
	if testing.Short() {
		t.Skip("opens real MDBX; skipped in -short mode")
	}
	prov := newRealExecProvider(t)
	backend := newEthELBackendWith(prov, prov)

	if err := backend.initAPIs(); err != nil {
		t.Fatalf("initAPIs against real provider: %v", err)
	}
	if backend.engineV4 == nil {
		t.Errorf("engineV4 not built")
	}
	if backend.engineV1 == nil {
		t.Errorf("engineV1 not built")
	}
	if backend.stateAdpt == nil {
		t.Errorf("stateAdpt not built")
	}
	if backend.apiCore == nil {
		t.Errorf("apiCore not built")
	}

	// Second call must be a no-op.
	if err := backend.initAPIs(); err != nil {
		t.Errorf("second initAPIs: %v", err)
	}
}

// openingProvider is a node whose storage opens step by step.
type openingProvider struct {
	*realExecProvider
	db, freezer bool
	engines     atomic.Int32
}

func (p *openingProvider) RwDB() kv.RwDB {
	if !p.db {
		return nil
	}
	return p.rw
}

func (p *openingProvider) OutFreezer() *freezer.Freezer {
	if !p.freezer {
		return nil
	}
	return p.frz
}

func (p *openingProvider) Engine() consensus.Engine {
	p.engines.Add(1)
	return p.engine
}

// A consensus layer that asks while the storage is still being opened is told
// so, and gets its answer once the storage is there.
func TestBackendInitAPIsAfterStorageOpens(t *testing.T) {
	prov := &openingProvider{realExecProvider: newRealExecProvider(t)}
	backend := newEthELBackendWith(prov, prov)
	for _, step := range []func(){func() {}, func() { prov.db = true }} {
		step()
		if err := backend.initAPIs(); !errors.Is(err, errStorageNotOpen) {
			t.Fatalf("database %v, freezer %v: got %v", prov.db, prov.freezer, err)
		}
	}
	prov.freezer = true

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := backend.initAPIs(); err != nil || backend.engineV4 == nil {
				t.Errorf("storage open: engine %v, err %v", backend.engineV4, err)
			}
		}()
	}
	wg.Wait()
	if n := prov.engines.Load(); n != 1 {
		t.Fatalf("built %d times", n)
	}
}

// Any other failure is final, as asking again can't mend it.
func TestBackendInitAPIsKeepsOtherFailures(t *testing.T) {
	prov := &openingProvider{realExecProvider: newRealExecProvider(t), db: true, freezer: true}
	engine := prov.engine
	prov.engine = nil
	backend := newEthELBackendWith(prov, prov)
	first := backend.initAPIs()
	prov.engine = engine
	if again := backend.initAPIs(); first == nil || again != first {
		t.Fatalf("first %v, then %v", first, again)
	}
}

func TestPhase71_BackendInProcess_ReadCurrentHeader_EmptyChaindata(t *testing.T) {
	if testing.Short() {
		t.Skip("opens real MDBX; skipped in -short mode")
	}
	prov := newRealExecProvider(t)
	backend := newEthELBackendWith(prov, prov)

	got, err := backend.ReadCurrentHeader(context.Background())
	if err != nil {
		t.Fatalf("ReadCurrentHeader on empty chaindata: %v", err)
	}
	if got != nil {
		t.Errorf("expected nil header on empty chaindata; got %+v", got)
	}
}

func TestPhase71_BackendInProcess_GetBodiesByRange_EmptyChaindata(t *testing.T) {
	if testing.Short() {
		t.Skip("opens real MDBX; skipped in -short mode")
	}
	prov := newRealExecProvider(t)
	backend := newEthELBackendWith(prov, prov)

	bodies, err := backend.GetBodiesByRange(context.Background(), 0, 5)
	if err != nil {
		t.Fatalf("GetBodiesByRange empty chaindata: %v", err)
	}
	if len(bodies) != 5 {
		t.Errorf("expected 5 nil entries; got %d", len(bodies))
	}
	for i, b := range bodies {
		if b != nil {
			t.Errorf("entry %d should be nil for missing canonical; got %+v", i, b)
		}
	}
}

func TestPhase71_BackendInProcess_ExecutePayload_SyntheticIsInvalid(t *testing.T) {
	if testing.Short() {
		t.Skip("real EVM verify; skipped in -short mode")
	}
	prov := newRealExecProvider(t)
	backend := newEthELBackendWith(prov, prov)

	// Build a synthetic Pectra Eth1Block. It will fail blockhash /
	// state-root validation inside NewPayloadV4 because the chaindata
	// has no parent — that's the explicit pass condition: the wiring
	// reaches NewPayloadV4 and returns an Invalidated status (or a
	// well-typed error), not a panic.
	beaconCfg := &clparams.MainnetBeaconConfig
	blk := cltypes.NewEth1Block(clparams.ElectraVersion, beaconCfg)
	blk.ParentHash = depcommon.Hash{0x11}
	blk.FeeRecipient = depcommon.Address{0x22}
	blk.StateRoot = depcommon.Hash{0x33}
	blk.ReceiptsRoot = depcommon.Hash{0x44}
	blk.PrevRandao = depcommon.Hash{0x55}
	blk.BlockNumber = 25_101_867
	blk.GasLimit = 30_000_000
	blk.GasUsed = 0
	blk.Time = 1_747_000_000
	blk.Extra = solid.NewExtraData()
	blk.Extra.SetBytes([]byte("p71-test"))
	blk.BlockHash = depcommon.Hash{0x66}
	blk.Transactions = solid.NewTransactionsSSZFromTransactions(nil)
	parentRoot := depcommon.Hash{0x77}

	status, err := backend.ExecutePayload(context.Background(), blk, &parentRoot, nil, nil)
	// Either path is a pass: a well-typed error (e.g. fork rules
	// reject the synthetic timestamp) OR an InvalidStatus return.
	// The contract for the wiring is "no panic + reachable
	// NewPayloadV4"; the contract for the validation is enforced by
	// EngineAPIv4 tests in internal/api/.
	if err == nil {
		// If no error, status MUST be invalidated (synthetic block is
		// definitionally invalid against empty chaindata).
		if status == execution_client.PayloadStatusValidated {
			t.Errorf("synthetic block reported VALID against empty chaindata: %v", status)
		}
	}
}

func TestPhase71_BackendInProcess_UpdateForkchoice_UnknownHead(t *testing.T) {
	if testing.Short() {
		t.Skip("real EVM verify; skipped in -short mode")
	}
	prov := newRealExecProvider(t)
	backend := newEthELBackendWith(prov, prov)

	head := depcommon.Hash{0xab}
	_, err := backend.UpdateForkchoice(context.Background(), head, head, head, nil, clparams.ElectraVersion)
	if !errors.Is(err, eladapter.ErrForkchoiceSyncing) {
		t.Fatalf("unknown head: got %v, want syncing", err)
	}
}

// Compile-time assertion: realExecProvider satisfies both interfaces
// the Backend uses. Catches signature drift between this test helper
// and the production wiring at build time.
var (
	_ chaindbProvider   = (*realExecProvider)(nil)
	_ executionProvider = (*realExecProvider)(nil)
	_ eladapter.Backend = (*ethELBackend)(nil)
	_ types.Hash        = types.Hash{} // pin the import used in synthetic fields
)

// The download road reads how far the state is from the head marker. The built-in
// consensus layer has to move it, or blocks it has run are downloaded again.
func TestBackendForkchoiceMovesHeadMarker(t *testing.T) {
	prov := newRealExecProvider(t)
	backend := newEthELBackendWith(prov, prov)
	if err := backend.initAPIs(); err != nil {
		t.Fatal(err)
	}
	h := &block.Header{Number: uint256.NewInt(50), Difficulty: uint256.NewInt(0)}
	if err := prov.rw.Update(t.Context(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, h)
		return rawdb.WriteCanonicalHash(tx, h.Hash(), 50)
	}); err != nil {
		t.Fatal(err)
	}
	if err := backend.stateAdpt.ForkchoiceUpdated(h.Hash(), types.Hash{}, types.Hash{}); err != nil {
		t.Fatal(err)
	}
	if err := prov.rw.View(t.Context(), func(tx kv.Tx) error {
		if n, ok := ethel.ReadHeadMarker(tx); !ok || n != 50 {
			t.Fatalf("head marker %d %v, want 50", n, ok)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
