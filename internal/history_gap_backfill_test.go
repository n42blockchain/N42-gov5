// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"fmt"
	"math"
	"math/big"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// The deferred catch-up history tests import one deterministic chain twice:
// into a reference database with history written inline, and into a second
// database with the catch-up deferral on. After the background backfill the
// changeset, history and plain-state tables must be byte-identical.

// gapStoreRuntime: SSTORE(calldata[0:32], calldata[32:64]); STOP.
var gapStoreRuntime = []byte{0x60, 0x20, 0x35, 0x60, 0x00, 0x35, 0x55, 0x00}

var gapContract = types.HexToAddress("0x5700000000000000000000000000000000000057")

type gapChainSpec struct {
	cfg      *params.ChainConfig
	keys     []*ecdsa.PrivateKey
	addrs    []types.Address
	coinbase types.Address
	genesis  *GenesisBlock
}

func newGapChainSpec(tb testing.TB) *gapChainSpec {
	tb.Helper()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	s := &gapChainSpec{
		cfg: &params.ChainConfig{
			ChainID: big.NewInt(1337), Consensus: params.Faker,
			HomesteadBlock: big.NewInt(0), TangerineWhistleBlock: big.NewInt(0), SpuriousDragonBlock: big.NewInt(0),
			ByzantiumBlock: big.NewInt(0), ConstantinopleBlock: big.NewInt(0), PetersburgBlock: big.NewInt(0),
			IstanbulBlock: big.NewInt(0), BerlinBlock: big.NewInt(0), LondonBlock: big.NewInt(0),
		},
		coinbase: types.HexToAddress("0x1111111111111111111111111111111111111111"),
	}
	alloc := conf.GenesisAlloc{gapContract: conf.GenesisAccount{Balance: "0x0", Code: gapStoreRuntime}}
	for i := 0; i < 4; i++ {
		k, err := crypto.ToECDSA(bytes.Repeat([]byte{byte(0x40 + i)}, 32))
		require.NoError(tb, err)
		s.keys = append(s.keys, k)
		a := crypto.PubkeyToAddress(k.PublicKey)
		s.addrs = append(s.addrs, a)
		alloc[a] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000"}
	}
	s.genesis = &GenesisBlock{GenesisConfig: &conf.Genesis{
		Config: s.cfg, Alloc: alloc, GasLimit: 30_000_000, Difficulty: uint256.NewInt(0),
		Timestamp: 1, BaseFee: uint256.NewInt(1), Coinbase: s.coinbase,
	}}
	return s
}

func (s *gapChainSpec) open(tb testing.TB, db kv.RwDB) *BlockChain {
	tb.Helper()
	var g *block.Block
	require.NoError(tb, db.Update(context.Background(), func(tx kv.RwTx) error {
		blk, _, err := s.genesis.Write(tx)
		g = blk
		return err
	}))
	bcIface, err := NewBlockChain(context.Background(), g, coreTFakerEngine{}, db, nil, s.cfg)
	require.NoError(tb, err)
	return bcIface.(*BlockChain)
}

