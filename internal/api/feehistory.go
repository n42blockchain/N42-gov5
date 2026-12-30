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
// eth_feeHistory implementation for EIP-1559 fee market data.
// Computes base fees, gas used ratios and reward percentiles across a
// block range with up to maxBlockFetchers parallel block loads. Guards
// against invalid percentile inputs and requests past the chain head
// via errInvalidPercentile and errRequestBeyondHead sentinels.

package api

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"sync/atomic"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

var (
	errInvalidPercentile = errors.New("invalid reward percentile")
	errRequestBeyondHead = errors.New("request beyond head block")
)

const (
	// maxBlockFetchers is the max number of goroutines to spin up to pull blocks
	// for the fee history calculation (mostly relevant for LES).
	maxBlockFetchers = 4
)

// blockFees represents a single block for processing
type blockFees struct {
	// set by the caller
	blockNumber uint64
	header      block.IHeader
	block       block.IBlock // only set if reward percentiles are requested
	receipts    block.Receipts
	// filled by processBlock
	results processedFees
	err     error
}

type cacheKey struct {
	number      uint64
	percentiles string
}

// processedFees contains the results of a processed block.
type processedFees struct {
	reward               []*big.Int
	baseFee, nextBaseFee *big.Int
	gasUsedRatio         float64
}

// txGasAndReward is sorted in ascending order based on reward
type (
	txGasAndReward struct {
		gasUsed uint64
		reward  *big.Int
	}
	sortGasAndReward []txGasAndReward
)

func (s sortGasAndReward) Len() int { return len(s) }
func (s sortGasAndReward) Swap(i, j int) {
	s[i], s[j] = s[j], s[i]
}
func (s sortGasAndReward) Less(i, j int) bool {
	return s[i].reward.Cmp(s[j].reward) < 0
}

// processBlock takes a blockFees structure with the blockNumber, the header and optionally
// the block field filled in, retrieves the block from the backend if not present yet and
// fills in the rest of the fields.
func (oracle *Oracle) processBlock(bf *blockFees, percentiles []float64) {
	if bf.header == nil {
		bf.err = errors.New("header is nil in processBlock")
		return
	}
	headerBaseFee := bf.header.BaseFee64()
	if headerBaseFee != nil {
		bf.results.baseFee = headerBaseFee.ToBig()
	}
	if bf.results.baseFee == nil {
		bf.results.baseFee = new(big.Int)
	}

	// todo baseFee = 0
	bf.results.nextBaseFee = new(big.Int)

	if oracle.chainConfig.IsLondon(bf.blockNumber + 1) {
		concreteHeader, ok := bf.header.(*block.Header)
		if !ok {
			bf.err = errors.New("unexpected header type in processBlock")
			return
		}
		bf.results.nextBaseFee = misc.CalcBaseFee(oracle.chainConfig, concreteHeader)
	} else {
		bf.results.nextBaseFee = new(big.Int)
	}

	// The ratio is that of the header. Its gas can differ from the sum of the
	// receipts': under deferred execution it is the parent's, and from Amsterdam it
	// counts regular and state gas apart and before refunds.
	if header, ok := bf.header.(*block.Header); ok && header != nil && header.GasLimit > 0 {
		bf.results.gasUsedRatio = float64(header.GasUsed) / float64(header.GasLimit)
	}
	if len(percentiles) == 0 {
		// rewards were not requested, return null
		return
	}
	if bf.block == nil {
		bf.err = errors.New("block is nil in processBlock")
		return
	}
	// The gas basis of the reward percentiles is the sum of the receipts' gas,
	// which their numerator accumulates; the header's when there are none.
	blockGasUsed := bf.block.GasUsed()
	if len(bf.receipts) > 0 {
		var sum uint64
		for _, r := range bf.receipts {
			if r == nil {
				bf.err = errors.New("nil receipt in processBlock")
				return
			}
			if math.MaxUint64-sum < r.GasUsed {
				bf.err = errors.New("receipt gas overflow in processBlock")
				return
			}
			sum += r.GasUsed
		}
		blockGasUsed = sum
	}
	if bf.receipts == nil && len(bf.block.Transactions()) != 0 {
		log.Error("Receipts are missing while reward percentiles are requested")
		return
	}

	bf.results.reward = make([]*big.Int, len(percentiles))
	if len(bf.block.Transactions()) == 0 {
		// return an all zero row if there are no transactions to gather data from
		for i := range bf.results.reward {
			bf.results.reward[i] = new(big.Int)
		}
		return
	}

	txs := bf.block.Transactions()
	sorter := make(sortGasAndReward, 0, len(txs))
	for i, tx := range txs {
		// Bounds check: ensure receipts index is valid
		if i >= len(bf.receipts) {
			break
		}
		reward, err := tx.EffectiveGasTip(headerBaseFee)
		if err != nil {
			continue
		}
		sorter = append(sorter, txGasAndReward{gasUsed: bf.receipts[i].GasUsed, reward: reward.ToBig()})
	}
	sort.Stable(sorter)

	var txIndex int
	// Bounds check: ensure sorter is not empty
	if len(sorter) == 0 {
		return
	}
	sumGasUsed := sorter[0].gasUsed

	for i, p := range percentiles {
		thresholdGasUsed := uint64(float64(blockGasUsed) * p / 100)
		for sumGasUsed < thresholdGasUsed && txIndex < len(sorter)-1 {
			txIndex++
			sumGasUsed += sorter[txIndex].gasUsed
		}
		bf.results.reward[i] = sorter[txIndex].reward
	}
}

