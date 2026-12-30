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

package api

// Blockscout compatibility APIs.
//
// This file provides additional RPC methods required by the Blockscout block explorer.
// Reference: https://docs.blockscout.com/
//
// Blockscout v9.3.3 (2026-02-06)
// Supports: EIP-1559, EIP-2930, EIP-4844, EIP-7560, EIP-7702

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common"
	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	avmcommon "github.com/n42blockchain/N42/common/avmutil"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/api/rpchelper"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

const maxBatchAddresses = 1000

// SyncProgress represents synchronization progress.
type SyncProgress struct {
	StartingBlock   hexutil.Uint64 `json:"startingBlock"`
	CurrentBlock    hexutil.Uint64 `json:"currentBlock"`
	HighestBlock    hexutil.Uint64 `json:"highestBlock"`
	PulledStates    hexutil.Uint64 `json:"pulledStates,omitempty"`
	KnownStates     hexutil.Uint64 `json:"knownStates,omitempty"`
	SyncedAccounts  hexutil.Uint64 `json:"syncedAccounts,omitempty"`
	SyncedStorage   hexutil.Uint64 `json:"syncedStorage,omitempty"`
	HealedTrienodes hexutil.Uint64 `json:"healedTrienodes,omitempty"`
}

// Syncing returns false when the node is fully synced, otherwise returns sync progress.
func (s *BlockChainAPI) Syncing() (interface{}, error) {
	currentBlock := s.api.BlockChain().CurrentBlock()
	if currentBlock == nil {
		return false, nil
	}
	currentHeight := uint256ToUint64OrZero(currentBlock.Number64())

	highestBlock := currentHeight
	if s.api.p2p != nil {
		if h := s.api.p2p.HighestPeerBlock(); h > highestBlock {
			highestBlock = h
		}
	}

	if currentHeight >= highestBlock {
		return false, nil
	}

	return &SyncProgress{
		StartingBlock: hexutil.Uint64(0),
		CurrentBlock:  hexutil.Uint64(currentHeight),
		HighestBlock:  hexutil.Uint64(highestBlock),
	}, nil
}

// Coinbase returns the current coinbase address.
func (s *BlockChainAPI) Coinbase() (types.Address, error) {
	currentBlock := s.api.BlockChain().CurrentBlock()
	if currentBlock == nil {
		return types.Address{}, nil
	}
	return currentBlock.Coinbase(), nil
}

// Mining returns whether this node is currently mining.
func (s *BlockChainAPI) Mining() bool {
	if s.api.miner != nil {
		return s.api.miner.Mining()
	}
	return false
}

// Hashrate returns the POW hashrate. N42 uses POS/POA, so always returns 0.
func (s *BlockChainAPI) Hashrate() hexutil.Uint64 {
	return hexutil.Uint64(0)
}

// getBlockByNumber resolves a block by its jsonrpc.BlockNumber.
// PendingBlockNumber and LatestBlockNumber both return the current head block.
// Negative numbers (other than the two special values above) are rejected.
func (s *BlockChainAPI) getBlockByNumber(number jsonrpc.BlockNumber) (block.IBlock, error) {
	number, err := s.api.gateNumber(kindBlock, number)
	if err != nil {
		return nil, err
	}
	resolvedNumber, err := normalizeBlockNumberForHistory(number, s.api.BlockChain())
	if err != nil {
		return nil, err
	}
	if resolvedNumber < jsonrpc.EarliestBlockNumber {
		if blk := s.api.resolveForkchoiceTaggedBlock(resolvedNumber); blk != nil {
			return blk, nil
		}
		return nil, nil
	}
	if s.api != nil && s.api.engineOverlay != nil {
		if blk := s.api.engineOverlay.blockByNumber(uint64(resolvedNumber.Int64())); blk != nil {
			return blk, nil
		}
	}
	return s.api.BlockChain().GetBlockByNumber(uint256.NewInt(uint64(resolvedNumber.Int64())))
}

func (s *BlockChainAPI) getBlockByHash(hash types.Hash) (block.IBlock, error) {
	if s.api != nil && s.api.engineOverlay != nil {
		if blk := s.api.engineOverlay.canonicalBlockByHash(hash); blk != nil {
			return blk, nil
		}
	}
	if blk, err := s.api.BlockChain().GetBlockByHash(hash); err == nil && blk != nil {
		return blk, nil
	}
	// Cold tier: blockHash aged out of the MDBX HeaderNumber table — resolve via
	// the blockhash RecSplit index (self-verified by header-hash recompute).
	if blk := s.api.coldBlockByHash(hash); blk != nil {
		return blk, nil
	}
	return s.api.BlockChain().GetBlockByHash(hash)
}

func (s *BlockChainAPI) overlayBlockHash(blk block.IBlock) *types.Hash {
	if s == nil || s.api == nil || s.api.engineOverlay == nil || blk == nil {
		return nil
	}
	hash, ok := s.api.engineOverlay.hashOverrideForBlock(blk)
	if !ok || hash == (types.Hash{}) {
		return nil
	}
	return &hash
}

