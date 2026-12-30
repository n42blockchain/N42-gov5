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
// StateTransition: per-transaction execution driver. Handles nonce
// and balance checks, buys gas, creates or calls the target
// contract through the EVM, refunds unused gas and commits or
// reverts the IntraBlockState accordingly. Central entry point
// invoked by ApplyTransaction.

package internal

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"sync"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	cmath "github.com/n42blockchain/N42/common/math"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/u256"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/lib/common/fixedgas"
	"github.com/n42blockchain/N42/params"
)

var emptyCodeHash = crypto.Keccak256Hash(nil)

/*
The State Transitioning Model

A state transition is a change made when a transaction is applied to the current world state.
The state transitioning model does all the necessary work to work out a valid new state root.

1) Nonce handling
2) Pre pay gas
3) Create a new state object if the recipient is \0*32
4) Value transfer
== If contract creation ==

	4a) Attempt to run transaction data
	4b) If valid, use result as code for the new state object

== end ==
5) Run Script section
6) Derive new state root
*/
type StateTransition struct {
	gp         *common.GasPool
	msg        Message
	gas        uint64
	gasPrice   *uint256.Int
	gasFeeCap  *uint256.Int
	tip        *uint256.Int
	initialGas uint64
	value      *uint256.Int
	data       []byte
	state      evmtypes.IntraBlockState
	evm        vm2.VMInterface

	sharedBuyGas        *uint256.Int
	sharedBuyGasBalance *uint256.Int

	policy transitionChainPolicy

	// feeSink, when set, receives the priority-fee and EIP-1559 collector
	// credits instead of the state. The parallel executor uses it: credited
	// in every transaction, the coinbase is otherwise one write set shared by
	// the whole block, and Block-STM serialises on it. The caller applies the
	// summed credits once after the block. nil means credit the state.
	feeSink FeeSink
}

// FeeSink receives a fee credit that a StateTransition would otherwise have
// added to recipient's balance.
type FeeSink func(recipient types.Address, amount *uint256.Int)

type transitionChainPolicy struct {
	forceGasBailout            bool
	priorityFeeToSystemAddress bool
}

func newTransitionChainPolicy(cfg *params.ChainConfig) transitionChainPolicy {
	if cfg == nil {
		return transitionChainPolicy{}
	}
	parliaSemantics := cfg.UsesParliaRules()
	return transitionChainPolicy{
		forceGasBailout:            parliaSemantics,
		priorityFeeToSystemAddress: parliaSemantics,
	}
}

func (p transitionChainPolicy) shouldForceGasBailout() bool {
	return p.forceGasBailout
}

func (p transitionChainPolicy) priorityFeeRecipient(coinbase types.Address) types.Address {
	if p.priorityFeeToSystemAddress {
		return consensus.SystemAddress
	}
	return coinbase
}

func (p transitionChainPolicy) shouldCollectEIP1559Fee(msg Message, rules *params.Rules) bool {
	return rules != nil && !msg.IsFree() && rules.IsLondon && rules.IsEip1559FeeCollector
}

// Message represents a message sent to a contract.
type Message interface {
	From() types.Address
	To() *types.Address

	GasPrice() *uint256.Int
	FeeCap() *uint256.Int
	Tip() *uint256.Int
	BlobFeeCap() *uint256.Int
	BlobHashes() []types.Hash
	Gas() uint64
	Value() *uint256.Int

	Nonce() uint64
	CheckNonce() bool
	Data() []byte
	AccessList() transaction.AccessList
	AuthList() transaction.AuthorizationList // EIP-7702

	IsFree() bool
}

// directExecutionValues is implemented by *transaction.Message. Keeping this
// optional preserves compatibility with tracers, tests and chain-specific
// Message implementations while avoiding four escaping value-receiver copies
// on the normal transaction path.
type directExecutionValues interface {
	ExecutionValues() (gasPrice, feeCap, tip, value *uint256.Int)
}

// blobTxMessage is implemented by *transaction.Message. It tells a blob
// transaction without blob hashes apart from a non-blob message, which
// BlobHashes alone cannot (geth uses msg.BlobHashes != nil for this).
type blobTxMessage interface {
	IsBlobTx() bool
}

// txTypeMessage is implemented by transaction.Message: the EIP-2718 type of
// the transaction the message came from (legacy for a NewMessage one).
type txTypeMessage interface {
	TxType() uint8
}

// setCodeTxMessage is implemented by *transaction.Message. It tells a set-code
// transaction with an empty authorization list apart from other messages.
type setCodeTxMessage interface {
	IsSetCodeTx() bool
}

