// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package rawdb

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// ReadFramesFromLogDir reads the encoded frames named by hashes from the
// frame log in dir, through the index in the frame store transaction tx. It
// writes nothing and needs no open frame log, so it serves a stopped node's
// datadir. A frame that the index or the files do not hold is an error. The
// bytes are returned as stored; the caller checks them against the hash.
func ReadFramesFromLogDir(tx kv.Getter, dir string, hashes []types.Hash) ([][]byte, error) {
	files := make(map[uint32]*os.File)
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	out := make([][]byte, len(hashes))
	for i, h := range hashes {
		v, err := tx.GetOne(modules.FrameLogIndex, h[:])
		if err != nil {
			return nil, err
		}
		if len(v) != frameLogLocSize {
			return nil, fmt.Errorf("frame %s is not in the frame log's index", h.Hex())
		}
		seg, off, n := binary.LittleEndian.Uint32(v), int64(binary.LittleEndian.Uint64(v[4:])), binary.LittleEndian.Uint32(v[12:])
		if n == 0 || n > frameLogMaxFrame {
			return nil, fmt.Errorf("frame %s: the index names %d bytes", h.Hex(), n)
		}
		f := files[seg]
		if f == nil {
			if f, err = os.Open(filepath.Join(dir, frameLogSegmentName(seg))); err != nil {
				return nil, fmt.Errorf("frame %s: %w", h.Hex(), err)
			}
			files[seg] = f
		}
		out[i] = make([]byte, n)
		if _, err := f.ReadAt(out[i], off); err != nil {
			return nil, fmt.Errorf("frame %s in segment %d: %w", h.Hex(), seg, err)
		}
	}
	return out, nil
}
