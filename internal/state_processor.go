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
// StateProcessor: canonical block-execution entry point. Iterates a
// block's transactions, applies each one via ApplyTransaction
// against the supplied IntraBlockState, updates the cumulative gas
// used and returns the resulting receipts, logs and bloom filter
// used by the block validator.

package internal

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/metrics"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/layered"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/ethdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"

	"github.com/holiman/uint256"
)

// ProcessPhases is a per-block breakdown of StateProcessor.Process, recorded
// for the import-path "blockimport phases" line. OBSERVABILITY ONLY — nothing
// here feeds execution or consensus.
//
// The split that matters is Exec vs Finalize: Finalize is where the engine
// computes state root #3 (engine.Finalize -> ibs.IntermediateRoot -> the live
// commitment tree), which on the block-production side is billed to the miner's
// separate "finalize" counter rather than to fillTx. Without the split, a
// follower's whole Process reads as "EVM execution" and looks arbitrarily
// slower than the leader's fillTx for the very same transactions.
type ProcessPhases struct {
	TransferComponents bool          // restricted execution was installed (diagnostic only)
	Prefetch           time.Duration // optional account preload, including snapshot checks
	Recover            time.Duration // parallel sender recovery (see recoverBlockSenders)
	Prep               time.Duration // start-of-block system calls (EIP-4788 / EIP-2935)
	Exec               time.Duration // pure EVM: the per-transaction ApplyTransaction loop
	Finalize           time.Duration // engine.Finalize: rewards + state root #3
	// Parallel path only (runParallel, strict mode); zero on the serial path.
	// Setup is worker readers/IBS/EVM + block start + executor construction;
	// Collect is the gap between the executor's last wave and applyMVSToIBS.
	// On the parallel path Exec is the executor's wall time (execute +
	// validate waves) and Finalize covers applyMVSToIBS through Finalize.
	Setup   time.Duration
	Collect time.Duration
	// Setup's parts on an ahead run (P12): before the affinity pass, the
	// pass (keys, messages, hashes) and the block-start system calls (their
	// first tree read waits for a parent root holding the tree).
	SetupBefore, SetupAffinity, SetupBlockStart time.Duration
	// Collect's parts on an ahead run (P10): the receipts assembly, the MVS
	// fold into the state, the pending-credit prefetch and the deferred fee
	// credit.
	CollectReceipts, CollectApply, CollectPrefetch, CollectFees time.Duration
	// CollectRcptRun: the receipts assembly's own time when it ran beside
	// the fold (N42_LAG_EARLY_PUBLISH); zero otherwise.
	CollectRcptRun time.Duration
	// StmEnd: when the Block-STM wave ended (ahead runs; zero otherwise).
	StmEnd time.Time
	// CollectApply's parts: the final-versions walk, the account pass
	// (wipes, accounts, credits) and the storage and code passes.
	ApplyWalk, ApplyAccounts, ApplyStorage time.Duration
	// Finalize's split on an ahead run's FinishParallel: the block end
	// (Prague system calls), the engine's part before the root (rewards),
	// the root's own steps (state.RootPrepPhases), all of it up to the
	// post-state hook (FinPreHook: the child launches at its end) and what
	// follows the root computer.
	FinBlockEnd, FinEngine, FinPreHook, FinAfter time.Duration
	// FinBlockEnd's parts: the Prague system calls and their FinalizeTx.
	FinSysCall, FinSysFinalize time.Duration
	RootPrep                                     state.RootPrepPhases
	finEngineStart                               time.Time
	// Skipped counts the transactions a frame block skipped (skip rule,
	// frame_exec.go); always zero for other blocks.
	Skipped int
	// SkipReasons splits Skipped by reason (frame blocks only).
	SkipReasons FrameSkipCounts
}

// StateProcessor implements Processor and handles state transitions.
type StateProcessor struct {
	config          *params.ChainConfig
	bc              *BlockChain
	engine          consensus.Engine
	slotRecorder    vm2.SlotAccessRecorder
	transferWorkers int

	// lastPhases holds the most recent successful Process breakdown. An atomic
	// pointer (published once per block, never mutated in place) keeps this
	// free of locks and of any effect on execution ordering.
	lastPhases atomic.Pointer[ProcessPhases]
}