// GetBlockTransactionCountByNumber returns the number of transactions in a block
// matching the given block number.
func (s *BlockChainAPI) GetBlockTransactionCountByNumber(ctx context.Context, blockNr jsonrpc.BlockNumber) (*hexutil.Uint, error) {
	blk, err := s.getBlockByNumber(blockNr)
	if err != nil {
		return nil, err
	}
	if blk == nil {
		return nil, nil
	}

	n := hexutil.Uint(len(blk.Transactions()))
	return &n, nil
}

// GetUncleCountByBlockNumber returns number of uncles in the block for the given block number.
// Only Ethereum proof-of-work blocks have uncles.
func (s *BlockChainAPI) GetUncleCountByBlockNumber(ctx context.Context, blockNr jsonrpc.BlockNumber) (*hexutil.Uint, error) {
	blk, err := s.getBlockByNumber(blockNr)
	if err != nil {
		return nil, err
	}
	if blk == nil {
		return nil, nil
	}

	uncles, err := s.api.uncles(ctx, blk)
	if err != nil {
		return nil, err
	}
	n := hexutil.Uint(len(uncles))
	return &n, nil
}

// GetUncleByBlockNumberAndIndex returns the uncle block for the given block hash and index.
// Only Ethereum proof-of-work blocks have uncles.
func (s *BlockChainAPI) GetUncleByBlockNumberAndIndex(ctx context.Context, blockNr jsonrpc.BlockNumber, index hexutil.Uint) (map[string]interface{}, error) {
	blk, err := s.getBlockByNumber(blockNr)
	if err != nil {
		return nil, err
	}
	return s.api.uncleByIndex(ctx, blk, index)
}

// getBlockByNumber resolves a block by its jsonrpc.BlockNumber for TransactionAPI.
func (s *TransactionAPI) getBlockByNumber(number jsonrpc.BlockNumber) (block.IBlock, error) {
	number, err := s.api.gateNumber(kindBlock, number)
	if err != nil {
		return nil, err
	}
	resolvedNumber, err := normalizeBlockNumberForHistory(number, s.api.BlockChain())
	if err != nil {
		return nil, err
	}
	if resolvedNumber < jsonrpc.EarliestBlockNumber {
		if blk := s.api.resolveForkchoiceTaggedBlock(resolvedNumber); blk != nil {
			return blk, nil
		}
		return nil, nil
	}
	if s.api != nil && s.api.engineOverlay != nil {
		if blk := s.api.engineOverlay.blockByNumber(uint64(resolvedNumber.Int64())); blk != nil {
			return blk, nil
		}
	}
	return s.api.BlockChain().GetBlockByNumber(uint256.NewInt(uint64(resolvedNumber.Int64())))
}

func (s *TransactionAPI) getBlockByHash(hash types.Hash) (block.IBlock, error) {
	if s.api != nil && s.api.engineOverlay != nil {
		if blk := s.api.engineOverlay.canonicalBlockByHash(hash); blk != nil {
			return blk, nil
		}
	}
	if blk, err := s.api.BlockChain().GetBlockByHash(hash); err == nil && blk != nil {
		return blk, nil
	}
	// Cold tier: blockHash aged out of the MDBX HeaderNumber table — resolve via
	// the blockhash RecSplit index (self-verified by header-hash recompute).
	if blk := s.api.coldBlockByHash(hash); blk != nil {
		return blk, nil
	}
	return s.api.BlockChain().GetBlockByHash(hash)
}

func (s *TransactionAPI) overlayBlockHash(blk block.IBlock) types.Hash {
	if s == nil || s.api == nil || blk == nil {
		return types.Hash{}
	}
	if s.api.engineOverlay != nil {
		if hash, ok := s.api.engineOverlay.hashOverrideForBlock(blk); ok {
			return hash
		}
	}
	return rpcBlockHash(blk, s.api.GetChainConfig())
}

// GetTransactionByBlockNumberAndIndex returns the transaction for the given block number and index.
func (s *TransactionAPI) GetTransactionByBlockNumberAndIndex(ctx context.Context, blockNr jsonrpc.BlockNumber, index hexutil.Uint) *RPCTransaction {
	blk, err := s.getBlockByNumber(blockNr)
	if err != nil || blk == nil {
		// F2 ledger fallback: the full body is unavailable (EIP-4444 Full node
		// past its window, or an F2-only node) but the position is addressable.
		if blockNr.Int64() >= 0 {
			return f2TxByNumberAndIndex(uint64(blockNr.Int64()), uint64(index), types.Hash{})
		}
		return nil
	}

	txs := blk.Transactions()
	if int(index) >= len(txs) {
		// Header present but body txs absent (cold body) → serve from F2.
		return f2TxByNumberAndIndex(uint256ToUint64OrZero(blk.Number64()), uint64(index), s.overlayBlockHash(blk))
	}

	header := blk.Header()
	if header == nil {
		return nil
	}
	headerBaseFee := header.BaseFee64()
	if headerBaseFee == nil {
		headerBaseFee = new(uint256.Int)
	}
	return newRPCTransaction(
		txs[index],
		s.overlayBlockHash(blk),
		uint256ToUint64OrZero(blk.Number64()),
		blk.Time(),
		uint64(index),
		headerBaseFee.ToBig(),
	)
}