// resolveBlockRange resolves the specified block range to absolute block numbers while also
// enforcing backend specific limitations. The pending block and corresponding receipts are
// also returned if requested and available.
// Note: an error is only returned if retrieving the head header has failed. If there are no
// retrievable blocks in the specified range then zero block count is returned with no error.
func (oracle *Oracle) resolveBlockRange(ctx context.Context, reqEnd jsonrpc.BlockNumber, blocks int) (block.IBlock, []*block.Receipt, uint64, int, error) {
	var (
		headBlock       block.IHeader
		pendingBlock    block.IBlock
		pendingReceipts block.Receipts
	)

	// Get the chain's current head.
	currentBlock := oracle.backend.CurrentBlock()
	if currentBlock == nil {
		return nil, nil, 0, 0, errors.New("current block not available")
	}
	headBlock = currentBlock.Header()
	if headBlock == nil {
		return nil, nil, 0, 0, errors.New("current block header not available")
	}
	headNumber := headBlock.Number64()
	if headNumber == nil {
		return nil, nil, 0, 0, errors.New("current block number not available")
	}

	head := jsonrpc.BlockNumber(headNumber.Uint64())
	earliest := jsonrpc.BlockNumber(oracle.backend.EarliestBlock())

	// Fail if request block is beyond the chain's current head.
	if head < reqEnd {
		return nil, nil, 0, 0, fmt.Errorf("%w: requested %d, head %d", errRequestBeyondHead, reqEnd, head)
	}

	// Resolve block tag.
	if reqEnd < 0 || reqEnd == jsonrpc.EarliestBlockNumber {
		var (
			resolved block.IHeader
			err      error
		)
		switch reqEnd {
		case jsonrpc.PendingBlockNumber:
			if oracle.miner != nil { // eth-el has none
				pendingBlock, pendingReceipts = oracle.miner.PendingBlockAndReceipts()
			}
			if pendingBlock != nil {
				resolved = pendingBlock.Header()
			} else {
				// Pending block not supported by backend, process only until latest block.
				resolved = headBlock

				// Update total blocks to return to account for this.
				blocks--
			}
		case jsonrpc.LatestBlockNumber:
			resolved = headBlock
		case jsonrpc.EarliestBlockNumber:
			resolved = oracle.backend.GetHeaderByNumber(uint256.NewInt(uint64(earliest)))
		}
		if resolved == nil || err != nil {
			return nil, nil, 0, 0, err
		}
		// Absolute number resolved.
		resolvedNumber := resolved.Number64()
		if resolvedNumber == nil {
			return nil, nil, 0, 0, errors.New("resolved block number not available")
		}
		reqEnd = jsonrpc.BlockNumber(resolvedNumber.Uint64())
	}

	// If there are no blocks to return, short circuit.
	if blocks == 0 {
		return nil, nil, 0, 0, nil
	}
	if reqEnd < earliest {
		reqEnd = earliest
		blocks = 1
	}
	// Ensure not trying to retrieve before the earliest available block.
	available := int(reqEnd-earliest) + 1
	if available < blocks {
		blocks = available
	}
	return pendingBlock, pendingReceipts, uint64(reqEnd), blocks, nil
}

