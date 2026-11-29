package internal

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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
	"github.com/n42blockchain/N42/lib/kv/memdb"
	lg "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// foldTestEngine is the faker engine under the HotStuff consensus type, so the
// importing chain is canonical-by-commit-only: blocks import as side blocks
// and only CommitToCanonical (or the fold) moves the canonical head.
type foldTestEngine struct{ coreTFakerEngine }

func (foldTestEngine) Type() params.ConsensusType { return params.HotStuffConsensus }

// foldTestCertifier stands in for the HotStuff service. A header extra of 32
// bytes is "a verified CommitQC" for that block hash. CommitFromHeaderExtra
// mirrors maybeCommitFromHeaderQC: skip a target already canonical at or
// below the head, otherwise CommitToCanonical.
type foldTestCertifier struct {
	bc        *BlockChain
	fallbacks atomic.Int32
	finished  atomic.Int32
}

func (c *foldTestCertifier) CertifiedHeaderCommit(extra []byte) (types.Hash, bool) {
	if len(extra) != types.HashLength {
		return types.Hash{}, false
	}
	return types.BytesToHash(extra), true
}

func (c *foldTestCertifier) CommitFromHeaderExtra(extra []byte) {
	c.fallbacks.Add(1)
	c.commit(extra)
	c.finished.Add(1)
}

func (c *foldTestCertifier) commit(extra []byte) {
	target, ok := c.CertifiedHeaderCommit(extra)
	if !ok {
		return
	}
	skip := false
	_ = c.bc.ChainDB.View(context.Background(), func(tx kv.Tx) error {
		qcNum := rawdb.ReadHeaderNumber(tx, target)
		head := rawdb.ReadHeaderNumber(tx, rawdb.ReadHeadBlockHash(tx))
		if qcNum == nil {
			skip = true
			return nil
		}
		if head != nil && *qcNum <= *head {
			canon, _ := rawdb.ReadCanonicalHash(tx, *qcNum)
			skip = canon == target
		}
		return nil
	})
	if !skip {
		_ = c.bc.CommitToCanonical(target)
	}
}

var foldTestKeys = []string{
	"8a1f9a8f95be41cd7ccb6168179afb4504aefe388d1e14474d32c45c72ce7b7a",
	"49a7b37aa6f6645917e7b807e9d1c00d4fa71f18343b0d4122a4d2df64dd6fee",
	"b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291",
}

func foldTestGenesis(tb testing.TB) (*params.ChainConfig, *GenesisBlock, []*ecdsa.PrivateKey) {
	tb.Helper()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	cfg := &params.ChainConfig{
		ChainID:               big.NewInt(1337),
		Consensus:             params.Faker,
		HomesteadBlock:        big.NewInt(0),
		TangerineWhistleBlock: big.NewInt(0),
		SpuriousDragonBlock:   big.NewInt(0),
		ByzantiumBlock:        big.NewInt(0),
		ConstantinopleBlock:   big.NewInt(0),
		PetersburgBlock:       big.NewInt(0),
		IstanbulBlock:         big.NewInt(0),
		BerlinBlock:           big.NewInt(0),
		LondonBlock:           big.NewInt(0),
	}
	keys := make([]*ecdsa.PrivateKey, 0, len(foldTestKeys))
	alloc := conf.GenesisAlloc{}
	for _, hx := range foldTestKeys {
		k, err := crypto.HexToECDSA(hx)
		require.NoError(tb, err)
		keys = append(keys, k)
		alloc[crypto.PubkeyToAddress(k.PublicKey)] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000"}
	}
	genesis := &GenesisBlock{GenesisConfig: &conf.Genesis{
		Config: cfg, Alloc: alloc, Number: 0, GasLimit: 30_000_000,
		Difficulty: uint256.NewInt(0), Timestamp: 1, BaseFee: uint256.NewInt(1),
		Coinbase: types.HexToAddress("0x1111111111111111111111111111111111111111"),
	}}
	return cfg, genesis, keys
}

func foldTestWriteGenesis(tb testing.TB, db kv.RwDB, genesis *GenesisBlock) *block.Block {
	tb.Helper()
	var g *block.Block
	require.NoError(tb, db.Update(context.Background(), func(tx kv.RwTx) error {
		blk, _, err := genesis.Write(tx)
		g = blk
		return err
	}))
	return g
}