// BlockReceipt represents a single transaction receipt.
type BlockReceipt struct {
	BlockHash         avmcommon.Hash     `json:"blockHash"`
	BlockNumber       hexutil.Uint64     `json:"blockNumber"`
	TransactionHash   avmcommon.Hash     `json:"transactionHash"`
	TransactionIndex  hexutil.Uint64     `json:"transactionIndex"`
	From              avmcommon.Address  `json:"from"`
	To                *avmcommon.Address `json:"to"`
	GasUsed           hexutil.Uint64     `json:"gasUsed"`
	CumulativeGasUsed hexutil.Uint64     `json:"cumulativeGasUsed"`
	ContractAddress   *avmcommon.Address `json:"contractAddress"`
	Logs              []*avmtypes.Log    `json:"logs"`
	LogsBloom         block.Bloom        `json:"logsBloom"`
	Status            *hexutil.Uint64    `json:"status,omitempty"` // nil when Root is set
	EffectiveGasPrice *hexutil.Big       `json:"effectiveGasPrice"`
	Type              hexutil.Uint64     `json:"type"`
	Root              hexutil.Bytes      `json:"root,omitempty"`
	BlobGasUsed       *hexutil.Uint64    `json:"blobGasUsed,omitempty"`
	BlobGasPrice      *hexutil.Big       `json:"blobGasPrice,omitempty"`
}

// GetBlockReceipts returns all transaction receipts for a given block.
func (s *BlockChainAPI) GetBlockReceipts(ctx context.Context, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]*BlockReceipt, error) {
	var blk block.IBlock
	var err error

	if blockNr, ok := blockNrOrHash.Number(); ok {
		blk, err = s.getBlockByNumber(blockNr)
	} else if hash, ok := blockNrOrHash.Hash(); ok {
		blk, err = s.getBlockByHash(hash)
	}

	if err != nil {
		return nil, err
	}
	if blk == nil {
		return nil, nil
	}

	receipts, err := s.api.BlockChain().GetReceipts(blk.Hash())
	if err != nil {
		return nil, err
	}

	txs := blk.Transactions()
	if len(receipts) != len(txs) {
		return nil, nil
	}

	header := blk.Header()
	blockHash := blk.Hash()
	blockNumber := uint256ToUint64OrZero(blk.Number64())
	headerBaseFee := header.BaseFee64()
	if headerBaseFee == nil {
		headerBaseFee = new(uint256.Int)
	}
	baseFee := headerBaseFee.ToBig()

	prewarmRPCSenders(txs)
	result := make([]*BlockReceipt, len(receipts))
	for i, receipt := range receipts {
		tx := txs[i]
		from := rpcTransactionFrom(tx)

		gasPrice := new(big.Int).Add(baseFee, tx.EffectiveGasTipValue(headerBaseFee).ToBig())

		br := &BlockReceipt{
			BlockHash:         avmtypes.FromastHash(blockHash),
			BlockNumber:       hexutil.Uint64(blockNumber),
			TransactionHash:   avmtypes.FromastHash(tx.Hash()),
			TransactionIndex:  hexutil.Uint64(i),
			From:              from,
			GasUsed:           hexutil.Uint64(receipt.GasUsed),
			CumulativeGasUsed: hexutil.Uint64(receipt.CumulativeGasUsed),
			LogsBloom:         receipt.Bloom,
			EffectiveGasPrice: (*hexutil.Big)(gasPrice),
			Type:              hexutil.Uint64(tx.Type()),
		}

		if to := tx.To(); to != nil {
			addr := avmtypes.FromastAddress(to)
			br.To = addr
		}

		if !receipt.ContractAddress.IsNull() {
			addr := avmtypes.FromastAddress(&receipt.ContractAddress)
			br.ContractAddress = addr
		}

		// geth serves "logs": [] for a receipt without logs, never null.
		if len(receipt.Logs) > 0 {
			br.Logs = rpcLogs(receipt.Logs, blk.Time())
		} else {
			br.Logs = []*avmtypes.Log{}
		}

		if len(receipt.PostState) > 0 {
			br.Root = receipt.PostState
		} else {
			status := hexutil.Uint64(receipt.Status)
			br.Status = &status
		}

		// Blob gas fields for EIP-4844 blob transactions
		if tx.Type() == transaction.BlobTxType {
			blobGasUsed := hexutil.Uint64(tx.BlobGas())
			br.BlobGasUsed = &blobGasUsed
			bh, _ := blk.Header().(*block.Header)
			br.BlobGasPrice = (*hexutil.Big)(s.api.headerBlobFee(bh).ToBig())
		}

		result[i] = br
	}

	return result, nil
}

// Accounts returns the collection of accounts this node manages.
func (s *BlockChainAPI) Accounts() []types.Address {
	if s.api.accountManager == nil {
		return []types.Address{}
	}
	return s.api.accountManager.Accounts()
}

// maxProofKeys is how many slots one eth_getProof on an Ethereum chain may name.
const maxProofKeys = 1024

// canonicalStorageKey is the form eth_getProof names a key in: 32 bytes as data,
// fewer as a quantity.
func canonicalStorageKey(key string) (string, error) {
	hash, err := decodeStorageKey(key)
	if err != nil {
		return "", err
	}
	if len(strings.TrimPrefix(strings.TrimPrefix(key, "0x"), "0X")) >= 2*types.HashLength-1 {
		return hash.Hex(), nil
	}
	return hexutil.EncodeBig(hash.Big()), nil
}

