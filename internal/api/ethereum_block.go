// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Blocks of the Ethereum part in Ethereum's own form: the RLP of the whole
// block and the body fields (withdrawals, uncles) that are stored beside it.

package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/rlp"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
)

// ethereumBody is what an Ethereum block has beside its header and transactions.
type ethereumBody struct {
	uncles      []*block.Header
	withdrawals []*Withdrawal // nil before Shanghai
}

// encodeUncles returns the RLP list of uncle headers.
func encodeUncles(uncles []block.IHeader) ([]byte, error) {
	list := make([]*ethRPCHeader, len(uncles))
	for i, u := range uncles {
		h, ok := u.(*block.Header)
		if !ok || h == nil {
			return nil, fmt.Errorf("uncle %d: unexpected header type", i)
		}
		list[i] = ethereumHeader(h, nil)
	}
	return rlp.EncodeToBytes(list)
}

// ethereumBody reads the uncles and withdrawals of blk. It is an error when the
// header commits to some and they are not stored.
func (n *API) ethereumBody(ctx context.Context, blk block.IBlock) (*ethereumBody, error) {
	header := blockHeader(blk)
	if header == nil {
		return nil, errors.New("block without header")
	}
	var (
		body   ethereumBody
		number = uint256ToUint64OrZero(blk.Number64())
	)
	uncleHash := ethereumHeader(header, n.GetChainConfig()).UncleHash
	if uncleHash == hash.EmptyUncleHash && header.WithdrawalsHash == nil {
		return &body, nil
	}
	if header.WithdrawalsHash != nil {
		if *header.WithdrawalsHash == withdrawalsRoot(nil) {
			body.withdrawals = []*Withdrawal{}
		} else if stored := n.engineOverlay.payloadBodyByHash(rpcBlockHash(blk, n.GetChainConfig())); stored != nil {
			body.withdrawals = stored.Withdrawals
		}
	}
	err := n.db.View(ctx, func(tx kv.Tx) error {
		if uncleHash != hash.EmptyUncleHash {
			raw, err := rawdb.ReadEngineUnclesRLP(tx, blk.Hash(), number)
			if err != nil {
				return err
			}
			if raw == nil {
				return fmt.Errorf("uncles of block %d are not stored", number)
			}
			var list []rlp.RawValue
			if err := rlp.DecodeBytes(raw, &list); err != nil {
				return err
			}
			for _, r := range list {
				u, err := ethel.DecodeUncleHeader(r)
				if err != nil {
					return err
				}
				body.uncles = append(body.uncles, u)
			}
		}
		if header.WithdrawalsHash != nil && body.withdrawals == nil {
			raw, err := rawdb.ReadEngineWithdrawalsRLP(tx, blk.Hash(), number)
			if err != nil {
				return err
			}
			if raw == nil {
				return fmt.Errorf("withdrawals of block %d are not stored", number)
			}
			return rlp.DecodeBytes(raw, &body.withdrawals)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &body, nil
}

// encodeEthereumBlock returns the RLP of the block as Ethereum peers send it.
func (n *API) encodeEthereumBlock(blk block.IBlock, body *ethereumBody) ([]byte, error) {
	header := blockHeader(blk)
	txs := make([]rlp.RawValue, len(blk.Transactions()))
	for i, tx := range blk.Transactions() {
		raw, err := transaction.EncodeEthereumTransaction(tx)
		if err != nil {
			return nil, err
		}
		if tx.Type() != transaction.LegacyTxType {
			if raw, err = rlp.EncodeToBytes(raw); err != nil {
				return nil, err
			}
		}
		txs[i] = raw
	}
	uncles := make([]*ethRPCHeader, len(body.uncles))
	for i, u := range body.uncles {
		uncles[i] = ethereumHeader(u, nil)
	}
	fields := []interface{}{ethereumHeader(header, n.GetChainConfig()), txs, uncles}
	if body.withdrawals != nil {
		fields = append(fields, body.withdrawals)
	}
	return rlp.EncodeToBytes(fields)
}

// addEthereumBody puts the size, withdrawals and uncles of an Ethereum block
// into its RPC form. Parts that are not stored are null, never shown as empty.
func (n *API) addEthereumBody(ctx context.Context, fields map[string]interface{}, blk block.IBlock) {
	body, err := n.ethereumBody(ctx, blk)
	if err != nil {
		for _, f := range []string{"size", "uncles", "withdrawals"} {
			if _, ok := fields[f]; ok {
				fields[f] = nil
			}
		}
		return
	}
	if raw, err := n.encodeEthereumBlock(blk, body); err == nil {
		fields["size"] = hexutil.Uint64(len(raw))
	}
	if body.withdrawals != nil {
		fields["withdrawals"] = body.withdrawals
	}
	hashes := make([]types.Hash, len(body.uncles))
	for i, u := range body.uncles {
		hashes[i] = ethCompatibleHeaderHash(u, nil)
	}
	fields["uncles"] = hashes
}

// uncles returns the uncles of blk; other chains than Ethereum have none.
func (n *API) uncles(ctx context.Context, blk block.IBlock) ([]*block.Header, error) {
	if !isEthereumChain(n.GetChainConfig()) {
		return nil, nil
	}
	body, err := n.ethereumBody(ctx, blk)
	if err != nil {
		return nil, err
	}
	return body.uncles, nil
}

// uncleByIndex returns the RPC form of one uncle, nil when there is none.
func (n *API) uncleByIndex(ctx context.Context, blk block.IBlock, index hexutil.Uint) (map[string]interface{}, error) {
	if blk == nil {
		return nil, nil
	}
	uncles, err := n.uncles(ctx, blk)
	if err != nil || uint64(index) >= uint64(len(uncles)) {
		return nil, err
	}
	fields := RPCMarshalHeader(uncles[index], n.GetChainConfig())
	raw, err := rlp.EncodeToBytes([]interface{}{ethereumHeader(uncles[index], nil), []rlp.RawValue{}, []rlp.RawValue{}})
	if err != nil {
		return nil, err
	}
	fields["size"] = hexutil.Uint64(len(raw))
	fields["uncles"] = []types.Hash{}
	return fields, nil
}

// RawAPI serves the debug_getRaw* methods in Ethereum's encoding.
type RawAPI struct{ api *API }

// NewRawAPI returns the debug_getRaw* methods of an Ethereum chain.
func NewRawAPI(api *API) *RawAPI { return &RawAPI{api} }

func (r *RawAPI) block(sel jsonrpc.BlockNumberOrHash) (block.IBlock, error) {
	chain := NewBlockChainAPI(r.api)
	var (
		blk block.IBlock
		err error
	)
	if h, ok := sel.Hash(); ok {
		blk, err = chain.getBlockByHash(h)
	} else if nr, ok := sel.Number(); ok {
		blk, err = chain.getBlockByNumber(nr)
	}
	if err != nil {
		return nil, err
	}
	if blk == nil {
		return nil, errors.New("block not found")
	}
	return blk, nil
}

// GetRawHeader returns the RLP of a header.
func (r *RawAPI) GetRawHeader(ctx context.Context, sel jsonrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	blk, err := r.block(sel)
	if err != nil {
		return nil, err
	}
	return rlp.EncodeToBytes(ethereumHeader(blockHeader(blk), r.api.GetChainConfig()))
}

// GetRawBlock returns the RLP of a block.
func (r *RawAPI) GetRawBlock(ctx context.Context, sel jsonrpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	blk, err := r.block(sel)
	if err != nil {
		return nil, err
	}
	body, err := r.api.ethereumBody(ctx, blk)
	if err != nil {
		return nil, err
	}
	return r.api.encodeEthereumBlock(blk, body)
}

// GetRawReceipts returns the consensus encoding of each receipt of a block.
func (r *RawAPI) GetRawReceipts(ctx context.Context, sel jsonrpc.BlockNumberOrHash) ([]hexutil.Bytes, error) {
	blk, err := r.block(sel)
	if err != nil {
		return nil, err
	}
	receipts, err := r.api.BlockChain().GetReceipts(blk.Hash())
	if err != nil {
		return nil, err
	}
	if len(receipts) != len(blk.Transactions()) {
		return nil, fmt.Errorf("receipts of block %d are not stored", uint256ToUint64OrZero(blk.Number64()))
	}
	out := make([]hexutil.Bytes, len(receipts))
	for i := range receipts {
		receipts[i].Type = blk.Transactions()[i].Type()
		out[i] = ethel.EncodeEthReceipt(receipts[i])
	}
	return out, nil
}

// GetRawTransaction returns the encoding of a transaction of the chain or the pool.
func (r *RawAPI) GetRawTransaction(ctx context.Context, h types.Hash) (hexutil.Bytes, error) {
	tx, _, _, _, err := r.api.readCanonicalTransaction(ctx, h)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		if pool := r.api.TxsPool(); pool != nil {
			tx = pool.GetTx(h)
		}
	}
	if tx == nil {
		return nil, nil
	}
	return transaction.EncodeEthereumTransaction(tx)
}