// build produces n executed blocks on bc (history inline) and returns them.
func (s *gapChainSpec) build(tb testing.TB, bc *BlockChain, db kv.RwDB, n int) []*block.Block {
	tb.Helper()
	signer := transaction.NewLondonSigner(s.cfg.ChainID)
	nonces := map[int]uint64{}
	tx := func(from int, to types.Address, value uint64, data []byte) *transaction.Transaction {
		nonce := nonces[from]
		nonces[from]++
		signed, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.MustFromBig(s.cfg.ChainID), Nonce: nonce,
			GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2), Gas: 200_000,
			To: &to, Value: uint256.NewInt(value), Data: data,
		}), signer, s.keys[from])
		require.NoError(tb, err)
		return signed
	}
	var out []*block.Block
	for b := 1; b <= n; b++ {
		var slot, val [32]byte
		slot[31] = byte(b % 7)
		if b%5 != 0 {
			val[31], val[30] = byte(b), 1
		}
		var slot2 [32]byte
		slot2[0] = byte(b)
		txs := []*transaction.Transaction{
			tx(b%4, s.addrs[(b+1)%4], uint64(1000+b), nil),
			tx((b+1)%4, gapContract, 0, append(slot[:], val[:]...)),
			tx((b+2)%4, gapContract, 0, append(slot2[:], val[:]...)),
		}
		parent := bc.CurrentBlock()
		ph := parent.Header().(*block.Header)
		header := &block.Header{
			ParentHash: parent.Hash(), Number: uint256.NewInt(ph.Number.Uint64() + 1), GasLimit: ph.GasLimit,
			Time: ph.Time + 10, Coinbase: s.coinbase, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(1),
		}
		var (
			receipts block.Receipts
			used     uint64
			ibs      *state.IntraBlockState
		)
		require.NoError(tb, db.View(context.Background(), func(rtx kv.Tx) error {
			ibs = state.New(state.NewPlainStateReader(rtx))
			gp := new(common.GasPool)
			gp.AddGas(header.GasLimit)
			for i, t := range txs {
				ibs.Prepare(t.Hash(), types.Hash{}, i)
				r, _, err := ApplyTransaction(s.cfg, nil, coreTFakerEngine{}, nil, gp, ibs, state.NewNoopWriter(), header, t, &used, vm2.Config{})
				if err != nil {
					return err
				}
				receipts = append(receipts, r)
			}
			return nil
		}))
		header.GasUsed = used
		header.Root = ibs.IntermediateRoot()
		header.ReceiptHash = hash.DeriveSha(receipts)
		header.Bloom = block.CreateBloom(receipts)
		bi, _, _, err := coreTFakerEngine{}.FinalizeAndAssemble(bc, header, ibs, txs, nil, receipts)
		require.NoError(tb, err)
		blk := bi.(*block.Block)
		// Keep an independent copy for the second import: the chain may
		// recycle the transactions of the instance it imported.
		raw, err := blk.Marshal()
		require.NoError(tb, err)
		cp := new(block.Block)
		require.NoError(tb, cp.Unmarshal(raw))
		k, err := bc.InsertChain([]block.IBlock{blk})
		require.NoError(tb, err)
		require.Equal(tb, 1, k)
		out = append(out, cp)
	}
	return out
}

// importDeferred imports blocks [0, deferN) with the catch-up deferral held,
// and the rest as live blocks.
func importDeferred(tb testing.TB, bc *BlockChain, blocks []*block.Block, deferN int) {
	tb.Helper()
	bc.SetCatchUpDeferHistory(true)
	release := bc.DeferHistoryForCatchUp()
	require.NotNil(tb, release)
	for i, b := range blocks {
		if i == deferN {
			release()
		}
		k, err := bc.InsertChain([]block.IBlock{b})
		require.NoError(tb, err)
		require.Equal(tb, 1, k)
	}
	release()
}

var gapComparedTables = []string{
	modules.AccountChangeSet, modules.StorageChangeSet,
	modules.AccountsHistory, modules.StorageHistory,
	modules.Account, modules.Storage,
}

func gapTableDump(tb testing.TB, db kv.RoDB, table string) [][2][]byte {
	tb.Helper()
	var rows [][2][]byte
	require.NoError(tb, db.View(context.Background(), func(tx kv.Tx) error {
		if table == modules.AccountChangeSet && changeset.Packed() {
			return changeset.ForRange(tx, table, 0, math.MaxUint64, func(bn uint64, k, v []byte) error {
				rows = append(rows, [2][]byte{modules.EncodeBlockNumber(bn), append(bytes.Clone(k), v...)})
				return nil
			})
		}
		return tx.ForEach(table, nil, func(k, v []byte) error {
			rows = append(rows, [2][]byte{bytes.Clone(k), bytes.Clone(v)})
			return nil
		})
	}))
	return rows
}

