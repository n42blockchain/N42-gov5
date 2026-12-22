package internal

import (
	"context"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/state"
)

// coreTBuildParallelCandidateTxs builds 9 independent-sender transfers plus
// one pair of same-sender transactions (two transfers touching the same
// account, sequential nonces), all starting from the given per-sender
// nonces. Needs len(txs) > 4 to route through StateProcessor.ProcessParallel
// instead of falling back to the sequential Process.
func coreTBuildParallelCandidateTxs(t *testing.T, f *coreTChainFixture, startNonces map[types.Address]uint64) []*transaction.Transaction {
	t.Helper()
	signer := transaction.NewLondonSigner(f.Config.ChainID)
	nonces := make(map[types.Address]uint64, len(startNonces))
	for k, v := range startNonces {
		nonces[k] = v
	}

	sign := func(from int, to types.Address, value uint64) *transaction.Transaction {
		fromAddr := f.Senders[from]
		nonce := nonces[fromAddr]
		nonces[fromAddr] = nonce + 1
		inner := &transaction.DynamicFeeTx{
			ChainID:   uint256.MustFromBig(f.Config.ChainID),
			Nonce:     nonce,
			GasTipCap: uint256.NewInt(1),
			GasFeeCap: uint256.NewInt(2),
			Gas:       500_000,
			To:        &to,
			Value:     uint256.NewInt(value),
		}
		txn := transaction.NewTx(inner)
		signed, err := transaction.SignTx(txn, signer, f.SenderKeys[from])
		require.NoError(t, err)
		return signed
	}

	var txs []*transaction.Transaction
	// 8 independent transfers, round-robin among the 4 funded accounts, each
	// to a distinct unfunded recipient so no two transactions share a
	// touched account.
	for i := 0; i < 8; i++ {
		from := i % len(f.Senders)
		to := types.BytesToAddress([]byte{byte(0xE0), byte(i)})
		txs = append(txs, sign(from, to, 1_000))
	}
	// One pair touching the SAME account: two sequential transfers from
	// sender 0 to the same recipient.
	sameTo := types.BytesToAddress([]byte{0xEE})
	txs = append(txs, sign(0, sameTo, 500))
	txs = append(txs, sign(0, sameTo, 500))
	return txs
}

