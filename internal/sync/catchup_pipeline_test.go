// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"encoding/binary"
	"errors"
	gosync "sync"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
)

// pipeTestChain records how a catch-up range was imported: pipelined calls
// (with the number of notices delivered when each call started) and serial
// InsertChain calls.
type pipeTestChain struct {
	common.IBlockChain
	enabled bool
	n       *pipeTestNotifier
	// fallbackAt, when >= 0, makes the first pipelined call stop there.
	fallbackAt int

	calls      [][]uint64 // block numbers of each pipelined call
	noticesAt  []int      // notices delivered when each call began
	serial     []uint64
	callsMu    gosync.Mutex
	authorized []bool
	gate       func(block.IHeader) error // the execute gate of the chain
}

func (c *pipeTestChain) mayExecute(b block.IBlock) error {
	if c.gate == nil {
		return nil
	}
	return c.gate(b.Header())
}

func (c *pipeTestChain) CatchUpPipelineEnabled() bool { return c.enabled }

func (c *pipeTestChain) InsertChainCatchUpPipelined(chain []block.IBlock, authorized bool, onDurable func(int)) (int, error) {
	c.callsMu.Lock()
	nums := make([]uint64, len(chain))
	for i, b := range chain {
		nums[i] = b.Number64().Uint64()
	}
	c.calls = append(c.calls, nums)
	c.noticesAt = append(c.noticesAt, c.n.count())
	c.authorized = append(c.authorized, authorized)
	fb := c.fallbackAt
	c.fallbackAt = -1
	c.callsMu.Unlock()
	for i := range chain {
		if fb >= 0 && i == fb {
			return i, internal.ErrCatchUpPipeFallback
		}
		if err := c.mayExecute(chain[i]); err != nil {
			return i, err
		}
		onDurable(i)
	}
	return len(chain), nil
}

func (c *pipeTestChain) InsertChain(chain []block.IBlock) (int, error) {
	for i, b := range chain {
		if err := c.mayExecute(b); err != nil {
			return i, err
		}
		c.serial = append(c.serial, b.Number64().Uint64())
	}
	return len(chain), nil
}

func (c *pipeTestChain) GetHeaderByHash(types.Hash) (block.IHeader, error) {
	return pipeTestHeader(0, types.Hash{}, 0), nil
}

func (c *pipeTestChain) HasAppliedBlock(types.Hash, uint64) bool { return false }

// pipeTestNotifier records the order of import notices and splits a run
// where the epoch (view / epochLength) changes.
type pipeTestNotifier struct {
	mu          gosync.Mutex
	imported    []types.Hash
	epochLength uint64
}

func (n *pipeTestNotifier) NotifyBlockImported(hash types.Hash, _ types.Hash) {
	n.mu.Lock()
	n.imported = append(n.imported, hash)
	n.mu.Unlock()
}
func (n *pipeTestNotifier) NotifyBlockChecked(types.Hash, types.Hash)             {}
func (n *pipeTestNotifier) NotifyBlockRejected(types.Hash)                        {}
func (n *pipeTestNotifier) NotifyBlockHeaderKnown(types.Hash, types.Hash, uint64) {}

func (n *pipeTestNotifier) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.imported)
}

func (n *pipeTestNotifier) CatchUpPipelineSplit(a, b block.IHeader) bool {
	if n.epochLength == 0 {
		return false
	}
	va := binary.LittleEndian.Uint64(a.(*block.Header).Extra)
	vb := binary.LittleEndian.Uint64(b.(*block.Header).Extra)
	return va/n.epochLength != vb/n.epochLength
}

func pipeTestHeader(number uint64, parent types.Hash, view uint64) *block.Header {
	extra := make([]byte, 8)
	binary.LittleEndian.PutUint64(extra, view)
	return &block.Header{ParentHash: parent, Number: uint256.NewInt(number), Difficulty: uint256.NewInt(0), Extra: extra}
}

// pipeTestBlocks returns blocks 1..n; block i was produced in view i.
func pipeTestBlocks(n int) []block.IBlock {
	out := make([]block.IBlock, 0, n)
	parent := types.Hash{0xaa}
	for i := 1; i <= n; i++ {
		b := block.NewBlock(pipeTestHeader(uint64(i), parent, uint64(i)), nil)
		out = append(out, b)
		parent = b.Hash()
	}
	return out
}