// GetProof returns account and storage values with verification data.
//
// Proof generation is intentionally routed through the blockchain's configured
// StateProofProvider so the current JMT-based path and a future canonical
// Ethereum MPT backend can be swapped independently of the RPC layer.
//
// When no trie-backed provider is wired, a simplified hash anchor is returned
// for the account proof and storage proofs remain empty.
func (s *BlockChainAPI) GetProof(ctx context.Context, address types.Address, storageKeys []string, blockNrOrHash jsonrpc.BlockNumberOrHash) (*AccountResult, error) {
	tx, err := s.api.db.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	blockNrOrHash, err = s.api.gateSelector(tx, kindState, blockNrOrHash)
	if err != nil {
		return nil, err
	}
	if isEthereumChain(s.api.GetChainConfig()) {
		if len(storageKeys) > maxProofKeys {
			return nil, &engineInvalidParamsError{msg: fmt.Sprintf("too many keys: %d, max %d", len(storageKeys), maxProofKeys)}
		}
		for i, key := range storageKeys {
			if storageKeys[i], err = canonicalStorageKey(key); err != nil {
				return nil, err
			}
		}
	}
	if src := s.api.proofSource; src != nil {
		if n, ok := proofBlockNumber(tx, blockNrOrHash); ok {
			res, err := src.ProveAt(ctx, tx, address, storageKeys, n)
			if err == nil {
				return res, nil
			}
			if !errors.Is(err, ErrProofNotCovered) {
				return nil, err
			}
		}
	}

	if isEthereumChain(s.api.GetChainConfig()) {
		// A client checks the proof against a header: no placeholder.
		return nil, errors.New("eth_getProof: this node has no Merkle proof for the block")
	}

	ibs := s.api.State(tx, blockNrOrHash)
	if ibs == nil {
		if pp, _ := s.stateProofProvider(); proofProviderIsQMDB(pp) {
			// A QMDB proof can exist for a height whose account values are
			// not readable here (pruned state history): say so instead of
			// answering null.
			return nil, &internal.StateProofUnavailableError{
				Reason: "state values for this block are unavailable (unknown block, or state history pruned below the prune horizon)",
			}
		}
		return nil, nil
	}

	balance := ibs.GetBalance(address)
	nonce := ibs.GetNonce(address)
	codeHash := ibs.GetCodeHash(address)
	if err := stateReadError(ibs); err != nil {
		return nil, err
	}

	proofProvider, _ := s.stateProofProvider()

	// Account proof.
	var accountProofStrings []string
	if proofProvider != nil {
		accountProofStrings, err = proofProvider.AccountProof(tx, address, blockNrOrHash)
		if err != nil {
			if proofProviderErrorsAreFatal(proofProvider) {
				return nil, err
			}
			accountProofStrings = nil
		}
	}
	// Fallback: hash-based proof when JMT is not available. Never for QMDB: a
	// keccak anchor is not a QMDB proof, and an empty accountProof is the
	// provider's honest "account absent, no membership proof".
	if len(accountProofStrings) == 0 && !proofProviderIsQMDB(proofProvider) {
		nonceBytes := new(uint256.Int).SetUint64(nonce).Bytes32()
		balanceBytes := balance.Bytes32()
		accountData := make([]byte, 0, 96)
		accountData = append(accountData, nonceBytes[:]...)
		accountData = append(accountData, balanceBytes[:]...)
		accountData = append(accountData, codeHash.Bytes()...)
		accountProofStrings = []string{crypto.Keccak256Hash(accountData).Hex()}
	}

	// Build storage proofs.
	storageProof := make([]StorageResult, len(storageKeys))
	slots := make([]types.Hash, len(storageKeys))
	values := make([]*uint256.Int, len(storageKeys))
	for i, key := range storageKeys {
		var value uint256.Int
		k := types.HexToHash(key)
		ibs.GetState(address, &k, &value)
		slots[i] = k
		values[i] = value.Clone()

		var proofStrings []string
		if proofProvider != nil {
			proofStrings, err = proofProvider.StorageProof(tx, address, k, blockNrOrHash)
			if err != nil {
				if proofProviderErrorsAreFatal(proofProvider) {
					return nil, err
				}
				proofStrings = nil
			}
		}
		if proofStrings == nil {
			proofStrings = []string{}
		}

		storageProof[i] = StorageResult{
			Key:   key,
			Value: (*hexutil.Big)(value.ToBig()),
			Proof: proofStrings,
		}
	}
	if err := stateReadError(ibs); err != nil {
		return nil, err
	}

	storageHash := computeQueryTupleStorageHash(slots, values)
	if proofProvider != nil {
		if computed, err := proofProvider.StorageHash(tx, address, slots, values, blockNrOrHash); err == nil {
			storageHash = computed
		} else if proofProviderErrorsAreFatal(proofProvider) {
			return nil, err
		}
	}

	return &AccountResult{
		Address:      address,
		AccountProof: accountProofStrings,
		Balance:      (*hexutil.Big)(balance.ToBig()),
		CodeHash:     codeHash,
		Nonce:        hexutil.Uint64(nonce),
		StorageHash:  storageHash,
		StorageProof: storageProof,
	}, nil
}