func requireSameTables(tb testing.TB, want, got kv.RoDB) {
	tb.Helper()
	for _, table := range gapComparedTables {
		a, b := gapTableDump(tb, want, table), gapTableDump(tb, got, table)
		require.Equal(tb, len(a), len(b), "%s row count", table)
		for i := range a {
			require.True(tb, bytes.Equal(a[i][0], b[i][0]) && bytes.Equal(a[i][1], b[i][1]),
				"%s row %d differs: key %x/%x", table, i, a[i][0], b[i][0])
		}
		if table == modules.AccountChangeSet || table == modules.AccountsHistory || table == modules.StorageHistory {
			require.NotEmpty(tb, a, "%s empty: the fixture does not exercise it", table)
		}
	}
}

func readGap(tb testing.TB, db kv.RoDB) changeset.HistoryGap {
	tb.Helper()
	var g changeset.HistoryGap
	require.NoError(tb, db.View(context.Background(), func(tx kv.Tx) error {
		var err error
		g, err = changeset.ReadHistoryGap(tx)
		return err
	}))
	return g
}

func runBackfillToCompletion(tb testing.TB, db kv.RwDB) {
	tb.Helper()
	b := NewHistoryGapBackfiller(db, nil)
	for i := 0; i < 100000; i++ {
		if !readGap(tb, db).Active {
			return
		}
		_, err := b.Step()
		require.NoError(tb, err)
	}
	tb.Fatal("backfill did not complete")
}

func openGapDiskDB(tb testing.TB, dir string) kv.RwDB {
	tb.Helper()
	// A small map: the default geometry reserves gigabytes, which counts
	// against the quota of a tmpfs TMPDIR.
	db, err := mdbx.NewMDBX(log.New()).Path(dir).Label(kv.ChainDB).
		MapSize(256 * datasize.MB).GrowthStep(4 * datasize.MB).
		WithTableCfg(func(kv.TableCfg) kv.TableCfg { return modules.N42TableCfg }).Open(context.Background())
	require.NoError(tb, err)
	return db
}

func TestDeferredCatchUpHistoryMatchesInline(t *testing.T) {
	spec := newGapChainSpec(t)
	refDB := openGapDiskDB(t, t.TempDir())
	defer refDB.Close()
	ref := spec.open(t, refDB)
	blocks := spec.build(t, ref, refDB, 40)
	ref.Close()

	db := openGapDiskDB(t, t.TempDir())
	defer db.Close()
	bc := spec.open(t, db)
	importDeferred(t, bc, blocks, 30)
	bc.Close()

	gap := readGap(t, db)
	require.True(t, gap.Active)
	require.Equal(t, uint64(1), gap.From)
	require.Equal(t, uint64(40), gap.To)
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		from, to, ok, err := changeset.StagedRange(tx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(1), from)
		require.Equal(t, uint64(30), to)
		// Blocks after the deferral wrote canonical changesets.
		n := 0
		require.NoError(t, changeset.ForRange(tx, modules.AccountChangeSet, 31, 41, func(uint64, []byte, []byte) error { n++; return nil }))
		require.Positive(t, n)
		return nil
	}))
	// The state itself never depended on the deferral.
	for _, table := range []string{modules.Account, modules.Storage} {
		require.Equal(t, gapTableDump(t, refDB, table), gapTableDump(t, db, table), table)
	}

	runBackfillToCompletion(t, db)
	requireSameTables(t, refDB, db)
}