func newPipeTestService(t *testing.T, chain *pipeTestChain, n *pipeTestNotifier) *Service {
	t.Helper()
	s := newBadBlockTestService(t, chain)
	s.cfg.blockImportNotifier = n
	return s
}

func requireNotices(t *testing.T, n *pipeTestNotifier, blocks []block.IBlock) {
	t.Helper()
	if len(n.imported) != len(blocks) {
		t.Fatalf("%d notices for %d blocks", len(n.imported), len(blocks))
	}
	for i, b := range blocks {
		if n.imported[i] != b.Hash() {
			t.Fatalf("notice %d is not block %d: out of order", i, i+1)
		}
	}
}

// TestCatchUpPipelineSplitsAtEpochChange: an anchored range is imported in
// pipelined calls that end on both sides of an epoch change, and every call
// starts only after all earlier blocks' notices were delivered -- the order
// the serial loop keeps, so the post-boundary header verifies against the
// set the boundary block's notice installed.
func TestCatchUpPipelineSplitsAtEpochChange(t *testing.T) {
	n := &pipeTestNotifier{epochLength: 5} // epochs: views 1-4, 5-9, 10-14
	chain := &pipeTestChain{enabled: true, n: n, fallbackAt: -1}
	s := newPipeTestService(t, chain, n)
	blocks := pipeTestBlocks(12)
	_, total, err := s.insertCatchUpBlocksAnchored(context.Background(), blocks, true)
	if err != nil || total != len(blocks) {
		t.Fatalf("imported %d, %v", total, err)
	}
	want := [][]uint64{{1, 2, 3, 4}, {5}, {6, 7, 8, 9}, {10}, {11, 12}}
	if len(chain.calls) != len(want) {
		t.Fatalf("calls %v, want %v", chain.calls, want)
	}
	done := 0
	for i, w := range want {
		if len(chain.calls[i]) != len(w) || chain.calls[i][0] != w[0] {
			t.Fatalf("call %d imported %v, want %v (all: %v)", i, chain.calls[i], w, chain.calls)
		}
		if chain.noticesAt[i] != done {
			t.Fatalf("call %d began with %d notices delivered, want %d", i, chain.noticesAt[i], done)
		}
		if !chain.authorized[i] {
			t.Fatalf("call %d lost the switch authority", i)
		}
		done += len(w)
	}
	if len(chain.serial) != 0 {
		t.Fatalf("serial imports %v on a pipelined range", chain.serial)
	}
	requireNotices(t, n, blocks)
}

// TestCatchUpPipelineOnlyForAnchoredRuns: an unanchored range, or a chain
// with the switch off, imports through InsertChain one block at a time.
func TestCatchUpPipelineOnlyForAnchoredRuns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enabled  bool
		anchored bool
	}{{"unanchored", true, false}, {"switch off", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			n := &pipeTestNotifier{}
			chain := &pipeTestChain{enabled: tc.enabled, n: n, fallbackAt: -1}
			s := newPipeTestService(t, chain, n)
			blocks := pipeTestBlocks(6)
			_, total, err := s.insertCatchUpBlocksMode(context.Background(), blocks, false, tc.anchored)
			if err != nil || total != len(blocks) {
				t.Fatalf("imported %d, %v", total, err)
			}
			if len(chain.calls) != 0 || len(chain.serial) != len(blocks) {
				t.Fatalf("pipelined calls %v, serial %v", chain.calls, chain.serial)
			}
			requireNotices(t, n, blocks)
		})
	}
}

// TestCatchUpPipelineFallbackContinuesSerially: a call that hands over at
// block k leaves blocks k.. to the serial loop, notices in order.
func TestCatchUpPipelineFallbackContinuesSerially(t *testing.T) {
	n := &pipeTestNotifier{}
	chain := &pipeTestChain{enabled: true, n: n, fallbackAt: 3}
	s := newPipeTestService(t, chain, n)
	blocks := pipeTestBlocks(7)
	_, total, err := s.insertCatchUpBlocksAnchored(context.Background(), blocks, false)
	if err != nil || total != len(blocks) {
		t.Fatalf("imported %d, %v", total, err)
	}
	if len(chain.calls) != 1 || len(chain.serial) != 4 || chain.serial[0] != 4 {
		t.Fatalf("pipelined %v, serial %v", chain.calls, chain.serial)
	}
	requireNotices(t, n, blocks)
}