// proofBlockNumber resolves eth_getProof's block argument for a ProofSource.
// A node that does not hold the old headers (eth-el bootstrapped from a
// snapshot) cannot resolve a historical number through the canonical index;
// an explicit number is then taken as given — the source answers for exactly
// that height, and a client checks the proof against its own header anyway.
func proofBlockNumber(tx kv.Tx, blockNrOrHash jsonrpc.BlockNumberOrHash) (uint64, bool) {
	if num, _, err := rpchelper.GetCanonicalBlockNumber(blockNrOrHash, tx); err == nil && num != nil {
		return num.Uint64(), true
	}
	if bn, ok := blockNrOrHash.Number(); ok && bn >= 0 {
		return uint64(bn), true
	}
	return 0, false
}

func (s *BlockChainAPI) stateProofProvider() (internal.StateProofProvider, internal.StateProofDescriptor) {
	if bc, ok := s.api.BlockChain().(*internal.BlockChain); ok {
		return bc.StateProofProvider(), bc.StateProofDescriptor()
	}
	return nil, internal.DefaultStateProofDescriptor(state.RootSchemeUnknown)
}

func computeQueryTupleStorageHash(slots []types.Hash, values []*uint256.Int) types.Hash {
	if len(slots) == 0 || len(slots) != len(values) {
		return types.Hash{}
	}
	data := make([]byte, 0, len(slots)*64)
	for i, slot := range slots {
		data = append(data, slot.Bytes()...)
		var word [32]byte
		if values[i] != nil {
			word = values[i].Bytes32()
		}
		data = append(data, word[:]...)
	}
	return crypto.Keccak256Hash(data)
}

// proofProviderErrorsAreFatal reports whether a provider error must reach the
// caller instead of degrading to the hash-only placeholder. QMDB errors are
// fatal: out-of-range heights and root-check failures would otherwise surface
// as an unverifiable placeholder that looks like a proof.
func proofProviderErrorsAreFatal(provider internal.StateProofProvider) bool {
	if provider == nil {
		return false
	}
	desc := provider.Descriptor()
	return desc.Backend == internal.StateProofBackendEthereumMPT ||
		desc.Backend == internal.StateProofBackendQMDB ||
		desc.Semantics == internal.StateProofSemanticsCanonicalEIP1186
}

func proofProviderIsQMDB(provider internal.StateProofProvider) bool {
	return provider != nil && provider.Descriptor().Backend == internal.StateProofBackendQMDB
}

// BlockscoutCompatibilityInfo contains Blockscout compatibility metadata.
type BlockscoutCompatibilityInfo struct {
	Compatible        bool                `json:"compatible"`
	BlockscoutVersion string              `json:"blockscoutVersion"`
	NodeVersion       string              `json:"nodeVersion"`
	SupportedAPIs     []string            `json:"supportedAPIs"`
	Features          *BlockscoutFeatures `json:"features"`
}

// BlockscoutFeatures lists supported Blockscout feature flags.
type BlockscoutFeatures struct {
	EIP1559            bool `json:"eip1559"`
	EIP2930            bool `json:"eip2930"`
	EIP4844            bool `json:"eip4844"`
	EIP7560            bool `json:"eip7560"`
	BlockReceipts      bool `json:"blockReceipts"`
	BlobBaseFee        bool `json:"blobBaseFee"`
	SimulateV1         bool `json:"simulateV1"`
	StateProofs        bool `json:"stateProofs"`
	BatchRequests      bool `json:"batchRequests"`
	WebSocketStreaming bool `json:"webSocketStreaming"`
	TraceAPI           bool `json:"traceAPI"`
	TxPoolAPI          bool `json:"txPoolAPI"`
	AccountEnumeration bool `json:"accountEnumeration"`
	UncleBlocks        bool `json:"uncleBlocks"`
	EIP7702            bool `json:"eip7702"`
}

// GetBlockscoutCompatibility returns Blockscout v9.3.3 compatibility info.
func (s *BlockChainAPI) GetBlockscoutCompatibility() *BlockscoutCompatibilityInfo {
	return &BlockscoutCompatibilityInfo{
		Compatible:        true,
		BlockscoutVersion: "9.3.3",
		NodeVersion:       "N42/v" + params.Version,
		SupportedAPIs: []string{
			"eth", "web3", "net", "txpool", "debug",
			"admin", "personal", "miner", "rpc",
		},
		Features: &BlockscoutFeatures{
			EIP1559:            true,
			EIP2930:            true,
			EIP4844:            true, // Blob transactions
			EIP7560:            true, // Transaction simulation
			BlockReceipts:      true,
			BlobBaseFee:        true, // eth_blobBaseFee
			SimulateV1:         true, // eth_simulateV1
			StateProofs:        true, // Partial support
			BatchRequests:      true,
			WebSocketStreaming: true,
			TraceAPI:           true,
			TxPoolAPI:          true,
			AccountEnumeration: true,
			UncleBlocks:        false, // POA/POS - no uncles
			EIP7702:            true,  // EIP-7702 SetCode authorization
		},
	}
}

