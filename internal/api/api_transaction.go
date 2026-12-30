package api

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/accounts"
	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/kzg"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"
)

// TransactionAPI exposes methods for reading and creating transaction data.
type TransactionAPI struct {
	api       *API
	nonceLock *AddrLocker
}

// NewTransactionAPI creates a new RPC service with methods for interacting with transactions.
func NewTransactionAPI(api *API, nonceLock *AddrLocker) *TransactionAPI {
	return &TransactionAPI{api, nonceLock}
}

// GetTransactionCount returns the number of transactions the given address has sent for the given block number.
func (s *TransactionAPI) GetTransactionCount(ctx context.Context, address avmcommon.Address, blockNrOrHash jsonrpc.BlockNumberOrHash) (*hexutil.Uint64, error) {
	if blockNr, ok := blockNrOrHash.Number(); ok && blockNr == jsonrpc.PendingBlockNumber {
		nonce := s.api.TxsPool().Nonce(*avmtypes.ToastAddress(&address))
		return (*hexutil.Uint64)(&nonce), nil
	}

	tx, err := s.api.db.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	state := s.api.State(tx, blockNrOrHash)
	if state == nil {
		return nil, s.api.StateUnavailableError(tx, blockNrOrHash)
	}
	nonce := state.GetNonce(*avmtypes.ToastAddress(&address))
	if err := stateReadError(state); err != nil {
		return nil, err
	}
	return (*hexutil.Uint64)(&nonce), nil

}

// admissionSigner is the signer of the head's fork rules; type 0x05 is
// admitted as soon as the next block may carry it.
func admissionSigner(config *params.ChainConfig, head *uint256.Int, time uint64) transaction.Signer {
	number := uint256ToBigOrZero(head)
	if config.IsPQTx(number.Uint64() + 1) {
		return transaction.NewFalconTransactionSigner(config.ChainID)
	}
	return transaction.MakeSignerWithTimestamp(config, number, time)
}

func (s *TransactionAPI) SendRawTransaction(ctx context.Context, input hexutil.Bytes) (avmcommon.Hash, error) {
	if len(input) == 0 {
		return avmcommon.Hash{}, errors.New("empty transaction data")
	}
	// S49 (docs/QS_BLOCK_TIME_BUDGET.md 6f0/6f2): reject before spending
	// decode + ECDSA sender recovery on a submission the pool would
	// discard anyway once it is at N42_TX_INGEST_HIGH_WATER.
	if rejectAboveHighWater(s.api.TxsPool()) {
		return avmcommon.Hash{}, errAboveHighWater
	}
	tx, err := transaction.DecodeEthereumTransaction(input)
	if err != nil {
		return avmcommon.Hash{}, err
	}
	currentBlock, rules, err := s.transactionHeadAndRules()
	if err != nil {
		return avmcommon.Hash{}, err
	}
	header := currentBlock.Header()
	if err := validateTransactionInitCodeSize(tx, rules); err != nil {
		return avmcommon.Hash{}, err
	}
	if err := validatePooledBlobTransaction(tx, rules); err != nil {
		return avmcommon.Hash{}, err
	}
	signer := admissionSigner(s.api.GetChainConfig(), header.Number64(), currentBlock.Time())
	// S59 (docs/QS_BLOCK_TIME_BUDGET.md 6fa): N42_HINT_RECOVERY_POOL routes
	// this single-tx recovery to the same bounded, dedicated pool the hint
	// feed uses (unset = today, inline on this connection's own goroutine);
	// RecoverSenderDeduped guarantees at most one real recovery per
	// transaction even if the hint feed is recovering the same hash at the
	// same instant.
	var from types.Address
	var recErr error
	transaction.RecoverOnPool(func() {
		from, recErr = transaction.RecoverSenderDeduped(signer, tx)
	})
	if recErr != nil {
		return avmcommon.Hash{}, recErr
	}
	tx.SetFrom(from)
	seedRecoveredSender(tx, transaction.LatestSignerForChainID(s.api.GetChainConfig().ChainID))
	return SubmitTransaction(context.Background(), s.api, tx)
}

// MaxBatchSize is the maximum number of transactions allowed in a single batch request.
const MaxBatchSize = 200