// TestCatchUpPipelineBoundsCalls: a long run is cut into calls of at most
// catchUpPipeMaxRun blocks, so a queued notice never trails its import by
// the applied probe's walk-back window.
func TestCatchUpPipelineBoundsCalls(t *testing.T) {
	n := &pipeTestNotifier{}
	chain := &pipeTestChain{enabled: true, n: n, fallbackAt: -1}
	s := newPipeTestService(t, chain, n)
	blocks := pipeTestBlocks(2*catchUpPipeMaxRun + 7)
	if _, total, err := s.insertCatchUpBlocksAnchored(context.Background(), blocks, false); err != nil || total != len(blocks) {
		t.Fatalf("imported %d, %v", total, err)
	}
	if len(chain.calls) != 3 || len(chain.calls[0]) != catchUpPipeMaxRun || len(chain.calls[2]) != 7 {
		t.Fatalf("call sizes %d %v", len(chain.calls), chain.calls)
	}
	requireNotices(t, n, blocks)
}

// TestCatchUpPipelineWriteErrorStops: a failed write ends the range with the
// durable prefix reported and no serial retry inside the same call.
func TestCatchUpPipelineWriteErrorStops(t *testing.T) {
	n := &pipeTestNotifier{}
	chain := &pipeTestChain{enabled: true, n: n, fallbackAt: -1}
	failing := &pipeFailChain{pipeTestChain: chain, failAt: 2}
	s := newPipeTestService(t, chain, n)
	s.cfg.chain = failing
	blocks := pipeTestBlocks(5)
	_, total, err := s.insertCatchUpBlocksAnchored(context.Background(), blocks, false)
	if !errors.Is(err, errPipeTestWrite) || total != 2 {
		t.Fatalf("imported %d, %v", total, err)
	}
	if len(chain.serial) != 0 {
		t.Fatalf("serial imports %v after a failed write", chain.serial)
	}
	requireNotices(t, n, blocks[:2])
}

var errPipeTestWrite = errors.New("write failed")

type pipeFailChain struct {
	*pipeTestChain
	failAt int
}

func (c *pipeFailChain) InsertChainCatchUpPipelined(chain []block.IBlock, authorized bool, onDurable func(int)) (int, error) {
	for i := range chain {
		if i == c.failAt {
			return i, errPipeTestWrite
		}
		onDurable(i)
	}
	return len(chain), nil
}

// leaveCanonNotifier also records which notices left the canonical advance
// to a newer one (2c).
type leaveCanonNotifier struct {
	pipeTestNotifier
	left []types.Hash
}

func (n *leaveCanonNotifier) NotifyBlockImportedLeaveCanonical(hash, _ types.Hash) {
	n.mu.Lock()
	n.imported = append(n.imported, hash)
	n.left = append(n.left, hash)
	n.mu.Unlock()
}

type coalesceChain struct {
	*pipeTestChain
	on bool
}

func (c *coalesceChain) CatchUpCoalesceCommitEnabled() bool { return c.on }

// TestCatchUpPipelineCoalescedCommit: with 2c every block is still reported
// once, in order; only notices with a newer one queued behind them leave
// the canonical advance, so the newest of every call canonicalizes. Without
// the switch no notice leaves it.
func TestCatchUpPipelineCoalescedCommit(t *testing.T) {
	for _, on := range []bool{true, false} {
		n := &leaveCanonNotifier{}
		chain := &coalesceChain{pipeTestChain: &pipeTestChain{enabled: true, n: &n.pipeTestNotifier, fallbackAt: -1}, on: on}
		s := newBadBlockTestService(t, chain)
		s.cfg.blockImportNotifier = n
		blocks := pipeTestBlocks(20)
		if _, total, err := s.insertCatchUpBlocksAnchored(context.Background(), blocks, false); err != nil || total != len(blocks) {
			t.Fatalf("imported %d, %v", total, err)
		}
		requireNotices(t, &n.pipeTestNotifier, blocks)
		if !on && len(n.left) != 0 {
			t.Fatalf("switch off: %d notices left the canonical advance", len(n.left))
		}
		for _, h := range n.left {
			if h == blocks[len(blocks)-1].Hash() {
				t.Fatal("the newest notice of the call left the canonical advance")
			}
		}
	}
}
