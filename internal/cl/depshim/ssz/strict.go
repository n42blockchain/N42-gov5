// Copyright 2021 The Erigon Authors
// This file is part of Erigon.
//
// Erigon is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Erigon is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Erigon. If not, see <http://www.gnu.org/licenses/>.

//go:build n42el

package ssz

import (
	"errors"
	"fmt"
	libssz "github.com/n42blockchain/N42/lib/types/ssz"
)

var (
	ErrTooBigList    = libssz.ErrTooBigList
	ErrTrailingBytes = errors.New("ssz(DecodeSSZ): trailing bytes")
)

// StrictUnmarshaler supports recursive strict decoding, which rejects
// non-canonical offsets, non-canonical boolean encodings, and trailing bytes.
type StrictUnmarshaler interface {
	DecodeSSZStrict(buf []byte, version int) error
}

func decodeObjectStrict(obj Unmarshaler, buf []byte, version int) error {
	if obj, ok := obj.(StrictUnmarshaler); ok {
		return obj.DecodeSSZStrict(buf, version)
	}
	return obj.DecodeSSZ(buf, version)
}

func DecodeDynamicListStrict[T Unmarshaler](bytes []byte, start, end uint32, _max uint64, version int) ([]T, error) {
	return DecodeDynamicListWithDecoder[T](bytes, start, end, _max, version, true, nil)
}

// DecodeDynamicListWithDecoder uses decode for each freshly cloned element, while
// retaining the ordinary or strict list offset and length checks. A nil callback
// uses the element's ordinary or strict decoder.
func DecodeDynamicListWithDecoder[T Unmarshaler](bytes []byte, start, end uint32, _max uint64, version int, strict bool, decode func(T, []byte, int) error) ([]T, error) {
	if start > end || len(bytes) < int(end) {
		return nil, ErrBadOffset
	}
	buf := bytes[start:end]
	var elementsNum, currentOffset uint32
	// In a canonical variable-element list, the first offset is the byte length
	// of the offset table; dividing it by four yields the element count.
	if strict && len(buf) != 0 {
		if len(buf) < 4 {
			return nil, ErrLowBufferSize
		}
		currentOffset = DecodeOffset(buf)
		if currentOffset == 0 || currentOffset%4 != 0 || currentOffset > uint32(len(buf)) {
			return nil, ErrBadOffset
		}
		elementsNum = currentOffset / 4
	} else if len(buf) >= 4 {
		currentOffset = DecodeOffset(buf)
		elementsNum = currentOffset / 4
	}
	inPos := 4
	if uint64(elementsNum) > _max {
		return nil, errors.Join(ErrTooBigList, fmt.Errorf("DecodeDynamicList: expected %d elements, got %d", _max, elementsNum))
	}
	objs := make([]T, elementsNum)
	// Equal consecutive offsets are valid because variable-size elements may
	// have empty encodings.
	for i := range objs {
		endOffset := uint32(len(buf))
		if i != len(objs)-1 {
			if len(buf[inPos:]) < 4 {
				return nil, ErrLowBufferSize
			}
			endOffset = DecodeOffset(buf[inPos:])
		}
		inPos += 4
		if endOffset < currentOffset || len(buf) < int(endOffset) {
			return nil, ErrBadOffset
		}
		objs[i] = objs[i].Clone().(T)
		var err error
		switch {
		case decode != nil:
			err = decode(objs[i], buf[currentOffset:endOffset], version)
		case strict:
			err = decodeObjectStrict(objs[i], buf[currentOffset:endOffset], version)
		default:
			err = objs[i].DecodeSSZ(buf[currentOffset:endOffset], version)
		}
		if err != nil {
			return nil, err
		}
		currentOffset = endOffset
	}
	return objs, nil
}

func DecodeStaticListStrict[T Unmarshaler](bytes []byte, start, end, bytesPerElement uint32, _max uint64, version int) ([]T, error) {
	return decodeStaticList[T](bytes, start, end, bytesPerElement, _max, version, true)
}

func decodeStaticList[T Unmarshaler](bytes []byte, start, end, bytesPerElement uint32, _max uint64, version int, strict bool) ([]T, error) {
	if start > end || len(bytes) < int(end) {
		return nil, ErrBadOffset
	}
	buf := bytes[start:end]
	elementsNum := uint64(len(buf)) / uint64(bytesPerElement)
	// Check for errors
	if uint32(len(buf))%bytesPerElement != 0 {
		return nil, ErrBufferNotRounded
	}
	if elementsNum > _max {
		return nil, errors.Join(ErrTooBigList, fmt.Errorf("DecodeStaticList: expected %d elements, got %d", _max, elementsNum))
	}
	objs := make([]T, elementsNum)
	for i := range objs {
		objs[i] = objs[i].Clone().(T)
		elemStart := i * int(bytesPerElement)
		elemEnd := elemStart + int(bytesPerElement)
		var err error
		if strict {
			err = decodeObjectStrict(objs[i], buf[elemStart:elemEnd], version)
		} else {
			err = objs[i].DecodeSSZ(buf[elemStart:elemEnd], version)
		}
		if err != nil {
			return nil, err
		}
	}
	return objs, nil
}