// seedRecoveredSender hands an already recovered sender (from a full ECDSA
// recovery under the chain's signer) to the transaction's sender
// memo, so the pool's own recovery of the same transaction becomes a cache
// hit instead of a second ~50 µs ecrecover. Measured on the 7-node rig: the
// RPC-submitted share of a full block was recovered twice, 4.4% of node CPU.
// Only chain-bound transactions are seeded: an unprotected legacy
// transaction is the one case where the block-number signer used by
// ToastTransaction and the pool's latest signer may diverge.
func seedRecoveredSender(tx *transaction.Transaction, signer transaction.Signer) {
	from := tx.From()
	if from == nil || !tx.Protected() {
		return
	}
	tx.CacheSender(signer, *from)
}

func (s *TransactionAPI) BatchRawTransaction(ctx context.Context, inputs []hexutil.Bytes) ([]avmcommon.Hash, error) {
	if len(inputs) == 0 {
		return []avmcommon.Hash{}, nil
	}
	if len(inputs) > MaxBatchSize {
		return nil, fmt.Errorf("batch size %d exceeds maximum allowed %d", len(inputs), MaxBatchSize)
	}
	// S49 (docs/QS_BLOCK_TIME_BUDGET.md 6f0/6f2): reject the WHOLE batch
	// before decoding any of it once the pool is at
	// N42_TX_INGEST_HIGH_WATER -- decode + sender recovery below run once
	// per entry regardless of whether the pool ultimately accepts it.
	if rejectAboveHighWater(s.api.TxsPool()) {
		return nil, errAboveHighWater
	}

	currentBlock, rules, err := s.transactionHeadAndRules()
	if err != nil {
		return nil, err
	}
	header := currentBlock.Header()

	// Decode and fee-check everything first, then admit the survivors to the
	// pool as ONE batch. The old loop called SubmitTransaction per entry —
	// each paying its own pool round — and aborted the whole batch on the
	// first bad entry, so a batch endpoint submitted no faster than the
	// single endpoint. A batch also engages the pool's parallel sender
	// pre-warm, which a size-1 add cannot.
	poolSigner := transaction.LatestSignerForChainID(s.api.GetChainConfig().ChainID)
	signer := admissionSigner(s.api.GetChainConfig(), header.Number64(), currentBlock.Time())
	// S53 (docs/QS_BLOCK_TIME_BUDGET.md 6f6): decode + sender recovery (the
	// ~50us/tx ECDSA cost) spread over N42_INGEST_WORKERS instead of one
	// goroutine doing all 200 entries serially -- off (0/1) reproduces
	// exactly the old loop below, in order, entry by entry.
	processOne := func(_ int, t hexutil.Bytes) (*transaction.Transaction, error) {
		if len(t) == 0 {
			return nil, errors.New("empty transaction data")
		}
		metaTx, err := transaction.DecodeEthereumTransaction(t)
		if err != nil {
			return nil, err
		}
		if err := validateTransactionInitCodeSize(metaTx, rules); err != nil {
			return nil, err
		}
		if err := validatePooledBlobTransaction(metaTx, rules); err != nil {
			return nil, err
		}
		// S59 (6fa): the batch path already has its own worker pool
		// (N42_INGEST_WORKERS, S53) it may be dispatched onto, so this uses
		// the dedup guarantee alone (RecoverSenderDeduped), not a nested
		// RecoverOnPool -- at most one real recovery per transaction even if
		// the hint feed is recovering the same hash concurrently.
		from, err := transaction.RecoverSenderDeduped(signer, metaTx)
		if err != nil {
			return nil, err
		}
		metaTx.SetFrom(from)
		seedRecoveredSender(metaTx, poolSigner)
		if err := checkTxFee(*metaTx.GasPrice(), s.api.rpcMaxGasPrice); err != nil {
			return nil, err
		}
		return metaTx, nil
	}
	workers, jobs := ingestWorkers()
	results := processBatchEntries(inputs, workers, jobs, processOne)

	hs := make([]avmcommon.Hash, len(inputs))
	txs := make([]*transaction.Transaction, 0, len(inputs))
	slot := make([]int, 0, len(inputs))
	var firstErr error
	for i, r := range results {
		if r.err != nil {
			if firstErr == nil {
				firstErr = r.err
			}
			continue
		}
		txs = append(txs, r.tx)
		slot = append(slot, i)
	}
	if len(txs) > 0 {
		errs := s.api.TxsPool().AddLocals(txs)
		for j, err := range errs {
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			hs[slot[j]] = avmtypes.FromastHash(txs[j].Hash())
		}
	}
	return hs, firstErr
}