// LastPhases returns the phase breakdown of the most recent successful
// Process call, or the zero value if none has completed.
func (p *StateProcessor) LastPhases() ProcessPhases {
	if ph := p.lastPhases.Load(); ph != nil {
		return *ph
	}
	return ProcessPhases{}
}

// SetSlotRecorder enables SLOAD access recording for predictive prefetching.
func (p *StateProcessor) SetSlotRecorder(r vm2.SlotAccessRecorder) {
	p.slotRecorder = r
}

// NewStateProcessor initialises a new StateProcessor.
func NewStateProcessor(config *params.ChainConfig, bc *BlockChain, engine consensus.Engine) *StateProcessor {
	return &StateProcessor{
		config:          config,
		bc:              bc,
		engine:          engine,
		transferWorkers: transferExecutionWorkers,
	}
}

// Process processes the state changes according to the Ethereum rules by running
// the transaction messages and applying rewards. Returns receipts, unpaid rewards,
// logs, and total gas used.
// senderSourceTrace (N42_SENDER_TRACE=1) logs, per block, how many senders
// came from pool hints vs the process-wide cache vs a full recovery. Kept
// behind an env gate: it is the only way to tell a cold cache from a cold
// pool when the import recov phase blows up.
var (
	senderSourceTrace = os.Getenv("N42_SENDER_TRACE") == "1"
	lastCacheHits     uint64
	lastCacheMisses   uint64
)

