// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package changeset

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/n42blockchain/N42/lib/common/length"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// EnvPack is N42_CHANGESET_PACK (perf branches only, default off).
//
// AccountChangeSet is one duplicate row per changed account: 313k inserts on
// the writer for a block of line G. With the switch on, a block's changes, in
// address order, go into rows of PackEntries entries each in
// modules.AccountChangePacks:
//
//	BE8(block) || first address(20) -> { address(20) uvarint(len) old value }*
//
// The first address in the key lets a lookup find the one row that can hold
// an address. Rows are made where the block's rows are encoded, off the
// writer. Storage changes keep their table.
//
// The form is fixed when the store is made: CheckPackedForm refuses a store
// of the other form. Every reader of account changes goes through this
// package or refuses (RefusePacked).
const EnvPack = "N42_CHANGESET_PACK"

// PackEntries is the number of accounts per row (about 25 KB of transfers).
const PackEntries = 512

const packKeyLen = 8 + length.Addr

var packed = os.Getenv(EnvPack) == "1"

// Packed reports whether N42_CHANGESET_PACK is on.
func Packed() bool { return packed }

// SetPackedForTest switches N42_CHANGESET_PACK and returns the restore.
func SetPackedForTest(on bool) func() {
	prev := packed
	packed = on
	return func() { packed = prev }
}

// ErrPackedForm: account changes are stored in the other form, or the caller
// cannot read the packed one.
var ErrPackedForm = errors.New("account changeset form differs from " + EnvPack)

var errPackRow = errors.New("damaged account change pack")

// RefusePacked is for code that reads modules.AccountChangeSet itself.
func RefusePacked() error {
	if packed {
		return fmt.Errorf("%w: this path reads one row per account", ErrPackedForm)
	}
	return nil
}

// RefusePackedStore is for tools that read modules.AccountChangeSet of a store
// they did not make: it fails when the store holds packed account changes,
// whatever the switch says, so they never report a full store as empty.
func RefusePackedStore(tx kv.Tx) error {
	if m, ok := tx.(interface{ ExistsBucket(string) (bool, error) }); ok {
		if exists, err := m.ExistsBucket(modules.AccountChangePacks); err == nil && !exists {
			// Not in the store, or only not in this program's table list, and
			// then it cannot look inside.
			l, ok := tx.(interface{ ListBuckets() ([]string, error) })
			if !ok {
				return nil
			}
			names, err := l.ListBuckets()
			if err != nil {
				return err
			}
			if slices.Contains(names, modules.AccountChangePacks) {
				return fmt.Errorf("%w: %s is in the store but not in this program's table list", ErrPackedForm, modules.AccountChangePacks)
			}
			return nil
		}
	}
	has, err := tableHasRows(tx, modules.AccountChangePacks)
	if err != nil {
		return err
	}
	if has {
		return fmt.Errorf("%w: %s has rows and this path reads one row per account", ErrPackedForm, modules.AccountChangePacks)
	}
	return nil
}

// rowsOrRefuse runs a walk over single rows. One that finds nothing fails if
// the account changes are packed, instead of passing for an empty store.
func rowsOrRefuse(tx kv.Tx, bucket string, walk func(saw *bool) error) error {
	saw := bucket != modules.AccountChangeSet
	if err := walk(&saw); err != nil || saw {
		return err
	}
	return RefusePackedStore(tx)
}

func tableHasRows(tx kv.Tx, table string) (bool, error) {
	if m, ok := tx.(interface{ ExistsBucket(string) (bool, error) }); ok {
		if exists, err := m.ExistsBucket(table); err == nil && !exists {
			return false, nil
		}
	}
	c, err := tx.Cursor(table)
	if err != nil {
		return false, err
	}
	defer c.Close()
	k, _, err := c.First()
	return k != nil, err
}

