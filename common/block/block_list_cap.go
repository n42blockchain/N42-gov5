// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package block

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/n42blockchain/N42/lib/rlp"
)

// maxListEntries bounds each list of a decoded block body; 0 is no bound.
var maxListEntries atomic.Uint64

// SetMaxBodyEntries bounds the transactions, the verifiers and the rewards a
// block body may list. Process-wide, called once at start, with a number no
// valid block of the chain reaches. The bound can't come from the block's
// header: that is unchecked when the body is decoded.
func SetMaxBodyEntries(n uint64) { maxListEntries.Store(n) }

// cappedList and cappedTxData are lists of a block body. Decoding one stops at the
// first entry above the bound; the errors are those of a plain list.
type (
	cappedList[T any] []T
	cappedTxData      [][]byte
)

// DecodeRLP implements rlp.Decoder.
func (l *cappedList[T]) DecodeRLP(s *rlp.Stream) error { return decodeCapped(s, (*[]T)(l)) }

// DecodeRLP implements rlp.Decoder.
func (l *cappedTxData) DecodeRLP(s *rlp.Stream) error { return decodeCapped(s, (*[][]byte)(l)) }

func decodeCapped[T any](s *rlp.Stream, list *[]T) error {
	limit := maxListEntries.Load()
	err := s.DecodeListMax(list, limit)
	if errors.Is(err, rlp.ErrListLimit) {
		return fmt.Errorf("block body lists more than %d entries: %w", limit, err)
	}
	return err // unwrapped: the caller adds the place to it
}