// FeeHistory returns data relevant for fee estimation based on the specified range of blocks.
// The range can be specified either with absolute block numbers or ending with the latest
// or pending block. Backends may or may not support gathering data from the pending block
// or blocks older than a certain age (specified in maxHistory). The first block of the
// actually processed range is returned to avoid ambiguity when parts of the requested range
// are not available or when the head has changed during processing this request.
// Three arrays are returned based on the processed blocks:
//   - reward: the requested percentiles of effective priority fees per gas of transactions in each
//     block, sorted in ascending order and weighted by gas used.
//   - baseFee: base fee per gas in the given block
//   - gasUsedRatio: gasUsed/gasLimit in the given block
//
// Note: baseFee includes the next block after the newest of the returned range, because this
// value can be derived from the newest block.
func (oracle *Oracle) FeeHistory(ctx context.Context, blocks int, unresolvedLastBlock jsonrpc.BlockNumber, resolvedLastBlock *uint256.Int, rewardPercentiles []float64) (*big.Int, [][]*big.Int, []*big.Int, []float64, error) {
	if blocks < 1 {
		return common.Big0, nil, nil, nil, nil // returning with no data and no error means there are no retrievable blocks
	}
	maxFeeHistory := oracle.maxHeaderHistory
	if len(rewardPercentiles) != 0 {
		maxFeeHistory = oracle.maxBlockHistory
	}
	if blocks > maxFeeHistory {
		log.Warn("Sanitizing fee history length", "requested", blocks, "truncated", maxFeeHistory)
		blocks = maxFeeHistory
	}
	for i, p := range rewardPercentiles {
		if p < 0 || p > 100 {
			return common.Big0, nil, nil, nil, fmt.Errorf("%w: %f", errInvalidPercentile, p)
		}
		if i > 0 && p < rewardPercentiles[i-1] {
			return common.Big0, nil, nil, nil, fmt.Errorf("%w: #%d:%f > #%d:%f", errInvalidPercentile, i-1, rewardPercentiles[i-1], i, p)
		}
	}
	var (
		pendingBlock    block.IBlock
		pendingReceipts []*block.Receipt
		err             error
	)
	pendingBlock, pendingReceipts, lastBlock, blocks, err := oracle.resolveBlockRange(ctx, unresolvedLastBlock, blocks)
	if err != nil || blocks == 0 {
		return common.Big0, nil, nil, nil, err
	}
	oldestBlock := lastBlock + 1 - uint64(blocks)

	var (
		next    = oldestBlock
		results = make(chan *blockFees, blocks)
	)
	percentileKey := make([]byte, 8*len(rewardPercentiles))
	for i, p := range rewardPercentiles {
		binary.LittleEndian.PutUint64(percentileKey[i*8:(i+1)*8], math.Float64bits(p))
	}
	var (
		pendingBlockNumber uint64
		hasPendingNumber   bool
	)
	if pendingBlock != nil {
		number, numberErr := requireUint256(pendingBlock.Number64(), "pending block number unavailable")
		if numberErr == nil {
			pendingBlockNumber = number.Uint64()
			hasPendingNumber = true
		}
	}
	for i := 0; i < maxBlockFetchers && i < blocks; i++ {
		go func() {
			for {
				// Retrieve the next block number to fetch with this goroutine
				blockNumber := atomic.AddUint64(&next, 1) - 1
				if blockNumber > lastBlock {
					return
				}

				fees := &blockFees{blockNumber: blockNumber}
				if pendingBlock != nil && hasPendingNumber && blockNumber >= pendingBlockNumber {
					fees.block, fees.receipts = pendingBlock, pendingReceipts
					fees.header = fees.block.Header()
					oracle.processBlock(fees, rewardPercentiles)
					results <- fees
				} else {
					cacheKey := cacheKey{number: blockNumber, percentiles: string(percentileKey)}

					if p, ok := oracle.historyCache.Get(cacheKey); ok {
						fees.results = p.(processedFees)
						results <- fees
					} else {
						// Fetch the block/header for THIS iteration's blockNumber, not
						// the range-end resolvedLastBlock: each worker covers a distinct
						// block and its result is stored at index blockNumber-oldestBlock.
						// Using resolvedLastBlock returned the last block's fees for the
						// whole range (and cached them per-block, so persistently wrong).
						blockNum256 := uint256.NewInt(blockNumber)
						if len(rewardPercentiles) != 0 {
							fees.block, fees.err = oracle.backend.GetBlockByNumber(blockNum256)
							if fees.block != nil && fees.err == nil {
								fees.receipts, fees.err = oracle.backend.GetReceipts(fees.block.Hash())
								fees.header = fees.block.Header()
							}
						} else {
							fees.err = nil
							fees.header = oracle.backend.GetHeaderByNumber(blockNum256)
						}
						if fees.header != nil && fees.err == nil {
							oracle.processBlock(fees, rewardPercentiles)
							if fees.err == nil {
								oracle.historyCache.Add(cacheKey, fees.results)
							}
						}
						// send to results even if empty to guarantee that blocks items are sent in total
						results <- fees
					}
				}
			}
		}()
	}
	var (
		reward       = make([][]*big.Int, blocks)
		baseFee      = make([]*big.Int, blocks+1)
		gasUsedRatio = make([]float64, blocks)
		firstMissing = blocks
	)
	for ; blocks > 0; blocks-- {
		fees := <-results
		if fees.err != nil {
			return common.Big0, nil, nil, nil, fees.err
		}
		i := int(fees.blockNumber - oldestBlock)
		if fees.results.baseFee != nil {
			reward[i], baseFee[i], baseFee[i+1], gasUsedRatio[i] = fees.results.reward, fees.results.baseFee, fees.results.nextBaseFee, fees.results.gasUsedRatio
		} else {
			// getting no block and no error means we are requesting into the future (might happen because of a reorg)
			if i < firstMissing {
				firstMissing = i
			}
		}
	}
	if firstMissing == 0 {
		return common.Big0, nil, nil, nil, nil
	}
	if len(rewardPercentiles) != 0 {
		reward = reward[:firstMissing]
	} else {
		reward = nil
	}
	baseFee, gasUsedRatio = baseFee[:firstMissing+1], gasUsedRatio[:firstMissing]
	return new(big.Int).SetUint64(oldestBlock), reward, baseFee, gasUsedRatio, nil
}