// ExecutionResult includes all output after executing given evm message
// no matter the execution itself is successful or not.
type ExecutionResult struct {
	UsedGas uint64 // Gas billed to the sender (refunds applied)
	// BlockGasUsed is what this tx adds to the receipts' cumulative gas.
	// Equal to UsedGas (under Amsterdam too: the block header's gas used is
	// the EIP-8037 two-dimensional figure kept by the GasPool instead).
	BlockGasUsed uint64
	// TxExecGas and TxStateGas are the transaction's EIP-8037 block-level
	// execution and state gas (Amsterdam only).
	TxExecGas  uint64
	TxStateGas uint64
	MaxUsedGas uint64 // Gas used before refunds
	Err        error  // Any error encountered during execution
	ReturnData []byte // Returned data from evm
}

// Unwrap returns the internal evm error for further analysis.
func (result *ExecutionResult) Unwrap() error {
	return result.Err
}

// Failed returns whether the execution failed.
func (result *ExecutionResult) Failed() bool { return result.Err != nil }

// Return returns the data after execution if no error occurs.
func (result *ExecutionResult) Return() []byte {
	if result.Err != nil {
		return nil
	}
	return types.CopyBytes(result.ReturnData)
}

// Revert returns the concrete revert reason if the execution is aborted by REVERT opcode.
func (result *ExecutionResult) Revert() []byte {
	if result.Err != vm2.ErrExecutionReverted {
		return nil
	}
	return types.CopyBytes(result.ReturnData)
}

// IntrinsicGas computes the 'intrinsic gas' for a message with the given data.
//
// Under Glamsterdam (Amsterdam EL) the flat 21000 decomposes per EIP-2780:
// TX_BASE (12000) + recipient touch (3000) + value write (6000), so a plain
// transfer still costs 21000 while self-transfers drop the recipient parts and
// creations charge CREATE_ACCESS instead. Access lists move to the EIP-8038
// prices plus the EIP-7981 64-gas-per-byte data surcharge. hasValue and
// isSelfTransfer feed the 2780 decomposition; they are ignored pre-Amsterdam.
func IntrinsicGas(data []byte, accessList transaction.AccessList, authList transaction.AuthorizationList, isContractCreation bool, isHomestead, isEIP2028 bool, isEIP3860 bool, isPrague bool, isGlamsterdam bool, hasValue bool, isSelfTransfer bool) (uint64, error) {
	var gas uint64
	if isGlamsterdam {
		// EIP-2780 component-based intrinsic gas.
		gas = params.TxBaseCostEIP2780
		if isContractCreation {
			gas += params.CreateAccessEIP8038
		} else if !isSelfTransfer {
			gas += params.TxColdAccountEIP2780
			if hasValue {
				gas += params.TxValueCostEIP2780
			}
		}
	} else if isContractCreation && isHomestead {
		gas = params.TxGasContractCreation
	} else {
		gas = params.TxGas
	}

	dataLen := uint64(len(data))
	if dataLen > 0 {
		var nz uint64
		for _, byt := range data {
			if byt != 0 {
				nz++
			}
		}

		// Amsterdam keeps the standard 4/16 calldata prices (EIP-7976 raises
		// only the EIP-7623 floor, applied in FloorDataGas).
		nonZeroGas := params.TxDataNonZeroGasFrontier
		if isEIP2028 || isGlamsterdam {
			nonZeroGas = params.TxDataNonZeroGasEIP2028
		}
		if (math.MaxUint64-gas)/nonZeroGas < nz {
			return 0, ErrGasUintOverflow
		}
		gas += nz * nonZeroGas

		zeroGas := params.TxDataZeroGas
		z := dataLen - nz
		if (math.MaxUint64-gas)/zeroGas < z {
			return 0, ErrGasUintOverflow
		}
		gas += z * zeroGas

		if isContractCreation && isEIP3860 {
			lenWords := toWordSize(dataLen)
			if (math.MaxUint64-gas)/params.InitCodeWordGas < lenWords {
				return 0, ErrGasUintOverflow
			}
			gas += lenWords * params.InitCodeWordGas
		}
	}

	if accessList != nil {
		accessListAddressGas := params.TxAccessListAddressGas
		accessListStorageKeyGas := params.TxAccessListStorageKeyGas
		if isGlamsterdam {
			// EIP-8038 base prices + EIP-7981 per-byte data surcharge.
			accessListAddressGas = params.TxAccessListAddressGasEIP8038 +
				params.AccessListAddressBytes*params.AccessListBytesSurchargeEIP7981
			accessListStorageKeyGas = params.TxAccessListStorageKeyGasEIP8038 +
				params.AccessListStorageKeyBytes*params.AccessListBytesSurchargeEIP7981
		}
		gas += uint64(len(accessList)) * accessListAddressGas
		gas += uint64(accessList.StorageKeys()) * accessListStorageKeyGas
	}
	if isPrague && len(authList) > 0 {
		perAuth := params.PerEmptyAccountCost
		if isGlamsterdam {
			// EIP-2780: intrinsic part of a 7702 authorization; the state
			// bytes are charged at runtime under EIP-8037.
			perAuth = params.TxAuthBaseCostEIP2780
		}
		if (math.MaxUint64-gas)/perAuth < uint64(len(authList)) {
			return 0, ErrGasUintOverflow
		}
		gas += uint64(len(authList)) * perAuth
	}
	return gas, nil
}