// BatchGetBalance returns balances for multiple addresses in a single call.
func (s *BlockChainAPI) BatchGetBalance(ctx context.Context, addresses []types.Address, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]*hexutil.Big, error) {
	if len(addresses) > maxBatchAddresses {
		return nil, fmt.Errorf("batch size %d exceeds maximum of %d", len(addresses), maxBatchAddresses)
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

	result := make([]*hexutil.Big, len(addresses))
	for i, address := range addresses {
		balance := state.GetBalance(address)
		result[i] = (*hexutil.Big)(balance.ToBig())
	}
	if err := stateReadError(state); err != nil {
		return nil, err
	}
	return result, nil
}

// BatchGetCode returns contract code for multiple addresses in a single call.
func (s *BlockChainAPI) BatchGetCode(ctx context.Context, addresses []types.Address, blockNrOrHash jsonrpc.BlockNumberOrHash) ([]hexutil.Bytes, error) {
	if len(addresses) > maxBatchAddresses {
		return nil, fmt.Errorf("batch size %d exceeds maximum of %d", len(addresses), maxBatchAddresses)
	}
	tx, err := s.api.db.BeginRo(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	ibs := s.api.State(tx, blockNrOrHash)
	if ibs == nil {
		return nil, s.api.StateUnavailableError(tx, blockNrOrHash)
	}

	result := make([]hexutil.Bytes, len(addresses))
	for i, address := range addresses {
		code := ibs.GetCode(address)
		result[i] = code
	}
	if err := stateReadError(ibs); err != nil {
		return nil, err
	}
	return result, nil
}

// BlobBaseFee returns the current blob base fee in wei (EIP-4844).
func (s *BlockChainAPI) BlobBaseFee(ctx context.Context) (*hexutil.Big, error) {
	currentBlock := s.api.BlockChain().CurrentBlock()
	if currentBlock == nil {
		return nil, errors.New("no current block")
	}
	header, ok := currentBlock.Header().(*block.Header)
	if !ok || header == nil {
		return (*hexutil.Big)(new(big.Int)), nil
	}
	return (*hexutil.Big)(s.api.headerBlobFee(header).ToBig()), nil
}

// headerBlobFee prices blob gas at header h under the blob schedule active at
// h.Time, the same price execution charges (state_transition, evm.go). The
// Cancun-only transaction.CalcBlobFee keeps the 3,338,477 update fraction and
// is wrong from Prague on.
func (n *API) headerBlobFee(h *block.Header) *uint256.Int {
	var excessBlobGas uint64
	if h != nil && h.ExcessBlobGas != nil {
		excessBlobGas = *h.ExcessBlobGas
	}
	if n == nil || n.chainConfig == nil || h == nil {
		return transaction.CalcBlobFee(excessBlobGas)
	}
	return n.chainConfig.CalcBlobFee(excessBlobGas, h.Time)
}

// SimulateV1BlockOverride contains block-level overrides for simulation.
type SimulateV1BlockOverride struct {
	Number        *hexutil.Uint64 `json:"number,omitempty"`
	Time          *hexutil.Uint64 `json:"time,omitempty"`
	GasLimit      *hexutil.Uint64 `json:"gasLimit,omitempty"`
	FeeRecipient  *types.Address  `json:"feeRecipient,omitempty"`
	PrevRandao    *types.Hash     `json:"prevRandao,omitempty"`
	BaseFeePerGas *hexutil.Big    `json:"baseFeePerGas,omitempty"`
	BlobBaseFee   *hexutil.Big    `json:"blobBaseFee,omitempty"`
}

// SimulateV1BlockStateCalls represents a block with state overrides and calls
type SimulateV1BlockStateCalls struct {
	BlockOverrides *SimulateV1BlockOverride `json:"blockOverrides,omitempty"`
	StateOverrides *StateOverride           `json:"stateOverrides,omitempty"`
	Calls          []TransactionArgs        `json:"calls"`
}

// SimulateV1Options contains simulation options
type SimulateV1Options struct {
	TraceTransfers bool `json:"traceTransfers,omitempty"`
	Validation     bool `json:"validation,omitempty"`
}

// SimulateV1CallResult represents the result of a single simulated call
type SimulateV1CallResult struct {
	ReturnData hexutil.Bytes   `json:"returnData"`
	Logs       []*avmtypes.Log `json:"logs"`
	GasUsed    hexutil.Uint64  `json:"gasUsed"`
	Status     hexutil.Uint64  `json:"status"`
	Error      *SimulateError  `json:"error,omitempty"`
}

// SimulateError represents an error from simulation
type SimulateError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// SimulateV1BlockResult represents the result of simulating a block
type SimulateV1BlockResult struct {
	Number        hexutil.Uint64         `json:"number"`
	Hash          types.Hash             `json:"hash"`
	Timestamp     hexutil.Uint64         `json:"timestamp"`
	GasLimit      hexutil.Uint64         `json:"gasLimit"`
	GasUsed       hexutil.Uint64         `json:"gasUsed"`
	FeeRecipient  types.Address          `json:"feeRecipient"`
	BaseFeePerGas *hexutil.Big           `json:"baseFeePerGas"`
	PrevRandao    types.Hash             `json:"prevRandao"`
	Calls         []SimulateV1CallResult `json:"calls"`
}

const (
	// Bounds for eth_simulateV1 so a single request can't pin a worker:
	// max simulated blocks, max total calls across all blocks, and a wall-clock
	// deadline (mirrors debug_trace's 5s) — without these a long-looping call
	// runs until the block gas pool drains with no time limit.
	maxSimulateBlocks = 256
	maxSimulateCalls  = 1024
	simulateTimeout   = 5 * time.Second
)

// SimulateV1 executes a series of transactions against the state, returning the results.
// Implements EIP-7560 eth_simulateV1 for Blockscout compatibility.
func (s *BlockChainAPI) SimulateV1(ctx context.Context, blocks []SimulateV1BlockStateCalls, blockNrOrHash *jsonrpc.BlockNumberOrHash, opts *SimulateV1Options) ([]SimulateV1BlockResult, error) {
	if len(blocks) == 0 {
		return []SimulateV1BlockResult{}, nil
	}
	if len(blocks) > maxSimulateBlocks {
		return nil, fmt.Errorf("eth_simulateV1: too many blocks: %d (max %d)", len(blocks), maxSimulateBlocks)
	}
	totalCalls := 0
	for i := range blocks {
		totalCalls += len(blocks[i].Calls)
	}
	if totalCalls > maxSimulateCalls {
		return nil, fmt.Errorf("eth_simulateV1: too many calls: %d (max %d)", totalCalls, maxSimulateCalls)
	}
	// Wall-clock deadline for the whole request; propagated to each call's EVM
	// (see simulateCall) so a runaway loop is aborted instead of pinning a worker.
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, simulateTimeout)
	defer cancel()

	// Set default block
	bNrOrHash := jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber)
	if blockNrOrHash != nil {
		bNrOrHash = *blockNrOrHash
	}

	// Get base block
	var baseBlock block.IBlock
	var err error
	if blockNr, ok := bNrOrHash.Number(); ok {
		baseBlock, err = s.getBlockByNumber(blockNr)
	} else if hash, ok := bNrOrHash.Hash(); ok {
		baseBlock, err = s.api.BlockChain().GetBlockByHash(hash)
	}

	if err != nil || baseBlock == nil {
		return nil, errors.New("block not found")
	}

	baseHeader, ok := baseBlock.Header().(*block.Header)
	if !ok {
		return nil, errors.New("invalid header type")
	}

	results := make([]SimulateV1BlockResult, 0, len(blocks))

	// Process each simulated block
	// Each simulated block is the parent of the next, and none is stored.
	parentHash := baseHeader.Hash()
	simulated := make(map[types.Hash]*block.Header, len(blocks))
	for blockIdx, simBlock := range blocks {
		blockResult, simHeader, err := s.simulateBlock(ctx, simBlock, baseHeader, parentHash, simulated, uint64(blockIdx))
		if err != nil {
			return nil, err
		}
		parentHash = blockResult.Hash
		simulated[parentHash] = simHeader
		results = append(results, *blockResult)
	}

	return results, nil
}