func (p *StateProcessor) Process(b *block.Block, ibs *state.IntraBlockState, stateReader state.StateReader, stateWriter state.WriterWithChangeSets, blockHashFunc func(n uint64) types.Hash) (_ block.Receipts, _ map[types.Address]*uint256.Int, _ []*block.Log, _ uint64, retErr error) {
	processStart := time.Now()
	defer func() {
		// Only record metrics on successful block processing to avoid skewing data.
		if retErr == nil {
			metrics.BlockProcessingSeconds.UpdateDuration(processStart)
			metrics.BlockTxCount.Add(len(b.Transactions()))
		}
	}()
	blockNumber, err := requireBlockNumber(b, "block number unavailable")
	if err != nil {
		return nil, nil, nil, 0, err
	}
	concreteHeader, ok := b.Header().(*block.Header)
	if !ok {
		return nil, nil, nil, 0, fmt.Errorf("Process: invalid header type assertion for block %v", b.Number64())
	}

	usedGas := new(uint64)
	gp := new(common.GasPool)
	gp.AddGas(b.GasLimit())

	var (
		rejectedTxs []*RejectedTx
		includedTxs transaction.Transactions
		receipts    block.Receipts
	)

	chainConfig := p.config
	cfg := vm2.Config{SlotRecorder: p.slotRecorder}

	if chainConfig.DAOForkSupport && chainConfig.DAOForkBlock != nil && chainConfig.DAOForkBlock.Cmp(blockNumber.ToBig()) == 0 {
		misc.ApplyDAOHardFork(ibs)
	}

	// Phase timings (observability only) — see ProcessPhases.
	var phases ProcessPhases
	// Set by the recovery launch below; joined after execution. Always
	// non-nil so the defer is unconditional.
	joinRecover := func() {}
	defer func() { joinRecover() }()
	tPhase := time.Now()

	// Warm every transaction's sender cache on a worker pool before the serial
	// loop below. Transactions decoded from the wire carry no sender, so without
	// this each AsMessage inside ApplyTransaction pays for a secp256k1 recovery
	// on the critical path. Purely a prefetch — see recoverBlockSenders for why
	// it cannot change any execution outcome. The signer is derived exactly as
	// applyTransaction derives it; if the header number is unavailable the whole
	// block is about to fail anyway, so recovery is simply skipped.
	if hdrNum, hdrErr := requireHeaderNumber(concreteHeader, "header number unavailable"); hdrErr == nil {
		signer := transaction.MakeSignerWithTimestamp(chainConfig, hdrNum.ToBig(), concreteHeader.Time)
		// CONSENSUS-SAFETY gate: the native tx codec carries `From` on the
		// wire and TxRoot commits to it, but the tx hash does not bind it to
		// the signature — so an imported block's declared senders must be
		// verified against V/R/S or a byzantine leader could forge them.
		// Reject before any execution touches state.
		var hints SenderHintSource
		if p.bc != nil {
			hints = p.bc.senderHints
		}
		if _, err := verifyBlockSendersHinted(signer, b.Transactions(), hints); err != nil {
			return nil, nil, nil, 0, fmt.Errorf("block %s: %w", concreteHeader.Number.Hex(), err)
		}
		// First pass: senders the pool already recovered at admission. Second
		// pass: whatever the pool did not have recovers on the worker pool,
		// WHILE this goroutine goes on to execute the block. Recovery and
		// execution were serial — 63 ms then 69 ms of the 182 ms import, and
		// the import sits inside the follower's vote path — so overlapping
		// them takes the pair from a sum to a max. joinRecover below is the
		// only thing that waits.
		//
		// How much the FIRST pass is worth was measured on 2026-09-01 and it
		// is far less than this comment used to claim ("nearly every
		// transaction ... turning a 260 ms parallel recovery into map
		// lookups"). Paired per-block, same binary, 22,857-transaction blocks:
		//
		//   hint coverage   7.3%  ->  100%
		//   recov          1.059  ->  1.102 us/tx   (unchanged)
		//   exec           3.403  ->  3.033 us/tx
		//   total          148.2  ->  146.7 ms      (-1.0%)
		//
		// Two things to take from that. Coverage is a property of how
		// transactions REACH the pool, not of load: under the sharded bench
		// profile each node's pool sees ~1/7 of a block and coverage decays to
		// nothing over a round; broadcasting to every node makes it exactly
		// 100%. And "nearly every transaction" was never measured on the
		// sharded profile, which is the one the fleet actually runs.
		//
		// Do NOT read the saving off phases.Recover. Because recovery overlaps
		// execution and phases.Exec subtracts only joinWait, the CPU the
		// recovery workers burn alongside the executor is billed to exec by
		// construction -- so recov cannot show this saving even in principle,
		// and it does not. End-to-end total is the only honest reading of it.
		hintFills := 0
		framed := false
		if body, _ := b.Body().(*block.Body); body.IsFrameBody() {
			// A frame block recovers frame by frame under the frame store's
			// claims (P8a), joining the block's sender job, before it
			// executes: a transaction the executor reached first would be
			// recovered inline while admission or another block holds its
			// frame, i.e. twice. Admission has usually recovered the frames
			// already, so the barrier waits only for the rest. Its senders
			// come per frame in bulk, so the per-transaction hint pass is
			// skipped (P9: it filled nothing on frame blocks).
			txs := b.Transactions()
			if spans := FrameSpansOf(body, len(txs)); spans != nil {
				p.bc.recoverBlockSendersFor(b.Hash(), signer, txs, spans)
				framed = true
			}
		}
		if !framed {
			hintFills = applySenderHints(p.bc.senderHints, signer, b.Transactions())
			joinRecover = recoverBlockSendersAsync(signer, b.Transactions())
		}
		if senderSourceTrace && len(b.Transactions()) > 0 {
			h, m := transaction.SenderCacheStats()
			log.Info("sender source", "txs", len(b.Transactions()), "hintFills", hintFills,
				"cacheHits", h-lastCacheHits, "cacheMisses", m-lastCacheMisses)
			lastCacheHits, lastCacheMisses = h, m
		}
	}
	phases.Recover = time.Since(tPhase)
	prefetchBase := stateReader
	if pf, ok := stateReader.(*state.AccountPrefetch); ok {
		prefetchBase = pf.Base()
	}
	if prefetched, ok := prefetchBase.(*blockAccountPrefetchReader); ok {
		started := time.Now()
		prefetched.prepare(b.Transactions())
		phases.Prefetch = time.Since(started)
		defer func() {
			log.Info("account prefetch consumed", "n", blockNumber.Uint64(), "hits", prefetched.hits, "unused", len(prefetched.accounts))
		}()
	}
	tPhase = time.Now()

	if err := ProcessExecutionBlockStart(concreteHeader.ParentBeaconRoot, chainConfig, ibs, concreteHeader, p.engine); err != nil {
		return nil, nil, nil, 0, err
	}
	phases.Prep = time.Since(tPhase)
	tPhase = time.Now()

	noop := state.NewNoopWriter()

	// EIP-7928: when the BAL fork is active, wrap the per-tx finalize writer to
	// harvest each transaction's post-execution access changes, then verify the
	// recomputed block-access-list hash against the header below. The wrapper is a
	// pure observer (delegates to noop), so execution is unchanged; when the fork
	// is off, balCap is nil and there is zero overhead.
	var writer state.StateWriter = noop
	var balCap *BALCapture
	if chainConfig.IsBAL(concreteHeader.Time) {
		balCap = NewBALCapture(noop)
		writer = balCap
	}

	// Frame blocks run under the skip rule (frame_exec.go): each transaction
	// gets a snapshot so a skipped one leaves no trace. The transfer component
	// path has no skip rule, so frame blocks stay on the serial loop.
	frameBlock := false
	var frameSigner transaction.Signer
	if body, ok := b.Body().(*block.Body); ok && body.IsFrameBody() {
		frameBlock = true
		frameSigner = transaction.MakeSignerWithTimestamp(chainConfig, concreteHeader.Number.ToBig(), concreteHeader.Time)
	}
	transfersInstalled := false
	if p.transferWorkers > 0 && !frameBlock && len(b.Transactions()) >= 2048 && balCap == nil && !chainConfig.IsDeferredExecution(concreteHeader.Time) {
		started := time.Now()
		candidateReceipts, installed, err := tryTransferExecution(chainConfig, p.engine, concreteHeader, b.Hash(), b.Transactions(), ibs, cfg, p.transferWorkers)
		if err != nil {
			return nil, nil, nil, 0, fmt.Errorf("transfer component execution: %w", err)
		}
		if installed {
			receipts = candidateReceipts
			includedTxs = b.Transactions()
			*usedGas = concreteHeader.GasUsed
			if err := gp.SubGas(*usedGas); err != nil {
				return nil, nil, nil, 0, err
			}
			transfersInstalled = true
			phases.TransferComponents = true
		}
		log.Info("transfer component execution", "n", blockNumber.Uint64(), "workers", p.transferWorkers, "installed", installed, "duration", time.Since(started))
	}
	if !transfersInstalled {
		// The block context and fork rules are constant throughout this loop.
		// Reset transaction context/state for each call while retaining interpreter
		// scratch buffers, as the witness replay path already does.
		vmenv := vm2.NewEVM(NewEVMBlockContext(concreteHeader, blockHashFunc, p.engine, chainConfig, nil), evmtypes.TxContext{}, ibs, chainConfig, cfg)
		for i, tx := range b.Transactions() {
			ibs.Prepare(tx.Hash(), b.Hash(), i)
			if balCap != nil {
				balCap.BeginTx(tx.Hash())
			}
			snap := -1
			if frameBlock {
				snap = ibs.Snapshot()
			}
			receipt, _, err := ApplyTransactionWithEVM(vmenv, chainConfig, p.engine, gp, ibs, writer, concreteHeader, tx, usedGas, cfg)
			if err != nil && frameBlock && IsFrameSkippable(err, tx, frameSigner) {
				ibs.RevertToSnapshot(snap)
				if balCap != nil {
					balCap.DiscardTx()
				}
				phases.Skipped++
				phases.SkipReasons.Add(err)
				includedTxs = append(includedTxs, tx)
				if !cfg.NoReceipts {
					receipts = append(receipts, SkippedTxReceipt(tx, concreteHeader, i, *usedGas))
				}
				continue
			}
			if err != nil {
				if balCap != nil {
					balCap.DiscardTx()
				}
				if !cfg.StatelessExec {
					return nil, nil, nil, 0, fmt.Errorf("could not apply tx %d from block %d [%v]: %w", i, b.Number64(), tx.Hash().String(), err)
				}
				rejectedTxs = append(rejectedTxs, &RejectedTx{i, err.Error()})
			} else {
				if balCap != nil {
					balCap.CommitTx()
				}
				includedTxs = append(includedTxs, tx)
				if !cfg.NoReceipts {
					receipts = append(receipts, receipt)
				}
			}
			// Note: FinalizeTx (called inside applyTransaction) already handles
			// per-tx state finalization including empty account deletion.
			// No need to call SoftFinalise here.
		}
	}

	// Under deferred execution the header's GasUsed is the parent's; this
	// block's own is stored with its result and checked by the next header.
	// From Amsterdam the header carries the EIP-8037 block figure.
	if headerGas := HeaderGasUsed(chainConfig, concreteHeader, gp, *usedGas); !cfg.StatelessExec && !chainConfig.IsDeferredExecution(concreteHeader.Time) && headerGas != concreteHeader.GasUsed {
		return nil, nil, nil, 0, fmt.Errorf("gas used by execution: %d, in header: %d", headerGas, concreteHeader.GasUsed)
	}

	// EIP-7928 verification gate: the recomputed block-access-list hash must match
	// the one bound into the header by the block producer. Covers the block's
	// transactions (system-call writes are not yet harvested — miner and importer
	// omit them identically, so the binding stays consistent).
	if balCap != nil && !cfg.StatelessExec {
		order := blockTxHashes(b)
		got, err := balCap.HashFor(order)
		if err != nil {
			return nil, nil, nil, 0, fmt.Errorf("compute block access list hash for block %d: %w", b.Number64(), err)
		}
		want := concreteHeader.BlockAccessListHash
		if want == nil || *want != got {
			return nil, nil, nil, 0, fmt.Errorf("block access list hash mismatch at block %d: header %v, computed %s", b.Number64(), want, got.Hex())
		}
	}
	requests, err := ProcessExecutionBlockEnd(receipts, chainConfig, ibs, concreteHeader, p.engine)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	if !cfg.StatelessExec {
		if err := VerifyRequestsHash(chainConfig, concreteHeader, requests); err != nil {
			return nil, nil, nil, 0, err
		}
	}
	// Everything the recovery workers had left when execution finished. It was
	// the whole 63 ms before the overlap; what it reads now is the part that
	// did NOT fit under execution.
	tJoin := time.Now()
	joinRecover()
	joinRecover = func() {}
	joinWait := time.Since(tJoin)
	phases.Recover += joinWait
	phases.Exec = time.Since(tPhase) - joinWait
	tPhase = time.Now()

	var nopay map[types.Address]*uint256.Int
	if !cfg.ReadOnly {
		txs := b.Transactions()
		var err error
		var rewards []*block.Reward
		rewards, nopay, err = p.engine.Finalize(p.bc, concreteHeader, ibs, txs, nil)
		if err != nil {
			return nil, nil, nil, 0, err
		}
		var bodyRewards []*block.Reward
		if bd, ok := b.Body().(*block.Body); ok && bd != nil {
			bodyRewards = bd.Rewards
		}
		if err := checkProfile1Rewards(chainConfig, concreteHeader, rewards, bodyRewards); err != nil {
			return nil, nil, nil, 0, err
		}
	}
	phases.Finalize = time.Since(tPhase)
	p.lastPhases.Store(&phases)

	// Suppress unused variable warnings
	_ = rejectedTxs
	_ = includedTxs

	return receipts, nopay, ibs.Logs(), HeaderGasUsed(chainConfig, concreteHeader, gp, *usedGas), nil
}