var stateTransitionPool = sync.Pool{
	New: func() any {
		return &StateTransition{
			sharedBuyGas:        new(uint256.Int),
			sharedBuyGasBalance: new(uint256.Int),
		}
	},
}

// NewStateTransition initialises and returns a new state transition object.
func NewStateTransition(evm vm2.VMInterface, msg Message, gp *common.GasPool) *StateTransition {
	st := stateTransitionPool.Get().(*StateTransition)
	st.gp = gp
	st.evm = evm
	st.msg = msg
	st.gas = 0
	if direct, ok := msg.(directExecutionValues); ok {
		st.gasPrice, st.gasFeeCap, st.tip, st.value = direct.ExecutionValues()
	} else {
		st.gasPrice = msg.GasPrice()
		st.gasFeeCap = msg.FeeCap()
		st.tip = msg.Tip()
		st.value = msg.Value()
	}
	st.initialGas = 0
	st.data = msg.Data()
	st.state = evm.IntraBlockState()
	st.sharedBuyGas.Clear()
	st.sharedBuyGasBalance.Clear()
	st.policy = newTransitionChainPolicy(evm.ChainConfig())
	return st
}

// release returns the StateTransition to the pool. Safe only after
// TransitionDb has fully completed (no remaining references).
func (st *StateTransition) release() {
	st.gp = nil
	st.evm = nil
	st.msg = nil
	st.gasPrice = nil
	st.gasFeeCap = nil
	st.tip = nil
	st.value = nil
	st.data = nil
	st.state = nil
	stateTransitionPool.Put(st)
}

var dbgRefundBlock = func() uint64 {
	v := os.Getenv("DBG_SSTORE")
	if v == "" {
		return 0
	}
	n, _ := strconv.ParseUint(v, 10, 64)
	return n
}()

// dbgNonceBlock (N42_NONCETRACE=<blockNum>) traces every nonce increment in a
// target block — the tx-sender increment and each EIP-7702 authority increment
// — to diagnose "nonce too low" (an authority nonce bumped one too many times).
var dbgNonceBlock = func() uint64 {
	v := os.Getenv("N42_NONCETRACE")
	if v == "" {
		return 0
	}
	n, _ := strconv.ParseUint(v, 10, 64)
	return n
}()

var dbgNonceTraceN int

// ApplyMessage computes the new state by applying the given message against the old state.
// Returns the execution result and an error if the message would always fail for that state.
// `refunds` is false when gas refunds should not be applied.
// `gasBailout` is true when the transaction should not fail if balance is insufficient for gas.
func ApplyMessage(evm vm2.VMInterface, msg Message, gp *common.GasPool, refunds bool, gasBailout bool) (*ExecutionResult, error) {
	return ApplyMessageWithFeeSink(evm, msg, gp, refunds, gasBailout, nil)
}

// ApplyMessageWithFeeSink is ApplyMessage with the block-producer fee credits
// (priority fee, EIP-1559 collector) diverted to sink instead of the state.
// The sender's gas purchase and refund still go through the state. A nil sink
// is ApplyMessage. The caller owns the equivalence: the recipients must not
// be read or written by any transaction of the block, or the deferred credit
// changes what those transactions see.
func ApplyMessageWithFeeSink(evm vm2.VMInterface, msg Message, gp *common.GasPool, refunds bool, gasBailout bool, sink FeeSink) (*ExecutionResult, error) {
	st := NewStateTransition(evm, msg, gp)
	st.feeSink = sink
	res, err := st.TransitionDb(refunds, gasBailout)
	st.release()
	if hashErr := evm.Context().HashErr; hashErr != nil {
		if herr := hashErr(); herr != nil {
			return nil, herr
		}
	}
	return res, err
}

// creditFee adds a block-producer fee to recipient, or hands it to the fee
// sink when one is installed.
func (st *StateTransition) creditFee(recipient types.Address, amount *uint256.Int) {
	if st.feeSink != nil {
		st.feeSink(recipient, amount)
		return
	}
	st.state.AddBalance(recipient, amount)
}

func (st *StateTransition) to() types.Address {
	if st.msg == nil || st.msg.To() == nil {
		return types.Address{}
	}
	return *st.msg.To()
}

