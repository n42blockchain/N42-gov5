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

package sync_pb

// SSZ-compatible binary encoding for snap sync protocol messages.
// Uses a simple length-prefixed binary format that satisfies the
// fastssz.Marshaler and fastssz.Unmarshaler interfaces.

import (
	"encoding/binary"
	"errors"
)

var (
	errShortBuf    = errors.New("snap_ssz: buffer too short")
	errOverflow    = errors.New("snap_ssz: length overflow")
	errTooMany     = errors.New("snap_ssz: array count exceeds limit")
)

// maxArrayCount is the maximum number of entries allowed in a deserialized
// array to prevent OOM from malicious messages.
const maxArrayCount = 16384

// maxBytesLen is the maximum length of a single bytes field to prevent
// unbounded memory allocation on deserialization.
const maxBytesLen = 2 * 1024 * 1024 // 2 MB

// --- binary encoding helpers ---

func putUint64(dst []byte, v uint64) []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, v)
	return append(dst, b...)
}

func putBool(dst []byte, v bool) []byte {
	if v {
		return append(dst, 1)
	}
	return append(dst, 0)
}

func putBytes(dst, data []byte) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, uint32(len(data)))
	dst = append(dst, b...)
	return append(dst, data...)
}

func readUint64(buf []byte, offset int) (uint64, int, error) {
	if offset+8 > len(buf) {
		return 0, offset, errShortBuf
	}
	return binary.LittleEndian.Uint64(buf[offset : offset+8]), offset + 8, nil
}

func readBool(buf []byte, offset int) (bool, int, error) {
	if offset+1 > len(buf) {
		return false, offset, errShortBuf
	}
	return buf[offset] != 0, offset + 1, nil
}

func readBytes(buf []byte, offset int) ([]byte, int, error) {
	if offset+4 > len(buf) {
		return nil, offset, errShortBuf
	}
	n := binary.LittleEndian.Uint32(buf[offset : offset+4])
	offset += 4
	if n > maxBytesLen {
		return nil, offset, errOverflow
	}
	end := offset + int(n)
	if end > len(buf) || end < offset { // overflow check
		return nil, offset, errShortBuf
	}
	data := make([]byte, n)
	copy(data, buf[offset:end])
	return data, end, nil
}

func readUint32(buf []byte, offset int) (uint32, int, error) {
	if offset+4 > len(buf) {
		return 0, offset, errShortBuf
	}
	return binary.LittleEndian.Uint32(buf[offset : offset+4]), offset + 4, nil
}

func putUint32(dst []byte, v uint32) []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, v)
	return append(dst, b...)
}

func sizeBytes(data []byte) int { return 4 + len(data) }

// =============================================================================
// GetAccountRangeRequest
// =============================================================================

// =============================================================================
// AccountEntry
// =============================================================================

// =============================================================================
// AccountRangeResponse
// =============================================================================

// =============================================================================
// GetStorageRangeRequest
// =============================================================================

// =============================================================================
// StorageEntry
// =============================================================================

// =============================================================================
// StorageRangeResponse
// =============================================================================

// =============================================================================
// GetCodeRequest
// =============================================================================

// =============================================================================
// CodeEntry
// =============================================================================

// =============================================================================
// CodeResponse
// =============================================================================