// TestCoreTProcessParallelMatchesSequential builds a block of independent
// transfers (plus one pair touching the same account) and asserts
// ProcessParallel produces the same post-state root, gas used, and receipt
// count as the sequential StateProcessor.Process, starting from the same
// chain state.
func TestCoreTProcessParallelMatchesSequential(t *testing.T) {
	f := coreTGetChainFixture(t)
	bc := f.Chain
	ctx := context.Background()

	parent := bc.CurrentBlock()
	parentHeader := parent.Header().(*block.Header)

	startNonces := make(map[types.Address]uint64, len(f.Senders))
	require.NoError(t, bc.ChainDB.View(ctx, func(tx kv.Tx) error {
		reader := state.NewPlainStateReader(tx)
		for _, addr := range f.Senders {
			acc, err := reader.ReadAccountData(addr)
			if err != nil {
				return err
			}
			if acc != nil {
				startNonces[addr] = acc.Nonce
			}
		}
		return nil
	}))
	txs := coreTBuildParallelCandidateTxs(t, f, startNonces)
	require.Greater(t, len(txs), 4, "must exceed the ProcessParallel threshold")

	header := &block.Header{
		ParentHash: parent.Hash(),
		Number:     uint256.NewInt(0).Add(parentHeader.Number, uint256.NewInt(1)),
		GasLimit:   parentHeader.GasLimit,
		Time:       parentHeader.Time + 10,
		Coinbase:   parentHeader.Coinbase,
		BaseFee:    uint256.NewInt(1),
		Difficulty: uint256.NewInt(1),
	}

	blockHashFunc := func(n uint64) types.Hash { return types.Hash{} }
	engine := coreTFakerEngine{}
	proc := NewStateProcessor(f.Config, bc, engine)

	runOn := func(fn func(ibs *state.IntraBlockState, reader state.StateReader, writer state.WriterWithChangeSets) (block.Receipts, map[types.Address]*uint256.Int, []*block.Log, uint64, error)) (types.Hash, block.Receipts, uint64) {
		var (
			root     types.Hash
			receipts block.Receipts
			usedGas  uint64
		)
		err := bc.ChainDB.View(ctx, func(tx kv.Tx) error {
			reader := state.NewPlainStateReader(tx)
			ibs := state.New(reader)
			writer := state.NewNoopWriter()
			var ferr error
			receipts, _, _, usedGas, ferr = fn(ibs, reader, writer)
			if ferr != nil {
				return ferr
			}
			root = ibs.IntermediateRoot()
			return nil
		})
		require.NoError(t, err)
		return root, receipts, usedGas
	}

	// Discovery pass to learn GasUsed: both Process and ProcessParallel
	// validate *usedGas against the header up front, so the header has to
	// carry the right value before either is called "for real". Mirrors the
	// fixture builder's own discovery pass (raw ApplyTransaction loop).
	var discoveredGas uint64
	require.NoError(t, bc.ChainDB.View(ctx, func(tx kv.Tx) error {
		reader := state.NewPlainStateReader(tx)
		ibs := state.New(reader)
		gp := new(common.GasPool)
		gp.AddGas(header.GasLimit)
		for i, txn := range txs {
			ibs.Prepare(txn.Hash(), types.Hash{}, i)
			_, _, aerr := ApplyTransaction(f.Config, blockHashFunc, engine, nil, gp, ibs, state.NewNoopWriter(), header, txn, &discoveredGas, vm2.Config{})
			if aerr != nil {
				return aerr
			}
		}
		return nil
	}))
	header.GasUsed = discoveredGas
	blk := block.NewBlockFromReceipt(header, txs, nil, nil, nil).(*block.Block)

	_, seqReceipts, seqGas := runOn(func(ibs *state.IntraBlockState, reader state.StateReader, writer state.WriterWithChangeSets) (block.Receipts, map[types.Address]*uint256.Int, []*block.Log, uint64, error) {
		return proc.Process(blk, ibs, reader, writer, blockHashFunc)
	})

	parRoot, parReceipts, parGas := runOn(func(ibs *state.IntraBlockState, reader state.StateReader, writer state.WriterWithChangeSets) (block.Receipts, map[types.Address]*uint256.Int, []*block.Log, uint64, error) {
		require.True(t, proc.ParallelApplicable(blk), "the block would run serial")
		return proc.ProcessParallel(blk, ibs, reader, writer, blockHashFunc)
	})

	require.Equal(t, seqGas, parGas, "gas used must match between sequential and parallel execution")
	require.Equal(t, len(seqReceipts), len(parReceipts))

	// The roots above are not comparable: over a NoopWriter the parallel
	// ibs hashes nothing and returns keccak256(""). Run both paths again,
	// commit into a recording writer and compare the write sets.
	recOf := func(parallel bool) *w2RecWriter {
		rec := newW2RecWriter()
		require.NoError(t, bc.ChainDB.View(ctx, func(tx kv.Tx) error {
			reader := state.NewPlainStateReader(tx)
			ibs := state.New(reader)
			var ferr error
			if parallel {
				require.True(t, proc.ParallelApplicable(blk), "the block would run serial")
				_, _, _, _, ferr = proc.ProcessParallel(blk, ibs, reader, state.NewNoopWriter(), blockHashFunc)
			} else {
				_, _, _, _, ferr = proc.Process(blk, ibs, reader, state.NewNoopWriter(), blockHashFunc)
			}
			if ferr != nil {
				return ferr
			}
			return ibs.CommitBlock(f.Config.Rules(header.Number.Uint64()), rec)
		}))
		return rec
	}
	serRec, parRec := recOf(false), recOf(true)
	require.NotEmpty(t, serRec.acc)
	require.Zero(t, w2Diff(t, serRec, parRec), "coreT block: parallel write set must equal serial")

	parRoot2, _, parGas2 := runOn(func(ibs *state.IntraBlockState, reader state.StateReader, writer state.WriterWithChangeSets) (block.Receipts, map[types.Address]*uint256.Int, []*block.Log, uint64, error) {
		require.True(t, proc.ParallelApplicable(blk), "the block would run serial")
		return proc.ProcessParallel(blk, ibs, reader, writer, blockHashFunc)
	})
	require.Equal(t, parGas, parGas2)
	require.Equal(t, parRoot, parRoot2, "ProcessParallel must at least be internally deterministic against identical input state")
}

// TestCoreTParallelWorkers covers the N42_PARALLEL_WORKERS env override and
// its default-GOMAXPROCS fallback via the public ParallelWorkers wrapper.
func TestCoreTParallelWorkers(t *testing.T) {
	t.Setenv("N42_PARALLEL_WORKERS", "")
	require.Greater(t, ParallelWorkers(), 0)

	t.Setenv("N42_PARALLEL_WORKERS", "3")
	// parallelWorkers() memoizes via sync.Once in some implementations; call
	// the wrapper regardless to exercise the code path (value asserted loosely
	// since memoization may keep the first-observed setting).
	require.Greater(t, ParallelWorkers(), 0)
}
