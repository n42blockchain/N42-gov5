// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package commitment

import (
	"context"
	"errors"
	"fmt"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/trie"
	"github.com/n42blockchain/N42/modules"
)

// ErrProofRoot: the trie the proof was read from does not have the block's root.
var ErrProofRoot = errors.New("state trie does not have the block's state root")

// ProveMPT returns the Merkle proof of an account and its slots in the state
// after block n, whose state root is root. The hashed state and the trie nodes
// in tx are those of block head; the blocks above n are taken back from their
// changesets. Nothing is written. A trie that does not come to root gives
// ErrProofRoot, never a proof.
func ProveMPT(ctx context.Context, tx kv.Tx, n, head uint64, root types.Hash, addr types.Address, slots []types.Hash) (*account.AccProofResult, error) {
	if err := trieNodesPresent(tx); err != nil {
		return nil, err
	}
	ov := NewStateOverlay()
	rl := trie.NewRetainList(0)
	put := func(accounts map[types.Address]*account.StateAccount, storage map[types.Address]map[types.Hash]*uint256.Int) {
		for a, acc := range accounts {
			key := crypto.Keccak256Hash(a[:])
			// The marker makes the loader read the leaves around the key: the
			// stored nodes do not know a leaf that is new to them.
			rl.AddKeyWithMarker(key[:], true)
			if acc == nil {
				ov.Delete(modules.HashedAccounts, key[:])
				continue
			}
			if acc.CodeHash == (types.Hash{}) {
				acc.CodeHash = emptyCodeHash
			}
			ov.Put(modules.HashedAccounts, key[:], acc.MarshalV2())
		}
		for a, values := range storage {
			accKey := crypto.Keccak256Hash(a[:])
			for slot, value := range values {
				slotKey := crypto.Keccak256Hash(slot[:])
				key := append(append(make([]byte, 0, 64), accKey[:]...), slotKey[:]...)
				rl.AddKeyWithMarker(key, true)
				if value == nil || value.IsZero() {
					ov.Delete(modules.HashedStorage, key)
				} else {
					ov.Put(modules.HashedStorage, key, value.Bytes())
				}
			}
		}
	}
	for b := head; b > n; b-- {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		accounts, storage, err := readBlockChangeset(tx, b)
		if err != nil {
			return nil, fmt.Errorf("changes of block %d: %w", b, err)
		}
		put(accounts, storage)
	}

	view := WrapStateOverlay(tx, ov)
	var acc account.StateAccount
	accKey := crypto.Keccak256Hash(addr[:])
	enc, err := view.GetOne(modules.HashedAccounts, accKey[:])
	if err != nil {
		return nil, err
	}
	if len(enc) > 0 {
		if err := acc.DecodeForStorageV2(enc); err != nil {
			return nil, fmt.Errorf("decode account: %w", err)
		}
		acc.Initialised = true
	}
	pr, err := trie.NewProofRetainer(addr, &acc, slots, rl)
	if err != nil {
		return nil, err
	}
	loader := trie.NewFlatDBTrieLoader("eth_getProof", rl, nil, nil, false)
	loader.SetProofRetainer(pr)
	got, err := loader.CalcTrieRoot(view, ctx.Done())
	if err != nil {
		return nil, err
	}
	if got != root {
		return nil, fmt.Errorf("%w: have %x, want %x", ErrProofRoot, got, root)
	}
	return pr.ProofResult()
}

// trieNodesPresent refuses a state without stored trie nodes, whose root would
// be built from every leaf. A small state may have no nodes to store.
func trieNodesPresent(tx kv.Tx) error {
	const small = 4096
	nodes, err := tx.Cursor(modules.TrieOfAccounts)
	if err != nil {
		return err
	}
	defer nodes.Close()
	if k, _, err := nodes.First(); err != nil || k != nil {
		return err
	}
	leaves, err := tx.Cursor(modules.HashedAccounts)
	if err != nil {
		return err
	}
	defer leaves.Close()
	k, _, err := leaves.First()
	for i := 0; k != nil && err == nil; i++ {
		if i == small {
			return errors.New("this node keeps no state trie nodes")
		}
		k, _, err = leaves.Next()
	}
	return err
}
