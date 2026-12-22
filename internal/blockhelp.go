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
// Package core implements the Ethereum consensus protocol.

package internal

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/math"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/u256"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

type SyncMode string

const (
	TriesInMemory               = 128
	systemCallGas               = 30_000_000
	beaconRootsHistoryBufferLen = 8191
)

type RejectedTx struct {
	Index int    `json:"index"    gencodec:"required"`
	Err   string `json:"error"    gencodec:"required"`
}

type RejectedTxs []*RejectedTx

type EphemeralExecResult struct {
	StateRoot        types.Hash            `json:"stateRoot"`
	TxRoot           types.Hash            `json:"txRoot"`
	ReceiptRoot      types.Hash            `json:"receiptsRoot"`
	LogsHash         types.Hash            `json:"logsHash"`
	Bloom            types.Bloom           `json:"logsBloom"        gencodec:"required"`
	Receipts         block.Receipts        `json:"receipts"`
	Rejected         RejectedTxs           `json:"rejected,omitempty"`
	Difficulty       *math.HexOrDecimal256 `json:"currentDifficulty" gencodec:"required"`
	GasUsed          math.HexOrDecimal64   `json:"gasUsed"`
	StateSyncReceipt *block.Receipt        `json:"-"`
}

// SysCallContract executes a system call to a contract using the system address as sender.
func SysCallContract(contract types.Address, data []byte, chainConfig params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine) (result []byte, err error) {
	headerNumber, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		return nil, err
	}
	if chainConfig.DAOForkSupport && chainConfig.DAOForkBlock != nil && chainConfig.DAOForkBlock.Cmp(headerNumber.ToBig()) == 0 {
		misc.ApplyDAOHardFork(ibs)
	}

	msg := transaction.NewMessage(
		state.SystemAddress,
		&contract,
		0, u256.Num0,
		systemCallGas, u256.Num0,
		nil, nil, nil, nil,
		data, nil, false,
		true, // isFree
	)
	vmConfig := vm.Config{NoReceipts: true}

	policy := newExecutionChainPolicy(&chainConfig, params.ConsensusType(""))
	author, txContext := policy.systemCallContext(header, msg)

	blockContext := NewEVMBlockContext(header, GetHashFn(header, nil), engine, &chainConfig, author)
	if chainConfig.IsGlamsterdam(header.Time) {
		// Like the start-of-block system calls and geth's system-call
		// mode, make no value transfer: the system address is then never
		// touched and stays out of the EIP-7928 block access list.
		transfer := blockContext.Transfer
		blockContext.Transfer = func(db evmtypes.IntraBlockState, sender, recipient types.Address, amount *uint256.Int, bailout bool) {
			if sender == state.SystemAddress {
				return
			}
			transfer(db, sender, recipient, amount, bailout)
		}
	}
	evm := vm.NewEVM(blockContext, txContext, ibs, &chainConfig, vmConfig)
	if rules := evm.ChainRules(); rules.IsBerlin {
		ibs.PrepareAccessList(msg.From(), msg.To(), vm.ActivePrecompiles(rules), nil)
		if rules.IsShanghai {
			ibs.AddAddressToAccessList(blockContext.Coinbase)
		}
	}

	setSystemCallStateGasReservoir(evm)
	ret, _, err := evm.Call(
		vm.AccountRef(msg.From()),
		*msg.To(),
		msg.Data(),
		msg.Gas(),
		msg.Value(),
		false,
	)
	if policy.shouldIgnoreSystemCallError() && err != nil {
		return nil, nil
	}
	return ret, err
}

// setSystemCallStateGasReservoir gives an Amsterdam system call its EIP-8037
// state-gas reservoir, sized for SYSTEM_MAX_SSTORES_PER_CALL new slots, on
// top of its execution gas. Earlier forks have no reservoir.
func setSystemCallStateGasReservoir(evm *vm.EVM) {
	if evm.ChainRules().IsGlamsterdam {
		evm.SetStateGasReservoir(params.SystemMaxSStoresPerCallEIP8037 * params.StateBytesPerStorageSet * params.CostPerStateByteEIP8037)
	}
}