// Unwinding a staged block restores its changesets first, so the rewind
// reads the same pre-values as on a node that never deferred.
func TestDeferredCatchUpHistoryUnwindRestoresStaged(t *testing.T) {
	spec := newGapChainSpec(t)
	refDB := openGapDiskDB(t, t.TempDir())
	defer refDB.Close()
	ref := spec.open(t, refDB)
	blocks := spec.build(t, ref, refDB, 12)
	ref.Close()

	db := openGapDiskDB(t, t.TempDir())
	defer db.Close()
	bc := spec.open(t, db)
	importDeferred(t, bc, blocks, 12)
	bc.Close()

	unwind := func(d kv.RwDB) {
		require.NoError(t, d.Update(context.Background(), func(tx kv.RwTx) error {
			for h := uint64(12); h > 8; h-- {
				if err := commitment.UnwindPlainStateBlock(tx, h); err != nil {
					return err
				}
			}
			return nil
		}))
	}
	unwind(refDB)
	unwind(db)
	for _, table := range []string{modules.Account, modules.Storage, modules.AccountChangeSet, modules.StorageChangeSet} {
		if table == modules.AccountChangeSet || table == modules.StorageChangeSet {
			continue // the deferred node still holds blocks 1-8 staged
		}
		require.Equal(t, gapTableDump(t, refDB, table), gapTableDump(t, db, table), table)
	}
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		from, to, ok, err := changeset.StagedRange(tx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(1), from)
		require.Equal(t, uint64(8), to)
		last, err := highestChangesetBlock(tx)
		require.NoError(t, err)
		require.Equal(t, uint64(8), last)
		return nil
	}))
}

// The SIGKILL test: a child process runs the backfill on an on-disk database
// and is killed at random points several times; the parent then finishes it
// and byte-compares the tables with the inline reference.
func TestDeferredCatchUpHistoryBackfillHelper(t *testing.T) {
	// The database directory belongs to the parent test (its t.TempDir);
	// the child creates no directory of its own.
	dir := os.Getenv("N42_GAP_BACKFILL_CHILD_DB")
	if dir == "" {
		t.Skip("subprocess helper")
	}
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db := openGapDiskDB(t, dir)
	b := NewHistoryGapBackfiller(db, nil)
	b.stagedBatch, b.foldBatch = 1, 3
	for i := 0; ; i++ {
		if !readGap(t, db).Active {
			fmt.Println("BACKFILL-DONE")
			db.Close()
			return
		}
		if _, err := b.Step(); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			fmt.Println("BACKFILL-STEPPING")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestDeferredCatchUpHistorySIGKILLResumes(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns child processes")
	}
	spec := newGapChainSpec(t)
	refDB := openGapDiskDB(t, t.TempDir())
	defer refDB.Close()
	ref := spec.open(t, refDB)
	blocks := spec.build(t, ref, refDB, 150)
	ref.Close()

	dir := t.TempDir()
	db := openGapDiskDB(t, dir)
	bc := spec.open(t, db)
	importDeferred(t, bc, blocks, 120)
	bc.Close()
	db.Close()

	// The parent owns every directory: the child gets the database path and
	// a TMPDIR inside the parent's t.TempDir, and must leave the latter
	// empty, so a SIGKILLed child can never leak into the shared /tmp.
	childTmp := t.TempDir()
	defer func() {
		left, err := os.ReadDir(childTmp)
		require.NoError(t, err)
		require.Empty(t, left, "child process left files in its TMPDIR")
	}()

	kills := 0
	for round, delay := range []time.Duration{40, 120, 60, 200, 90, 150, 70} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDeferredCatchUpHistoryBackfillHelper$", "-test.v")
		cmd.Env = append(os.Environ(), "N42_GAP_BACKFILL_CHILD_DB="+dir, "TMPDIR="+childTmp, "GOTMPDIR="+childTmp)
		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		cmd.Stdout, cmd.Stderr = pw, pw
		require.NoError(t, cmd.Start())
		pw.Close()
		stepping, done := make(chan struct{}), make(chan struct{})
		go func() {
			sc := bufio.NewScanner(pr)
			seen := false
			for sc.Scan() {
				if !seen && strings.Contains(sc.Text(), "BACKFILL-STEPPING") {
					seen = true
					close(stepping)
				}
				if strings.Contains(sc.Text(), "BACKFILL-DONE") {
					close(done)
				}
			}
		}()
		finished := false
		select {
		case <-stepping:
			select {
			case <-time.After(delay * time.Millisecond):
			case <-done:
				finished = true
			}
		case <-done:
			finished = true
		case <-time.After(30 * time.Second):
			t.Fatal("child never started stepping")
		}
		_ = cmd.Process.Signal(syscall.SIGKILL)
		_ = cmd.Wait()
		pr.Close()
		if finished {
			t.Logf("round %d: child finished before the kill", round)
			break
		}
		kills++
		db := openGapDiskDB(t, dir)
		g := readGap(t, db)
		var sFrom uint64
		var sOk bool
		require.NoError(t, db.View(context.Background(), func(tx kv.Tx) (err error) {
			sFrom, _, sOk, err = changeset.StagedRange(tx)
			return err
		}))
		db.Close()
		t.Logf("round %d: SIGKILL %dms into the backfill, gap now %d-%d active=%v, first staged %d (any=%v)",
			round, int(delay), g.From, g.To, g.Active, sFrom, sOk)
		require.True(t, g.Active, "a killed round must leave work for the next")
	}
	require.GreaterOrEqual(t, kills, 4, "too few kills landed mid-backfill")

	db = openGapDiskDB(t, dir)
	defer db.Close()
	require.True(t, readGap(t, db).Active || kills > 0)
	runBackfillToCompletion(t, db)
	requireSameTables(t, refDB, db)
}

