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
// Validator deposit record accessors for the modules.Deposit bucket.
// PutDeposit serializes a (BLS public key, uint256 amount) tuple into
// a PublicKeyLength+32 blob keyed by address. GetDeposit restores
// both fields with a bls.PublicKeyFromBytes validation step, used by
// the staking contract integration and validator set rebuilds.

package rawdb

import (
	"errors"
	"fmt"
	"sync"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// ErrNoDeposit marks an address without a usable deposit record: none is
// stored, or the stored one has the form of an older version (see GetDeposit).
// An error of GetDeposit that does not wrap it is a failed read or a damaged
// record of this node and says nothing about the address.
var ErrNoDeposit = errors.New("no usable deposit record")

// maxNamedDeposits bounds the addresses olderDeposits remembers. An address
// beyond it is not named.
const maxNamedDeposits = 1024

// olderDeposits holds the addresses already named in a warning since the start.
var olderDeposits = addressSet{max: maxNamedDeposits}

type addressSet struct {
	mu   sync.Mutex
	max  int
	seen map[types.Address]struct{}
}

// first reports whether addr is new to the set and still fits in it.
func (s *addressSet) first(addr types.Address) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.seen[addr]; ok || len(s.seen) >= s.max {
		return false
	}
	if s.seen == nil {
		s.seen = make(map[types.Address]struct{})
	}
	s.seen[addr] = struct{}{}
	return true
}

// warnOlderDeposit is a variable for the tests.
var warnOlderDeposit = func(addr types.Address, length int) {
	log.Warn("deposit record in the form before 2026-01-30: counted as no deposit", "address", addr.Hex(), "length", length)
}

// PutDeposit stores a deposit record (public key + amount) for an address.
func PutDeposit(db kv.Putter, addr types.Address, pub types.PublicKey, amount uint256.Int) error {
	const amountLen = 32
	data := make([]byte, types.PublicKeyLength+amountLen)
	copy(data[:types.PublicKeyLength], pub.Bytes())
	amountBytes := amount.Bytes32()
	copy(data[types.PublicKeyLength:], amountBytes[:])
	if err := db.Put(modules.Deposit, addr[:], data); err != nil {
		return fmt.Errorf("failed to store address deposit: %w", err)
	}
	return nil
}

// GetDeposit retrieves the public key and amount for a deposit address. An
// address without a usable record gives ErrNoDeposit.
//
// Versions before cea824c67 stored the amount without its leading zeros, so an
// intact record of theirs is shorter than expectedLen (57 bytes for 50 N). It
// counts as no deposit, with one warning per address; only a record that no version wrote is damaged.
func GetDeposit(db kv.Getter, addr types.Address) (types.PublicKey, *uint256.Int, error) {
	const amountLen = 32
	const expectedLen = types.PublicKeyLength + amountLen
	valBytes, err := db.GetOne(modules.Deposit, addr[:])
	if err != nil {
		return types.PublicKey{}, nil, err
	}
	if len(valBytes) == 0 {
		return types.PublicKey{}, nil, ErrNoDeposit
	}
	if len(valBytes) < types.PublicKeyLength {
		return types.PublicKey{}, nil, fmt.Errorf("damaged deposit record: expected %d bytes, got %d", expectedLen, len(valBytes))
	}
	if _, err = bls.PublicKeyFromBytes(valBytes[:types.PublicKeyLength]); err != nil {
		return types.PublicKey{}, nil, fmt.Errorf("damaged deposit record: invalid BLS public key: %w", err)
	}
	if len(valBytes) < expectedLen {
		if olderDeposits.first(addr) {
			warnOlderDeposit(addr, len(valBytes))
		}
		return types.PublicKey{}, nil, fmt.Errorf("%w: record of an older version: expected %d bytes, got %d", ErrNoDeposit, expectedLen, len(valBytes))
	}
	var pubkey types.PublicKey
	if err = pubkey.SetBytes(valBytes[:types.PublicKeyLength]); err != nil {
		return types.PublicKey{}, nil, fmt.Errorf("failed to set public key bytes: %w", err)
	}
	amount := new(uint256.Int).SetBytes(valBytes[types.PublicKeyLength:expectedLen])
	return pubkey, amount, nil
}

// DeleteDeposit removes Deposit data associated with an address.
func DeleteDeposit(db kv.Deleter, addr types.Address) error {
	return db.Delete(modules.Deposit, addr[:])
}

// IsDeposit checks whether the given address has a deposit record.
func IsDeposit(db kv.Getter, addr types.Address) bool {
	has, _ := db.Has(modules.Deposit, addr[:])
	return has
}

// DepositNum returns the total number of deposit records.
func DepositNum(tx kv.Tx) (uint64, error) {
	cur, err := tx.Cursor(modules.Deposit)
	if err != nil {
		return 0, err
	}
	defer cur.Close()
	return cur.Count()
}
