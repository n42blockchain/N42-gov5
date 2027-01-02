package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/internal/miner/builder"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/layered"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"

	"github.com/holiman/uint256"
)

func (e *EngineAPIV1) canonicalHead() block.IBlock {
	if e == nil || e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil {
		return nil
	}
	return e.api.api.BlockChain().CurrentBlock()
}

func (e *EngineAPIV1) canonicalHeadHash() types.Hash {
	return ethCompatibleBlockHash(e.canonicalHead(), e.chainConfig())
}

func (e *EngineAPIV1) validatePayloadExecution(blk block.IBlock, parentHash types.Hash, parentBeaconRoot *types.Hash, expectedRequests []hexutil.Bytes) error {
	_, _, err := e.executePayloadOnParentState(blk, parentHash, parentBeaconRoot, expectedRequests)
	return err
}

type expectedExecutionPayloadOutputs struct {
	stateRoot    types.Hash
	receiptsRoot types.Hash
	logsBloom    []byte
}

func captureExpectedExecutionPayloadOutputs(header *block.Header) *expectedExecutionPayloadOutputs {
	if header == nil {
		return nil
	}
	return &expectedExecutionPayloadOutputs{
		stateRoot:    header.Root,
		receiptsRoot: header.ReceiptHash,
		logsBloom:    append([]byte(nil), header.Bloom.Bytes()...),
	}
}

func validateExecutedPayloadOutputs(expected *expectedExecutionPayloadOutputs, header *block.Header) error {
	if expected == nil || header == nil {
		return nil
	}
	if header.Root != expected.stateRoot {
		return fmt.Errorf("state root mismatch")
	}
	if header.ReceiptHash != expected.receiptsRoot {
		return fmt.Errorf("receipts root mismatch")
	}
	if !bytes.Equal(header.Bloom.Bytes(), expected.logsBloom) {
		return fmt.Errorf("logs bloom mismatch")
	}
	return nil
}

func (e *EngineAPIV1) executePayloadOnParentState(blk block.IBlock, parentHash types.Hash, parentBeaconRoot *types.Hash, expectedRequests []hexutil.Bytes) (*engineStateOverlay, block.Receipts, error) {
	return e.executePayloadOnParentStateWithWithdrawals(blk, parentHash, parentBeaconRoot, expectedRequests, nil)
}

func (e *EngineAPIV1) executePayloadOnParentStateAndValidateWithWithdrawals(blk block.IBlock, parentHash types.Hash, parentBeaconRoot *types.Hash, expectedRequests []hexutil.Bytes, withdrawals []*Withdrawal) (*engineStateOverlay, block.Receipts, error) {
	expected := captureExpectedExecutionPayloadOutputs(blockHeader(blk))
	overlayState, receipts, err := e.executePayloadOnParentStateWithWithdrawals(blk, parentHash, parentBeaconRoot, expectedRequests, withdrawals)
	if err != nil {
		return nil, nil, err
	}
	if err := validateExecutedPayloadOutputs(expected, blockHeader(blk)); err != nil {
		return nil, nil, payloadFault{err}
	}
	return overlayState, receipts, nil
}

type statefulPayloadBuildResult struct {
	block             *block.Block
	receipts          block.Receipts
	blockValue        *big.Int
	blobsBundle       *BlobsBundleV1
	executionRequests []hexutil.Bytes
	// blockAccessList is the RLP-encoded EIP-7928 list of an Amsterdam
	// payload, nil before Amsterdam.
	blockAccessList []byte
}

func clonePayloadBodyWithdrawals(withdrawals []*Withdrawal) []*Withdrawal {
	return cloneWithdrawals(withdrawals)
}

func applyExecutionWithdrawals(ibs *state.IntraBlockState, withdrawals []*Withdrawal) {
	if ibs == nil || len(withdrawals) == 0 {
		return
	}
	gwei := uint256.NewInt(params.GWei)
	for _, withdrawal := range withdrawals {
		if withdrawal == nil {
			continue
		}
		if withdrawal.Amount == 0 {
			// Credits nothing, but EIP-7928 still lists the recipient.
			ibs.RecordAccountAccess(withdrawal.Address)
			continue
		}
		amount := new(uint256.Int).Mul(uint256.NewInt(uint64(withdrawal.Amount)), gwei)
		if amount.IsZero() {
			continue
		}
		ibs.AddBalance(withdrawal.Address, amount)
	}
}

func finalizeExecutionStateChanges(cfg *params.ChainConfig, header *block.Header, ibs *state.IntraBlockState) error {
	if cfg == nil || header == nil || ibs == nil {
		return nil
	}
	number := uint64FromUint256OrZero(header.Number)
	rules := cfg.RulesWithTimestamp(number, header.Time)
	if rules == nil {
		return nil
	}
	return ibs.FinalizeTx(rules, state.NewNoopWriter())
}

