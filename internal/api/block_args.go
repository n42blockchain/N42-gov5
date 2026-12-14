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
// Block and transaction JSON marshalling helpers for RPC responses.
// RPCMarshalBlock formats a block.IBlock into the canonical eth_getBlock*
// map representation, optionally inlining transactions in either hash-only
// or full-object form, and honours a blockHashOverride for engine API
// payload responses where the canonical hash differs from the computed one.

package api

import (
	"context"
	"errors"
	"math/big"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

func RPCMarshalBlock(block block.IBlock, chain common.IBlockChain, cfg *params.ChainConfig, inclTx bool, fullTx bool, blockHashOverride *types.Hash) (map[string]interface{}, error) {
	fields := RPCMarshalHeader(block.Header(), cfg)
	if zethParisOnlyRPCView() {
		view, err := parisView(chain, cfg, block.Number64().Uint64(), nil)
		if err != nil {
			return nil, err
		}
		if view.native.Hash() != block.Hash() {
			return nil, errors.New("noncanonical Paris block")
		}
		blockHashOverride = &view.hash
		fields["parentHash"] = avmtypes.FromastHash(view.parent)
		fields["transactionsRoot"] = avmtypes.FromastHash(view.tx)
		fields["receiptsRoot"] = avmtypes.FromastHash(view.receipts)
	}
	if blockHashOverride != nil {
		fields["hash"] = avmtypes.FromastHash(*blockHashOverride)
	}
	// "size" is the encoded size of the whole block (header and body), as on
	// Ethereum; RPCMarshalHeader can only report the header's.
	if size, ok := rpcBlockSize(block); ok {
		fields["size"] = hexutil.Uint64(size)
	}

	if inclTx {
		num := uint256ToUint64OrZero(block.Number64())
		txs := block.Transactions()
		var transactions []interface{}

		// F2 ledger fallback: the full body is unavailable (an EIP-4444 Full
		// node past its window, or an F2-only node) but the ledger view is in
		// the F2 store. fullTx serves the ledger objects; a hash-only listing
		// needs canonical hashes from the optional tx-hash sidecar (§7), so it
		// is only served when that sidecar is configured.
		if len(txs) == 0 && ethel.F2Reader() != nil && (fullTx || ethel.F2Hashes() != nil) {
			if fb, ferr := ethel.F2LedgerBody(num); ferr == nil && len(fb.Txs) > 0 {
				bh := block.Hash()
				if blockHashOverride != nil {
					bh = *blockHashOverride
				}
				hashes, _ := ethel.F2BlockHashes(num) // optional sidecar; nil if absent
				transactions = make([]interface{}, len(fb.Txs))
				for i := range fb.Txs {
					var th types.Hash
					if i < len(hashes) {
						copy(th[:], hashes[i][:])
					}
					if fullTx {
						rt := newRPCTransactionFromF2(&fb.Txs[i], bh, num, uint64(i))
						if th != (types.Hash{}) {
							rt.Hash = avmtypes.FromastHash(th)
						}
						transactions[i] = rt
					} else {
						transactions[i] = avmtypes.FromastHash(th)
					}
				}
			}
		}

		if transactions == nil {
			formatTx := func(tx *transaction.Transaction) (interface{}, error) {
				hash := tx.Hash()
				return avmtypes.FromastHash(hash), nil
			}
			transactions = make([]interface{}, len(txs))
			if fullTx {
				// One block hash and one base fee for the whole block, and the
				// position from the loop: per transaction, looking the hash up
				// again was O(n^2) and recomputed the block hash from a header
				// copy each time.
				bh := rpcBlockHash(block, cfg)
				if blockHashOverride != nil {
					bh = *blockHashOverride
				}
				baseFee := new(big.Int)
				if bf := block.Header().BaseFee64(); bf != nil {
					baseFee = bf.ToBig()
				}
				prewarmRPCSenders(txs)
				for i, tx := range txs {
					transactions[i] = newRPCTransaction(tx, bh, num, uint64(i), baseFee)
				}
			} else {
				var err error
				for i, tx := range txs {
					if transactions[i], err = formatTx(tx); err != nil {
						return nil, err
					}
				}
			}
		}
		fields["transactions"] = transactions

		// verifiers
		body := block.Body()
		var verifiers []interface{}
		if body != nil {
			verifiers = make([]interface{}, len(body.Verifier()))
			for i, verifier := range body.Verifier() {
				verifiers[i] = verifier
			}
		}
		fields["verifier"] = verifiers

		// reward
		type RPCReward struct {
			Address types.Address
			Amount  *hexutil.U256 // hex whatever holiman/uint256 version is linked
		}
		var rewards []*RPCReward
		if body != nil {
			rewards = make([]*RPCReward, len(body.Reward()))
			for i, reward := range body.Reward() {
				rewards[i] = &RPCReward{
					reward.Address,
					hexutil.U256Ptr(reward.Amount),
				}
			}
		}
		fields["rewards"] = rewards
	}

	td := chain.GetTd(block.Hash(), block.Number64())
	if td == nil {
		td = new(uint256.Int)
	}
	fields["totalDifficulty"] = (*hexutil.Big)(td.ToBig())
	// POA
	uncleHashes := make([]types.Hash, 0)
	fields["uncles"] = uncleHashes

	return fields, nil
}

func ethCompatibleMPTStateRoot(blk block.IBlock, chain common.IBlockChain) *types.Hash {
	if blk == nil || chain == nil || chain.DB() == nil || blk.Number64() == nil {
		return nil
	}
	var root types.Hash
	if err := chain.DB().View(context.Background(), func(tx kv.Tx) error {
		var err error
		root, err = commitment.ReadHistoricalMPTRoot(tx, blk.Number64().Uint64())
		return err
	}); err != nil || root == (types.Hash{}) {
		return nil
	}
	// Zeth/Reth 会用 block.stateRoot 校验 eth_getProof，RPC 头必须和保存的 MPT root 一致。
	return &root
}

func ethCompatibleTxRoot(blk block.IBlock) *types.Hash {
	if !zethParisOnlyRPCView() || blk == nil {
		return nil
	}
	// Zeth/Reth 按 Ethereum 交易编码重算 transactionsRoot，不能使用 N42 内部交易根。
	root := hash.DeriveShaErigon(transaction.EthTransactions(blk.Transactions()))
	return &root
}

func ethCompatibleReceiptRoot(blk block.IBlock, chain common.IBlockChain) *types.Hash {
	if !zethParisOnlyRPCView() || blk == nil {
		return nil
	}
	var receipts block.Receipts
	if chain != nil {
		var err error
		receipts, err = chain.GetReceipts(blk.Hash())
		if err != nil {
			return nil
		}
	}
	if len(blk.Transactions()) != len(receipts) {
		return nil
	}
	// Zeth/Reth 执行后按 Ethereum receipt 编码重算 receiptsRoot。
	root := ethel.EthReceiptHash(receipts)
	return &root
}

type parisBlockView struct {
	native                     block.IBlock
	hash, parent, tx, receipts types.Hash
}

// Rebuild the short dev chain in order. Never fall back to a native hash
// when a parent, checkpoint or receipt is missing.
func parisView(chain common.IBlockChain, cfg *params.ChainConfig, height uint64, find *types.Hash) (parisBlockView, error) {
	var v parisBlockView
	var last types.Hash
	for n := uint64(0); ; n++ {
		b, err := chain.GetBlockByNumber(uint256.NewInt(n))
		if err != nil || b == nil || b.ParentHash() != last {
			return parisBlockView{}, errors.New("incomplete ancestor chain")
		}
		root, tx, rs := ethCompatibleMPTStateRoot(b, chain), ethCompatibleTxRoot(b), ethCompatibleReceiptRoot(b, chain)
		if root == nil || *root != b.StateRoot() || tx == nil || rs == nil {
			return parisBlockView{}, errors.New("incomplete ancestor commitments")
		}
		v = parisBlockView{native: b, parent: v.hash, tx: *tx, receipts: *rs}
		v.hash = ethCompatibleHeaderHashWithOverrides(b.Header(), cfg, &v.parent, root, tx, rs)
		if find != nil && v.hash == *find {
			return v, nil
		}
		if n == height {
			break
		}
		last = b.Hash()
	}
	if find != nil {
		return parisBlockView{}, errors.New("unknown Paris block hash")
	}
	return v, nil
}

func (a *API) parisBlock(id types.Hash) (block.IBlock, error) {
	chain := a.BlockChain()
	v, err := parisView(chain, a.GetChainConfig(), chain.CurrentBlock().Number64().Uint64(), &id)
	return v.native, err
}

// newRPCTransactionFromBlockHash returns a transaction that will serialize to the RPC representation.
func newRPCTransactionFromBlockHash(b block.IBlock, findHash types.Hash, cfg *params.ChainConfig, blockHashOverride *types.Hash) *RPCTransaction {
	for idx, tx := range b.Transactions() {
		hash := tx.Hash()
		if hash == findHash {
			return newRPCTransactionFromBlockIndex(b, uint64(idx), cfg, blockHashOverride)
		}
	}
	return nil
}

// newRPCTransactionFromBlockIndex returns a transaction that will serialize to the RPC representation.
func newRPCTransactionFromBlockIndex(b block.IBlock, index uint64, cfg *params.ChainConfig, blockHashOverride *types.Hash) *RPCTransaction {
	txs := b.Transactions()
	if index >= uint64(len(txs)) {
		return nil
	}
	blockHash := rpcBlockHash(b, cfg)
	if blockHashOverride != nil {
		blockHash = *blockHashOverride
	}
	baseFee := new(big.Int)
	if bf := b.Header().BaseFee64(); bf != nil {
		baseFee = bf.ToBig()
	}
	return newRPCTransaction(txs[index], blockHash, uint256ToUint64OrZero(b.Number64()), index, baseFee)
}

// RPCMarshalHeader converts the given header to the RPC output .
func RPCMarshalHeader(head block.IHeader, cfg *params.ChainConfig) map[string]interface{} {
	header, ok := head.(*block.Header)
	if !ok || header == nil {
		return nil
	}
	ethHeader := avmtypes.FromN42Header(head)
	number := uint64FromUint256OrZero(header.Number)
	difficulty := uint256ToBigOrZero(header.Difficulty)
	if zethParisOnlyRPCView() && cfg != nil && cfg.IsParisAt(number, header.Time) {
		// Zeth/Reth 按 merge 后 Ethereum 规则校验 header，RPC 兼容视图必须暴露 0 difficulty。
		difficulty = new(big.Int)
	}

	result := map[string]interface{}{
		"number":           (*hexutil.Big)(uint256ToBigOrZero(head.Number64())),
		"hash":             avmtypes.FromastHash(rpcHeaderHash(head, cfg)),
		"parentHash":       avmtypes.FromastHash(header.ParentHash),
		"nonce":            header.Nonce,
		"mixHash":          avmtypes.FromastHash(header.MixDigest),
		"sha3Uncles":       avmtypes.FromastHash(hash.EmptyUncleHash),
		"miner":            avmtypes.FromastAddress(&header.Coinbase),
		"difficulty":       (*hexutil.Big)(difficulty),
		"extraData":        hexutil.Bytes(header.Extra),
		"size":             hexutil.Uint64(ethHeader.Size()),
		"gasLimit":         hexutil.Uint64(header.GasLimit),
		"gasUsed":          hexutil.Uint64(header.GasUsed),
		"timestamp":        hexutil.Uint64(header.Time),
		"transactionsRoot": avmtypes.FromastHash(header.TxHash),
		"receiptsRoot":     avmtypes.FromastHash(header.ReceiptHash),
		"logsBloom":        ethHeader.Bloom,
		"stateRoot":        avmtypes.FromastHash(header.Root),
	}

	if header.BaseFee != nil {
		result["baseFeePerGas"] = (*hexutil.Big)(header.BaseFee.ToBig())
	}

	if !zethParisOnlyRPCView() && cfg != nil && cfg.IsShanghaiAt(number, header.Time) {
		withdrawalsHash := withdrawalsRoot(nil)
		if header.WithdrawalsHash != nil {
			withdrawalsHash = *header.WithdrawalsHash
		}
		result["withdrawalsRoot"] = avmtypes.FromastHash(withdrawalsHash)
		result["withdrawals"] = []interface{}{}
	}
	if !zethParisOnlyRPCView() && cfg != nil && cfg.IsCancunAt(number, header.Time) {
		if _, ok := result["withdrawalsRoot"]; !ok {
			result["withdrawalsRoot"] = avmtypes.FromastHash(withdrawalsRoot(nil))
		}
		if _, ok := result["withdrawals"]; !ok {
			result["withdrawals"] = []interface{}{}
		}
		var bgu, ebg uint64
		if header.BlobGasUsed != nil {
			bgu = *header.BlobGasUsed
		}
		if header.ExcessBlobGas != nil {
			ebg = *header.ExcessBlobGas
		}
		result["blobGasUsed"] = hexutil.Uint64(bgu)
		result["excessBlobGas"] = hexutil.Uint64(ebg)
		parentBeaconRoot := types.Hash{}
		if header.ParentBeaconRoot != nil {
			parentBeaconRoot = *header.ParentBeaconRoot
		}
		result["parentBeaconBlockRoot"] = avmtypes.FromastHash(parentBeaconRoot)
	}
	if !zethParisOnlyRPCView() && cfg != nil && (cfg.IsPrague(header.Time) || cfg.IsPectra(header.Time) || cfg.IsOsaka(header.Time)) {
		requestsHash := executionRequestsHash(nil)
		if header.RequestsHash != nil {
			requestsHash = *header.RequestsHash
		}
		result["requestsHash"] = avmtypes.FromastHash(requestsHash)
	}

	// Amsterdam and N42 header elements 22-24, when the header carries them.
	if header.BlockAccessListHash != nil {
		result["blockAccessListHash"] = avmtypes.FromastHash(*header.BlockAccessListHash)
	}
	if header.SlotNumber != nil {
		result["slotNumber"] = hexutil.Uint64(*header.SlotNumber)
	}
	if header.MobileRegistryRoot != nil {
		result["mobileRegistryRoot"] = avmtypes.FromastHash(*header.MobileRegistryRoot)
	}

	return result
}

// rpcBlockSize returns the length of the block's wire encoding
// (block.Block.EncodeRLP: header and full body).
func rpcBlockSize(b block.IBlock) (uint64, bool) {
	blk, ok := b.(*block.Block)
	if !ok || blk == nil {
		return 0, false
	}
	size, err := blk.EncodedSize()
	if err != nil {
		return 0, false
	}
	return size, true
}

// ParisCandidateHash binds a not-yet-canonical child to the local parent's
// canonical Ethereum view. No child block or receipt lookup is possible here.
func ParisCandidateHash(parent, b block.IBlock, chain common.IBlockChain, cfg *params.ChainConfig, root types.Hash, rs block.Receipts) (types.Hash, error) {
	v, err := parisView(chain, cfg, parent.Number64().Uint64(), nil)
	if err != nil {
		return types.Hash{}, err
	}
	if v.native.Hash() != parent.Hash() || parent.Hash() != b.ParentHash() {
		return types.Hash{}, errors.New("ancestor mismatch")
	}
	p := v.hash
	r := ethel.EthReceiptHash(rs)
	return ethCompatibleHeaderHashWithOverrides(b.Header(), cfg, &p, &root, ethCompatibleTxRoot(b), &r), nil
}

func zethParisOnlyRPCView() bool { return commitment.ParisHistoryEnabled() }
