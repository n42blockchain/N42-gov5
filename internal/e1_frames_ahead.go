package internal

import (
	"context"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// e1FramesAheadOn is N42_E1_LIGHT_FRAMES_AHEAD=1 (default off). A light
// node's import wrote each block's frames (~20 MB at 173k transfers) to
// the frame store in its own durable transaction inside the block's write:
// ~70-90 ms a block, longer than the block interval at 2x blocks, so the
// lag queue ran 15-30 blocks (1-2 s) behind and frames in those blocks
// held the frame store budget (QS run 45). With the flag, one writer
// goroutine stores the frames of every queued block ahead of its import,
// several blocks per transaction, and the import only waits for its own
// block's frames before writing the block (WriteBlockFramesStored). A
// block is still written only after its frames are durable.
var e1FramesAheadOn = os.Getenv("N42_E1_LIGHT_FRAMES_AHEAD") == "1"

// SetE1FramesAheadForTest overrides N42_E1_LIGHT_FRAMES_AHEAD.
func SetE1FramesAheadForTest(on bool) func() {
	prev := e1FramesAheadOn
	e1FramesAheadOn = on
	return func() { e1FramesAheadOn = prev }
}

// e1FramesAheadMaxBlocks bounds the blocks one ahead transaction stores.
const e1FramesAheadMaxBlocks = 8

// e1AheadWrite is one block's frames on the ahead writer.
type e1AheadWrite struct {
	n      uint64
	hashes []types.Hash
	raws   [][]byte
	done   chan struct{}
	err    error
	// The batch that wrote it (valid once done closed): its blocks, its
	// start and end (unix ms) and the frame log write's split.
	batchBlocks      int
	startTMs, endTMs int64
	times            rawdb.FrameWriteTimes
}

type e1FramesAhead struct {
	mu      sync.Mutex
	entries map[types.Hash]*e1AheadWrite
	work    []*e1AheadWrite
	kick    chan struct{}
	once    sync.Once

	batches, blocks atomic.Uint64
	lastLog         atomic.Int64
}

// queue hands every queued block above committedNum whose frames are in
// memory to the writer, once each, and forgets entries at or below it. It
// returns the list's entries.
func (a *e1FramesAhead) queue(bc *BlockChain, list []*lagQueued, committedNum uint64) map[types.Hash]*e1AheadWrite {
	if rawdb.FrameStore() == nil {
		return nil
	}
	a.once.Do(func() {
		a.entries = make(map[types.Hash]*e1AheadWrite)
		a.kick = make(chan struct{}, 1)
		ctx := bc.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		go a.loop(ctx)
	})
	added := false
	out := make(map[types.Hash]*e1AheadWrite, len(list))
	a.mu.Lock()
	for h, e := range a.entries {
		if e.n <= committedNum {
			delete(a.entries, h)
		}
	}
	for _, q := range list {
		b := q.blk
		n := b.Number64().Uint64()
		if n <= committedNum {
			continue
		}
		if e, ok := a.entries[b.Hash()]; ok {
			out[b.Hash()] = e
			continue
		}
		body, ok := b.Body().(*block.Body)
		if !ok || len(body.FrameData) != len(body.FrameHashes) || !body.IsFrameBody() && !perfU1Bodies {
			continue
		}
		e := &e1AheadWrite{n: n, hashes: body.FrameHashes, raws: body.FrameData, done: make(chan struct{})}
		if perfU1Bodies {
			// The block itself (header, frame list), under its own hash.
			raw, err := b.Marshal()
			if err != nil {
				log.Error("e1 light: block not encoded for the frame store", "n", n, "err", err)
				continue
			}
			e.hashes = append(slices.Clone(e.hashes), b.Hash())
			e.raws = append(slices.Clone(e.raws), raw)
		}
		a.entries[b.Hash()] = e
		out[b.Hash()] = e
		a.work = append(a.work, e)
		added = true
	}
	a.mu.Unlock()
	if added {
		select {
		case a.kick <- struct{}{}:
		default:
		}
	}
	return out
}

// queued returns the blocks waiting for the writer.
func (a *e1FramesAhead) queued() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.work)
}

// take returns hash's ahead write and forgets it, or nil.
func (a *e1FramesAhead) take(hash types.Hash) *e1AheadWrite {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.entries[hash]
	if e != nil {
		delete(a.entries, hash)
	}
	return e
}

func (a *e1FramesAhead) loop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			a.failAll(ctx.Err())
			return
		case <-a.kick:
		}
		for {
			a.mu.Lock()
			k := len(a.work)
			if k > e1FramesAheadMaxBlocks {
				k = e1FramesAheadMaxBlocks
			}
			batch := append([]*e1AheadWrite(nil), a.work[:k]...)
			a.work = a.work[k:]
			a.mu.Unlock()
			if len(batch) == 0 {
				break
			}
			a.write(ctx, batch)
		}
	}
}

func (a *e1FramesAhead) write(ctx context.Context, batch []*e1AheadWrite) {
	t0 := time.Now()
	var hashes []types.Hash
	var raws [][]byte
	for _, e := range batch {
		hashes = append(hashes, e.hashes...)
		raws = append(raws, e.raws...)
	}
	var times rawdb.FrameWriteTimes
	err := rawdb.WriteFramesToStoreTimed(ctx, hashes, raws, &times)
	end := time.Now().UnixMilli()
	for _, e := range batch {
		e.err = err
		e.batchBlocks, e.startTMs, e.endTMs, e.times = len(batch), t0.UnixMilli(), end, times
		close(e.done)
	}
	a.batches.Add(1)
	a.blocks.Add(uint64(len(batch)))
	if err != nil {
		log.Warn("e1 light: ahead frames write failed; the imports write them", "blocks", len(batch), "err", err)
		return
	}
	if now := time.Now().UnixNano(); now-a.lastLog.Load() > int64(10*time.Second) {
		a.lastLog.Store(now)
		log.Info("e1 light: frames written ahead", "blocks", len(batch), "frames", len(hashes),
			"tookUs", time.Since(t0).Microseconds(), "batches", a.batches.Load(), "totalBlocks", a.blocks.Load(),
			"lockUs", times.LockWait.Microseconds(), "ioUs", times.IO.Microseconds(), "idxUs", times.Index.Microseconds(),
			"rollUs", times.Roll.Microseconds(), "queued", a.queued(), "tMs", end)
	}
}

func (a *e1FramesAhead) failAll(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, e := range a.work {
		e.err = err
		close(e.done)
	}
	a.work = nil
}