func appendExecutionRequest(requests []hexutil.Bytes, requestType byte, payload []byte) []hexutil.Bytes {
	if len(payload) == 0 {
		return requests
	}
	grouped := make([]byte, 1+len(payload))
	grouped[0] = requestType
	copy(grouped[1:], payload)
	return append(requests, hexutil.Bytes(grouped))
}

// CollectDepositExecutionRequests extracts EIP-6110 deposit requests from block
// receipts, taking DepositEvent logs from the given deposit contract only.
func CollectDepositExecutionRequests(receipts block.Receipts, depositContract types.Address) ([]hexutil.Bytes, error) {
	var serialized []byte
	for _, receipt := range receipts {
		if receipt == nil {
			continue
		}
		for _, lg := range receipt.Logs {
			if lg == nil || lg.Address != depositContract {
				continue
			}
			if len(lg.Topics) == 0 || lg.Topics[0] != vm.DepositEventSignature {
				continue
			}
			deposit, err := vm.ParseDepositLog(lg.Topics, lg.Data)
			if err != nil {
				return nil, fmt.Errorf("failed to parse deposit logs: %w", err)
			}
			serialized = append(serialized, deposit.Serialize()...)
		}
	}
	return appendExecutionRequest(nil, vm.DepositRequestType, serialized), nil
}

// ProcessBeaconBlockRoot applies the EIP-4788 system call before block transaction execution.
func ProcessBeaconBlockRoot(beaconRoot *types.Hash, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine) error {
	// Standard block execution finalizes the system-call with a NoopWriter; the
	// changes live in the IntraBlockState dirty set and are persisted later by
	// the end-of-block CommitBlock/MakeWriteSet (which flushes stateObjectsDirty).
	return processBeaconBlockRoot(beaconRoot, chainConfig, ibs, header, engine, state.NewNoopWriter())
}

// ProcessBeaconBlockRootWithWriter is ProcessBeaconBlockRoot but finalizes the
// EIP-4788 beacon-roots system writes through the supplied writer rather than
// discarding them. Callers that persist block state via FinalizeTx (journal-
// based) instead of CommitBlock/MakeWriteSet (stateObjectsDirty-based) MUST use
// this: ProcessBeaconBlockRoot's own FinalizeTx clears the journal, so a later
// journal-based flush never persists the beacon writes — they would reach the
// hashed-state root (via the still-dirty storage at IntermediateRoot) but never
// the plain Storage table, diverging the two. The replay engine uses this.
func ProcessBeaconBlockRootWithWriter(beaconRoot *types.Hash, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, writer state.StateWriter) error {
	return processBeaconBlockRoot(beaconRoot, chainConfig, ibs, header, nil, writer)
}

func processBeaconBlockRoot(beaconRoot *types.Hash, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine, writer state.StateWriter) error {
	if beaconRoot == nil || chainConfig == nil || ibs == nil || header == nil {
		return nil
	}
	headerNumber, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		return err
	}
	rules := chainConfig.RulesWithTimestamp(headerNumber.Uint64(), header.Time)
	if rules == nil || !rules.IsCancun {
		return nil
	}

	if !chainConfig.UsesDirectBeaconRootWrites() {
		beaconRootSystemCall(*beaconRoot, chainConfig, ibs, header, engine)
		return ibs.FinalizeTx(rules, writer)
	}

	// N42 native chains: write the ring buffer slots directly, whether or not
	// the contract has code (see params.ChainConfig.UsesDirectBeaconRootWrites).
	timestampSlot := types.Hash{}
	uint256.NewInt(header.Time % beaconRootsHistoryBufferLen).WriteToSlice(timestampSlot[:])

	rootSlot := types.Hash{}
	uint256.NewInt((header.Time % beaconRootsHistoryBufferLen) + beaconRootsHistoryBufferLen).WriteToSlice(rootSlot[:])

	timestampValue := uint256.NewInt(header.Time)
	rootValue := uint256.NewInt(0).SetBytes(beaconRoot[:])
	ibs.SetState(params.BeaconRootsAddress, &timestampSlot, *timestampValue)
	ibs.SetState(params.BeaconRootsAddress, &rootSlot, *rootValue)
	return ibs.FinalizeTx(rules, writer)
}