// validatePooledBlobTransaction applies blob sidecar admission (EIP-4844 /
// EIP-7594) to a transaction entering the pool at the head described by
// rules: the sidecar must be present, have the head fork's version (1 from
// Osaka, 0 before) and pass KZG verification. Other types pass unchanged.
//
// From Osaka a version-0 sidecar is first converted to version 1, as geth
// does on submission, so a wallet that still attaches blob proofs is not
// refused: the cell proofs are computed from the blobs. Peers get no such
// conversion.
func validatePooledBlobTransaction(tx *transaction.Transaction, rules *params.Rules) error {
	if tx == nil || tx.Type() != transaction.BlobTxType {
		return nil
	}
	osaka := rules != nil && rules.IsOsaka
	if sc := tx.BlobTxSidecar(); osaka && sc != nil && sc.Version == transaction.BlobSidecarVersion0 {
		if err := kzg.SidecarToV1(sc); err != nil {
			return fmt.Errorf("blob sidecar conversion failed: %w", err)
		}
	}
	return kzg.ValidatePooledBlobTx(tx, osaka)
}

func (s *TransactionAPI) transactionHeadAndRules() (block.IBlock, *params.Rules, error) {
	if s == nil || s.api == nil {
		return nil, nil, errors.New("transaction API unavailable")
	}
	currentBlock := s.api.resolveForkchoiceTaggedBlock(jsonrpc.LatestBlockNumber)
	if currentBlock == nil {
		return nil, nil, errors.New("no current block available")
	}
	header := currentBlock.Header()
	if header == nil || header.Number64() == nil {
		return nil, nil, errors.New("no header available")
	}
	chainConfig := s.api.GetChainConfig()
	if chainConfig == nil {
		return nil, nil, errors.New("no chain configuration available")
	}
	return currentBlock, chainConfig.RulesWithTimestamp(header.Number64().Uint64(), currentBlock.Time()), nil
}