// HeaderGasUsed returns the gas used a block header must carry after its
// transactions ran through gp: under Amsterdam the EIP-8037 figure,
// max(cumulative execution gas, cumulative state gas); before it the
// receipts' cumulative gas.
func HeaderGasUsed(config *params.ChainConfig, header *block.Header, gp *common.GasPool, cumulative uint64) uint64 {
	if config != nil && config.IsGlamsterdam(header.Time) {
		return gp.UsedAmsterdam()
	}
	return cumulative
}

// applyTransaction applies a single transaction and returns its receipt.
func applyTransaction(config *params.ChainConfig, engine consensus.Engine, gp *common.GasPool, ibs *state.IntraBlockState, stateWriter state.StateWriter, header *block.Header, tx *transaction.Transaction, usedGas *uint64, evm vm2.VMInterface, cfg vm2.Config) (*block.Receipt, []byte, error) {
	headerNumber, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		return nil, nil, err
	}
	rules := evm.ChainRules()

	msg, err := tx.AsMessage(transaction.MakeSignerWithTimestamp(config, headerNumber.ToBig(), header.Time), header.BaseFee)
	if err != nil {
		return nil, nil, err
	}
	NormalizeExecutionMessage(&msg, cfg.StatelessExec, engine != nil)

	txContext := NewEVMTxContext(&msg)
	if cfg.TraceJumpDest {
		txContext.TxHash = tx.Hash()
	}

	evm.Reset(txContext, ibs)

	result, err := ApplyMessage(evm, &msg, gp, true, false)
	if err != nil {
		return nil, nil, err
	}
	if err = ibs.FinalizeTx(rules, stateWriter); err != nil {
		return nil, nil, err
	}
	// EIP-7778 (Amsterdam): the block consumes the pre-refund gas; the
	// receipt's per-tx GasUsed below stays the sender-billed amount.
	*usedGas += result.BlockGasUsed

	var receipt *block.Receipt
	if !cfg.NoReceipts {
		receipt = &block.Receipt{Type: tx.Type(), CumulativeGasUsed: *usedGas}
		if result.Failed() {
			receipt.Status = block.ReceiptStatusFailed
		} else {
			receipt.Status = block.ReceiptStatusSuccessful
		}

		receipt.TxHash = tx.Hash()
		receipt.GasUsed = result.UsedGas
		if msg.To() == nil {
			receipt.ContractAddress = crypto.CreateAddress(evm.TxContext().Origin, tx.Nonce())
		}
		receipt.Logs = ibs.GetLogs(tx.Hash())
		receipt.SetBloom(block.CreateBloom(block.Receipts{receipt}))
		receipt.BlockNumber = header.Number
		receipt.TransactionIndex = uint(ibs.TxIndex())
	}

	return receipt, result.ReturnData, err
}

