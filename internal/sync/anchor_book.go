// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Anchor book of the S1 anchored catch-up (sync v2 design §2, N42 sync
// standard §3.3-§3.4): the hashes authenticated by a verified commit-domain
// QC, the parent links of fetched blocks that let authentication propagate
// downwards, and the bounded unanchored tail the sync importer holds
// unexecuted (enforce mode).

package sync

import (
	gosync "sync"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// anchorTailMaxBlocks and anchorTailMaxBytes bound the unanchored tail
// (standard §3.4 step 6). On overflow the highest blocks are evicted; their
// links stay in the book so they can be re-fetched and recognised later.
// Variables only so tests can lower them.
var (
	anchorTailMaxBlocks        = 64
	anchorTailMaxBytes  uint64 = 512 << 20
)

const (

	// maxAnchorAuth bounds the authenticated-hash set and maxAnchorLinks the
	// parent-link skeleton. Both evict oldest first. 64 Ki links cover 64
	// full ranges of skeleton at about 100 bytes each.
	maxAnchorAuth  = 1 << 16
	maxAnchorLinks = 1 << 16
)

type anchorLink struct {
	parent types.Hash
	number uint64
}

// anchorBook is safe for concurrent use. The catch-up goroutine (single
// owner through catchUpInProgress) screens ranges and drains the tail; the
// consensus layer adds anchors from Decides and commit targets.
type anchorBook struct {
	mu gosync.Mutex

	// auth holds every hash known to lie on the parent chain at or below a
	// verified CommitQC anchor, with the block that anchor names.
	auth      map[types.Hash]types.Hash
	authOrder []types.Hash

	// links is the parent-hash skeleton of fetched blocks (bodies may be gone).
	links     map[types.Hash]anchorLink
	linkOrder []types.Hash

	// skelTop is the highest block number fetched for the current anchoring
	// attempt: the top of the last range that superseded the tail, raised by
	// look-ahead ranges above it.
	skelTop uint64

	// tail is the held, contiguous, unanchored chain above the executed
	// prefix, ascending. tailBytes is its estimated decoded size.
	tail      []block.IBlock
	tailBytes uint64
}

func (b *anchorBook) initLocked() {
	if b.auth == nil {
		b.auth = make(map[types.Hash]types.Hash)
		b.links = make(map[types.Hash]anchorLink)
	}
}

func (b *anchorBook) addAuthLocked(h, anchor types.Hash) bool {
	if _, ok := b.auth[h]; ok {
		return false
	}
	if len(b.authOrder) >= maxAnchorAuth {
		delete(b.auth, b.authOrder[0])
		b.authOrder = b.authOrder[1:]
	}
	b.auth[h] = anchor
	b.authOrder = append(b.authOrder, h)
	return true
}

// markAuthLocked authenticates h and walks the link skeleton downwards,
// authenticating every ancestor it knows, until a missing link or an
// already-authenticated hash.
func (b *anchorBook) markAuthLocked(h types.Hash) {
	b.initLocked()
	anchor, ok := b.auth[h]
	if !ok {
		anchor = h
	}
	for cur, steps := h, 0; steps <= maxAnchorLinks; steps++ {
		if !b.addAuthLocked(cur, anchor) && steps > 0 {
			return
		}
		l, ok := b.links[cur]
		if !ok {
			return
		}
		cur = l.parent
	}
}

// noteAnchor records a hash named by a verified CommitQC.
func (b *anchorBook) noteAnchor(h types.Hash) {
	if h == (types.Hash{}) {
		return
	}
	b.mu.Lock()
	b.markAuthLocked(h)
	b.mu.Unlock()
}

// anchorOf is the block named by the CommitQC that authenticated h, zero if none did.
func (b *anchorBook) anchorOf(h types.Hash) types.Hash {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.auth[h]
}

func (b *anchorBook) isAuth(h types.Hash) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.auth[h]
	return ok
}

// recordLinksLocked adds the parent links of blocks (ascending, linked) and
// propagates authentication through them: a block whose hash is already
// authenticated authenticates its ancestors.
func (b *anchorBook) recordLinksLocked(blocks []block.IBlock) {
	b.initLocked()
	for _, blk := range blocks {
		h := blk.Hash()
		if _, ok := b.links[h]; ok {
			continue
		}
		if len(b.linkOrder) >= maxAnchorLinks {
			delete(b.links, b.linkOrder[0])
			b.linkOrder = b.linkOrder[1:]
		}
		b.links[h] = anchorLink{parent: blk.ParentHash(), number: blk.Number64().Uint64()}
		b.linkOrder = append(b.linkOrder, h)
	}
	for i := len(blocks) - 1; i >= 0; i-- {
		if _, ok := b.auth[blocks[i].Hash()]; ok {
			// Walk down from the highest authenticated block of the run.
			b.markAuthLocked(blocks[i].Hash())
			break
		}
	}
}