// Deferred blocks, and live blocks after them while the lag lasts, write no
// index entries; the lag marker covers all of them.
func TestDeferredCatchUpHistoryDefersIndexInOrder(t *testing.T) {
	spec := newGapChainSpec(t)
	refDB := openGapDiskDB(t, t.TempDir())
	defer refDB.Close()
	ref := spec.open(t, refDB)
	blocks := spec.build(t, ref, refDB, 20)
	ref.Close()

	db := openGapDiskDB(t, t.TempDir())
	defer db.Close()
	bc := spec.open(t, db)
	importDeferred(t, bc, blocks, 15)
	defer bc.Close()
	genesisOnly := openGapDiskDB(t, t.TempDir())
	defer genesisOnly.Close()
	spec.open(t, genesisOnly).Close()
	// Blocks 16-20 were written live: still lagging, no inline index.
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		lag, ok, err := changeset.ReadHistoryLag(tx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, uint64(1), lag.From)
		require.Equal(t, uint64(20), lag.To)
		return nil
	}))
	for _, table := range []string{modules.AccountsHistory, modules.StorageHistory} {
		require.Equal(t, gapTableDump(t, genesisOnly, table), gapTableDump(t, db, table), "%s: only genesis entries", table)
	}
}

func TestCatchUpHistoryDeferralQuietPeriod(t *testing.T) {
	bc := &BlockChain{}
	require.Nil(t, bc.DeferHistoryForCatchUp(), "off by default")
	require.False(t, bc.CatchUpHistoryDeferralActive())
	bc.SetCatchUpDeferHistory(true)
	rel := bc.DeferHistoryForCatchUp()
	require.True(t, bc.catchUpHistoryDeferred())
	rel()
	rel() // idempotent
	require.False(t, bc.catchUpHistoryDeferred())
	require.True(t, bc.CatchUpHistoryDeferralActive(), "quiet period after the last batch")
	bc.catchUpHistDeferEnd.Store(time.Now().Add(-2 * catchUpQuietPeriod).UnixNano())
	require.False(t, bc.CatchUpHistoryDeferralActive())
}