func (st *StateTransition) buyGas(gasBailout bool) error {
	mgval := st.sharedBuyGas
	mgval.SetUint64(st.msg.Gas())
	mgval, overflow := mgval.MulOverflow(mgval, st.gasPrice)
	if overflow {
		return fmt.Errorf("%w: address %v", ErrInsufficientFunds, st.msg.From().Hex())
	}

	balanceCheck := mgval
	if st.gasFeeCap != nil {
		balanceCheck = st.sharedBuyGasBalance.SetUint64(st.msg.Gas())
		balanceCheck, overflow = balanceCheck.MulOverflow(balanceCheck, st.gasFeeCap)
		if overflow {
			return fmt.Errorf("%w: address %v", ErrInsufficientFunds, st.msg.From().Hex())
		}
		balanceCheck, overflow = balanceCheck.AddOverflow(balanceCheck, st.value)
		if overflow {
			return fmt.Errorf("%w: address %v", ErrInsufficientFunds, st.msg.From().Hex())
		}
	}
	blobBalanceCheck, blobFee := st.blobFeeCost(balanceCheck)
	if blobBalanceCheck != nil {
		balanceCheck = blobBalanceCheck
	}

	var subBalance bool
	if have, want := st.state.GetBalance(st.msg.From()), balanceCheck; have.Cmp(want) < 0 {
		if !gasBailout {
			return fmt.Errorf("%w: address %v have %v want %v", ErrInsufficientFunds, st.msg.From().Hex(), have, want)
		}
	} else {
		subBalance = true
	}

	if st.evm.ChainRules().IsGlamsterdam {
		// EIP-8037: the block must still have room for the worst case in
		// both dimensions; the pool is charged when the transaction settles.
		if err := st.gp.CheckGasAmsterdam(minGas(st.msg.Gas(), fixedgas.MaxTxnGasLimit), st.msg.Gas()); err != nil && !gasBailout {
			return err
		}
	} else if err := st.gp.SubGas(st.msg.Gas()); err != nil {
		if !gasBailout {
			return err
		}
	}
	st.gas += st.msg.Gas()
	st.initialGas = st.msg.Gas()

	if subBalance {
		st.state.SubBalance(st.msg.From(), mgval)
		if blobFee != nil {
			st.state.SubBalance(st.msg.From(), blobFee)
		}
	}
	return nil
}

// CheckEip1559TxGasFeeCap validates that the gas fee cap and tip conform to EIP-1559 rules.
func CheckEip1559TxGasFeeCap(from types.Address, gasFeeCap, tip, baseFee *uint256.Int, isFree bool) error {
	if gasFeeCap.Lt(tip) {
		return fmt.Errorf("%w: address %v, tip: %s, gasFeeCap: %s", ErrTipAboveFeeCap,
			from.Hex(), tip, gasFeeCap)
	}
	if baseFee != nil && gasFeeCap.Lt(baseFee) && !isFree {
		return fmt.Errorf("%w: address %v, gasFeeCap: %s baseFee: %s", ErrFeeCapTooLow,
			from.Hex(), gasFeeCap, baseFee)
	}
	return nil
}