// CheckPackedForm refuses a store whose account changes have the other form.
func CheckPackedForm(tx kv.Tx) error {
	table := modules.AccountChangePacks
	if packed {
		table = modules.AccountChangeSet
	}
	has, err := tableHasRows(tx, table)
	if err != nil {
		return err
	}
	if has {
		return fmt.Errorf("%w: %s has rows", ErrPackedForm, table)
	}
	return nil
}

// AppendPacks appends block's packs to dst. changes must be in address order.
func AppendPacks(block uint64, changes []Change, emit func(k, v []byte) error) error {
	for len(changes) > 0 {
		n := min(PackEntries, len(changes))
		size := 0
		for _, c := range changes[:n] {
			if len(c.Key) != length.Addr {
				return fmt.Errorf("account change key of %d bytes", len(c.Key))
			}
			size += length.Addr + 2 + len(c.Value)
		}
		k := make([]byte, packKeyLen)
		binary.BigEndian.PutUint64(k, block)
		copy(k[8:], changes[0].Key)
		v := make([]byte, 0, size)
		for _, c := range changes[:n] {
			v = append(v, c.Key...)
			v = binary.AppendUvarint(v, uint64(len(c.Value)))
			v = append(v, c.Value...)
		}
		if err := emit(k, v); err != nil {
			return err
		}
		changes = changes[n:]
	}
	return nil
}

// AppendEntry appends one account change to b in the form of a pack's entry.
func AppendEntry(b, addr, value []byte) []byte {
	b = append(b, addr...)
	b = binary.AppendUvarint(b, uint64(len(value)))
	return append(b, value...)
}

// Packer makes the rows AppendPacks makes, from entries given in address order.
type Packer struct {
	Block uint64
	Emit  func(k, v []byte) error

	k, v []byte
	n    int
}

// Entry adds the encoded entry e (AppendEntry).
func (p *Packer) Entry(e []byte) error {
	if p.n == 0 {
		p.k = binary.BigEndian.AppendUint64(make([]byte, 0, packKeyLen), p.Block)
		p.k = append(p.k, e[:length.Addr]...)
		p.v = make([]byte, 0, PackEntries*48) // a transfer's entry has up to ~35 bytes
	}
	p.v = append(p.v, e...)
	if p.n++; p.n == PackEntries {
		return p.Flush()
	}
	return nil
}

// Flush gives out the last row.
func (p *Packer) Flush() error {
	if p.n == 0 {
		return nil
	}
	p.n = 0
	return p.Emit(p.k, p.v)
}

// SplitEntry gives the parts of the first entry of v and what follows it.
func SplitEntry(v []byte) (addr, value, rest []byte, err error) { return packEntry(v) }

func packEntry(v []byte) (addr, val, rest []byte, err error) {
	if len(v) < length.Addr+1 {
		return nil, nil, nil, errPackRow
	}
	n, w := binary.Uvarint(v[length.Addr:])
	at := length.Addr + w
	if w <= 0 || n > uint64(len(v)-at) {
		return nil, nil, nil, errPackRow
	}
	end := at + int(n)
	return v[:length.Addr:length.Addr], v[at:end:end], v[end:], nil
}

// FindAccountPacked returns addr's value before block, ok=false when the
// block did not change addr. The value is valid while tx is.
func FindAccountPacked(tx kv.Tx, block uint64, addr []byte) (val []byte, ok bool, err error) {
	if len(addr) != length.Addr {
		return nil, false, fmt.Errorf("account change key of %d bytes", len(addr))
	}
	c, err := tx.Cursor(modules.AccountChangePacks)
	if err != nil {
		return nil, false, err
	}
	defer c.Close()
	want := append(modules.EncodeBlockNumber(block), addr...)
	k, v, err := c.Seek(want)
	if err != nil {
		return nil, false, err
	}
	if !bytes.Equal(k, want) { // the row before is the one that can hold addr
		if k == nil {
			k, v, err = c.Last()
		} else {
			k, v, err = c.Prev()
		}
		if err != nil {
			return nil, false, err
		}
	}
	if len(k) != packKeyLen || !bytes.Equal(k[:8], want[:8]) {
		return nil, false, nil
	}
	for len(v) > 0 {
		var a, old []byte
		if a, old, v, err = packEntry(v); err != nil {
			return nil, false, fmt.Errorf("block %d: %w", block, err)
		}
		switch bytes.Compare(a, addr) {
		case 0:
			return old, true, nil
		case 1:
			return nil, false, nil
		}
	}
	return nil, false, nil
}

