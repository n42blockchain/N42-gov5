// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A kept perf leg's chaindata holds frame blocks as hash lists; the frame
// bytes themselves were pruned (frame store keeps a handful of blocks). The
// txflood corpus the leg streamed (-presign file, TXFC0002: magic, header,
// fingerprint, then [len u32][ntx u32][frame bytes]...) holds every frame
// byte for byte, so a frame is found by hashing the corpus: the frame hash is
// keccak256(header || payload), the same one the block body lists.

const (
	corpusMagicLen  = 8
	corpusHdrLen    = 4 + 1 + 8 + 8 // peers, broadcast, total, frames (packed)
	corpusFPLen     = 32
	corpusFirstByte = corpusMagicLen + corpusHdrLen + corpusFPLen
)

type frameLoc struct {
	file uint16
	off  int64
	n    uint32
}

// corpusIndex maps the wanted frame hashes to their place in the corpus files.
type corpusIndex struct {
	files []*os.File
	locs  map[types.Hash]frameLoc
}

func (ci *corpusIndex) close() {
	for _, f := range ci.files {
		f.Close()
	}
}

// buildCorpusIndex scans every corpus-*.bin in dir (workers files at a time)
// and records the location of each frame whose hash is in want.
func buildCorpusIndex(dir string, want map[types.Hash]struct{}, workers int) (*corpusIndex, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "corpus-*.bin"))
	if err != nil || len(paths) == 0 {
		return nil, fmt.Errorf("no corpus-*.bin in %s", dir)
	}
	sort.Strings(paths)
	ci := &corpusIndex{locs: make(map[types.Hash]frameLoc, len(want))}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			ci.close()
			return nil, err
		}
		ci.files = append(ci.files, f)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, workers)
	errs := make(chan error, len(paths))
	var scanned int64
	t0 := time.Now()
	for i := range ci.files {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			local := map[types.Hash]frameLoc{}
			n, err := scanCorpusFile(ci.files[i], uint16(i), want, local)
			if err != nil {
				errs <- fmt.Errorf("%s: %w", paths[i], err)
			}
			mu.Lock()
			for h, l := range local {
				ci.locs[h] = l
			}
			scanned += n
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		ci.close()
		return nil, err
	}
	fmt.Printf("corpus index: %d files, %d frames hashed, %d of %d wanted frames found, %s\n",
		len(paths), scanned, len(ci.locs), len(want), time.Since(t0).Round(time.Second))
	return ci, nil
}

func scanCorpusFile(f *os.File, idx uint16, want map[types.Hash]struct{}, out map[types.Hash]frameLoc) (int64, error) {
	var magic [corpusMagicLen]byte
	if _, err := f.ReadAt(magic[:], 0); err != nil || string(magic[:]) != "TXFC0002" {
		return 0, fmt.Errorf("not a TXFC0002 corpus")
	}
	var hdr [corpusHdrLen]byte
	if _, err := f.ReadAt(hdr[:], corpusMagicLen); err != nil {
		return 0, err
	}
	total := binary.LittleEndian.Uint64(hdr[13:21])
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	off := int64(corpusFirstByte)
	var n int64
	buf := make([]byte, 0, frame.MaxFrameSize)
	var hd [8]byte
	for uint64(n) < total && off+8 <= st.Size() {
		if _, err := f.ReadAt(hd[:], off); err != nil {
			return n, err
		}
		l := binary.LittleEndian.Uint32(hd[0:4])
		if l > frame.MaxFrameSize || l < frame.HeaderSize {
			return n, fmt.Errorf("frame at %d has length %d", off, l)
		}
		buf = buf[:l]
		if _, err := f.ReadAt(buf, off+8); err != nil && err != io.EOF {
			return n, err
		}
		h, err := frame.ParseHeader(buf)
		if err != nil {
			return n, fmt.Errorf("frame at %d: %w", off, err)
		}
		hash := crypto.Keccak256Hash(buf[:frame.HeaderSize+int(h.PayloadLen)])
		if _, ok := want[hash]; ok {
			out[hash] = frameLoc{file: idx, off: off + 8, n: l}
		}
		off += 8 + int64(l)
		n++
	}
	return n, nil
}

// get reads the frame bytes of hash from the corpus.
func (ci *corpusIndex) get(h types.Hash) ([]byte, error) {
	l, ok := ci.locs[h]
	if !ok {
		return nil, fmt.Errorf("frame %x is in no corpus file", h[:8])
	}
	raw := make([]byte, l.n)
	if _, err := ci.files[l.file].ReadAt(raw, l.off); err != nil {
		return nil, err
	}
	return raw, nil
}

// stageFrames puts the frames of one block into the registered frame store, so
// the body reader finds them there, and returns a function that removes them.
func (ci *corpusIndex) stageFrames(ctx context.Context, hashes []types.Hash) (func() error, error) {
	fdb := rawdb.FrameStore()
	if fdb == nil {
		return nil, fmt.Errorf("no frame store registered: run with N42_FRAME_DB=1")
	}
	raws := make([][]byte, len(hashes))
	for i, h := range hashes {
		r, err := ci.get(h)
		if err != nil {
			return nil, err
		}
		raws[i] = r
	}
	if err := fdb.Update(ctx, func(tx kv.RwTx) error {
		for i, h := range hashes {
			if err := tx.Put(modules.Frames, h[:], raws[i]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return func() error {
		return fdb.Update(ctx, func(tx kv.RwTx) error {
			for _, h := range hashes {
				if err := tx.Delete(modules.Frames, h[:]); err != nil {
					return err
				}
			}
			return nil
		})
	}, nil
}
