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

// Snapshot protocol messages.
// These types implement fastssz.Marshaler/Unmarshaler for P2P encoding.

// GetSnapshotInfoRequest asks a peer for its available snapshot heights.
type GetSnapshotInfoRequest struct{}

// SnapshotInfoEntry describes one available snapshot on a peer.
type SnapshotInfoEntry struct {
	BlockNumber  uint64
	AccountCount uint64
	StorageCount uint64
	CodeCount    uint64
}

// SnapshotInfoResponse lists the snapshots a peer can serve.
type SnapshotInfoResponse struct {
	Snapshots []*SnapshotInfoEntry `ssz-max:"16"`
}

// GetSnapshotAccountRangeRequest requests account state at a snapshot height.
// Unlike GetAccountRangeRequest, this uses WalkAsOf to reconstruct state at
// the exact snapshot height rather than reading the current PlainState.
type GetSnapshotAccountRangeRequest struct {
	SnapshotBlock uint64 //              snapshot height
	Start         []byte `ssz-max:"20"` // inclusive start address
	End           []byte `ssz-max:"20"` // exclusive end address
	MaxBytes      uint64 //              soft response size limit
}

// GetSnapshotStorageRangeRequest requests storage at a snapshot height.
type GetSnapshotStorageRangeRequest struct {
	SnapshotBlock uint64 //              snapshot height
	Account       []byte `ssz-max:"20"` // account address
	Incarnation   uint16 //              account incarnation
	Start         []byte `ssz-max:"32"` // start storage key
	End           []byte `ssz-max:"32"` // end storage key
	MaxBytes      uint64
}

// CompressedBatchResponse is a generic response that carries bulk key-value
// data compressed with zstd. The payload is produced by snapshot.EncodeBatch
// and can be decoded by snapshot.DecodeBatch. Using a single compressed blob
// instead of per-entry SSZ encoding provides 2-4x bandwidth reduction for
// account and storage data.
//
// Wire format:
//   [4 bytes] EntryCount   — number of entries (for quick pre-allocation)
//   [1 byte]  Completed    — 1 if range is exhausted
//   [N bytes] NextStart    — pagination cursor (length-prefixed)
//   [M bytes] Data         — zstd-compressed batch (length-prefixed)
type CompressedBatchResponse struct {
	EntryCount uint32
	Completed  bool
	NextStart  []byte `ssz-max:"54"` // pagination cursor, max = storage key length
	Data       []byte               // zstd-compressed batch (EncodeBatch output)
}