// GetTransactionReceipt returns the transaction receipt for the given transaction hash.
func (s *TransactionAPI) GetTransactionReceipt(ctx context.Context, hash avmcommon.Hash) (map[string]interface{}, error) {
	var (
		tx          *transaction.Transaction
		blockHash   = avmtypes.ToastHash(avmcommon.Hash{})
		blockNumber uint64
		index       uint64
		receipt     *block.Receipt
		err         error
	)
	if s.api != nil && s.api.engineOverlay != nil {
		if lookup := s.api.engineOverlay.txLookup(avmtypes.ToastHash(hash)); lookup != nil {
			tx = lookup.tx
			blockHash = lookup.blockHash
			blockNumber = lookup.blockNumber
			index = lookup.index
			receipts := s.api.engineOverlay.receiptsByBlockHash(blockHash)
			if len(receipts) > int(index) {
				receipt = receipts[index]
			}
		}
	}
	if tx == nil {
		if tx, blockHash, blockNumber, index, err = s.api.readCanonicalTransaction(ctx, avmtypes.ToastHash(hash)); err != nil {
			return nil, err
		}
		if tx == nil {
			log.Tracef("readCanonicalTransaction, txhash = %v not found\n", hash)
		}
	}
	// Cold tier: a tx aged out of the MDBX TxLookup table is resolved via the
	// txlookup RecSplit segment index → block → (tx, index). Same self-verifying
	// path as GetTransactionByHash; the receipt is then read from that block.
	if tx == nil && s.api != nil && s.api.txIndex != nil {
		want := avmtypes.ToastHash(hash)
		if blkNum, _ := s.api.txIndex.Lookup(nil, want); blkNum != nil {
			if blk, _ := s.api.BlockChain().GetBlockByNumber(uint256.NewInt(*blkNum)); blk != nil {
				for i, btx := range blk.Transactions() {
					if btx.Hash() == want {
						tx = btx
						blockNumber = *blkNum
						index = uint64(i)
						blockHash = blk.Hash()
						break
					}
				}
			}
		}
	}
	if tx == nil {
		return nil, nil
	}
	if receipt == nil {
		receipts, err := s.api.BlockChain().GetReceipts(blockHash)
		if err != nil {
			return nil, err
		}
		if len(receipts) <= int(index) {
			return nil, nil
		}
		receipt = receipts[index]
	}

	from := rpcTransactionFrom(tx)
	fields := map[string]interface{}{
		"blockHash":         avmtypes.FromastHash(blockHash),
		"blockNumber":       hexutil.Uint64(blockNumber),
		"transactionHash":   hash,
		"transactionIndex":  hexutil.Uint64(index),
		"from":              from,
		"to":                avmtypes.FromastAddress(tx.To()),
		"gasUsed":           hexutil.Uint64(receipt.GasUsed),
		"cumulativeGasUsed": hexutil.Uint64(receipt.CumulativeGasUsed),
		"contractAddress":   nil,
		"logsBloom":         receipt.Bloom,
		"type":              hexutil.Uint(tx.Type()),
	}
	// Assign the effective gas price paid
	var header block.IHeader
	if blk, _ := s.getBlockByHash(blockHash); blk != nil {
		header = blk.Header()
	} else {
		header, err = s.api.BlockChain().GetHeaderByHash(blockHash)
		if err != nil {
			return nil, err
		}
	}
	if header == nil {
		return nil, errors.New("header not found for receipt")
	}
	headerBaseFee := header.BaseFee64()
	if headerBaseFee == nil {
		headerBaseFee = new(uint256.Int)
	}
	gasPrice := new(big.Int).Add(headerBaseFee.ToBig(), tx.EffectiveGasTipValue(headerBaseFee).ToBig())
	fields["effectiveGasPrice"] = (*hexutil.Big)(gasPrice)
	// Add blob gas fields for EIP-4844 blob transactions
	if tx.Type() == transaction.BlobTxType {
		fields["blobGasUsed"] = hexutil.Uint64(tx.BlobGas())
		bh, _ := header.(*block.Header)
		fields["blobGasPrice"] = (*hexutil.Big)(s.api.headerBlobFee(bh).ToBig()) // same price as eth_getBlockReceipts
	}
	// Assign receipt status or post state.
	if len(receipt.PostState) > 0 {
		fields["root"] = hexutil.Bytes(receipt.PostState)
	} else {
		fields["status"] = hexutil.Uint(receipt.Status)
	}
	if len(receipt.Logs) == 0 {
		fields["logs"] = []*avmtypes.Log{}
	} else {
		fields["logs"] = rpcLogs(receipt.Logs, headerTime(header))
	}
	// If the ContractAddress is 20 0x0 bytes, assume it is not a contract creation
	if !receipt.ContractAddress.IsNull() {
		fields["contractAddress"] = avmtypes.FromastAddress(&receipt.ContractAddress)
	}

	return fields, nil
}

// GetBlockTransactionCountByHash returns the number of transactions in the block with the given hash.
func (s *TransactionAPI) GetBlockTransactionCountByHash(ctx context.Context, blockHash avmcommon.Hash) *hexutil.Uint {
	if block, _ := s.getBlockByHash(avmtypes.ToastHash(blockHash)); block != nil {
		n := hexutil.Uint(len(block.Transactions()))
		return &n
	}
	return nil
}

