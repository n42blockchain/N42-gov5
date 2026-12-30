// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// eth_getProof from the node's own state trie, for the head and the blocks just
// below it. Older blocks need the DATC archive (datc.go).

package publicrpc

import (
	"context"
	"errors"
	"fmt"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// proofWindow is how many blocks below the head are taken back for a proof.
const proofWindow = 128

// proofSources asks each source in turn until one covers the height.
type proofSources []api.ProofSource

func (s proofSources) ProveAt(ctx context.Context, tx kv.Tx, address types.Address, storageKeys []string, n uint64) (*api.AccountResult, error) {
	err := api.ErrProofNotCovered
	for _, src := range s {
		var res *api.AccountResult
		if res, err = src.ProveAt(ctx, tx, address, storageKeys, n); !errors.Is(err, api.ErrProofNotCovered) {
			return res, err
		}
	}
	return nil, err
}

type trieSource struct{}

func (trieSource) ProveAt(ctx context.Context, tx kv.Tx, address types.Address, storageKeys []string, n uint64) (*api.AccountResult, error) {
	head := headBlockNumber(tx)
	if n > head {
		return nil, fmt.Errorf("block %d is above the head %d", n, head)
	}
	if head-n > proofWindow {
		return nil, fmt.Errorf("eth_getProof at %d: proofs go back %d blocks from the head %d", n, proofWindow, head)
	}
	header := rawdb.ReadHeaderByNumber(tx, n)
	if header == nil {
		return nil, fmt.Errorf("eth_getProof at %d: no header to verify the proof against", n)
	}
	slots := make([]types.Hash, len(storageKeys))
	for i, k := range storageKeys {
		slots[i] = types.HexToHash(k)
	}
	p, err := commitment.ProveMPT(ctx, tx, n, head, header.StateRoot(), address, slots)
	if err != nil {
		return nil, fmt.Errorf("eth_getProof at %d: %w", n, err)
	}
	balance, err := uint256.FromDecimal(p.Balance)
	if err != nil {
		return nil, err
	}
	res := &api.AccountResult{
		Address:      address,
		AccountProof: hexNodes(p.AccountProof),
		Balance:      (*hexutil.Big)(balance.ToBig()),
		CodeHash:     p.CodeHash,
		Nonce:        hexutil.Uint64(p.Nonce),
		StorageHash:  p.StorageHash,
		StorageProof: make([]api.StorageResult, len(p.StorageProof)),
	}
	for i, sp := range p.StorageProof {
		value, err := uint256.FromDecimal(sp.Value)
		if err != nil {
			return nil, err
		}
		res.StorageProof[i] = api.StorageResult{Key: storageKeys[i], Value: (*hexutil.Big)(value.ToBig()), Proof: hexNodes(sp.Proof)}
	}
	return res, nil
}