// beaconRootSystemCall makes the EIP-4788 system call the way geth's
// ProcessBeaconBlockRoot does: caller SYSTEM_ADDRESS, 30M gas, zero value,
// input = the beacon root, error ignored. Like geth's system-call mode the
// call does no value transfer, so neither the system address nor the contract
// is touched: the system address is never read or created, and an absent
// contract stays absent (EIP-158 early return). It also keeps the state reads
// identical to the direct write (contract account, then its two slots), which
// the eth-el witness stream depends on. The caller finalizes the state.
func beaconRootSystemCall(beaconRoot types.Hash, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine) {
	contract := params.BeaconRootsAddress
	msg := transaction.NewMessage(
		state.SystemAddress,
		&contract,
		0, u256.Num0,
		systemCallGas, u256.Num0,
		nil, nil, nil, nil,
		beaconRoot[:], nil, false,
		true, // isFree
	)
	blockContext := NewEVMBlockContext(header, GetHashFn(header, nil), engine, chainConfig, &header.Coinbase)
	transfer := blockContext.Transfer
	blockContext.Transfer = func(db evmtypes.IntraBlockState, sender, recipient types.Address, amount *uint256.Int, bailout bool) {
		if sender == state.SystemAddress {
			return
		}
		transfer(db, sender, recipient, amount, bailout)
	}
	evm := vm.NewEVM(blockContext, NewEVMTxContext(msg), ibs, chainConfig, vm.Config{NoReceipts: true})
	// geth resets the access list to {0x0} and adds the contract. Warmth only
	// affects gas, which the system call does not charge to the block, but it
	// must not leak into the first transaction: reset the list again after the
	// call rather than relying on every caller to Prepare before it.
	ibs.ResetAccessList()
	if evm.ChainRules().IsBerlin {
		ibs.AddAddressToAccessList(types.Address{})
		ibs.AddAddressToAccessList(contract)
	}
	setSystemCallStateGasReservoir(evm)
	_, _, _ = evm.Call(vm.AccountRef(state.SystemAddress), contract, beaconRoot[:], systemCallGas, u256.Num0, false)
	ibs.ResetAccessList()
}

// ProcessExecutionBlockStart applies shared start-of-block execution hooks in
// canonical order.
func ProcessExecutionBlockStart(parentBeaconRoot *types.Hash, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine) error {
	if err := ProcessBeaconBlockRoot(parentBeaconRoot, chainConfig, ibs, header, engine); err != nil {
		return err
	}
	return ProcessPragueBlockStart(chainConfig, ibs, header)
}

// ProcessPragueBlockStart applies Prague/Pectra start-of-block system operations:
//   - EIP-2935: store the parent block hash in the ring buffer once the history
//     contract has been deployed.
//
// Must be called BEFORE transaction execution, after ProcessBeaconBlockRoot.
func ProcessPragueBlockStart(chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header) error {
	return ProcessPragueBlockStartWithWriter(chainConfig, ibs, header, state.NewNoopWriter())
}

// ProcessPragueBlockStartWithWriter is ProcessPragueBlockStart finalizing the
// EIP-2935 write through the supplied writer.
func ProcessPragueBlockStartWithWriter(chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, writer state.StateWriter) error {
	if chainConfig == nil || ibs == nil || header == nil {
		return nil
	}
	headerNumber, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		return err
	}
	rules := chainConfig.RulesWithTimestamp(headerNumber.Uint64(), header.Time)
	if rules == nil || !rules.IsPrague {
		return nil
	}
	registry := resolvePragueSystemContractRegistry(chainConfig, rules, header.Time)

	// EIP-2935 deployment may happen before, on, or after the fork block depending
	// on the fixture. Only store history once the contract actually exists.
	if ibs.GetCodeSize(registry.historyStorage) == 0 {
		return nil
	}
	if rules.IsGlamsterdam {
		historySystemCall(registry.historyStorage, chainConfig, ibs, header)
		return ibs.FinalizeTx(rules, writer)
	}
	vm.StoreParentBlockHash(ibs, headerNumber.Uint64()-1, header.ParentHash)
	return ibs.FinalizeTx(rules, writer)
}