// simulateBlock simulates a single block with calls
func (s *BlockChainAPI) simulateBlock(ctx context.Context, simBlock SimulateV1BlockStateCalls, baseHeader *block.Header, parentHash types.Hash, simulated map[types.Hash]*block.Header, blockOffset uint64) (*SimulateV1BlockResult, *block.Header, error) {
	// Set up block parameters
	blockNumber := uint256ToUint64OrZero(baseHeader.Number64()) + blockOffset + 1
	blockTime := baseHeader.Time + (blockOffset+1)*12 // Assume 12s block time
	gasLimit := baseHeader.GasLimit
	feeRecipient := baseHeader.Coinbase
	baseFee := baseHeader.BaseFee
	prevRandao := baseHeader.MixDigest

	// Apply block overrides
	if simBlock.BlockOverrides != nil {
		if simBlock.BlockOverrides.Number != nil {
			blockNumber = uint64(*simBlock.BlockOverrides.Number)
		}
		if simBlock.BlockOverrides.Time != nil {
			blockTime = uint64(*simBlock.BlockOverrides.Time)
		}
		if simBlock.BlockOverrides.GasLimit != nil {
			gasLimit = uint64(*simBlock.BlockOverrides.GasLimit)
		}
		if simBlock.BlockOverrides.FeeRecipient != nil {
			feeRecipient = *simBlock.BlockOverrides.FeeRecipient
		}
		if simBlock.BlockOverrides.BaseFeePerGas != nil {
			convertedBaseFee, err := uint256FromBig(simBlock.BlockOverrides.BaseFeePerGas.ToInt())
			if err != nil {
				return nil, nil, fmt.Errorf("invalid baseFeePerGas: %w", err)
			}
			baseFee = convertedBaseFee
		}
		if simBlock.BlockOverrides.PrevRandao != nil {
			prevRandao = *simBlock.BlockOverrides.PrevRandao
		}
	}

	// Create simulated header
	simHeader := &block.Header{
		Number:     uint256.NewInt(blockNumber),
		Time:       blockTime,
		GasLimit:   gasLimit,
		Coinbase:   feeRecipient,
		BaseFee:    baseFee,
		MixDigest:  prevRandao,
		ParentHash: parentHash,
		Difficulty: baseHeader.Difficulty,
	}

	// Get state
	// The defaults come first: the fee oracle and the pool read the database
	// themselves, which nothing may do while the state's transaction is held.
	type preparedCall struct {
		args     TransactionArgs
		allGas   bool // no gas limit given
		argError error
	}
	calls := make([]preparedCall, len(simBlock.Calls))
	for i, args := range simBlock.Calls {
		c := preparedCall{args: args, allGas: args.Gas == nil}
		if c.allGas {
			c.args.Gas = new(hexutil.Uint64) // simulateCall sets it; no estimate
		}
		c.argError = c.args.setDefaults(ctx, s.api)
		calls[i] = c
	}
	ibs, dbTx, err := s.api.stateAfter(ctx, baseHeader.Hash())
	if err != nil {
		return nil, nil, err
	}
	defer dbTx.Rollback()
	stored := s.api.ancestorHeaderIn(dbTx)
	getHeader := func(hash types.Hash, number uint64) *block.Header {
		if h := simulated[hash]; h != nil {
			return h
		}
		return stored(hash, number)
	}

	// Apply state overrides
	if simBlock.StateOverrides != nil {
		if err := simBlock.StateOverrides.Apply(ibs); err != nil {
			return nil, nil, err
		}
	}

	// Execute calls
	callResults := make([]SimulateV1CallResult, 0, len(simBlock.Calls))
	totalGasUsed := uint64(0)
	gp := new(common.GasPool).AddGas(gasLimit)

	for _, call := range calls {
		if call.argError != nil {
			callResults = append(callResults, SimulateV1CallResult{Error: &SimulateError{Code: -32000, Message: call.argError.Error()}})
			continue
		}
		// A call without a gas limit has the block's REMAINING gas (gp drains
		// across the calls), not an estimate, as the simulate spec executes calls
		// as given. ToMessage still caps at RPCGasCap. Mirrors reth #24387.
		if call.allGas {
			*call.args.Gas = hexutil.Uint64(gp.Gas())
		}
		callResult := s.simulateCall(ctx, call.args, simHeader, getHeader, ibs, gp)
		if err := stateReadError(ibs); err != nil {
			return nil, nil, err
		}
		totalGasUsed += uint64(callResult.GasUsed)
		callResults = append(callResults, callResult)
	}

	return &SimulateV1BlockResult{
		Number:        hexutil.Uint64(blockNumber),
		Hash:          simHeader.Hash(),
		Timestamp:     hexutil.Uint64(blockTime),
		GasLimit:      hexutil.Uint64(gasLimit),
		GasUsed:       hexutil.Uint64(totalGasUsed),
		FeeRecipient:  feeRecipient,
		BaseFeePerGas: (*hexutil.Big)(uint256ToBigOrZero(baseFee)),
		PrevRandao:    prevRandao,
		Calls:         callResults,
	}, simHeader, nil
}