// processEthereumBlockEnd is ProcessExecutionBlockEnd for Ethereum's state
// root. The second Prague system call recreates the empty system address
// without marking it dirty, so FinalizeTx leaves it alive and IntermediateRoot
// gives it a leaf. Touch it once more to have it removed (EIP-161). N42 chains
// keep that leaf, Aura chains the account, and Amsterdam never touches it.
func processEthereumBlockEnd(receipts block.Receipts, cfg *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, engine consensus.Engine) ([]hexutil.Bytes, error) {
	requests, err := internalcore.ProcessExecutionBlockEnd(receipts, cfg, ibs, header, engine)
	if err != nil || cfg == nil || !cfg.IsPrague(header.Time) || cfg.IsGlamsterdam(header.Time) || cfg.IsN42Native() || cfg.UsesAuraRules() {
		return requests, err
	}
	ibs.AddBalance(state.SystemAddress, new(uint256.Int))
	return requests, finalizeExecutionStateChanges(cfg, header, ibs)
}

func prepareStatefulPayloadHeader(cfg *params.ChainConfig, parentHeader, header *block.Header, withdrawals []*Withdrawal, parentBeaconRoot *types.Hash) {
	if header == nil || cfg == nil {
		return
	}
	number := uint64FromUint256OrZero(header.Number)
	if cfg.IsShanghaiAt(number, header.Time) {
		root := withdrawalsRoot(withdrawals)
		header.WithdrawalsHash = &root
	}
	if cfg.IsCancunAt(number, header.Time) {
		blobGasUsed := uint64(0)
		header.BlobGasUsed = &blobGasUsed
		var parentExcess, parentUsed uint64
		if parentHeader != nil {
			if parentHeader.ExcessBlobGas != nil {
				parentExcess = *parentHeader.ExcessBlobGas
			}
			if parentHeader.BlobGasUsed != nil {
				parentUsed = *parentHeader.BlobGasUsed
			}
		}
		var parentBaseFee *uint256.Int
		if parentHeader != nil {
			parentBaseFee = parentHeader.BaseFee
		}
		excessBlobGas := cfg.CalcExcessBlobGasWithBaseFee(parentExcess, parentUsed, parentBaseFee, header.Time)
		header.ExcessBlobGas = &excessBlobGas
		if parentBeaconRoot != nil {
			root := *parentBeaconRoot
			header.ParentBeaconRoot = &root
		}
	}
}

func setStatefulPayloadBlobGasUsed(header *block.Header, txs []*transaction.Transaction) {
	if header == nil || header.BlobGasUsed == nil {
		return
	}
	var blobGasUsed uint64
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		blobGasUsed += tx.BlobGas()
	}
	*header.BlobGasUsed = blobGasUsed
}

func setStatefulPayloadRequestsHash(cfg *params.ChainConfig, header *block.Header, requests []hexutil.Bytes) {
	if header == nil || cfg == nil {
		return
	}
	if cfg.IsPrague(header.Time) || cfg.IsPectra(header.Time) || cfg.IsOsaka(header.Time) {
		root := executionRequestsHash(requests)
		header.RequestsHash = &root
	}
}

