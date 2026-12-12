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

package rawdb

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// Frame-referenced bodies (docs/QS_MULTI_MILLION_DESIGN.md P1b).
//
// The BlockBody row keeps its 12-byte BodyForStorage form with no
// transactions (TxAmount 2: the two system slots), so every reader of that
// table keeps working. The ordered frame-hash list sits beside it under the
// body key plus one tag byte ('F'), like the withdrawals sidecar, and the
// frames themselves are in the Frames table keyed by FrameHash.

const frameBodyTag = 0x46

func frameBodyKey(number uint64, hash types.Hash) []byte {
	key := make([]byte, modules.NumberLength+types.HashLength+1)
	copy(key, modules.BlockBodyKey(number, hash))
	key[len(key)-1] = frameBodyTag
	return key
}

// The frame store (N42_FRAME_DB, docs/QS_MULTI_MILLION_DESIGN.md P11).
//
// A 163k-transfer block names ~17 MB of frames, keyed by hash: random
// inserts into a table that only grows, more than half of every block's
// chaindata payload and of its commit. With a frame store registered,
// frames are written there, in their own durable transaction that commits
// before the block's chaindata transaction (the ordered writer starts it at
// the hand-off, so it overlaps the previous block's write), and the
// chaindata Frames table keeps only what was stored before. Readers look in
// the frame store first, then in the Frames table.

type frameStoreHolder struct {
	db  kv.RwDB
	log *frameLog // nil unless a frame log is open (frame_log.go)
}

var frameStore atomic.Pointer[frameStoreHolder]

// FrameStoreTables is the frame store's table configuration.
func FrameStoreTables(kv.TableCfg) kv.TableCfg {
	return kv.TableCfg{modules.Frames: {}}
}

// SetFrameStore registers db (nil unregisters) as the frame store and
// returns the restore.
func SetFrameStore(db kv.RwDB) func() {
	var h *frameStoreHolder
	if db != nil {
		h = &frameStoreHolder{db: db}
	}
	prev := frameStore.Swap(h)
	return func() { frameStore.Store(prev) }
}

// OpenFrameLog opens the frame log in dir over the registered frame store,
// whose table configuration must include FrameLogIndexTables, and returns
// its close. From then on frame data is appended to the log and the store
// keeps the index; frames stored before stay readable from the store.
// keepSegments > 0 (BENCH ONLY) deletes all but the newest segments.
func OpenFrameLog(dir string, keepSegments int) (func(), error) {
	h := frameStore.Load()
	if h == nil {
		return nil, fmt.Errorf("frame log: no frame store registered")
	}
	l, err := openFrameLog(dir, h.db, keepSegments)
	if err != nil {
		return nil, err
	}
	frameStore.Store(&frameStoreHolder{db: h.db, log: l})
	return func() {
		if cur := frameStore.Load(); cur != nil && cur.log == l {
			frameStore.Store(&frameStoreHolder{db: cur.db})
		}
		l.close()
	}, nil
}

// CloseFrameLog closes the open frame log, if any; the frame store stays
// registered.
func CloseFrameLog() {
	if cur := frameStore.Load(); cur != nil && cur.log != nil {
		frameStore.Store(&frameStoreHolder{db: cur.db})
		cur.log.close()
	}
}

// FrameStore returns the registered frame store, or nil.
func FrameStore() kv.RwDB {
	if h := frameStore.Load(); h != nil {
		return h.db
	}
	return nil
}

// framePruneBatches is N42_FRAME_DB_PRUNE_BATCHES (BENCH ONLY, 0 = off): the
// frame store keeps the frames of the last N WriteFramesToStore calls (about
// one block each) and deletes older ones in the same transaction. A node
// run with it cannot serve or re-read older blocks' transactions. It exists
// so a bench fleet's frame stores stay small enough to spread over a second
// disk (E1N26 run 50: seven stores on one NVMe wrote 2.4 GB/s, the bound).
var framePruneBatches = func() int {
	n, _ := strconv.Atoi(strings.TrimSpace(os.Getenv("N42_FRAME_DB_PRUNE_BATCHES")))
	if n < 0 {
		n = 0
	}
	return n
}()

// FramePruneBatches reports the bench-only frame store retention (0 = off).
func FramePruneBatches() int { return framePruneBatches }

// SetFramePruneBatchesForTest sets the retention, clears the window and
// returns the restore.
func SetFramePruneBatchesForTest(n int) func() {
	framePruneMu.Lock()
	prev := framePruneBatches
	framePruneBatches, framePruneWindow = n, nil
	framePruneMu.Unlock()
	return func() {
		framePruneMu.Lock()
		framePruneBatches, framePruneWindow = prev, nil
		framePruneMu.Unlock()
	}
}