func (st *StateTransition) preCheck(gasBailout bool) error {
	if st.msg.CheckNonce() {
		stNonce := st.state.GetNonce(st.msg.From())
		if msgNonce := st.msg.Nonce(); stNonce < msgNonce {
			return fmt.Errorf("%w: address %v, tx: %d state: %d", ErrNonceTooHigh,
				st.msg.From().Hex(), msgNonce, stNonce)
		} else if stNonce > msgNonce {
			return fmt.Errorf("%w: address %v, tx: %d state: %d", ErrNonceTooLow,
				st.msg.From().Hex(), msgNonce, stNonce)
		} else if stNonce+1 < stNonce {
			return fmt.Errorf("%w: address %v, nonce: %d", ErrNonceMax,
				st.msg.From().Hex(), stNonce)
		}

		// EIP-7825: cap the transaction gas limit from Osaka. Checked here for
		// real transactions (eth_call/estimate messages skip nonce checks and
		// this cap alike, as geth's skipGasLimitCapCheck does), so blocks that
		// arrive over devp2p or through replay are held to the same rule as
		// newPayload and the pool.
		// Amsterdam lifts the cap on the limit itself: the excess becomes the
		// EIP-8037 state-gas reservoir (checked in transitionAmsterdam).
		if st.evm.ChainRules().IsOsaka && !st.evm.ChainRules().IsGlamsterdam && st.msg.Gas() > fixedgas.MaxTxnGasLimit {
			return fmt.Errorf("%w (cap: %d, tx: %d)", ErrGasLimitTooHigh, fixedgas.MaxTxnGasLimit, st.msg.Gas())
		}
		if st.evm.ChainRules().IsGlamsterdam && st.msg.Gas() > params.MaxTxTotalGasEIP8037 {
			return fmt.Errorf("%w (cap: %d, tx: %d)", ErrGasLimitTooHigh, params.MaxTxTotalGasEIP8037, st.msg.Gas())
		}

		// EIP-3607: Reject transactions from senders with deployed code.
		// EIP-7702 exception: accounts with delegation code (0xef0100 prefix) are still valid EOA senders.
		if codeHash := st.state.GetCodeHash(st.msg.From()); codeHash != emptyCodeHash && codeHash != (types.Hash{}) {
			code := st.state.GetCode(st.msg.From())
			if !vm2.HasDelegation(code) {
				return fmt.Errorf("%w: address %v, codehash: %s", ErrSenderNoEOA,
					st.msg.From().Hex(), codeHash)
			}
		}
	}

	// EIP-1559: Validate gas fee cap against block base fee
	if st.evm.ChainRules().IsLondon {
		if !st.evm.Config().NoBaseFee || !st.gasFeeCap.IsZero() || !st.tip.IsZero() {
			if err := CheckEip1559TxGasFeeCap(st.msg.From(), st.gasFeeCap, st.tip, st.evm.Context().BaseFee, st.msg.IsFree()); err != nil {
				return err
			}
		}
	}
	// Blob transaction shape (EIP-4844, EIP-7594), checked as geth does for
	// every message including eth_call ones, so blocks imported over devp2p
	// or replayed are held to the same rules as newPayload.
	blobHashes := st.msg.BlobHashes()
	isBlobTx := len(blobHashes) > 0
	if !isBlobTx {
		if m, ok := st.msg.(blobTxMessage); ok {
			isBlobTx = m.IsBlobTx()
		}
	}
	if cfg := st.evm.ChainConfig(); cfg.IsProfile1() {
		// Standard Profile 1 admits types 0, 1, 2 and 4, and 0x05 from pqTxBlock on.
		typ := uint8(transaction.LegacyTxType)
		if m, ok := st.msg.(txTypeMessage); ok {
			typ = m.TxType()
		}
		if isBlobTx {
			typ = transaction.BlobTxType
		}
		if err := CheckProfile1TxType(cfg, st.evm.Context().BlockNumber, typ); err != nil {
			return fmt.Errorf("%w (sender %v)", err, st.msg.From().Hex())
		}
	}
	if isBlobTx {
		rules := st.evm.ChainRules()
		if !rules.IsCancun {
			return fmt.Errorf("%w: blob tx (sender %v)", ErrTxTypeNotSupported, st.msg.From().Hex())
		}
		if st.msg.To() == nil {
			return transaction.ErrBlobTxCreate
		}
		if len(blobHashes) == 0 {
			return transaction.ErrNoBlobs
		}
		if rules.IsOsaka && len(blobHashes) > transaction.BlobTxMaxBlobs {
			return transaction.ErrTooManyBlobs
		}
		for i := range blobHashes {
			if blobHashes[i][0] != transaction.VersionedHashVersionKZG {
				return fmt.Errorf("%w: blob %d", ErrInvalidBlobHashVersion, i)
			}
		}
	}
	if err := st.checkSetCodeTxShape(); err != nil {
		return err
	}
	// A call that names no blob fee (NoBaseFee is set for RPC calls only) pays none.
	if len(blobHashes) > 0 && !(st.evm.Config().NoBaseFee && st.msg.BlobFeeCap() == nil) {
		blobFeeCap := st.msg.BlobFeeCap()
		currentBlobFee := st.currentBlobBaseFee()
		if blobFeeCap == nil || currentBlobFee == nil || blobFeeCap.Lt(currentBlobFee) {
			return fmt.Errorf("%w: address %v, blobFeeCap: %s blobBaseFee: %s", transaction.ErrBlobFeeCapTooLow,
				st.msg.From().Hex(), formatUint256(blobFeeCap), formatUint256(currentBlobFee))
		}
	}
	return st.buyGas(gasBailout)
}