// historySystemCall makes the EIP-2935 system call the way geth's
// ProcessParentBlockHash does: caller SYSTEM_ADDRESS, 30M gas plus the
// EIP-8037 state-gas reservoir, zero value, input = the parent hash. Earlier
// forks write the ring-buffer slot directly (vm.StoreParentBlockHash), which
// matches the canonical contract; Amsterdam executes whatever code the
// contract holds, as its state-gas accounting applies to it. A failing call
// leaves the state as the call left it and does not invalidate the block.
// Like beaconRootSystemCall it does no value transfer and keeps the access
// list of the first transaction clean. The caller finalizes the state.
func historySystemCall(contract types.Address, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header) {
	msg := transaction.NewMessage(
		state.SystemAddress,
		&contract,
		0, u256.Num0,
		systemCallGas, u256.Num0,
		nil, nil, nil, nil,
		header.ParentHash[:], nil, false,
		true, // isFree
	)
	blockContext := NewEVMBlockContext(header, GetHashFn(header, nil), nil, chainConfig, &header.Coinbase)
	transfer := blockContext.Transfer
	blockContext.Transfer = func(db evmtypes.IntraBlockState, sender, recipient types.Address, amount *uint256.Int, bailout bool) {
		if sender == state.SystemAddress {
			return
		}
		transfer(db, sender, recipient, amount, bailout)
	}
	evm := vm.NewEVM(blockContext, NewEVMTxContext(msg), ibs, chainConfig, vm.Config{NoReceipts: true})
	ibs.ResetAccessList()
	ibs.AddAddressToAccessList(types.Address{})
	ibs.AddAddressToAccessList(contract)
	setSystemCallStateGasReservoir(evm)
	_, _, _ = evm.Call(vm.AccountRef(state.SystemAddress), contract, header.ParentHash[:], systemCallGas, u256.Num0, false)
	ibs.ResetAccessList()
}

// ProcessPragueSystemCalls applies Prague/Pectra end-of-block system contract
// calls that may invalidate the payload if they error.
// EIP-7002 (withdrawal requests) and EIP-7251 (consolidation requests) system
// contracts MUST have code deployed at their addresses; otherwise the block is invalid.
func ProcessPragueSystemCalls(chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine) ([]hexutil.Bytes, error) {
	return processPragueSystemCalls(chainConfig, ibs, header, engine, state.NewNoopWriter())
}