// foldTestSourceChain builds n executed blocks on a canonical-on-insert faker
// chain. Every header extra is the parent's hash: block i "carries the
// CommitQC" for block i-1, as a HotStuff header carries its leader's last
// CommitQC.
func foldTestSourceChain(tb testing.TB, n int) []*block.Block {
	tb.Helper()
	ctx := context.Background()
	cfg, genesis, keys := foldTestGenesis(tb)
	db := memdb.NewTestDB(tb)
	g := foldTestWriteGenesis(tb, db, genesis)
	engine := coreTFakerEngine{}
	bcI, err := NewBlockChain(ctx, g, engine, db, nil, cfg)
	require.NoError(tb, err)
	bc := bcI.(*BlockChain)
	tb.Cleanup(func() { bc.Close() })
	signer := transaction.NewLondonSigner(cfg.ChainID)
	nonces := make([]uint64, len(keys))
	out := make([]*block.Block, 0, n)
	for b := 0; b < n; b++ {
		parent := bc.CurrentBlock()
		ph := parent.Header().(*block.Header)
		header := &block.Header{
			ParentHash: parent.Hash(),
			Number:     uint256.NewInt(0).Add(ph.Number, uint256.NewInt(1)),
			GasLimit:   ph.GasLimit,
			Time:       ph.Time + 10,
			Coinbase:   ph.Coinbase,
			BaseFee:    uint256.NewInt(1),
			Difficulty: uint256.NewInt(1),
		}
		require.NoError(tb, engine.Prepare(bc, header))
		header.Extra = parent.Hash().Bytes()
		var txs []*transaction.Transaction
		for i := 0; i < 1+b%3; i++ {
			from := (b + i) % len(keys)
			to := crypto.PubkeyToAddress(keys[(from+1)%len(keys)].PublicKey)
			inner := &transaction.DynamicFeeTx{
				ChainID: uint256.MustFromBig(cfg.ChainID), Nonce: nonces[from],
				GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2), Gas: 21000,
				To: &to, Value: uint256.NewInt(uint64(1000 + b)),
			}
			nonces[from]++
			signed, serr := transaction.SignTx(transaction.NewTx(inner), signer, keys[from])
			require.NoError(tb, serr)
			// The native transactions root covers the sender; import sets it
			// by recovery, so the builder must too.
			signed.SetFrom(crypto.PubkeyToAddress(keys[from].PublicKey))
			txs = append(txs, signed)
		}
		var receipts block.Receipts
		var usedGas uint64
		var ibs *state.IntraBlockState
		require.NoError(tb, db.View(ctx, func(tx kv.Tx) error {
			ibs = state.New(state.NewPlainStateReader(tx))
			gp := new(common.GasPool)
			gp.AddGas(header.GasLimit)
			for i, txn := range txs {
				ibs.Prepare(txn.Hash(), types.Hash{}, i)
				r, _, aerr := ApplyTransaction(cfg, nil, engine, nil, gp, ibs, state.NewNoopWriter(), header, txn, &usedGas, vm2.Config{})
				if aerr != nil {
					return aerr
				}
				receipts = append(receipts, r)
			}
			return nil
		}))
		header.GasUsed = usedGas
		header.Root = ibs.IntermediateRoot()
		header.ReceiptHash = hash.DeriveSha(receipts)
		header.Bloom = block.CreateBloom(receipts)
		header.TxHash = block.TxRootAt(txs, header.Time)
		built, _, _, ferr := engine.FinalizeAndAssemble(bc, header, ibs, txs, nil, receipts)
		require.NoError(tb, ferr)
		blk := built.(*block.Block)
		_, ierr := bc.InsertChain([]block.IBlock{blk})
		require.NoError(tb, ierr)
		out = append(out, blk)
	}
	return out
}

// foldTestImporter is a HotStuff-type chain wired like the node: the executed
// hook runs the header-QC canonicalization (unless the fold took the extra).
type foldTestImporter struct {
	bc   *BlockChain
	cert *foldTestCertifier
	hook chan struct{}
}

