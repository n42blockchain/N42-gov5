// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// hash_only_computer.go — cheap HashedState-only state commitment.
//
// HashOnlyComputer implements state.RootComputer but only updates the
// HashedAccounts and HashedStorage tables, skipping the CalcTrieRoot
// pass. It is used for non-verify blocks during replay so that hashed
// tables stay in sync with PlainState without paying the trie-build cost
// every block. A full state-root verification via CalcStateRoot is only
// performed at VerifyInterval boundaries.

package ethel

import (
	"bytes"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// HashOnlyComputer implements state.RootComputer but only updates
// HashedAccounts/HashedStorage without computing CalcTrieRoot.
// Used for non-verify blocks to keep hashed tables in sync cheaply.
type HashOnlyComputer struct {
	tx kv.RwTx
}

func NewHashOnlyComputer(tx kv.RwTx) *HashOnlyComputer {
	return &HashOnlyComputer{tx: tx}
}

var hoEmptyCodeHash = crypto.Keccak256Hash(nil)

func (h *HashOnlyComputer) ComputeRoot(
	accounts map[types.Address]*account.StateAccount,
	storage map[types.Address]map[types.Hash]*uint256.Int,
) (types.Hash, error) {
	// Phase 1: Update HashedAccounts.
	for addr, acct := range accounts {
		addrHash := crypto.Keccak256(addr[:])

		if acct == nil {
			if err := h.tx.Delete(modules.HashedAccounts, addrHash); err != nil {
				return types.Hash{}, err
			}
			// Delete storage for this account.
			if err := h.deleteAccountStorage(addrHash); err != nil {
				return types.Hash{}, err
			}
			continue
		}

		// CalcTrieRoot uses IsEmptyCodeHash() to decide whether to include CodeHash
		// in the trie. Zero hash != emptyCodeHash, so we must normalize it.
		if acct.CodeHash == (types.Hash{}) {
			acct.CodeHash = hoEmptyCodeHash
		}
		if err := h.tx.Put(modules.HashedAccounts, addrHash, acct.MarshalV2()); err != nil {
			return types.Hash{}, err
		}
	}

	// Phase 2: Update HashedStorage.
	for addr, slots := range storage {
		addrHash := crypto.Keccak256(addr[:])
		for slot, val := range slots {
			slotHash := crypto.Keccak256(slot[:])
			var compositeKey [64]byte
			copy(compositeKey[:32], addrHash)
			copy(compositeKey[32:], slotHash)

			if val == nil || val.IsZero() {
				if err := h.tx.Delete(modules.HashedStorage, compositeKey[:]); err != nil {
					return types.Hash{}, err
				}
			} else {
				b := val.Bytes32()
				start := 0
				for start < 31 && b[start] == 0 {
					start++
				}
				if err := h.tx.Put(modules.HashedStorage, compositeKey[:], b[start:]); err != nil {
					return types.Hash{}, err
				}
			}
		}
	}

	// Return empty hash — no trie computation.
	return types.Hash{}, nil
}

func (h *HashOnlyComputer) deleteAccountStorage(addrHash []byte) error {
	c, err := h.tx.Cursor(modules.HashedStorage)
	if err != nil {
		return err
	}
	defer c.Close()

	// Collect keys first, then delete — cursor Delete + Next skips entries.
	var toDelete [][]byte
	prefix := make([]byte, 40)
	copy(prefix[:32], addrHash)

	for k, _, err := c.Seek(prefix); ; k, _, err = c.Next() {
		if err != nil {
			return err
		}
		if len(k) < 40 {
			break
		}
		if !bytes.Equal(k[:32], addrHash) {
			break
		}
		toDelete = append(toDelete, append([]byte{}, k...))
	}
	for _, k := range toDelete {
		if err := h.tx.Delete(modules.HashedStorage, k); err != nil {
			return err
		}
	}
	return nil
}