// ApplyTransaction creates the EVM environment and applies a transaction.
func ApplyTransaction(config *params.ChainConfig, blockHashFunc func(n uint64) types.Hash, engine consensus.Engine, author *types.Address, gp *common.GasPool, ibs *state.IntraBlockState, stateWriter state.StateWriter, header *block.Header, tx *transaction.Transaction, usedGas *uint64, cfg vm2.Config) (*block.Receipt, []byte, error) {
	blockContext := NewEVMBlockContext(header, blockHashFunc, engine, config, author)
	vmenv := vm2.NewEVM(blockContext, evmtypes.TxContext{}, ibs, config, cfg)

	return applyTransaction(config, engine, gp, ibs, stateWriter, header, tx, usedGas, vmenv, cfg)
}

// ApplyTransactionWithEVM applies a transaction reusing a pre-built EVM.
// The EVM's block context is left untouched (callers must build the EVM
// with the correct block context for `header`); only txContext + ibs
// are reset via EVM.Reset before execution. Used by block execution, mining,
// and witness replay to avoid constructing an interpreter per transaction.
func ApplyTransactionWithEVM(evm vm2.VMInterface, config *params.ChainConfig, engine consensus.Engine, gp *common.GasPool, ibs *state.IntraBlockState, stateWriter state.StateWriter, header *block.Header, tx *transaction.Transaction, usedGas *uint64, cfg vm2.Config) (*block.Receipt, []byte, error) {
	return applyTransaction(config, engine, gp, ibs, stateWriter, header, tx, usedGas, evm, cfg)
}

// NewStateReaderWriter creates a new state reader and writer pair.
// If cache is non-nil, the reader and writer are wrapped with cache-aware
// decorators to accelerate hot-path reads across blocks.
func NewStateReaderWriter(batch ethdb.Database, tx kv.RwTx, blockNumber uint64, writeChangeSets bool, cache *layered.ShardedCache) (state.StateReader, state.WriterWithChangeSets, error) {
	var stateReader state.StateReader = state.NewPlainStateReader(tx)

	var stateWriter state.WriterWithChangeSets
	if writeChangeSets {
		stateWriter = state.NewPlainStateWriter(batch, tx, blockNumber)
	} else {
		stateWriter = state.NewPlainStateWriterNoHistory(batch)
	}

	// Wrap with cache if available (LayeredDB mode).
	if cache != nil {
		stateReader = state.NewCachedStateReader(stateReader, cache)
		stateWriter = state.NewCachedStateWriter(stateWriter, cache)
	}

	return stateReader, stateWriter, nil
}