func processPragueSystemCalls(chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine, noop state.StateWriter) ([]hexutil.Bytes, error) {
	if chainConfig == nil || ibs == nil || header == nil {
		return nil, nil
	}
	headerNumber, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		return nil, err
	}
	rules := chainConfig.RulesWithTimestamp(headerNumber.Uint64(), header.Time)
	if rules == nil || !rules.IsPrague {
		return nil, nil
	}
	registry := resolvePragueSystemContractRegistry(chainConfig, rules, header.Time)

	requests := make([]hexutil.Bytes, 0, 2)
	var callNs, finNs int64
	// N42_SYSCALL_FINALIZE_ONCE on a state that keeps its pending credits
	// detached: both calls, then one FinalizeTx over their union. The
	// first finalize after the parallel fold is the one that walks the
	// whole block; the second only re-walked the pending credits the first
	// left in the journal. Nothing the second call does reads what the
	// first finalize changes: the two contracts' storage is disjoint
	// (storageEpoch and transient storage only matter per slot of the
	// same address), the access list and the refund are not reset by
	// FinalizeTx's effect on the call (the refund of a system call is
	// discarded), the call's snapshot reverts only its own entries, and
	// the one account both calls touch, the system address, is finalized
	// between them (FinalizeSharedCaller) when the skipped finalize would
	// have deleted it, so the second call replaces it as before.
	once := state.SyscallFinalizeOnceOn() && ibs.DetachedPendingCredits()
	for _, systemCall := range registry.executionRequests {
		t0 := time.Now()
		if ibs.GetCodeSize(systemCall.contract) == 0 {
			return nil, fmt.Errorf("System contract address %s has empty code", systemCall.contract.Hex())
		}
		ret, err := SysCallContract(systemCall.contract, nil, *chainConfig, ibs, header, engine)
		if err != nil {
			return nil, fmt.Errorf("system call failed to execute: %w", err)
		}
		requests = appendExecutionRequest(requests, systemCall.requestType, ret)
		t1 := time.Now()
		if once {
			// What the skipped FinalizeTx does that the next call sees:
			// the caller both calls share, touched empty, is deleted.
			ibs.FinalizeSharedCaller(rules, state.SystemAddress)
			callNs += int64(time.Since(t0))
			continue
		}
		if err := ibs.FinalizeTx(rules, noop); err != nil {
			return nil, err
		}
		callNs += int64(t1.Sub(t0))
		finNs += int64(time.Since(t1))
	}
	if once {
		t1 := time.Now()
		if err := ibs.FinalizeTx(rules, noop); err != nil {
			return nil, err
		}
		finNs = int64(time.Since(t1))
	}
	lastBlockEndCallNanos.Store(callNs)
	lastBlockEndFinalizeNanos.Store(finNs)
	return requests, nil
}

// lastBlockEndCallNanos / lastBlockEndFinalizeNanos split the most recent
// Prague block end (ProcessPragueSystemCalls): the system calls themselves
// and their FinalizeTx, for the import phases line (whichever state ran it
// last: observability only).
var lastBlockEndCallNanos, lastBlockEndFinalizeNanos atomic.Int64

// ProcessExecutionBlockEnd applies shared end-of-block execution hooks and
// returns any execution requests emitted by the active fork.
func ProcessExecutionBlockEnd(receipts block.Receipts, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine) ([]hexutil.Bytes, error) {
	return ProcessExecutionBlockEndWithWriter(receipts, chainConfig, ibs, header, engine, state.NewNoopWriter())
}

// ProcessExecutionBlockEndWithWriter is ProcessExecutionBlockEnd finalizing
// the system calls' writes through writer (replay).
func ProcessExecutionBlockEndWithWriter(receipts block.Receipts, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine, writer state.StateWriter) ([]hexutil.Bytes, error) {
	if chainConfig == nil || ibs == nil || header == nil {
		return nil, nil
	}
	headerNumber, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		return nil, err
	}
	rules := chainConfig.RulesWithTimestamp(headerNumber.Uint64(), header.Time)
	if rules == nil || !rules.IsPrague {
		return nil, nil
	}

	requests, err := CollectDepositExecutionRequests(receipts, chainConfig.DepositContract())
	if err != nil {
		return nil, err
	}
	pragueRequests, err := processPragueSystemCalls(chainConfig, ibs, header, engine, writer)
	if err != nil {
		return nil, err
	}
	requests = append(requests, pragueRequests...)
	// The deferred-execution write stores this hash with the block's result
	// (on profile 1 the next header carries it, AM25).
	ibs.SetBlockRequestsHash(ExecutionRequestsHash(requests))
	return requests, nil
}

// StampRequestsHash sets a built header's RequestsHash from the requests the
// block's execution produced, from the chain's Prague time on (EIP-7685);
// other headers are left as they are. On profile 1 the value is the block's
// own result, which the builder replaces with the parent's before sealing:
// requestsHash is a deferred field there (AM25, A10).
func StampRequestsHash(chainConfig *params.ChainConfig, header *block.Header, requests []hexutil.Bytes) {
	if !chainConfig.IsPrague(header.Time) {
		return
	}
	rh := ExecutionRequestsHash(requests)
	header.RequestsHash = &rh
}