var (
	framePruneMu     sync.Mutex
	framePruneWindow [][]types.Hash // written batches, oldest first
)

// WriteFramesToStore stores the frames with data in the frame store in one
// transaction, durable when it returns (nil: no frame store).
func WriteFramesToStore(ctx context.Context, hashes []types.Hash, raws [][]byte) error {
	return WriteFramesToStoreTimed(ctx, hashes, raws, nil)
}

// WriteFramesToStoreTimed is WriteFramesToStore filling times (when set)
// with a frame log write's split; without a frame log it stays zero.
func WriteFramesToStoreTimed(ctx context.Context, hashes []types.Hash, raws [][]byte, times *FrameWriteTimes) error {
	fdb := FrameStore()
	if fdb == nil {
		return nil
	}
	if h := frameStore.Load(); h != nil && h.log != nil {
		return h.log.write(ctx, hashes, raws, times)
	}
	var expired [][]types.Hash
	var written []types.Hash
	if framePruneBatches > 0 {
		// One writer at a time: the window and the store move together.
		framePruneMu.Lock()
		defer framePruneMu.Unlock()
		if over := len(framePruneWindow) + 1 - framePruneBatches; over > 0 {
			expired = framePruneWindow[:over]
		}
		written = make([]types.Hash, 0, len(hashes))
	}
	err := fdb.Update(ctx, func(tx kv.RwTx) error {
		for i, h := range hashes {
			if i >= len(raws) || len(raws[i]) == 0 {
				continue
			}
			if err := tx.Put(modules.Frames, h[:], raws[i]); err != nil {
				return err
			}
			if written != nil {
				written = append(written, h)
			}
		}
		for _, batch := range expired {
			for _, h := range batch {
				if err := tx.Delete(modules.Frames, h[:]); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil && framePruneBatches > 0 {
		framePruneWindow = append(framePruneWindow[len(expired):], written)
	}
	return err
}

// readFrameStore returns copies of the frames of hashes the frame store
// holds (nil entries for the others).
func readFrameStore(fdb kv.RwDB, hashes []types.Hash) ([][]byte, error) {
	out := make([][]byte, len(hashes))
	if h := frameStore.Load(); h != nil && h.log != nil && h.db == fdb {
		var err error
		if out, err = h.log.read(hashes); err != nil {
			return nil, err
		}
	}
	err := fdb.View(context.Background(), func(tx kv.Tx) error {
		for i, h := range hashes {
			if out[i] != nil {
				continue
			}
			v, err := tx.GetOne(modules.Frames, h[:])
			if err != nil {
				return err
			}
			if len(v) > 0 {
				out[i] = append([]byte(nil), v...)
			}
		}
		return nil
	})
	return out, err
}

// WriteFrame stores one encoded frame under its hash in the Frames table.
func WriteFrame(db kv.Putter, h types.Hash, raw []byte) error {
	return db.Put(modules.Frames, h[:], raw)
}

// ReadFrame returns the encoded frame stored under h -- from the frame
// store, else the Frames table -- or nil.
func ReadFrame(db kv.Getter, h types.Hash) ([]byte, error) {
	if fdb := FrameStore(); fdb != nil {
		raws, err := readFrameStore(fdb, []types.Hash{h})
		if err != nil {
			return nil, err
		}
		if raws[0] != nil {
			return raws[0], nil
		}
	}
	return db.GetOne(modules.Frames, h[:])
}

// HasFrame reports whether the frame store or the Frames table holds h.
func HasFrame(db kv.Getter, h types.Hash) (bool, error) {
	if fdb := FrameStore(); fdb != nil {
		raws, err := readFrameStore(fdb, []types.Hash{h})
		if err != nil {
			return false, err
		}
		if raws[0] != nil {
			return true, nil
		}
	}
	return db.Has(modules.Frames, h[:])
}

// ReadFrameBodyHashes returns the frame-hash list of a frame-referenced
// body, or nil for any other body.
func ReadFrameBodyHashes(db kv.Getter, hash types.Hash, number uint64) ([]types.Hash, error) {
	v, err := db.GetOne(modules.BlockBody, frameBodyKey(number, hash))
	if err != nil || len(v) == 0 {
		return nil, err
	}
	if len(v)%types.HashLength != 0 {
		return nil, fmt.Errorf("frame body: hash list is %d bytes", len(v))
	}
	out := make([]types.Hash, len(v)/types.HashLength)
	for i := range out {
		copy(out[i][:], v[i*types.HashLength:])
	}
	return out, nil
}

// ReadFrameTxs decodes the transactions of the named frames, in order,
// from the Frames table.
func ReadFrameTxs(db kv.Getter, hashes []types.Hash) ([]*transaction.Transaction, error) {
	raws := make([][]byte, len(hashes))
	if fdb := FrameStore(); fdb != nil {
		var err error
		if raws, err = readFrameStore(fdb, hashes); err != nil {
			return nil, err
		}
	}
	for i, h := range hashes {
		if raws[i] != nil {
			continue
		}
		raw, err := db.GetOne(modules.Frames, h[:])
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			return nil, fmt.Errorf("frame %s missing from the Frames table", h.Hex())
		}
		// The value aliases the read transaction's memory; decoded
		// transactions must outlive it.
		raws[i] = append([]byte(nil), raw...)
	}
	txs, _, err := frame.DecodeFrames(raws, 0)
	return txs, err
}

// writeFrameBody persists a frame-referenced body: the 12-byte body row with
// no transactions, the hash list, every frame not yet in the Frames table,
// and the verifiers and rewards as for any body.
func writeFrameBody(db kv.RwTx, hash types.Hash, number uint64, body *block.Body) error {
	return writeFrameBodyOpts(db, hash, number, body, false)
}

// WriteBlockFramesStored is WriteBlock for a frame-referenced block whose
// frames with data the caller already stored in the frame store
// (WriteFramesToStore): it writes the header, the body row and the hash
// list, and checks that each frame without data is stored somewhere.
func WriteBlockFramesStored(db kv.RwTx, b *block.Block) error {
	body, ok := b.Body().(*block.Body)
	if !ok || !body.IsFrameBody() || FrameStore() == nil {
		return WriteBlock(db, b)
	}
	blockNumber, err := requireBlockNumber(b, "block number unavailable")
	if err != nil {
		return err
	}
	if err := writeFrameBodyOpts(db, b.Hash(), blockNumber.Uint64(), body, true); err != nil {
		return err
	}
	header, ok := b.Header().(*block.Header)
	if !ok {
		return fmt.Errorf("illegal: assert header")
	}
	WriteHeader(db, header)
	return nil
}

// writeFrameBodyOpts writes a frame body; with a frame store its frames go
// there (in their own transaction, before this one commits) unless stored
// says the caller did that already.
func writeFrameBodyOpts(db kv.RwTx, hash types.Hash, number uint64, body *block.Body, stored bool) error {
	baseTxId, err := db.IncrementSequence(modules.BlockTx, 2)
	if err != nil {
		return err
	}
	if err := WriteBodyForStorage(db, hash, number, &block.BodyForStorage{BaseTxId: baseTxId, TxAmount: 2}); err != nil {
		return fmt.Errorf("failed to write body: %w", err)
	}
	list := make([]byte, 0, len(body.FrameHashes)*types.HashLength)
	for _, h := range body.FrameHashes {
		list = append(list, h[:]...)
	}
	if err := db.Put(modules.BlockBody, frameBodyKey(number, hash), list); err != nil {
		return fmt.Errorf("failed to write frame body: %w", err)
	}
	if skipFrameData.Load() {
		// PERF S1: the hash list is the whole body; no frame is stored.
		return writeFrameBodyTail(db, hash, number, body)
	}
	toStore := FrameStore() != nil
	if toStore && !stored {
		if err := WriteFramesToStore(context.Background(), body.FrameHashes, body.FrameData); err != nil {
			return fmt.Errorf("failed to write frames to the frame store: %w", err)
		}
	}
	for i, h := range body.FrameHashes {
		var raw []byte
		if i < len(body.FrameData) {
			raw = body.FrameData[i]
		}
		if len(raw) > 0 && toStore {
			continue
		}
		if len(raw) == 0 {
			ok, err := HasFrame(db, h)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("frame body: frame %d (%s) has no data", i, h.Hex())
			}
			continue
		}
		if err := WriteFrame(db, h, raw); err != nil {
			return fmt.Errorf("failed to write frame: %w", err)
		}
	}
	return writeFrameBodyTail(db, hash, number, body)
}

// writeFrameBodyTail writes a frame body's verifiers and rewards.
func writeFrameBodyTail(db kv.RwTx, hash types.Hash, number uint64, body *block.Body) error {
	if len(body.Verifiers) > 0 {
		if err := WriteVerifies(db, hash, number, body.Verifiers); err != nil {
			return err
		}
	}
	if len(body.Rewards) > 0 {
		if err := WriteRewards(db, hash, number, body.Rewards); err != nil {
			return err
		}
	}
	return nil
}

// skipFrameData is the PERF S1 switch: a frame body is written as its hash
// list only (no frame is stored or checked).
var skipFrameData atomic.Bool

// SetSkipFrameData turns the S1 frame-body write skip on or off.
func SetSkipFrameData(on bool) { skipFrameData.Store(on) }