// checkSetCodeTxShape applies geth's EIP-7702 transaction checks: no set-code
// transaction before Prague, none without a recipient, none with an empty
// authorization list. N42 native chains are left to their own rules, except a
// Profile-1 chain, which holds the shape as part of the type (standard C3).
func (st *StateTransition) checkSetCodeTxShape() error {
	m, ok := st.msg.(setCodeTxMessage)
	cfg := st.evm.ChainConfig()
	if !ok || !m.IsSetCodeTx() || (cfg.IsN42Native() && !cfg.IsProfile1()) {
		return nil
	}
	if !st.evm.ChainRules().IsPrague {
		return fmt.Errorf("%w: set code tx (sender %v)", ErrTxTypeNotSupported, st.msg.From().Hex())
	}
	if st.msg.To() == nil {
		return fmt.Errorf("%w (sender %v)", ErrSetCodeTxCreate, st.msg.From().Hex())
	}
	if len(st.msg.AuthList()) == 0 {
		return fmt.Errorf("%w (sender %v)", ErrEmptyAuthList, st.msg.From().Hex())
	}
	return nil
}

// TransitionDb transitions the state by applying the current message and
// returning the evm execution result.
func (st *StateTransition) TransitionDb(refunds bool, gasBailout bool) (*ExecutionResult, error) {
	// BSC/Parlia always uses gas bailout for system transactions
	if st.policy.shouldForceGasBailout() {
		gasBailout = true
	}

	if err := st.preCheck(gasBailout); err != nil {
		return nil, err
	}

	if st.evm.Config().Debug {
		st.evm.Config().Tracer.CaptureTxStart(st.initialGas)
		defer func() {
			st.evm.Config().Tracer.CaptureTxEnd(st.gas)
		}()
	}

	if st.evm.ChainRules().IsGlamsterdam {
		return st.transitionAmsterdam(refunds, gasBailout)
	}

	msg := st.msg
	sender := vm2.AccountRef(msg.From())
	contractCreation := msg.To() == nil
	rules := st.evm.ChainRules()

	// Check intrinsic gas
	hasValue := st.value != nil && !st.value.IsZero()
	isSelfTransfer := !contractCreation && msg.To() != nil && *msg.To() == msg.From()
	gas, err := IntrinsicGas(st.data, st.msg.AccessList(), st.msg.AuthList(), contractCreation, rules.IsHomestead, rules.IsIstanbul, rules.IsShanghai, rules.IsPrague, rules.IsGlamsterdam, hasValue, isSelfTransfer)
	if err != nil {
		return nil, err
	}
	if st.gas < gas {
		return nil, fmt.Errorf("%w: have %d, want %d", ErrIntrinsicGas, st.gas, gas)
	}
	st.gas -= gas

	// EIP-7623: Floor data gas for Prague/Pectra
	var floorDataGas uint64
	if rules.IsPrague {
		floorDataGas = vm2.FloorDataGas(st.data, rules.IsGlamsterdam)
		if st.initialGas < floorDataGas {
			return nil, fmt.Errorf("%w: have %d, want %d", ErrIntrinsicGas, st.initialGas, floorDataGas)
		}
	}

	// EIP-3860: cap the initcode of a creation transaction (raised by
	// EIP-7954 in Glamsterdam). N42 native chains are left to their own rules,
	// except a Profile-1 chain, which takes Amsterdam's cap from block 0 (C6).
	if cfg := st.evm.ChainConfig(); contractCreation && rules.IsShanghai && (!cfg.IsN42Native() || cfg.IsProfile1()) {
		maxInitCode := uint64(params.MaxInitCodeSize)
		if rules.IsGlamsterdam {
			maxInitCode = params.MaxInitCodeSizeEIP7954
		}
		if uint64(len(st.data)) > maxInitCode {
			return nil, fmt.Errorf("%w: code size %d limit %d", ErrMaxInitCodeSizeExceeded, len(st.data), maxInitCode)
		}
	}

	var bailout bool
	if gasBailout {
		if !msg.Value().IsZero() && !st.evm.Context().CanTransfer(st.state, msg.From(), msg.Value()) {
			bailout = true
		}
	}

	// Set up access list (EIP-2929)
	if rules.IsBerlin {
		st.state.PrepareAccessList(msg.From(), msg.To(), vm2.ActivePrecompiles(rules), msg.AccessList())
		// EIP-3651: Warm COINBASE
		if rules.IsShanghai {
			st.state.AddAddressToAccessList(st.evm.Context().Coinbase)
		}
	}

	var (
		ret   []byte
		vmerr error
	)
	if contractCreation {
		ret, _, st.gas, vmerr = st.evm.Create(sender, st.data, st.gas, st.value)
	} else {
		if dbgNonceBlock > 0 && dbgNonceTraceN < 80 {
			dbgNonceTraceN++
			fmt.Fprintf(os.Stderr, "NONCE want=%d bn=%d sender=%x nonceBefore=%d nAuth=%d\n",
				dbgNonceBlock, st.evm.Context().BlockNumber, msg.From(), st.state.GetNonce(sender.Address()), len(msg.AuthList()))
		}
		st.state.SetNonce(msg.From(), st.state.GetNonce(sender.Address())+1)
		if rules.IsPrague && msg.AuthList() != nil {
			if err := st.applyAuthorizations(msg.AuthList()); err != nil {
				return nil, err
			}
		}
		if rules.IsPrague {
			if delegatedAddr, ok := vm2.ParseDelegation(st.state.GetCode(st.to())); ok {
				st.state.AddAddressToAccessList(delegatedAddr)
			}
		}
		ret, st.gas, vmerr = st.evm.Call(sender, st.to(), st.data, st.gas, st.value, bailout)
	}

	maxUsedGas := max(st.gasUsed(), floorDataGas)
	if refunds {
		// Dump refund state when DBG_SSTORE targets this block.
		if dbgRefundBlock > 0 && st.evm.Context().BlockNumber == dbgRefundBlock {
			if ti, ok := st.state.(interface{ TxIndex() int }); ok {
				fmt.Fprintf(os.Stderr, "REFUND bn=%d ti=%d gasUsed=%d refund=%d\n",
					st.evm.Context().BlockNumber, ti.TxIndex(), st.gasUsed(), st.state.GetRefund())
			}
		}
		if rules.IsLondon {
			st.refundGas(params.RefundQuotientEIP3529, floorDataGas)
		} else {
			st.refundGas(params.RefundQuotient, floorDataGas)
		}
	} else if rules.IsPrague && floorDataGas > 0 {
		if gasUsed := st.gasUsed(); gasUsed < floorDataGas {
			st.gas = st.initialGas - floorDataGas
		}
	}

	// Calculate effective tip and distribute to block producer
	effectiveTip := st.gasPrice
	if rules.IsLondon {
		if st.gasFeeCap.Gt(st.evm.Context().BaseFee) {
			effectiveTip = cmath.Min256(st.tip, new(uint256.Int).Sub(st.gasFeeCap, st.evm.Context().BaseFee))
		} else {
			effectiveTip = u256.Num0
		}
	}

	amount := new(uint256.Int).SetUint64(st.gasUsed())
	amount.Mul(amount, effectiveTip)
	st.creditFee(st.policy.priorityFeeRecipient(st.evm.Context().Coinbase), amount)

	// EIP-1559 fee collection
	if st.policy.shouldCollectEIP1559Fee(msg, rules) {
		burntContractAddress := *st.evm.ChainConfig().Eip1559FeeCollector
		burnAmount := new(uint256.Int).Mul(new(uint256.Int).SetUint64(st.gasUsed()), st.evm.Context().BaseFee)
		st.creditFee(burntContractAddress, burnAmount)
	}

	return &ExecutionResult{
		UsedGas:      st.gasUsed(),
		BlockGasUsed: st.gasUsed(),
		MaxUsedGas:   maxUsedGas,
		Err:          vmerr,
		ReturnData:   ret,
	}, nil
}