// RequestsHashDeferred reports whether a header at time carries its parent's
// executed requests hash instead of its own: profile 1 (AM25, A10).
func RequestsHashDeferred(chainConfig *params.ChainConfig, time uint64) bool {
	return chainConfig.IsProfile1() && chainConfig.IsPrague(time) && chainConfig.IsDeferredExecution(time)
}

// VerifyRequestsHash checks a header's RequestsHash against the requests the
// block's execution produced, from the chain's Prague time on (EIP-7685);
// other blocks pass. On profile 1 the header carries the parent's value,
// checked against the stored result of the parent (checkDeferredHeader).
func VerifyRequestsHash(chainConfig *params.ChainConfig, header *block.Header, requests []hexutil.Bytes) error {
	if !chainConfig.IsPrague(header.Time) || RequestsHashDeferred(chainConfig, header.Time) {
		return nil
	}
	got := ExecutionRequestsHash(requests)
	if header.RequestsHash == nil || *header.RequestsHash != got {
		return fmt.Errorf("requests hash mismatch at block %s: header %v, computed %s", header.Number, header.RequestsHash, got.Hex())
	}
	return nil
}

// ExecutionRequestsHash computes the EIP-7685 requests hash committed in the
// header from Prague: sha256 over the sha256 of each non-empty request, in
// request-type order. Requests carrying only a type byte are skipped.
func ExecutionRequestsHash(requests []hexutil.Bytes) types.Hash {
	sorted := make([]hexutil.Bytes, len(requests))
	copy(sorted, requests)
	sort.SliceStable(sorted, func(i, j int) bool {
		if len(sorted[i]) == 0 {
			return false
		}
		if len(sorted[j]) == 0 {
			return true
		}
		return sorted[i][0] < sorted[j][0]
	})
	aggregate := sha256.New()
	for _, request := range sorted {
		if len(request) <= 1 {
			continue
		}
		sum := sha256.Sum256(request)
		_, _ = aggregate.Write(sum[:])
	}
	var out types.Hash
	_ = out.SetBytes(aggregate.Sum(nil))
	return out
}

// CollectPragueExecutionRequests assembles Prague execution requests from both
// deposit receipts and Prague end-of-block system calls.
func CollectPragueExecutionRequests(receipts block.Receipts, chainConfig *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine) ([]hexutil.Bytes, error) {
	return ProcessExecutionBlockEnd(receipts, chainConfig, ibs, header, engine)
}

// FinalizeBlockExecution finalizes block execution by running engine finalization
// and committing state changes.
func FinalizeBlockExecution(engine consensus.Engine, header *block.Header,
	txs transaction.Transactions, stateWriter state.WriterWithChangeSets, cc *params.ChainConfig, ibs *state.IntraBlockState,
	receipts block.Receipts, headerReader consensus.ChainHeaderReader, isMining bool) (newBlock block.IBlock, newTxs transaction.Transactions, newReceipt block.Receipts, err error) {
	headerNumber, err := requireHeaderNumber(header, "header number unavailable")
	if err != nil {
		return nil, nil, nil, err
	}

	if isMining {
		newBlock, _, _, err = engine.FinalizeAndAssemble(headerReader, header, ibs, txs, nil, receipts)
	} else {
		_, _, err = engine.Finalize(headerReader, header, ibs, txs, nil)
	}
	if err != nil {
		return nil, nil, nil, err
	}

	if err := ibs.CommitBlock(cc.Rules(headerNumber.Uint64()), stateWriter); err != nil {
		return nil, nil, nil, fmt.Errorf("committing block %d failed: %w", headerNumber.Uint64(), err)
	}
	if err := stateWriter.WriteChangeSets(); err != nil {
		return nil, nil, nil, fmt.Errorf("writing changesets for block %d failed: %w", headerNumber.Uint64(), err)
	}
	if err := stateWriter.WriteHistory(); err != nil {
		return nil, nil, nil, fmt.Errorf("writing history for block %d failed: %w", headerNumber.Uint64(), err)
	}

	return newBlock, newTxs, newReceipt, nil
}