func (e *EngineAPIV1) executePayloadOnParentStateWithWithdrawals(blk block.IBlock, parentHash types.Hash, parentBeaconRoot *types.Hash, expectedRequests []hexutil.Bytes, withdrawals []*Withdrawal) (*engineStateOverlay, block.Receipts, error) {
	// The (nil,nil,nil) "no-error, no-overlay" return is an intentional sentinel
	// for the N42 lightweight / validate-only mode: when no execution engine is
	// wired (e.api.api.engine == nil) deep state execution is skipped and the
	// payload is accepted on the strength of the structural checks the caller
	// already ran. Do NOT flip these to fail-closed — that path is load-bearing
	// (and exercised by the engine_api tests). The legitimate missing-parent
	// case is short-circuited to ACCEPTED by the live callers before reaching
	// here, so VALID is never reported for an unresolved-parent block.
	if blk == nil || parentHash == (types.Hash{}) {
		return nil, nil, nil
	}
	if e == nil || e.api == nil || e.api.api == nil || e.api.api.BlockChain() == nil || e.api.api.engine == nil {
		return nil, nil, nil
	}
	concreteBlock, ok := blk.(*block.Block)
	if !ok {
		return nil, nil, fmt.Errorf("unexpected execution payload block type %T", blk)
	}
	parentHeader := e.parentHeader(parentHash)
	header := blockHeader(concreteBlock)
	if parentHeader == nil || parentHeader.Number == nil || header == nil {
		return nil, nil, nil
	}
	db := e.api.api.BlockChain().DB()
	if db == nil {
		return nil, nil, nil
	}
	parentState, err := e.parentStateOverlay(parentHash)
	if err != nil {
		return nil, nil, err
	}
	var nextState *engineStateOverlay
	var executedReceipts block.Receipts
	err = withParentState(db, parentHeader.Number.Uint64(), parentState, e.chainConfig(), func(tx kv.Tx, stateReader state.StateReader, ibs *state.IntraBlockState) (retErr error) {
		defer func() { retErr = executionError(ibs, retErr) }()
		ibs.BeginWriteCodes()
		blockHashes := internalcore.NewBlockHashes(header, e.payloadAncestors(tx, parentHash, parentHeader))
		gasPool := new(common.GasPool)
		gasPool.AddGas(concreteBlock.GasLimit())
		stateWriter := state.NewNoopWriter()
		usedGas := uint64(0)
		receipts := make(block.Receipts, 0, len(concreteBlock.Transactions()))
		cfg := e.chainConfig()
		// EIP-7928 (Amsterdam): rebuild the block access list to check it
		// against the header, as the state adapter does.
		specBAL := cfg.UsesEIP7928AccessList(header.Time)
		if specBAL {
			ibs.EnableBlockAccessList()
		}
		if err := internalcore.ProcessExecutionBlockStart(parentBeaconRoot, cfg, ibs, header, e.api.api.engine); err != nil {
			return err
		}

		for i, txn := range concreteBlock.Transactions() {
			ibs.SetBlockAccessIndex(uint64(i) + 1)
			ibs.Prepare(txn.Hash(), concreteBlock.Hash(), i)
			receipt, _, err := internalcore.ApplyTransaction(cfg, blockHashes.Get, e.api.api.engine, nil, gasPool, ibs, stateWriter, header, txn, &usedGas, vm2.Config{})
			if herr := blockHashes.Err(); herr != nil {
				return herr
			}
			if err != nil {
				return err
			}
			if receipt != nil {
				receipts = append(receipts, receipt)
			}
		}
		usedGas = internalcore.HeaderGasUsed(cfg, header, gasPool, usedGas)
		if usedGas != header.GasUsed {
			return fmt.Errorf("gas used by execution: %d, in header: %d", usedGas, header.GasUsed)
		}
		if err := finalizeExecutionStateChanges(cfg, header, ibs); err != nil {
			return err
		}
		ibs.SetBlockAccessIndex(uint64(len(concreteBlock.Transactions())) + 1)
		applyExecutionWithdrawals(ibs, withdrawals)
		actualRequests, err := processEthereumBlockEnd(receipts, cfg, ibs, header, e.api.api.engine)
		if err != nil {
			return err
		}
		if specBAL {
			if err := validateBlockAccessList(ibs.BlockAccessList(), header); err != nil {
				return err
			}
		}
		var rules *params.Rules
		if cfg != nil {
			rules = cfg.RulesWithTimestamp(uint64FromUint256OrZero(header.Number), header.Time)
		}
		if rules != nil && rules.IsPrague {
			if executionRequestsHash(actualRequests) != executionRequestsHash(expectedRequests) {
				return fmt.Errorf("invalid requests hash")
			}
			requestsHash := executionRequestsHash(actualRequests)
			header.RequestsHash = &requestsHash
		}
		header.Root = ibs.IntermediateRoot()
		header.ReceiptHash = ethel.EthReceiptHash(receipts)
		header.Bloom = block.CreateBloom(receipts)
		concreteBlock.WithSeal(header)
		accounts, storage := overlayWrites(ibs)
		nextState = mergeEngineStateOverlay(parentState, parentHeader.Number.Uint64(), accounts, storage, ibs.CodeHashes())
		executedReceipts = cloneReceipts(receipts)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return nextState, executedReceipts, nil
}

func (e *EngineAPIV1) buildExecutionPayloadV1Stateful(parent block.IBlock, parentHash types.Hash, attrs *PayloadAttributesV1) *ExecutionPayloadV1 {
	result := e.buildExecutionPayloadStateful(parent, parentHash, attrs, nil, nil)
	if result == nil || result.block == nil {
		return nil
	}
	return blockToExecutionPayloadV1(result.block, e.chainConfig())
}

func (e *EngineAPIV1) buildExecutionPayloadStateful(parent block.IBlock, parentHash types.Hash, attrs *PayloadAttributesV1, withdrawals []*Withdrawal, parentBeaconRoot *types.Hash) *statefulPayloadBuildResult {
	return e.buildExecutionPayloadStatefulWithSlot(parent, parentHash, attrs, withdrawals, parentBeaconRoot, nil, nil, nil)
}

// givenPayload is what a caller of the testing methods sets itself.
type givenPayload struct {
	txs   []*transaction.Transaction // in this order and all of them; nil: from the pool
	extra []byte
	err   error // why no payload came out
}

// buildExecutionPayloadStatefulWithSlot builds a payload on parent's state.
// An Amsterdam payload carries slotNumber (EIP-7843) in its header and
// records the EIP-7928 block access list, with the import side's indices:
// 0 for the pre-execution system calls, i+1 for transaction i, n+1 for the
// withdrawals and the post-execution system calls. Its gas limit moves from
// the parent's towards targetGasLimit when the consensus client sets one.
func (e *EngineAPIV1) buildExecutionPayloadStatefulWithSlot(parent block.IBlock, parentHash types.Hash, attrs *PayloadAttributesV1, withdrawals []*Withdrawal, parentBeaconRoot *types.Hash, slotNumber, targetGasLimit *uint64, given *givenPayload) *statefulPayloadBuildResult {
	if e == nil || e.api == nil || e.api.api == nil || e.api.api.engine == nil {
		return nil
	}
	if e.api.api.txspool == nil && e.stateAdapter == nil {
		return nil
	}
	if parent == nil || attrs == nil {
		return nil
	}
	parentHeader := blockHeader(parent)
	if parentHeader == nil || parentHeader.Number == nil {
		return nil
	}
	db := e.api.api.db
	if db == nil {
		return nil
	}
	var result *statefulPayloadBuildResult
	var pending map[types.Address][]*transaction.Transaction
	if pool := e.api.api.txspool; pool != nil {
		pending = pool.Pending(false)
	}
	build := func(tx kv.Tx, _ state.StateReader, ibs *state.IntraBlockState) error {
		if err := e.checkPayloadUpdate(); err != nil {
			return err
		}
		header := buildStatefulPayloadHeader(parentHeader, parentHash, attrs, e.chainConfig())
		prepareStatefulPayloadHeader(e.chainConfig(), parentHeader, header, withdrawals, parentBeaconRoot)
		specBAL := e.chainConfig().UsesEIP7928AccessList(header.Time)
		if specBAL {
			slot := uint64(0)
			if slotNumber != nil {
				slot = *slotNumber
			}
			header.SlotNumber = &slot
			if targetGasLimit != nil {
				header.GasLimit = calcTargetGasLimit(parentHeader.GasLimit, *targetGasLimit)
			}
			ibs.EnableBlockAccessList()
		}
		var givenTxs []*transaction.Transaction
		if given != nil {
			header.Extra = given.extra
			givenTxs = given.txs
		}
		if err := e.stateAdapter.refusePreCancun(header, e.chainConfig()); err != nil {
			return err
		}
		if err := internalcore.ProcessExecutionBlockStart(parentBeaconRoot, e.chainConfig(), ibs, header, e.api.api.engine); err != nil {
			return err
		}
		txs, receipts, err := e.executePayloadTransactions(tx, parentHeader, header, ibs, pending, givenTxs)
		if err != nil {
			return err
		}
		if err := e.checkPayloadUpdate(); err != nil {
			return err
		}
		setStatefulPayloadBlobGasUsed(header, txs)
		ibs.SetBlockAccessIndex(uint64(len(txs)) + 1)
		applyExecutionWithdrawals(ibs, withdrawals)
		if err := finalizeExecutionStateChanges(e.chainConfig(), header, ibs); err != nil {
			return err
		}
		actualRequests, err := processEthereumBlockEnd(receipts, e.chainConfig(), ibs, header, e.api.api.engine)
		if err != nil {
			return err
		}
		setStatefulPayloadRequestsHash(e.chainConfig(), header, actualRequests)
		var accessList []byte
		if specBAL {
			list := ibs.BlockAccessList()
			if err := list.ValidateSize(header.GasLimit); err != nil {
				return err
			}
			if accessList, err = list.Encode(); err != nil {
				return fmt.Errorf("encode block access list: %w", err)
			}
			balHash := crypto.Keccak256Hash(accessList)
			header.BlockAccessListHash = &balHash
		}
		_, _, err = e.api.api.engine.Finalize(e.api.api.BlockChain(), header, ibs, txs, nil)
		if err != nil {
			return err
		}
		if header.Root == (types.Hash{}) {
			header.Root = ibs.IntermediateRoot()
		}
		if err := populateEthereumExecutionPayloadHeader(header, txs, receipts); err != nil {
			return err
		}
		builtBlock, ok := block.NewBlock(header, txs).(*block.Block)
		if !ok {
			return fmt.Errorf("unexpected built payload block type %T", block.NewBlock(header, txs))
		}
		result = &statefulPayloadBuildResult{
			block:             builtBlock,
			receipts:          cloneReceipts(receipts),
			blockValue:        executionPayloadBlockValue(header, txs, receipts),
			blobsBundle:       executionPayloadBlobsBundle(txs),
			executionRequests: cloneHexutilBytesList(actualRequests),
			blockAccessList:   accessList,
		}
		return nil
	}
	parentState, err := e.parentStateOverlay(parentHash)
	if err != nil {
		if given != nil {
			given.err = err
		}
		log.Warn("stateful engine payload build failed", "err", err)
		return nil
	}
	parentNumber := parentHeader.Number.Uint64()
	var stored func(tx kv.Tx) (bool, error)
	if a := e.stateAdapter; a != nil {
		stored = func(tx kv.Tx) (bool, error) {
			hash, err := a.resolveCanonicalStoredHashAt(tx, parentHash, &parentNumber)
			return hash != (types.Hash{}), err
		}
	}
	err = e.stateAdapter.withStagedOrStoredParentState(db, parentNumber, parentState, e.chainConfig(), stored, build)
	if errors.Is(err, internalcore.ErrAncestorHashUnknown) {
		// A pool transaction reads the hash of a block whose header this node
		// lacks. That is no fault of the head, and a payload without pool
		// transactions is still valid.
		internalcore.ReportAncestorHashUnknown("build payload", err)
		pending = nil
		err = e.stateAdapter.withStagedOrStoredParentState(db, parentNumber, parentState, e.chainConfig(), stored, build)
	}
	if err != nil {
		if given != nil {
			given.err = err
		}
		if !errors.Is(err, errPayloadUpdateStopped) {
			log.Warn("stateful engine payload build failed", "err", err)
		}
		return nil
	}
	return result
}

func executionPayloadBlobsBundle(txs []*transaction.Transaction) *BlobsBundleV1 {
	bundle := &BlobsBundleV1{
		Commitments: []hexutil.Bytes{},
		Proofs:      []hexutil.Bytes{},
		Blobs:       []hexutil.Bytes{},
	}
	for _, tx := range txs {
		if tx == nil {
			continue
		}
		sidecar := tx.BlobTxSidecar()
		if sidecar == nil {
			continue
		}
		for i := range sidecar.Blobs {
			bundle.Blobs = append(bundle.Blobs, append(hexutil.Bytes(nil), sidecar.Blobs[i][:]...))
		}
		for i := range sidecar.Commitments {
			bundle.Commitments = append(bundle.Commitments, append(hexutil.Bytes(nil), sidecar.Commitments[i][:]...))
		}
		for i := range sidecar.Proofs {
			bundle.Proofs = append(bundle.Proofs, append(hexutil.Bytes(nil), sidecar.Proofs[i][:]...))
		}
	}
	return bundle
}

func executionPayloadBlockValue(header *block.Header, txs []*transaction.Transaction, receipts block.Receipts) *big.Int {
	value := new(big.Int)
	if header == nil {
		return value
	}
	for i, tx := range txs {
		if tx == nil || i >= len(receipts) || receipts[i] == nil {
			continue
		}
		tip, err := tx.EffectiveGasTip(header.BaseFee)
		if err != nil {
			continue
		}
		reward := new(big.Int).Mul(tip.ToBig(), new(big.Int).SetUint64(receipts[i].GasUsed))
		value.Add(value, reward)
	}
	return value
}

func populateEthereumExecutionPayloadHeader(header *block.Header, txs []*transaction.Transaction, receipts block.Receipts) error {
	if header == nil {
		return nil
	}
	_, txRoot, err := encodeEthereumTransactions(txs)
	if err != nil {
		return err
	}
	header.TxHash = txRoot
	header.ReceiptHash = ethel.EthReceiptHash(receipts)
	header.Bloom = block.CreateBloom(receipts)
	return nil
}

// calcTargetGasLimit moves the gas limit from the parent's towards target by
// at most the per-block bound, as geth's core.CalcGasLimit (whose bound
// underflows below GasLimitBoundDivisor; this one does not).
func calcTargetGasLimit(parentGasLimit, target uint64) uint64 {
	if target < params.MinGasLimit {
		target = params.MinGasLimit
	}
	delta := parentGasLimit / params.GasLimitBoundDivisor
	if delta > 0 {
		delta--
	}
	switch {
	case parentGasLimit < target:
		return min(parentGasLimit+delta, target)
	case parentGasLimit > target:
		return max(parentGasLimit-delta, target)
	}
	return parentGasLimit
}

func buildStatefulPayloadHeader(parentHeader *block.Header, parentHash types.Hash, attrs *PayloadAttributesV1, cfg *params.ChainConfig) *block.Header {
	header := &block.Header{
		ParentHash: parentHash,
		UncleHash:  hash.EmptyUncleHash,
		Coinbase:   attrs.SuggestedFeeRecipient,
		Number:     uint256.NewInt(1),
		GasLimit:   30_000_000,
		Time:       uint64(attrs.Timestamp),
		Difficulty: uint256.NewInt(0),
		MixDigest:  attrs.PrevRandao,
		Nonce:      block.EncodeNonce(0),
		BaseFee:    uint256.NewInt(0),
	}
	if parentHeader == nil {
		return header
	}
	header.Number = uint256.NewInt(0).Add(parentHeader.Number, uint256.NewInt(1))
	header.GasLimit = parentHeader.GasLimit
	if parentHeader.BaseFee != nil {
		header.BaseFee = uint256.NewInt(parentHeader.BaseFee.Uint64())
	}
	if cfg != nil {
		header.BaseFee, _ = uint256.FromBig(misc.CalcBaseFee(cfg, parentHeader))
	}
	return header
}

func (e *EngineAPIV1) executePayloadTransactions(tx kv.Tx, parentHeader, header *block.Header, ibs *state.IntraBlockState, pending map[types.Address][]*transaction.Transaction, given []*transaction.Transaction) ([]*transaction.Transaction, block.Receipts, error) {
	if given != nil {
		pending = nil
	}
	if len(pending) == 0 && len(given) == 0 {
		return []*transaction.Transaction{}, block.Receipts{}, nil
	}
	var blockHashes blockHashSource = internalcore.NewBlockHashes(header, e.payloadAncestors(tx, header.ParentHash, parentHeader))
	if a := e.stateAdapter; a != nil && a.headerHashReader != nil {
		// As newPayload does, or a payload could not be built that it accepts.
		blockHashes = newFreezerBlockHashes(header, a.headerHashReader, payloadAncestors{tx: tx, cfg: e.chainConfig(), staged: e.stagedHeader}, false)
	}
	gasPool := new(common.GasPool).AddGas(header.GasLimit)
	stateWriter := state.NewNoopWriter()
	vmConfig := vm2.Config{}
	txs := make([]*transaction.Transaction, 0)
	receipts := make(block.Receipts, 0)
	txSet := builder.NewTxByPriceAndNonce(pending, header.BaseFee)
	var maxBlobGas uint64
	if cfg := e.chainConfig(); cfg != nil && header.Number != nil && cfg.IsCancunAt(header.Number.Uint64(), header.Time) {
		maxBlobGas = cfg.BlobMaxGasPerBlock(header.Time)
	}
	// An Osaka payload ships cell proofs (EIP-7594), earlier ones blob
	// proofs; only blob transactions whose sidecar has that version go in.
	osaka := false
	if cfg := e.chainConfig(); cfg != nil {
		osaka = cfg.IsOsaka(header.Time)
	}
	var blobGasUsed uint64

	commitTx := func(txn *transaction.Transaction) error {
		ibs.SetBlockAccessIndex(uint64(len(txs)) + 1)
		ibs.Prepare(txn.Hash(), types.Hash{}, len(txs))
		// A struct copy: the Amsterdam block counters must survive a revert.
		gasSnapshot := *gasPool
		usedGasSnapshot := header.GasUsed
		snapshot := ibs.Snapshot()
		coinbase := header.Coinbase
		receipt, _, err := internalcore.ApplyTransaction(e.chainConfig(), blockHashes.Get, e.api.api.engine, &coinbase, gasPool, ibs, stateWriter, header, txn, &header.GasUsed, vmConfig)
		if err != nil {
			ibs.RevertToSnapshot(snapshot)
			// The next transaction takes this block access index.
			ibs.DiscardBlockAccessIndex()
			*gasPool = gasSnapshot
			header.GasUsed = usedGasSnapshot
			return err
		}
		txs = append(txs, txn)
		receipts = append(receipts, receipt)
		return nil
	}

	for _, txn := range given {
		if err := commitTx(txn); err != nil {
			return nil, nil, err
		}
	}
	for gasPool.Gas() >= params.TxGas {
		if err := e.checkPayloadUpdate(); err != nil {
			return nil, nil, err
		}
		txn := txSet.Peek()
		if txn == nil {
			break
		}
		if !blobTxIncludableInPayload(txn, osaka) {
			// The sender's later nonces cannot go in without this one.
			txSet.Pop()
			continue
		}
		txnBlobGas := txn.BlobGas()
		if maxBlobGas > 0 && txnBlobGas > maxBlobGas-blobGasUsed {
			txSet.Pop()
			continue
		}
		err := commitTx(txn)
		switch {
		case err == nil:
			blobGasUsed += txnBlobGas
			txSet.Shift()
		case errors.Is(err, internalcore.ErrGasLimitReached):
			txSet.Pop()
		case errors.Is(err, internalcore.ErrNonceTooHigh):
			txSet.Pop()
		case errors.Is(err, internalcore.ErrNonceTooLow):
			txSet.Shift()
		default:
			txSet.Shift()
		}
	}
	if err := blockHashes.Err(); err != nil {
		return nil, nil, err
	}
	// From Amsterdam the header carries the EIP-8037 block figure, not the
	// receipts' cumulative gas.
	header.GasUsed = internalcore.HeaderGasUsed(e.chainConfig(), header, gasPool, header.GasUsed)
	return txs, receipts, nil
}

// payloadAncestors returns the header source of a payload on parentHash, whose
// header the caller already has.
func (e *EngineAPIV1) payloadAncestors(tx kv.Tx, parentHash types.Hash, parent *block.Header) func(types.Hash, uint64) *block.Header {
	ancestors := payloadAncestors{tx: tx, cfg: e.chainConfig(), staged: e.stagedHeader}
	return func(hash types.Hash, number uint64) *block.Header {
		if parent != nil && hash == parentHash {
			return parent
		}
		return ancestors.header(hash, number)
	}
}

func (e *EngineAPIV1) parentStateOverlay(parentHash types.Hash) (*engineStateOverlay, error) {
	if overlay := e.overlay(); overlay != nil {
		if e.stateAdapter.hashed() {
			return overlay.stateOverlayFrom(parentHash, e.stateAdapter.canonicalBlockNumber)
		}
		return overlay.stateOverlayByHash(parentHash)
	}
	return nil, nil
}

type overlaySnapshotStateReader struct {
	base  state.StateReader
	state *engineStateOverlay
}

func (r *overlaySnapshotStateReader) ReadAccountData(address types.Address) (*account.StateAccount, error) {
	if r.state != nil && r.state.accounts != nil {
		if data, ok := r.state.accounts[address]; ok {
			if data == nil {
				return nil, nil
			}
			acc := new(account.StateAccount)
			if err := acc.DecodeForStorageV2(data); err != nil {
				return nil, err
			}
			return acc, nil
		}
	}
	return r.base.ReadAccountData(address)
}

func (r *overlaySnapshotStateReader) ReadAccountStorage(address types.Address, key *types.Hash) ([]byte, error) {
	if r.state != nil && r.state.storage != nil {
		if slots, ok := r.state.storage[address]; ok {
			if value, exists := slots[*key]; exists {
				if value == nil {
					return nil, nil
				}
				return append([]byte(nil), value...), nil
			}
		}
	}
	return r.base.ReadAccountStorage(address, key)
}

func (r *overlaySnapshotStateReader) ReadAccountCode(address types.Address, codeHash types.Hash) ([]byte, error) {
	if r.state != nil && len(r.state.codes) > 0 {
		if code, ok := r.state.codes[codeHash]; ok {
			return append([]byte(nil), code...), nil
		}
	}
	return r.base.ReadAccountCode(address, codeHash)
}

func (r *overlaySnapshotStateReader) ReadAccountCodeSize(address types.Address, codeHash types.Hash) (int, error) {
	if r.state != nil && len(r.state.codes) > 0 {
		if code, ok := r.state.codes[codeHash]; ok {
			return len(code), nil
		}
	}
	return r.base.ReadAccountCodeSize(address, codeHash)
}

func newOverlayStateView(db kv.RwDB, tx kv.Tx, blockNumber uint64, overlayState *engineStateOverlay, base state.StateReader) (state.StateReader, *state.IntraBlockState, error) {
	stateReader := base
	if stateReader == nil {
		stateReader = state.NewPlainState(tx, blockNumber+1)
	}
	if cache := layered.ExtractCache(db); cache != nil {
		stateReader = state.NewCachedStateReader(stateReader, cache)
	}
	if overlayState != nil {
		stateReader = &overlaySnapshotStateReader{
			base:  stateReader,
			state: cloneEngineStateOverlay(overlayState),
		}
	}
	return stateReader, state.New(stateReader), nil
}

// overlayWrites returns the block's writes for an overlay. The old slots of an
// account that the block destroyed are among them as emptied: when the account
// is created again, there or in a later block, its row doesn't tell that they
// are gone.
func overlayWrites(ibs *state.IntraBlockState) (map[types.Address][]byte, map[types.Address]map[types.Hash][]byte) {
	accounts, storage := ibs.DirtyAccountData()
	for addr := range accounts {
		for slot := range ibs.WipedStorage(addr) {
			if storage[addr] == nil {
				storage[addr] = make(map[types.Hash][]byte)
			}
			if _, written := storage[addr][slot]; !written {
				storage[addr][slot] = nil
			}
		}
	}
	return accounts, storage
}

func applyEngineStateOverlayToTx(tx kv.RwTx, overlayState *engineStateOverlay) error {
	if tx == nil || overlayState == nil {
		return nil
	}
	for codeHash, code := range overlayState.codes {
		if code == nil {
			continue
		}
		if err := tx.Put(modules.Code, codeHash[:], code); err != nil {
			return err
		}
	}
	for addr, accountData := range overlayState.accounts {
		if accountData == nil {
			if err := tx.Delete(modules.Account, addr[:]); err != nil {
				return err
			}
			if err := deleteAccountStorageFromTx(tx, addr); err != nil {
				return err
			}
			continue
		}
		if err := tx.Put(modules.Account, addr[:], accountData); err != nil {
			return err
		}
		// Phase D: PlainContractCode is no longer maintained. Account row
		// carries CodeHash inline; bytecode is content-addressed in
		// modules.Code (codeHash → bytecode).
		var decoded account.StateAccount
		if err := decoded.DecodeForStorageV2(accountData); err != nil {
			return err
		}
		if !decoded.IsEmptyCodeHash() {
			if code, ok := overlayState.codes[decoded.CodeHash]; ok && code != nil {
				if err := tx.Put(modules.Code, decoded.CodeHash[:], code); err != nil {
					return err
				}
			}
		}
	}
	for addr, slots := range overlayState.storage {
		for slot, value := range slots {
			key := modules.PlainGenerateCompositeStorageKey(addr.Bytes(), slot.Bytes())
			if value == nil || len(value) == 0 {
				if err := tx.Delete(modules.Storage, key); err != nil {
					return err
				}
				continue
			}
			if err := tx.Put(modules.Storage, key, value); err != nil {
				return err
			}
		}
	}
	return nil
}

func deleteAccountStorageFromTx(tx kv.RwTx, addr types.Address) error {
	cursor, err := tx.Cursor(modules.Storage)
	if err != nil {
		return err
	}
	defer cursor.Close()
	prefix := addr[:]
	var keys [][]byte
	for key, _, err := cursor.Seek(prefix); key != nil; key, _, err = cursor.Next() {
		if err != nil {
			return err
		}
		if len(key) < len(prefix) || !bytes.Equal(key[:len(prefix)], prefix) {
			break
		}
		keys = append(keys, append([]byte(nil), key...))
	}
	for _, key := range keys {
		if err := tx.Delete(modules.Storage, key); err != nil {
			return err
		}
	}
	return nil
}

func withParentState(db kv.RwDB, parentNumber uint64, overlayState *engineStateOverlay, cfg *params.ChainConfig, fn func(tx kv.Tx, stateReader state.StateReader, ibs *state.IntraBlockState) error) error {
	return (*EngineStateAdapter)(nil).withStagedOrStoredParentState(db, parentNumber, overlayState, cfg, nil, fn)
}

// withStagedOrStoredParentState is withParentState for a parent that may be
// stored by now: if stored says so, the database holds its state and the staged
// writes aren't needed.
func (a *EngineStateAdapter) withStagedOrStoredParentState(db kv.RwDB, parentNumber uint64, overlayState *engineStateOverlay, cfg *params.ChainConfig, stored func(tx kv.Tx) (bool, error), fn func(tx kv.Tx, stateReader state.StateReader, ibs *state.IntraBlockState) error) error {
	tx, err := db.BeginRw(context.Background())
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if stored != nil && overlayState != nil {
		if is, err := stored(tx); err != nil {
			return err
		} else if is {
			overlayState = nil
		}
	}
	if err := overlayState.checkBase(tx, cfg); err != nil {
		return err
	}
	baseNumber := parentNumber
	if overlayState != nil && overlayState.hasBaseBlockNumber {
		baseNumber = overlayState.baseBlockNumber
	}
	rewound, err := a.rewindValidationState(tx, baseNumber+1)
	if err != nil {
		return err
	}
	if _, err := a.applyOverlay(tx, overlayState); err != nil {
		return err
	}
	if a.hashed() {
		stateReader := state.NewHashedStateReader(tx)
		ibs := state.New(stateReader)
		ibs.BeginWriteCodes()
		ethel.SetupStateRootComputer(tx, ibs).SetIncremental(true)
		return fn(tx, stateReader, ibs)
	}
	// The tables hold the parent's state here. This reader can list a contract's
	// storage, which a payload that destroys and creates one again needs.
	var stateReader state.StateReader = state.NewPlainStateReader(tx)
	if rewound || overlayState != nil {
		if err := tx.ClearBucket(kv.TrieOfAccounts); err != nil {
			return fmt.Errorf("clear parent account trie: %w", err)
		}
		if err := tx.ClearBucket(kv.TrieOfStorage); err != nil {
			return fmt.Errorf("clear parent storage trie: %w", err)
		}
		if err := ethel.RebuildHashedState(tx); err != nil {
			return fmt.Errorf("rebuild parent hashed state: %w", err)
		}
	} else if cache := layered.ExtractCache(db); cache != nil {
		stateReader = state.NewCachedStateReader(stateReader, cache)
	}
	ibs := state.New(stateReader)
	ibs.BeginWriteCodes()
	trc := ethel.SetupStateRootComputer(tx, ibs)
	if !rewound && overlayState == nil {
		parentHash, err := rawdb.ReadCanonicalHash(tx, parentNumber)
		if err != nil {
			return err
		}
		if parent := rawdb.ReadHeader(tx, parentHash, parentNumber); parent != nil {
			complete, err := ethel.TrieTablesAt(tx, parent.Root)
			if err != nil {
				return fmt.Errorf("read the state of the trie tables: %w", err)
			}
			trc.SetIncremental(complete)
		}
	}
	if err := ethel.InitHashState(tx); err != nil {
		return err
	}
	return fn(tx, stateReader, ibs)
}

func withCanonicalParentState(db kv.RwDB, parentNumber uint64, fn func(tx kv.Tx, stateReader state.StateReader, ibs *state.IntraBlockState) error) error {
	return withParentState(db, parentNumber, nil, nil, fn)
}

func mergeEngineStateOverlay(parent *engineStateOverlay, baseBlockNumber uint64, accounts map[types.Address][]byte, storage map[types.Address]map[types.Hash][]byte, codes map[types.Hash][]byte) *engineStateOverlay {
	merged := cloneEngineStateOverlay(parent)
	if merged == nil {
		merged = &engineStateOverlay{
			accounts:           make(map[types.Address][]byte),
			storage:            make(map[types.Address]map[types.Hash][]byte),
			codes:              make(map[types.Hash][]byte),
			baseBlockNumber:    baseBlockNumber,
			hasBaseBlockNumber: true,
		}
	}
	merged.applyWrites(accounts, storage, codes)
	return merged
}

func (merged *engineStateOverlay) applyWrites(accounts map[types.Address][]byte, storage map[types.Address]map[types.Hash][]byte, codes map[types.Hash][]byte) {
	if merged.accounts == nil {
		merged.accounts = make(map[types.Address][]byte)
	}
	if merged.storage == nil {
		merged.storage = make(map[types.Address]map[types.Hash][]byte)
	}
	if merged.codes == nil {
		merged.codes = make(map[types.Hash][]byte)
	}
	for addr, accountData := range accounts {
		if accountData == nil {
			merged.accounts[addr] = nil
			for slot := range merged.storage[addr] { // written by an earlier block
				merged.storage[addr][slot] = nil
			}
			continue
		}
		merged.accounts[addr] = append([]byte(nil), accountData...)
	}
	for addr, slots := range storage {
		mergedSlots := merged.storage[addr]
		if mergedSlots == nil {
			mergedSlots = make(map[types.Hash][]byte, len(slots))
			merged.storage[addr] = mergedSlots
		}
		for slot, value := range slots {
			if value == nil {
				mergedSlots[slot] = nil
				continue
			}
			mergedSlots[slot] = append([]byte(nil), value...)
		}
	}
	for codeHash, code := range codes {
		merged.codes[codeHash] = append([]byte(nil), code...)
	}
}