// refundGas returns unused gas to the sender and the block gas pool.
// Glamsterdam blocks settle gas in transitionAmsterdam instead.
func (st *StateTransition) refundGas(refundQuotient uint64, floorDataGas uint64) {
	refund := st.gasUsed() / refundQuotient
	if refund > st.state.GetRefund() {
		refund = st.state.GetRefund()
	}
	st.gas += refund
	if floorDataGas > 0 {
		maxRemainingGas := st.initialGas - floorDataGas
		if st.gas > maxRemainingGas {
			st.gas = maxRemainingGas
		}
	}

	remaining := new(uint256.Int).Mul(new(uint256.Int).SetUint64(st.gas), st.gasPrice)
	st.state.AddBalance(st.msg.From(), remaining)
	st.gp.AddGas(st.gas)
}

func (st *StateTransition) gasUsed() uint64 {
	return st.initialGas - st.gas
}

func (st *StateTransition) currentBlobBaseFee() *uint256.Int {
	if len(st.msg.BlobHashes()) == 0 {
		return nil
	}
	if cfg := st.evm.ChainConfig(); cfg != nil && !st.evm.Context().BlobFeeGiven {
		return cfg.CalcBlobFee(st.evm.Context().ExcessBlobGas, st.evm.Context().Time)
	}
	if st.evm.Context().BlobBaseFee == nil {
		return nil
	}
	return new(uint256.Int).Set(st.evm.Context().BlobBaseFee)
}