// GetTransactionByHash returns the transaction for the given hash
func (s *TransactionAPI) GetTransactionByHash(ctx context.Context, hash avmcommon.Hash) (*RPCTransaction, error) {
	var (
		tx          *transaction.Transaction
		blockHash   = avmtypes.ToastHash(avmcommon.Hash{})
		blockNumber uint64
		index       uint64
		err         error
	)
	if s.api != nil && s.api.engineOverlay != nil {
		if lookup := s.api.engineOverlay.txLookup(avmtypes.ToastHash(hash)); lookup != nil {
			blk, _ := s.getBlockByHash(lookup.blockHash)
			if blk == nil || blk.Header() == nil {
				return nil, nil
			}
			headerBaseFee := blk.Header().BaseFee64()
			if headerBaseFee == nil {
				headerBaseFee = new(uint256.Int)
			}
			return newRPCTransaction(lookup.tx, lookup.blockHash, lookup.blockNumber, blk.Time(), lookup.index, headerBaseFee.ToBig()).forChain(s.api.GetChainConfig()), nil
		}
	}
	if tx, blockHash, blockNumber, index, err = s.api.readCanonicalTransaction(ctx, avmtypes.ToastHash(hash)); err != nil {
		return nil, err
	}

	if tx != nil {
		header := s.api.BlockChain().GetHeaderByNumber(uint256.NewInt(blockNumber))
		if header == nil {
			return nil, nil
		}
		headerBaseFee := header.BaseFee64()
		if headerBaseFee == nil {
			headerBaseFee = new(uint256.Int)
		}
		return newRPCTransaction(tx, blockHash, blockNumber, headerTime(header), index, headerBaseFee.ToBig()).forChain(s.api.GetChainConfig()), nil
	}

	if tx := s.api.TxsPool().GetTx(avmtypes.ToastHash(hash)); tx != nil {
		currentBlock := s.api.BlockChain().CurrentBlock()
		if currentBlock == nil {
			return nil, nil
		}
		return newRPCPendingTransaction(tx, currentBlock.Header()), nil
	}

	// Cold tier: a historical tx no longer in the MDBX TxLookup table is
	// resolved via the txlookup RecSplit segment index → block number → the
	// real block, returning the FULL tx (with signature). Preferred over the F2
	// ledger view below (which has no r/s/v). The Service's verifier already
	// confirmed the candidate block actually holds this hash.
	if s.api != nil && s.api.txIndex != nil {
		if blkNum, _ := s.api.txIndex.Lookup(nil, avmtypes.ToastHash(hash)); blkNum != nil {
			if blk, _ := s.api.BlockChain().GetBlockByNumber(uint256.NewInt(*blkNum)); blk != nil {
				if rpcTx := newRPCTransactionFromBlockHash(blk, avmtypes.ToastHash(hash), s.api.GetChainConfig(), nil); rpcTx != nil {
					return rpcTx, nil
				}
			}
		}
	}

	// F2 ledger fallback (F1.5): the full tx isn't in the index/store, but the
	// MPHF tx-hash index can resolve it to (block,index) → serve the F2 ledger
	// view, echoing the queried hash. r/s/v stay empty (F2 has no signature).
	if t := s.f2TxByHash(avmtypes.ToastHash(hash)); t != nil {
		return t, nil
	}

	return nil, nil
}

// GetTransactionByBlockHashAndIndex returns the transaction for the given block hash and index.
func (s *TransactionAPI) GetTransactionByBlockHashAndIndex(ctx context.Context, blockHash avmcommon.Hash, index hexutil.Uint) *RPCTransaction {
	blk, _ := s.getBlockByHash(avmtypes.ToastHash(blockHash))
	if blk == nil {
		return nil
	}
	txs := blk.Transactions()
	if int(index) >= len(txs) {
		// Header present but body txs absent (cold body) → serve from F2.
		return f2TxByNumberAndIndex(uint256ToUint64OrZero(blk.Number64()), uint64(index), avmtypes.ToastHash(blockHash))
	}
	hdr := blk.Header()
	if hdr == nil {
		return nil
	}
	headerBaseFee := hdr.BaseFee64()
	if headerBaseFee == nil {
		headerBaseFee = new(uint256.Int)
	}
	return newRPCTransaction(txs[index], avmtypes.ToastHash(blockHash), uint256ToUint64OrZero(blk.Number64()), blk.Time(), uint64(index), headerBaseFee.ToBig()).forChain(s.api.GetChainConfig())
}

