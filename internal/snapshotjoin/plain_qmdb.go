// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// PlainQMDBReport is the result of VerifyPlainQMDB: how the plain Account
// and Storage tables compare with the live leaves of a QMDB tree.
type PlainQMDBReport struct {
	Accounts uint64 // plain account rows checked
	Slots    uint64 // plain storage rows checked
	Matched  uint64 // plain rows whose live QMDB leaf holds the same bytes

	Missing uint64 // plain rows with no live QMDB leaf
	Differ  uint64 // plain rows whose live QMDB leaf holds other bytes
	// Extra is the number of live QMDB keys no plain row covers (EIP-161
	// empty accounts QMDB retains excepted). The coverage rule counts them;
	// it cannot name them.
	Extra int64

	Live          uint64 // live QMDB keys
	RetainedEmpty uint64 // live QMDB empty-account leaves
	EmptyRows     uint64 // plain empty-account rows that matched

	// Samples names the first mismatching rows (at most the requested number).
	Samples []string
}

// OK reports whether plain state and the tree hold the same state.
func (r *PlainQMDBReport) OK() bool {
	return r.Missing == 0 && r.Differ == 0 && r.Extra == 0
}

// Err returns nil when OK, else an error summarising the mismatches.
func (r *PlainQMDBReport) Err() error {
	if r.OK() {
		return nil
	}
	msg := fmt.Sprintf("plain state and QMDB differ: %d plain rows without a QMDB leaf, %d with other bytes, %d QMDB keys without a plain row (accounts %d, slots %d, live %d, retained empty %d)",
		r.Missing, r.Differ, r.Extra, r.Accounts, r.Slots, r.Live, r.RetainedEmpty)
	if len(r.Samples) > 0 {
		msg += "; first: " + strings.Join(r.Samples, "; ")
	}
	return errors.New(msg)
}

// VerifyPlainQMDB checks that the plain state of tx and tree hold the same
// state, by the exporter's rules (ExportAccounts): every plain account and
// storage row must be a live leaf of tree with the same bytes, authenticated
// by tree.GetChecked, and every live leaf must be covered by a row
// (VerifyExportCoverage; EIP-161 empty accounts QMDB retains are allowed).
// Unlike the exporter it does not stop at the first mismatch: it counts
// them all and names the first maxSamples. tree's entries must be readable
// through tx (flushed to qmdb.EntryTable). The error is for read failures
// only; mismatches are in the report (PlainQMDBReport.Err).
func VerifyPlainQMDB(tx kv.Tx, tree *qmdb.Tree, maxSamples int) (*PlainQMDBReport, error) {
	r := &PlainQMDBReport{}
	sample := func(format string, args ...any) {
		if len(r.Samples) < maxSamples {
			r.Samples = append(r.Samples, fmt.Sprintf(format, args...))
		}
	}
	check := func(key qmdb.Hash, value []byte, what string) (bool, error) {
		committed, ok, err := tree.GetChecked(key)
		if err != nil {
			return false, fmt.Errorf("%s: %w", what, err)
		}
		switch {
		case !ok:
			r.Missing++
			sample("%s in plain only", what)
			return false, nil
		case !bytes.Equal(committed, value):
			r.Differ++
			sample("%s plain %x, QMDB %x", what, value, committed)
			return false, nil
		}
		r.Matched++
		return true, nil
	}

	err := tx.ForEach(modules.Account, nil, func(k, v []byte) error {
		if len(k) != types.AddressLength {
			return fmt.Errorf("malformed Account key length %d", len(k))
		}
		var a account.StateAccount
		if err := a.DecodeForStorage(v); err != nil {
			return fmt.Errorf("decode account %x: %w", k, err)
		}
		r.Accounts++
		value := commitment.EncodeAccountValue(&a)
		ok, err := check(qmdb.Hash(commitment.AccountKeyHash(types.BytesToAddress(k))), value, fmt.Sprintf("account %x", k))
		if ok && bytes.Equal(value, emptyAccountLeaf) {
			r.EmptyRows++
		}
		return err
	})
	if err != nil {
		return r, fmt.Errorf("walk Account: %w", err)
	}
	err = tx.ForEach(modules.Storage, nil, func(k, v []byte) error {
		addr, slot, ok := modules.SplitPlainStorageKey(k)
		if !ok || len(v) > types.HashLength {
			return fmt.Errorf("malformed Storage row key=%d value=%d", len(k), len(v))
		}
		r.Slots++
		var value [types.HashLength]byte
		copy(value[len(value)-len(v):], v)
		_, err := check(qmdb.Hash(commitment.StorageKeyHash(addr, slot)), value[:], fmt.Sprintf("storage %x/%x", addr, slot))
		return err
	})
	if err != nil {
		return r, fmt.Errorf("walk Storage: %w", err)
	}

	// Coverage, as VerifyExportCoverage counts it: the live keys less the
	// empty accounts QMDB retains, plus the empty-account rows that matched.
	if err = qmdb.RefusePackedEntries(); err != nil {
		return r, err
	}
	err = tx.ForEach(qmdb.EntryTable, nil, func(k, v []byte) error {
		if len(k) != 8 {
			return fmt.Errorf("malformed QMDB entry key length %d", len(k))
		}
		active, ok := tree.SlotActive(binary.BigEndian.Uint64(k))
		if ok && active && len(v) == 33 && v[32] == 0 {
			r.RetainedEmpty++
		}
		return nil
	})
	if err != nil {
		return r, fmt.Errorf("check QMDB coverage: %w", err)
	}
	r.Live = uint64(tree.LiveCount())
	want := int64(r.Live) - int64(r.RetainedEmpty) + int64(r.EmptyRows)
	// A row with other bytes still names a live key: it covers it.
	covered := r.Matched + r.Differ
	r.Extra = want - int64(covered)
	if r.Extra != 0 {
		sample("%d QMDB live keys, %d covered by plain rows (%d retained empty accounts)", r.Live, covered, r.RetainedEmpty)
	}
	return r, nil
}

// VerifyPlainQMDBAt is VerifyPlainQMDB on the QMDB tree persisted in tx,
// loaded and authenticated the way ExportBundle loads it (LoadFrom, then
// VerifyPersistedValues). The tree is rebuilt in memory.
func VerifyPlainQMDBAt(tx kv.Tx, maxSamples int) (*PlainQMDBReport, error) {
	computer := commitment.NewQMDBRootComputer()
	computer.SetCold(tx)
	defer computer.SetCold(nil)
	if err := computer.LoadFrom(tx); err != nil {
		return nil, fmt.Errorf("load QMDB forest: %w", err)
	}
	tree := computer.Tree()
	if err := tree.VerifyPersistedValues(tx); err != nil {
		return nil, fmt.Errorf("authenticate QMDB live entries: %w", err)
	}
	return VerifyPlainQMDB(tx, tree, maxSamples)
}