func gapStagedDB(t *testing.T, n, deferN int) kv.RwDB {
	t.Helper()
	spec := newGapChainSpec(t)
	refDB := openGapDiskDB(t, t.TempDir())
	ref := spec.open(t, refDB)
	blocks := spec.build(t, ref, refDB, n)
	ref.Close()
	refDB.Close()
	db := openGapDiskDB(t, t.TempDir())
	t.Cleanup(db.Close)
	bc := spec.open(t, db)
	importDeferred(t, bc, blocks, deferN)
	bc.Close()
	return db
}

// runLoopUntilDone drives the real loop body (pacing included) to completion.
func runLoopUntilDone(t *testing.T, b *HistoryGapBackfiller, db kv.RwDB) time.Duration {
	t.Helper()
	start := time.Now()
	for readGap(t, db).Active {
		require.Less(t, time.Since(start), 60*time.Second, "backfill did not finish")
		b.runUntilIdle()
	}
	return time.Since(start)
}

// --sync.history-backfill-rate: each phase is paced to the rate on average.
func TestHistoryGapBackfillRate(t *testing.T) {
	const (
		n    = 100
		rate = 200.0 // blocks/s per phase
	)
	db := gapStagedDB(t, n, n)
	b := NewHistoryGapBackfiller(db, nil)
	b.SetRate(rate)
	elapsed := runLoopUntilDone(t, b, db)
	work := float64(b.restored + b.folded)
	want := time.Duration(work / rate * float64(time.Second))
	t.Logf("restored %d, indexed %d at %.0f blk/s: %s (paced minimum %s)", b.restored, b.folded, rate, elapsed, want)
	require.EqualValues(t, n, b.restored)
	require.GreaterOrEqual(t, b.folded, uint64(n))
	// The last step's sleep is the only slack the pacer may leave unspent.
	require.GreaterOrEqual(t, elapsed, want-time.Duration(float64(b.foldBatch)/rate*float64(time.Second)))
	require.Less(t, elapsed, want*3/2+500*time.Millisecond)
}

func TestHistoryGapBackfillRateZeroUnthrottled(t *testing.T) {
	b := NewHistoryGapBackfiller(nil, nil)
	b.SetRate(0)
	require.Equal(t, 16, b.stagedBatch)
	require.EqualValues(t, 256, b.foldBatch)
	now := time.Now()
	require.Zero(t, b.paceDelay(now, now, 1000))

	db := gapStagedDB(t, 100, 100)
	u := NewHistoryGapBackfiller(db, nil)
	elapsed := runLoopUntilDone(t, u, db)
	// Unthrottled: well under what even a generous rate would impose.
	require.Less(t, elapsed, 2*time.Second)
}

func TestHistoryGapPaceDelay(t *testing.T) {
	b := NewHistoryGapBackfiller(nil, nil)
	b.SetRate(10)
	require.EqualValues(t, 10, b.foldBatch)
	require.Equal(t, 10, b.stagedBatch)
	t0 := time.Now()
	// 5 blocks at 10/s: due 500 ms after the step started.
	require.Equal(t, 400*time.Millisecond, b.paceDelay(t0, t0.Add(100*time.Millisecond), 5))
	// The next step starts on time and runs 100 ms: its 5 blocks are due
	// 500 ms after its own start.
	require.Equal(t, 400*time.Millisecond, b.paceDelay(t0.Add(600*time.Millisecond), t0.Add(700*time.Millisecond), 5))
	// A step that starts early (before its slot) is charged from the slot.
	require.Equal(t, 1200*time.Millisecond, b.paceDelay(t0.Add(800*time.Millisecond), t0.Add(900*time.Millisecond), 10))
	// A step slower than its budget does not sleep.
	require.Zero(t, b.paceDelay(t0.Add(3*time.Second), t0.Add(5*time.Second), 5))
	// Idle time is not banked as credit.
	later := t0.Add(10 * time.Second)
	require.Equal(t, 500*time.Millisecond, b.paceDelay(later, later, 5))
}
