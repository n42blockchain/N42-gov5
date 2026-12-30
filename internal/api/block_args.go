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
	"github.com/n42blockchain/N42/params"
)

func RPCMarshalBlock(block block.IBlock, chain common.IBlockChain, cfg *params.ChainConfig, inclTx bool, fullTx bool, blockHashOverride *types.Hash) (map[string]interface{}, error) {
	fields := RPCMarshalHeader(block.Header(), cfg)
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
					transactions[i] = newRPCTransaction(tx, bh, num, block.Time(), uint64(i), baseFee).forChain(cfg)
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
	}
	if inclTx && !isEthereumChain(cfg) {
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
		if w := rewardWithdrawals(cfg, uint256ToUint64OrZero(block.Number64()), body); len(w) > 0 {
			fields["withdrawals"] = w
		}
	}

	if !isEthereumChain(cfg) {
		td := chain.GetTd(block.Hash(), block.Number64())
		if td == nil {
			td = new(uint256.Int)
		}
		fields["totalDifficulty"] = (*hexutil.Big)(td.ToBig())
	}
	// POA
	uncleHashes := make([]types.Hash, 0)
	fields["uncles"] = uncleHashes

	return fields, nil
}

// rewardWithdrawals shows the rewards of a Profile 1 block as withdrawals, the
// form explorers read. It is display only: blocks and roots don't change. An
// explorer takes the index as unique in the whole chain, and a block has at
// most two rewards, so the index is 2 x height + place. Amounts are in gwei.
func rewardWithdrawals(cfg *params.ChainConfig, number uint64, body block.IBody) []*Withdrawal {
	if body == nil || !cfg.IsProfile1() || cfg.HotStuff == nil || cfg.HotStuff.EthELCompat {
		return nil
	}
	var list []*Withdrawal
	for i, r := range body.Reward() {
		if r == nil || r.Amount == nil || r.Amount.IsZero() {
			continue
		}
		list = append(list, &Withdrawal{
			Index:   hexutil.Uint64(2*number + uint64(i)),
			Address: r.Address,
			Amount:  hexutil.Uint64(new(uint256.Int).Div(r.Amount, uint256.NewInt(params.GWei)).Uint64()),
		})
	}
	return list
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
	return newRPCTransaction(txs[index], blockHash, uint256ToUint64OrZero(b.Number64()), b.Time(), index, baseFee).forChain(cfg)
}

// headerTime returns the header's timestamp.
func headerTime(h block.IHeader) uint64 {
	if header, ok := h.(*block.Header); ok && header != nil {
		return header.Time
	}
	return 0
}

// rpcLogs returns the RPC form of the logs of a block with the given timestamp.
func rpcLogs(logs []*block.Log, blockTime uint64) []*avmtypes.Log {
	out := avmtypes.FromastLogs(logs)
	for _, l := range out {
		l.BlockTimestamp = blockTime
	}
	return out
}

// rpcUncleHash returns the uncles hash RPC shows: on HotStuff chains the header's
// own, which the block hash is made with, elsewhere that of the empty list. On APoS
// that can differ from the header's; it is kept because it was always shown.
func rpcUncleHash(header *block.Header, cfg *params.ChainConfig) types.Hash {
	if cfg != nil && cfg.Consensus == params.HotStuffConsensus {
		return header.UncleHash
	}
	if isEthereumChain(cfg) {
		return ethereumHeader(header, cfg).UncleHash
	}
	return hash.EmptyUncleHash
}

// RPCMarshalHeader converts the given header to the RPC output .
func RPCMarshalHeader(head block.IHeader, cfg *params.ChainConfig) map[string]interface{} {
	header, ok := head.(*block.Header)
	if !ok || header == nil {
		return nil
	}
	ethHeader := avmtypes.FromN42Header(head)

	result := map[string]interface{}{
		"number":           (*hexutil.Big)(uint256ToBigOrZero(head.Number64())),
		"hash":             avmtypes.FromastHash(rpcHeaderHash(head, cfg)),
		"parentHash":       avmtypes.FromastHash(header.ParentHash),
		"nonce":            header.Nonce,
		"mixHash":          avmtypes.FromastHash(header.MixDigest),
		"sha3Uncles":       avmtypes.FromastHash(rpcUncleHash(header, cfg)),
		"miner":            avmtypes.FromastAddress(&header.Coinbase),
		"difficulty":       (*hexutil.Big)(uint256ToBigOrZero(header.Difficulty)),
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

	number := uint64FromUint256OrZero(header.Number)
	if cfg != nil && cfg.IsShanghaiAt(number, header.Time) {
		withdrawalsHash := withdrawalsRoot(nil)
		if header.WithdrawalsHash != nil {
			withdrawalsHash = *header.WithdrawalsHash
		}
		result["withdrawalsRoot"] = avmtypes.FromastHash(withdrawalsHash)
		result["withdrawals"] = []interface{}{}
	}
	if cfg != nil && cfg.IsCancunAt(number, header.Time) {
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
	if cfg != nil && (cfg.IsPrague(header.Time) || cfg.IsPectra(header.Time) || cfg.IsOsaka(header.Time)) {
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

// MarshalHeader renders the header of a new head, for newHeads.
func (n *API) MarshalHeader(head block.IHeader) map[string]interface{} {
	fields := RPCMarshalHeader(head, n.GetChainConfig())
	delete(fields, "withdrawals") // a list of the body, not known here
	return fields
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