func (st *StateTransition) blobFeeCost(balanceCheck *uint256.Int) (*uint256.Int, *uint256.Int) {
	if len(st.msg.BlobHashes()) == 0 {
		return nil, nil
	}
	blobGas := uint64(len(st.msg.BlobHashes())) * params.BlobTxBlobGasPerBlob
	blobFeeCap := st.msg.BlobFeeCap()
	currentBlobFee := st.currentBlobBaseFee()
	if blobFeeCap == nil || currentBlobFee == nil {
		return nil, nil
	}
	maxBlobCost := new(uint256.Int).SetUint64(blobGas)
	maxBlobCost.Mul(maxBlobCost, blobFeeCap)
	balanceCheck = new(uint256.Int).Add(balanceCheck, maxBlobCost)

	actualBlobCost := new(uint256.Int).SetUint64(blobGas)
	actualBlobCost.Mul(actualBlobCost, currentBlobFee)
	return balanceCheck, actualBlobCost
}

func formatUint256(v *uint256.Int) string {
	if v == nil {
		return "<nil>"
	}
	return v.Hex()
}

// toWordSize returns the ceiled word size required for init code payment calculation.
func toWordSize(size uint64) uint64 {
	if size > math.MaxUint64-31 {
		return math.MaxUint64/32 + 1
	}
	return (size + 31) / 32
}

// applyAuthorizations processes the EIP-7702 authorization list.
// For each valid authorization, it sets delegation code on the signer's account.
func (st *StateTransition) applyAuthorizations(authList transaction.AuthorizationList) error {
	for _, auth := range authList {
		if auth == nil {
			continue
		}

		// Chain ID must match or be 0 (wildcard)
		if !auth.ChainID.IsZero() && auth.ChainID.CmpBig(st.evm.ChainConfig().ChainID) != 0 {
			continue
		}
		// Nonce must remain within EIP-2681 bounds.
		if auth.Nonce+1 < auth.Nonce {
			continue
		}

		signer, err := auth.RecoverSigner()
		if err != nil {
			continue
		}
		st.state.AddAddressToAccessList(signer)

		// Nonce must match
		signerNonce := st.state.GetNonce(signer)
		if auth.Nonce != signerNonce {
			continue
		}

		wasEmpty := st.state.Empty(signer)
		// The refund keys on existence in the trie, not emptiness: an empty
		// account that predates EIP-158 still exists (geth: state.Exist).
		existed := st.state.Exist(signer)

		// Account must not have non-delegation code
		existingCode := st.state.GetCode(signer)
		if len(existingCode) > 0 && !vm2.HasDelegation(existingCode) {
			continue
		}

		rules := st.evm.ChainRules()
		if existed && params.PerEmptyAccountCost > params.PerAuthBaseCost && !rules.IsGlamsterdam {
			// Pre-Amsterdam 7702 refund for pre-existing authorities.
			// EIP-2780 removes it: the (lower) intrinsic auth charge
			// applies unconditionally, with no refund.
			st.state.AddRefund(params.PerEmptyAccountCost - params.PerAuthBaseCost)
		}
		if rules.IsGlamsterdam {
			// EIP-2780/8037/8038 runtime charges per applied authority:
			// first write to the account (ACCOUNT_WRITE), state gas for a
			// brand-new account, and state gas for net-new delegation
			// designator bytes (23 x 1530).
			//
			// Exhaustion STOPS applying further authorizations; it does not
			// invalidate the transaction. This keeps EIP-7702's established
			// shape — an authorization that cannot be applied is skipped and
			// the transaction proceeds — and, critically, keeps transaction
			// validity a function of the intrinsic cost alone, which is what
			// the pool and the block builder can price at admission. Making
			// it fatal instead would make validity depend on per-authority
			// state the pool cannot see, handing an attacker free miner work
			// (execute N-1 authorizations, then force a revert).
			// The charge is evaluated BEFORE any mutation for this authority,
			// so a skipped one leaves no partial state.
			// (Recheck the charged AMOUNTS when the EIP text freezes; the
			// failure MODE above is the conservative choice either way.)
			charge := uint64(params.AccountWriteEIP8038)
			if wasEmpty {
				charge += params.StateBytesPerNewAccount * params.CostPerStateByteEIP8037
			}
			if auth.Address != (types.Address{}) && len(existingCode) == 0 {
				charge += params.StateBytesPerAuthBase * params.CostPerStateByteEIP8037
			}
			if st.gas < charge {
				break
			}
			st.gas -= charge
		}
		if dbgNonceBlock > 0 && dbgNonceTraceN < 200 {
			dbgNonceTraceN++
			fmt.Fprintf(os.Stderr, "NONCE bn=%d AUTH signer=%x authNonce=%d stateNonce=%d -> %d (txSender=%x)\n",
				st.evm.Context().BlockNumber, signer, auth.Nonce, signerNonce, signerNonce+1, st.msg.From())
		}
		st.state.SetNonce(signer, signerNonce+1)
		if auth.Address == (types.Address{}) {
			st.state.SetCode(signer, nil)
		} else {
			st.state.SetCode(signer, vm2.AddressToDelegation(auth.Address))
		}
	}

	return nil
}
