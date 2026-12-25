// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/qmdb"
)

// codes.bin holds the code of every code hash that a live account leaf names,
// once and no other, strictly ascending by code hash. A record is the length
// (u32 little-endian) and the code; the file has no header, count or trailer.

// maxCodeSize is the longest code a record holds. It is a bound of the format,
// not the chain's limit for contracts.
const maxCodeSize = 16 << 20

// codeSet is a set of code hashes.
type codeSet map[types.Hash]struct{}

// codeBook collects codes under their hash.
type codeBook map[types.Hash][]byte

// add keeps code, whose hash the caller has checked, unless it is there.
func (b codeBook) add(hash types.Hash, code []byte) {
	if _, ok := b[hash]; !ok {
		b[hash] = bytes.Clone(code)
	}
}

// write writes the codes in the layout of codes.bin.
func (b codeBook) write(w io.Writer) error {
	hashes := make([]types.Hash, 0, len(b))
	for h := range b {
		hashes = append(hashes, h)
	}
	slices.SortFunc(hashes, func(x, y types.Hash) int { return bytes.Compare(x[:], y[:]) })
	for _, h := range hashes {
		code := b[h]
		if len(code) == 0 || len(code) > maxCodeSize {
			return fmt.Errorf("%s: code %x has %d bytes, a record holds 1 to %d", FileCodes, h, len(code), maxCodeSize)
		}
		var size [4]byte
		binary.LittleEndian.PutUint32(size[:], uint32(len(code)))
		if _, err := w.Write(size[:]); err != nil {
			return err
		}
		if _, err := w.Write(code); err != nil {
			return err
		}
	}
	return nil
}

// readCodes returns the code hashes of codes.bin.
func readCodes(data []byte) (codeSet, error) {
	set := codeSet{}
	var last types.Hash
	for at := 0; at < len(data); {
		fail := func(format string, args ...any) (codeSet, error) {
			return nil, fmt.Errorf("%s: record %d at byte %d: %s", FileCodes, len(set), at, fmt.Sprintf(format, args...))
		}
		rest := data[at:]
		if len(rest) < 4 {
			return fail("%d bytes left, a length has 4", len(rest))
		}
		size := uint64(binary.LittleEndian.Uint32(rest))
		rest = rest[4:]
		switch {
		case size == 0:
			return fail("an empty code")
		case size > maxCodeSize:
			return fail("length %d is above %d", size, maxCodeSize)
		case size > uint64(len(rest)):
			return fail("length %d, %d bytes left", size, len(rest))
		}
		hash := crypto.Keccak256Hash(rest[:size])
		if len(set) > 0 {
			switch c := bytes.Compare(hash[:], last[:]); {
			case c == 0:
				return fail("code %x stands twice", hash)
			case c < 0:
				return fail("code %x is below %x before it", hash, last)
			}
		}
		set[hash], last = struct{}{}, hash
		at += 4 + int(size)
	}
	return set, nil
}

// treeCodes returns the code hashes the live account leaves of tree name. A
// storage value has 32 bytes and an account value with a code hash more, with
// the hash at its end (commitment.EncodeAccountValue).
func treeCodes(tree *qmdb.Tree) (codeSet, error) {
	const hasCode = 8
	set := codeSet{}
	err := tree.WalkLive(func(_ uint64, _ qmdb.Hash, value []byte) error {
		if len(value) > types.HashLength && value[0]&hasCode != 0 {
			set[types.BytesToHash(value[len(value)-types.HashLength:])] = struct{}{}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the code hashes of the tree: %w", err)
	}
	return set, nil
}

// checkCodes checks codes.bin against the code hashes of tree.
func checkCodes(data []byte, tree *qmdb.Tree) error {
	have, err := readCodes(data)
	if err != nil {
		return err
	}
	want, err := treeCodes(tree)
	if err != nil {
		return err
	}
	var errs []error
	for h := range want {
		if _, ok := have[h]; !ok {
			errs = append(errs, fmt.Errorf("%s: code %x of an account is missing", FileCodes, h))
			break
		}
	}
	for h := range have {
		if _, ok := want[h]; !ok {
			errs = append(errs, fmt.Errorf("%s: no account has the code %x", FileCodes, h))
			break
		}
	}
	return errors.Join(errs...)
}