// SubmitTransaction submits a transaction to the transaction pool.
func SubmitTransaction(ctx context.Context, api *API, tx *transaction.Transaction) (avmcommon.Hash, error) {
	if api == nil || api.TxsPool() == nil {
		return avmcommon.Hash{}, errors.New("transaction pool unavailable")
	}
	if err := checkTxFee(*tx.GasPrice(), api.rpcMaxGasPrice); err != nil {
		return avmcommon.Hash{}, err
	}
	if err := api.TxsPool().AddLocal(tx); err != nil {
		return avmcommon.Hash{}, err
	}
	hash := tx.Hash()
	return avmtypes.FromastHash(hash), nil
}

// SendTransaction creates a transaction for the given argument, signs it and submits it to the transaction pool.
func (s *TransactionAPI) SendTransaction(ctx context.Context, args TransactionArgs) (avmcommon.Hash, error) {
	// Look up the wallet containing the requested signer
	account := accounts.Account{Address: args.from()}

	wallet, err := s.api.accountManager.Find(account)
	if err != nil {
		return avmcommon.Hash{}, err
	}

	if args.Nonce == nil {
		s.nonceLock.LockAddr(args.from())
		defer s.nonceLock.UnlockAddr(args.from())
	}

	if err := args.setDefaults(ctx, s.api); err != nil {
		return avmcommon.Hash{}, err
	}
	tx, err := args.toTransaction()
	if err != nil {
		return avmcommon.Hash{}, err
	}

	signed, err := wallet.SignTx(account, tx, s.api.GetChainConfig().ChainID)
	if err != nil {
		return avmcommon.Hash{}, err
	}
	signed.SetFrom(args.from())
	return SubmitTransaction(ctx, s.api, signed)
}

// checkTxFee enforces the operator's RPC admission policy. This does not change
// consensus validity or the transaction pool's base-fee/balance validation.
const defaultRPCMaxGasPriceWei = 1000_000_000_000

func checkTxFee(gasPrice uint256.Int, ceiling uint64) error {
	if ceiling == 0 {
		ceiling = defaultRPCMaxGasPriceWei
	}
	maxGasPrice := uint256.NewInt(ceiling)
	if gasPrice.Cmp(maxGasPrice) > 0 {
		return fmt.Errorf("gas price %s exceeds maximum allowed %s", gasPrice.Hex(), maxGasPrice.Hex())
	}
	return nil
}

// toHexSlice creates a slice of hex-strings based on []byte.
func toHexSlice(b [][]byte) []string {
	r := make([]string, len(b))
	for i := range b {
		r[i] = hexutil.Encode(b[i])
	}
	return r
}

// readCanonicalTransaction resolves a mined transaction the way
// rawdb.ReadTransactionByHash does (TxLookup -> canonical hash -> body), but
// takes the body from the BlockChain block cache. An explorer asks for every
// transaction of a block in turn; decoding the whole body per call made one
// block's receipts cost O(n^2) transaction decodes.
func (api *API) readCanonicalTransaction(ctx context.Context, hash types.Hash) (*transaction.Transaction, types.Hash, uint64, uint64, error) {
	var (
		number    *uint64
		blockHash types.Hash
	)
	if err := api.Database().View(ctx, func(t kv.Tx) error {
		var err error
		if number, err = rawdb.ReadTxLookupEntry(t, hash); err != nil || number == nil {
			return err
		}
		blockHash, err = rawdb.ReadCanonicalHash(t, *number)
		return err
	}); err != nil {
		return nil, types.Hash{}, 0, 0, err
	}
	if number == nil || blockHash == (types.Hash{}) {
		return nil, types.Hash{}, 0, 0, nil
	}
	if bc := api.BlockChain(); bc != nil {
		if blk := bc.GetBlock(blockHash, *number); blk != nil {
			for i, tx := range blk.Transactions() {
				if tx.Hash() == hash {
					return tx, blockHash, *number, uint64(i), nil
				}
			}
		}
	}
	// Not in the assembled block (or no chain): the direct body read.
	var (
		tx                 *transaction.Transaction
		bh                 types.Hash
		blockNumber, index uint64
	)
	err := api.Database().View(ctx, func(t kv.Tx) error {
		var err error
		tx, bh, blockNumber, index, err = rawdb.ReadTransactionByHash(t, hash)
		return err
	})
	return tx, bh, blockNumber, index, err
}