// HasPacked reports whether block has account changes.
func HasPacked(tx kv.Tx, block uint64) (bool, error) {
	c, err := tx.Cursor(modules.AccountChangePacks)
	if err != nil {
		return false, err
	}
	defer c.Close()
	bn := modules.EncodeBlockNumber(block)
	k, _, err := c.Seek(bn)
	return err == nil && bytes.HasPrefix(k, bn), err
}

// walkPacked calls walker for every change from start (a block number, or
// more of a key) on; walker returns false to stop.
func walkPacked(tx kv.Tx, start []byte, walker func(block uint64, addr, val []byte) (bool, error)) error {
	if len(start) > 8 {
		return fmt.Errorf("%w: walk from inside a block", ErrPackedForm)
	}
	c, err := tx.Cursor(modules.AccountChangePacks)
	if err != nil {
		return err
	}
	defer c.Close()
	for k, v, err := c.Seek(start); ; k, v, err = c.Next() {
		if err != nil {
			return err
		}
		if k == nil {
			return nil
		}
		if len(k) != packKeyLen {
			return errPackRow
		}
		block := binary.BigEndian.Uint64(k)
		for len(v) > 0 {
			var a, old []byte
			if a, old, v, err = packEntry(v); err != nil {
				return fmt.Errorf("block %d: %w", block, err)
			}
			if more, err := walker(block, a, old); err != nil || !more {
				return err
			}
		}
	}
}

// DeletePacked removes the packs of blocks [from, to].
func DeletePacked(tx kv.RwTx, from, to uint64) error {
	c, err := tx.RwCursor(modules.AccountChangePacks)
	if err != nil {
		return err
	}
	defer c.Close()
	start := modules.EncodeBlockNumber(from)
	for {
		k, _, err := c.Seek(start)
		if err != nil {
			return err
		}
		if len(k) < 8 || binary.BigEndian.Uint64(k) > to {
			return nil
		}
		if err := c.DeleteCurrent(); err != nil {
			return err
		}
	}
}

// walkPackedRange is WalkAccountRange over packs. lo may lie inside a pack,
// so the walk begins with the last pack that starts at or below it.
func walkPackedRange(tx kv.Tx, bn, lo []byte, in func(addr []byte) bool, walker func(k, v []byte) error) error {
	c, err := tx.Cursor(modules.AccountChangePacks)
	if err != nil {
		return err
	}
	defer c.Close()
	want := append(append(make([]byte, 0, packKeyLen), bn...), lo...)
	k, v, err := c.Seek(want)
	if err != nil {
		return err
	}
	if !bytes.Equal(k, want) {
		pk, pv, err := []byte(nil), []byte(nil), error(nil)
		if k == nil {
			pk, pv, err = c.Last()
		} else {
			pk, pv, err = c.Prev()
		}
		if err != nil {
			return err
		}
		if bytes.HasPrefix(pk, bn) {
			k, v = pk, pv
		} else if k != nil { // no pack of this block before lo: go back to the first one
			if k, v, err = c.Seek(want); err != nil {
				return err
			}
		}
	}
	for ; bytes.HasPrefix(k, bn); k, v, err = c.Next() {
		if err != nil {
			return err
		}
		if len(k) != packKeyLen {
			return errPackRow
		}
		for len(v) > 0 {
			var a, old []byte
			if a, old, v, err = packEntry(v); err != nil {
				return err
			}
			if bytes.Compare(a, lo) < 0 {
				continue
			}
			if !in(a) {
				return nil
			}
			if err := walker(a, old); err != nil {
				return err
			}
		}
	}
	return err
}