func newFoldTestImporter(tb testing.TB, db kv.RwDB, fold bool) *foldTestImporter {
	tb.Helper()
	cfg, genesis, _ := foldTestGenesis(tb)
	var g *block.Block
	_ = db.View(context.Background(), func(tx kv.Tx) error {
		if h, err := rawdb.ReadCanonicalHash(tx, 0); err == nil && h != (types.Hash{}) {
			g = rawdb.ReadBlock(tx, h, 0)
		}
		return nil
	})
	if g == nil {
		g = foldTestWriteGenesis(tb, db, genesis)
	}
	bcI, err := NewBlockChain(context.Background(), g, foldTestEngine{}, db, nil, cfg)
	require.NoError(tb, err)
	imp := &foldTestImporter{bc: bcI.(*BlockChain), hook: make(chan struct{}, 1024)}
	imp.cert = &foldTestCertifier{bc: imp.bc}
	imp.bc.SetExecutedHook(func(_, _, _ types.Hash, _ uint64, extra []byte) {
		if len(extra) > 0 {
			imp.cert.commit(extra)
		}
		imp.hook <- struct{}{}
	})
	if fold {
		imp.bc.SetHeaderCommitCertifier(imp.cert)
	}
	return imp
}

// importOne imports blk and waits until the canonical head reaches the block
// its header certifies (the parent), so both paths are compared in the same
// settled state after every block.
func (imp *foldTestImporter) importOne(tb testing.TB, blk *block.Block, fold bool) {
	tb.Helper()
	var n int
	var err error
	if fold {
		n, err = imp.bc.InsertChainFoldCommits([]block.IBlock{blk}, false)
	} else {
		n, err = imp.bc.InsertChain([]block.IBlock{blk})
	}
	require.NoError(tb, err)
	require.Equal(tb, 1, n)
	select {
	case <-imp.hook:
	case <-time.After(10 * time.Second):
		tb.Fatal("executed hook did not run")
	}
	want := blk.Number64().Uint64() - 1
	deadline := time.Now().Add(10 * time.Second)
	for imp.bc.CurrentBlock().Number64().Uint64() != want {
		if time.Now().After(deadline) {
			tb.Fatalf("canonical head %d, want %d", imp.bc.CurrentBlock().Number64().Uint64(), want)
		}
		time.Sleep(time.Millisecond)
	}
	// The head moving proves any fallback commit has started; let it return
	// before the next block, so the two paths compare step by step.
	for imp.cert.finished.Load() != imp.cert.fallbacks.Load() {
		if time.Now().After(deadline) {
			tb.Fatal("fallback commit did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

// foldTestDump returns every row of every chaindata table.
func foldTestDump(tb testing.TB, db kv.RwDB) map[string][]string {
	tb.Helper()
	out := map[string][]string{}
	require.NoError(tb, db.View(context.Background(), func(tx kv.Tx) error {
		for table := range kv.ChaindataTablesCfg {
			var rows []string
			if err := tx.ForEach(table, nil, func(k, v []byte) error {
				rows = append(rows, fmt.Sprintf("%x=%x", k, v))
				return nil
			}); err != nil {
				continue // table not created in this database
			}
			if len(rows) > 0 {
				out[table] = rows
			}
		}
		return nil
	}))
	return out
}

// TestCatchUpFoldMatchesSeparateCommit range-imports the same chain through
// the old path (canonical move in the executed hook's own transaction) and
// through the fold, and requires every table to end up byte-identical.
func TestCatchUpFoldMatchesSeparateCommit(t *testing.T) {
	t.Setenv("N42_CATCHUP_FOLD_COMMIT", "1")
	const n = 12
	blocks := foldTestSourceChain(t, n)

	oldDB := memdb.NewTestDB(t)
	old := newFoldTestImporter(t, oldDB, false)
	defer old.bc.Close()
	for _, b := range blocks {
		old.importOne(t, b, false)
	}

	foldDB := memdb.NewTestDB(t)
	fold := newFoldTestImporter(t, foldDB, true)
	defer fold.bc.Close()
	var committed atomic.Int32
	fold.bc.SetOnBlockCommitted(func(uint64) { committed.Add(1) })
	for _, b := range blocks {
		fold.importOne(t, b, true)
	}

	// Block 1 certifies genesis (already canonical: nothing to do). Block 2
	// certifies block 1 while nothing is consensus-committed yet, so the
	// floor is empty and it takes the separate path; every later block folds.
	require.Equal(t, int32(1), fold.cert.fallbacks.Load(), "fallback count")
	deadline := time.Now().Add(5 * time.Second)
	for committed.Load() != n-1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	require.Equal(t, int32(n-1), committed.Load(), "commit notifications")

	require.Equal(t, old.bc.CurrentBlock().Hash(), fold.bc.CurrentBlock().Hash())
	require.Equal(t, blocks[n-2].Hash(), fold.bc.CurrentBlock().Hash())
	oldRows, foldRows := foldTestDump(t, oldDB), foldTestDump(t, foldDB)
	for _, table := range []string{kv.HeaderCanonical, kv.TxLookup} {
		require.NotEmpty(t, foldRows[table], "table %s not dumped", table)
	}
	tables := make([]string, 0, len(oldRows))
	for table := range oldRows {
		tables = append(tables, table)
	}
	for table := range foldRows {
		if _, ok := oldRows[table]; !ok {
			tables = append(tables, table)
		}
	}
	sort.Strings(tables)
	for _, table := range tables {
		require.Equal(t, oldRows[table], foldRows[table], "table %s differs", table)
	}
	require.NoError(t, foldDB.View(context.Background(), func(tx kv.Tx) error {
		for _, b := range blocks[:n-1] {
			for _, txn := range b.Transactions() {
				num, err := rawdb.ReadTxLookupEntry(tx, txn.Hash())
				require.NoError(t, err)
				require.NotNil(t, num)
				require.Equal(t, b.Number64().Uint64(), *num)
			}
		}
		require.Equal(t, blocks[n-2].Hash(), rawdb.ReadHotStuffCommittedHead(tx))
		return nil
	}))
}

// TestCatchUpFoldLiveInsertDoesNotFold: a plain InsertChain on a chain with a
// certifier attached keeps the old behaviour (the hook gets the extra).
func TestCatchUpFoldLiveInsertDoesNotFold(t *testing.T) {
	t.Setenv("N42_CATCHUP_FOLD_COMMIT", "1")
	blocks := foldTestSourceChain(t, 4)
	imp := newFoldTestImporter(t, memdb.NewTestDB(t), true)
	defer imp.bc.Close()
	for _, b := range blocks {
		imp.importOne(t, b, false)
	}
	require.Equal(t, int32(0), imp.cert.fallbacks.Load())
	require.Equal(t, blocks[2].Hash(), imp.bc.CurrentBlock().Hash())
}

// TestCatchUpFoldOffByDefault: without the switch the catch-up insert takes
// the separate-transaction path (the hook sees every extra).
func TestCatchUpFoldOffByDefault(t *testing.T) {
	t.Setenv("N42_CATCHUP_FOLD_COMMIT", "")
	blocks := foldTestSourceChain(t, 4)
	imp := newFoldTestImporter(t, memdb.NewTestDB(t), true)
	defer imp.bc.Close()
	for _, b := range blocks {
		imp.importOne(t, b, true)
	}
	require.Equal(t, int32(0), imp.cert.fallbacks.Load())
	require.Equal(t, blocks[2].Hash(), imp.bc.CurrentBlock().Hash())
}

const (
	foldCrashDirEnv = "N42_FOLD_CRASH_DIR"
	foldCrashBlocks = 60
)

func foldCrashOpen(dir string) kv.RwDB {
	return mdbx.NewMDBX(lg.New()).Path(dir).MustOpen()
}

// TestCatchUpFoldCrashChild is the child process of TestCatchUpFoldCrash: it
// range-imports into a durable MDBX database through the fold, printing each
// imported number, until it is killed.
func TestCatchUpFoldCrashChild(t *testing.T) {
	dir := os.Getenv(foldCrashDirEnv)
	if dir == "" {
		t.Skip("child process of TestCatchUpFoldCrash")
	}
	t.Setenv("N42_CATCHUP_FOLD_COMMIT", "1")
	blocks := foldTestSourceChain(t, foldCrashBlocks)
	db := foldCrashOpen(dir)
	imp := newFoldTestImporter(t, db, true)
	start := imp.bc.CurrentBlock().Number64().Uint64()
	var applied uint64
	_ = db.View(context.Background(), func(tx kv.Tx) error {
		for _, b := range blocks {
			if td, _ := rawdb.ReadTd(tx, b.Hash(), b.Number64().Uint64()); td != nil {
				applied = b.Number64().Uint64()
			}
		}
		return nil
	})
	if applied < start {
		applied = start
	}
	fmt.Printf("resume %d\n", applied)
	for _, b := range blocks[applied:] {
		imp.importOne(t, b, true)
		fmt.Printf("imported %d\n", b.Number64().Uint64())
		// Paced, so the parent's kill lands at a chosen point of the run.
		time.Sleep(4 * time.Millisecond)
	}
	fmt.Println("done")
	time.Sleep(time.Hour)
}

// foldCrashCheck asserts the reopened database is consistent: the head is
// the consensus-committed head, every canonical row up to it is a stored,
// linked block with its transaction lookups, and nothing is canonical above.
func foldCrashCheck(t *testing.T, dir string) uint64 {
	db := foldCrashOpen(dir)
	defer db.Close()
	var headNum uint64
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		head := rawdb.ReadHeadBlockHash(tx)
		hn := rawdb.ReadHeaderNumber(tx, head)
		require.NotNil(t, hn, "head header missing")
		headNum = *hn
		if headNum > 0 {
			require.Equal(t, head, rawdb.ReadHotStuffCommittedHead(tx))
		}
		require.Equal(t, head, rawdb.ReadHeadHeaderHash(tx))
		var prev types.Hash
		for i := uint64(0); i <= headNum; i++ {
			h, err := rawdb.ReadCanonicalHash(tx, i)
			require.NoError(t, err)
			b := rawdb.ReadBlock(tx, h, i)
			require.NotNil(t, b, "canonical block %d not stored", i)
			if i > 0 {
				require.Equal(t, prev, b.ParentHash(), "canonical %d not linked", i)
				td, _ := rawdb.ReadTd(tx, h, i)
				require.NotNil(t, td, "canonical %d has no td", i)
				for _, txn := range b.Transactions() {
					num, lerr := rawdb.ReadTxLookupEntry(tx, txn.Hash())
					require.NoError(t, lerr)
					require.NotNil(t, num, "lookup for block %d missing", i)
					require.Equal(t, i, *num)
				}
			}
			prev = h
		}
		require.Equal(t, head, prev)
		above, err := rawdb.ReadCanonicalHash(tx, headNum+1)
		require.NoError(t, err)
		require.Equal(t, types.Hash{}, above, "canonical row above the head")
		return nil
	}))
	return headNum
}

// TestCatchUpFoldCrash SIGKILLs a folding range import between and inside
// block writes, reopens the database, checks it is consistent, and resumes
// the import to the end.
func TestCatchUpFoldCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns child processes")
	}
	t.Setenv("N42_CATCHUP_FOLD_COMMIT", "1")
	dir := t.TempDir()
	run := func(killAfter int, delay time.Duration) (resumed uint64, finished bool) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestCatchUpFoldCrashChild$", "-test.v")
		cmd.Env = append(os.Environ(), foldCrashDirEnv+"="+dir)
		out, err := cmd.StdoutPipe()
		require.NoError(t, err)
		cmd.Stderr = nil
		require.NoError(t, cmd.Start())
		defer func() {
			_ = cmd.Process.Signal(syscall.SIGKILL)
			_ = cmd.Wait()
		}()
		sc := bufio.NewScanner(out)
		seen := 0
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "resume ") {
				resumed, _ = strconv.ParseUint(strings.TrimPrefix(line, "resume "), 10, 64)
			}
			if line == "done" {
				return resumed, true
			}
			if strings.HasPrefix(line, "imported ") {
				seen++
				if seen >= killAfter {
					time.Sleep(delay)
					_ = cmd.Process.Signal(syscall.SIGKILL)
					return resumed, false
				}
			}
		}
		return resumed, false
	}
	var lastHead uint64
	kills := []struct {
		after int
		delay time.Duration
	}{{5, 0}, {3, 300 * time.Microsecond}, {4, 2 * time.Millisecond}, {6, 4 * time.Millisecond}, {2, 4100 * time.Microsecond}, {3, 1 * time.Millisecond}}
	for i, k := range kills {
		_, finished := run(k.after, k.delay)
		require.False(t, finished, "child finished before kill %d", i)
		head := foldCrashCheck(t, dir)
		require.GreaterOrEqual(t, head, lastHead, "head went backwards after kill %d", i)
		lastHead = head
	}
	_, finished := run(1<<30, 0)
	require.True(t, finished, "resumed import did not finish")
	require.Equal(t, uint64(foldCrashBlocks-1), foldCrashCheck(t, dir))
}