// recordHeaderLinks adds the parent links of headers (any order, e.g. a
// commit_qc/1 reply from the QC's block down) to the skeleton, so a verified
// QC on the top header authenticates every one of them and the held tail
// block they reach.
func (b *anchorBook) recordHeaderLinks(headers []*block.Header) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initLocked()
	for _, h := range headers {
		if h == nil || h.Number == nil {
			continue
		}
		hash := h.Hash()
		if _, ok := b.links[hash]; ok {
			continue
		}
		if len(b.linkOrder) >= maxAnchorLinks {
			delete(b.links, b.linkOrder[0])
			b.linkOrder = b.linkOrder[1:]
		}
		b.links[hash] = anchorLink{parent: h.ParentHash, number: h.Number.Uint64()}
		b.linkOrder = append(b.linkOrder, hash)
	}
}

// hasUnauthLink reports whether h is a recorded link that is not yet
// authenticated (a QC naming it can extend authentication).
func (b *anchorBook) hasUnauthLink(h types.Hash) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.links[h]; !ok {
		return false
	}
	_, authed := b.auth[h]
	return !authed
}

// tailReleasable reports whether the held tail has an authenticated block,
// and the number of the tail's top block.
func (b *anchorBook) tailReleasable() (uint64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.tail) == 0 || b.highestAuthLocked(b.tail) < 0 {
		return 0, false
	}
	return b.tail[len(b.tail)-1].Number64().Uint64(), true
}

// authedLinkAt reports whether the skeleton holds an authenticated hash at
// number (a block whose body must be re-fetched and is then executable).
func (b *anchorBook) authedLinkAt(number uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for h, l := range b.links {
		if l.number != number {
			continue
		}
		if _, ok := b.auth[h]; ok {
			return true
		}
	}
	return false
}

// authedLinksAbove returns the authenticated skeleton hashes at numbers
// from+1..from+limit, grouped by number (one pass over the skeleton).
func (b *anchorBook) authedLinksAbove(from, limit uint64) map[uint64][]types.Hash {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[uint64][]types.Hash)
	for h, l := range b.links {
		if l.number <= from || l.number-from > limit {
			continue
		}
		if _, ok := b.auth[h]; ok {
			out[l.number] = append(out[l.number], h)
		}
	}
	return out
}

// highestAuthLocked returns the index of the highest authenticated block of
// chain (ascending, linked), or -1. Authentication is downward-closed along
// a linked chain, so everything at or below the index is authenticated.
func (b *anchorBook) highestAuthLocked(chain []block.IBlock) int {
	for i := len(chain) - 1; i >= 0; i-- {
		if _, ok := b.auth[chain[i].Hash()]; ok {
			return i
		}
	}
	return -1
}

// setTailLocked stores held as the new tail, evicting the highest blocks
// beyond the block and byte bounds. It returns how many were evicted.
func (b *anchorBook) setTailLocked(held []block.IBlock) int {
	var bytes uint64
	keep := 0
	for keep < len(held) && keep < anchorTailMaxBlocks {
		sz := estimateBlockBytes(held[keep])
		if keep > 0 && bytes+sz > anchorTailMaxBytes {
			break
		}
		bytes += sz
		keep++
	}
	b.tail = append([]block.IBlock(nil), held[:keep]...)
	b.tailBytes = bytes
	syncAnchorTailBlocks.Set(float64(len(b.tail)))
	return len(held) - keep
}

// dropTail discards the held tail (its links stay in the skeleton).
func (b *anchorBook) dropTail() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tail, b.tailBytes = nil, 0
	syncAnchorTailBlocks.Set(0)
}

func (b *anchorBook) tailLen() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.tail)
}

// releaseAuthenticatedTail splits off and returns the authenticated prefix of
// the held tail (nil if none), keeping the rest held.
func (b *anchorBook) releaseAuthenticatedTail() []block.IBlock {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.tail) == 0 {
		return nil
	}
	top := b.highestAuthLocked(b.tail)
	if top < 0 {
		return nil
	}
	released := append([]block.IBlock(nil), b.tail[:top+1]...)
	rest := b.tail[top+1:]
	b.tail = nil
	b.setTailLocked(rest)
	return released
}

// estimateBlockBytes is a cheap upper-ish estimate of a block's decoded size
// for the tail byte bound: header overhead plus calldata and a per-transaction
// envelope allowance. It avoids re-encoding a block of up to 64 MiB.
func estimateBlockBytes(blk block.IBlock) uint64 {
	n := uint64(1024)
	for _, tx := range blk.Transactions() {
		if tx == nil {
			continue
		}
		n += uint64(len(tx.Data())) + 160
	}
	return n
}