// simulateCall simulates a single call whose defaults are set.
func (s *BlockChainAPI) simulateCall(ctx context.Context, args TransactionArgs, header *block.Header, getHeader func(types.Hash, uint64) *block.Header, ibs *state.IntraBlockState, gp *common.GasPool) SimulateV1CallResult {
	// Create message
	msg, err := args.ToMessage(s.api.RPCGasCap(), headerBaseFeeBig(header))
	if err != nil {
		return SimulateV1CallResult{
			Status: hexutil.Uint64(0),
			Error: &SimulateError{
				Code:    -32000,
				Message: err.Error(),
			},
		}
	}

	// Set up EVM
	vmConfig := vm.Config{NoBaseFee: true}
	txContext := internal.NewEVMTxContext(msg)
	blockContext := internal.NewCheckedEVMBlockContext(header, getHeader, s.api.engine, s.api.GetChainConfig())
	evm := vm.NewEVM(blockContext, txContext, ibs, s.api.GetChainConfig(), vmConfig)

	// Abort the EVM if the request deadline (carried by ctx from SimulateV1)
	// expires, so a long-looping call can't run until the gas pool drains.
	go func() {
		<-ctx.Done()
		evm.Cancel()
	}()

	// Execute
	result, err := internal.ApplyMessage(evm, msg, gp, true, false)
	if err != nil {
		return SimulateV1CallResult{
			Status: hexutil.Uint64(0),
			Error: &SimulateError{
				Code:    -32000,
				Message: err.Error(),
			},
		}
	}

	// Build result
	status := uint64(1)
	if result.Failed() {
		status = 0
	}

	// Get logs
	logs := ibs.GetLogs(types.Hash{})
	var rpcLogs []*avmtypes.Log
	if len(logs) > 0 {
		rpcLogs = avmtypes.FromastLogs(logs)
	} else {
		rpcLogs = []*avmtypes.Log{}
	}

	callResult := SimulateV1CallResult{
		ReturnData: result.Return(),
		Logs:       rpcLogs,
		GasUsed:    hexutil.Uint64(result.UsedGas),
		Status:     hexutil.Uint64(status),
	}

	if result.Err != nil {
		callResult.Error = &SimulateError{
			Code:    3, // Execution reverted
			Message: result.Err.Error(),
		}
	}

	return callResult
}
