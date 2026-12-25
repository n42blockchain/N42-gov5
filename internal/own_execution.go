// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// The blocks that this node's own execution refused (profile 1). A refused block that
// turns out to be committed shows that this node's execution or state differs from that
// of the quorum. Under deferred execution the block that differs is mostly the parent:
// it is applied here, and the header of the refused block carries another result for it.

const (
	refusedBlocksKept = 4
	refusedNamesKept  = 1024
	// refusedAncestry bounds the search for a refused block below a committed one.
	refusedAncestry = 4096
)

// refusedBlock is a refused block. blk is nil when only its name is kept.
type refusedBlock struct {
	hash   types.Hash
	number uint64
	blk    *block.Block
	named  bool // by a verified commit
}

type refusedBlocks struct {
	mu   sync.Mutex
	list []refusedBlock // the oldest first
	// dropped is the highest block whose name was given up at refusedNamesKept, 0 for none.
	dropped uint64
	any     atomic.Bool
	// again counts the times that a refused block may be imported anew: it was taken, or
	// its body is wanted. The import forgets what it marked as bad then.
	again atomic.Uint64
}

// note keeps b. Of the blocks that no commit names the highest gives up its body first,
// of one height the last, since the block that a commit leads to is the lowest one above
// the committed head. The names go in the same order.
func (r *refusedBlocks) note(b *block.Block) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.any.Store(true)
	h := b.Hash()
	if i := slices.IndexFunc(r.list, func(o refusedBlock) bool { return o.hash == h }); i >= 0 {
		r.list[i].blk = b
	} else {
		r.list = append(r.list, refusedBlock{hash: h, number: b.Number64().Uint64(), blk: b})
	}
	if last, bodies := r.last(func(o refusedBlock) bool { return o.blk != nil }); bodies > refusedBlocksKept {
		r.list[last].blk = nil
	}
	if last, names := r.last(func(refusedBlock) bool { return true }); names > refusedNamesKept {
		r.dropped = max(r.dropped, r.list[last].number)
		r.list = slices.Delete(r.list, last, last+1)
	}
}

// last returns the block that note gives up first among those with has, and their number.
func (r *refusedBlocks) last(has func(refusedBlock) bool) (last, n int) {
	last = -1
	for i, o := range r.list {
		if !has(o) {
			continue
		}
		n++
		if last < 0 || !o.named && r.list[last].named || o.named == r.list[last].named && o.number >= r.list[last].number {
			last = i
		}
	}
	return last, n
}

func (r *refusedBlocks) forget(h types.Hash) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.list)
	if r.list = slices.DeleteFunc(r.list, func(b refusedBlock) bool { return b.hash == h }); len(r.list) < n {
		r.again.Add(1)
	}
	r.any.Store(len(r.list) > 0 || r.dropped > 0)
}

// committed drops the blocks that can no longer be committed.
func (r *refusedBlocks) committed(head uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	taken := false
	r.list = slices.DeleteFunc(r.list, func(b refusedBlock) bool {
		taken = taken || b.number <= head && b.named
		return b.number <= head
	})
	if taken { // the head passed it before forget was called
		r.again.Add(1)
	}
	if r.dropped <= head {
		r.dropped = 0
	}
	r.any.Store(len(r.list) > 0 || r.dropped > 0)
}

func (r *refusedBlocks) name(h types.Hash) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.list {
		r.list[i].named = r.list[i].named || r.list[i].hash == h
	}
}

// all returns the blocks, and whether names were dropped.
func (r *refusedBlocks) all() ([]refusedBlock, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.list), r.dropped > 0
}

// errRefusedUnknown: a block below a commit may be among the refused ones.
var errRefusedUnknown = errors.New("whether a committed block was refused here is not known: its ancestry is not known, or too many blocks were refused")

// parentResultDiffers is the refusal of a header that carries another result of its
// parent than the one stored here.
type parentResultDiffers struct{ error }

func (e parentResultDiffers) Unwrap() error { return e.error }

// executionRefused is the error of a block that the execution refused for err. The block
// is kept for OwnExecutionDiffers.
func (bc *BlockChain) executionRefused(tx kv.Tx, blk *block.Block, err error) error {
	if bc.chainConfig.IsProfile1() {
		if head, ok := committedHeadNumber(tx); ok {
			bc.refused.committed(head)
		}
		bc.refused.note(blk)
	}
	return fmt.Errorf("%w: %w", consensus.ErrExecutionInvalid, err)
}

// NoteRefusedBranch keeps the headers of blocks that were dropped because they build on a
// refused one. A commit of one of them leads to that one then.
func (bc *BlockChain) NoteRefusedBranch(blocks ...block.IBlock) { bc.noteStrayHeaders(blocks...) }

// HasRefusedBlocks reports whether any block was refused that can still be committed. It
// takes no lock.
func (bc *BlockChain) HasRefusedBlocks() bool { return bc.refused.any.Load() }

// RefusedBlocksAgain changes when blocks that were refused may be imported again.
func (bc *BlockChain) RefusedBlocksAgain() uint64 { return bc.refused.again.Load() }

// RefusedCommit returns the block that OwnExecutionDiffers would check and the commit that
// names it, without a check. An error without a block says that it is not known.
func (bc *BlockChain) RefusedCommit(commits []types.Hash) (refused, commit types.Hash, err error) {
	found, commit, err := bc.refusedBelow(commits)
	if found == nil {
		return types.Hash{}, types.Hash{}, err
	}
	bc.refused.name(found.hash)
	return found.hash, commit, err
}

// ExecutedHere reports whether this node has executed block and has it on its applied
// chain: a block at or below the pivot of a snapshot came with the state.
func (bc *BlockChain) ExecutedHere(hash types.Hash) (bool, error) {
	var number *uint64
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		bounds, snapshot, err := rawdb.ReadSnapshotBounds(tx)
		if n := rawdb.ReadHeaderNumber(tx, hash); err == nil && n != nil && (!snapshot || *n >= bounds.Number) {
			number = n
		}
		return err
	}); err != nil || number == nil {
		return false, err
	}
	here := bc.HasAppliedBlock(hash, *number)
	if here {
		bc.refused.forget(hash)
	}
	return here, nil
}

// OwnExecutionDiffers reports whether this node's execution refused one of commits, the
// blocks of verified CommitQCs, the highest last, or a block that they build on. refused
// is the lowest such block, zero for none, and commit the one that names it. It is checked
// again first: evidence says what differs if it is refused again. An error says that it
// could not be judged; neither a failed read nor a body that is not the one of the header
// is a verdict.
func (bc *BlockChain) OwnExecutionDiffers(commits []types.Hash) (refused, commit types.Hash, evidence string, err error) {
	found, commit, err := bc.refusedBelow(commits)
	if found == nil || err != nil {
		return types.Hash{}, types.Hash{}, "", err
	}
	bc.refused.name(found.hash)
	if found.blk == nil {
		bc.refused.again.Add(1)
		return found.hash, commit, "", fmt.Errorf("the body of refused block %d is not kept any more", found.number)
	}
	still, evidence, err := bc.refusedAgain(found.blk)
	if !still {
		return types.Hash{}, types.Hash{}, "", err
	}
	return found.hash, commit, evidence, err
}

// refusedAgain imports a refused block again. still is false if it was taken, or if the
// copy kept here is none of the block.
func (bc *BlockChain) refusedAgain(blk *block.Block) (still bool, evidence string, err error) {
	refused, number := blk.Hash(), blk.Number64().Uint64()
	if bc.HasAppliedBlock(refused, number) {
		bc.refused.forget(refused)
		return false, "", nil
	}
	if block.CopyHeader(blk.Header().(*block.Header)).Hash() != refused {
		err = errors.New("the header is not that of the block")
	} else {
		err = bc.CheckBlockBody(blk)
	}
	if err != nil {
		bc.refused.forget(refused)
		return false, "", fmt.Errorf("refused block %s dropped: %w", refused.Hex(), err)
	}
	_, err = bc.InsertChain([]block.IBlock{blk})
	if err == nil {
		if !bc.HasAppliedBlock(refused, number) { // it waits for its parent or its turn
			return true, "", fmt.Errorf("block %d was put aside and not executed", number)
		}
		bc.refused.forget(refused)
		return false, "", nil
	}
	if !errors.Is(err, consensus.ErrExecutionInvalid) {
		return true, "", err
	}
	evidence = fmt.Sprintf("refused block: %s number %d\nreason: %v", refused.Hex(), number, err)
	if parent := (parentResultDiffers{}); errors.As(err, &parent) {
		of, err := bc.parentAgain(blk.Header().(*block.Header))
		if err != nil {
			return true, "", fmt.Errorf("the parent of block %s is not executed again: %w", refused.Hex(), err)
		}
		evidence += "\n" + of
	}
	return true, evidence, nil
}

// refusedBelow returns the lowest refused block that is one of commits or, by the headers
// known here, an ancestor of one, and that commit. A refused block that a commit names
// itself needs no header above it. A search that ends before it is through is
// errRefusedUnknown, unless it found one.
func (bc *BlockChain) refusedBelow(commits []types.Hash) (found *refusedBlock, commit types.Hash, err error) {
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		if head, ok := committedHeadNumber(tx); ok {
			bc.refused.committed(head)
		}
		return nil
	}); err != nil {
		return nil, types.Hash{}, err
	}
	list, dropped := bc.refused.all()
	if len(list) == 0 && !dropped || len(commits) == 0 {
		return nil, types.Hash{}, nil
	}
	unknown := false
	if dropped { // the names that are gone can stand for any block not executed here
		all, err := bc.allApplied(commits)
		if unknown = !all; err != nil {
			return nil, types.Hash{}, err
		}
	}
	if len(list) == 0 {
		if unknown {
			err = errRefusedUnknown
		}
		return nil, types.Hash{}, err
	}
	lowest := slices.MinFunc(list, func(a, b refusedBlock) int { return cmp.Compare(a.number, b.number) }).number
	take := func(h, by types.Hash) {
		i := slices.IndexFunc(list, func(b refusedBlock) bool { return b.hash == h })
		if i >= 0 && (found == nil || list[i].number < found.number) {
			found, commit = &list[i], by
		}
	}
	for _, h := range commits {
		take(h, h)
	}
	err = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		seen := make(map[types.Hash]bool)
		for _, by := range slices.Backward(commits) {
			for h := by; !seen[h]; {
				if len(seen) >= refusedAncestry {
					unknown = true
					break
				}
				seen[h] = true
				take(h, by)
				hdr, known := bc.strayHeaderOf(h)
				if num := rawdb.ReadHeaderNumber(tx, h); !known && num != nil {
					if stored := rawdb.ReadHeader(tx, h, *num); stored != nil {
						hdr, known = strayHeader{number: *num, parent: stored.ParentHash}, true
					}
				}
				if unknown = unknown || !known; !known || hdr.number <= lowest {
					break
				}
				h = hdr.parent
			}
		}
		if unknown && found == nil {
			return errRefusedUnknown
		}
		return nil
	})
	return found, commit, err
}

// allApplied reports whether the highest of commits, which are on one chain, is executed
// here, and with it all.
func (bc *BlockChain) allApplied(commits []types.Hash) (bool, error) {
	var top types.Hash
	var number uint64
	known := true
	err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		for _, h := range commits {
			n := rawdb.ReadHeaderNumber(tx, h)
			if known = known && n != nil; !known {
				return nil
			}
			if *n >= number {
				top, number = h, *n
			}
		}
		return nil
	})
	return err == nil && known && bc.HasAppliedBlock(top, number), err
}

// parentAgain executes the parent of child again, on the state before it and without
// writing, and describes the three results: that of child's header, the stored one and
// the new one. The state root of the new one is not computed. The verdict stands on the
// stored result, which every later block builds on. A new result that is neither of the
// two is an error: then the state before the parent could not be read as it was.
func (bc *BlockChain) parentAgain(child *block.Header) (string, error) {
	number := child.Number.Uint64() - 1
	var stored, again rawdb.ExecutedResult
	err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		parent := rawdb.ReadBlock(tx, child.ParentHash, number)
		if parent == nil {
			return fmt.Errorf("block %d is not stored", number)
		}
		hdr := parent.Header().(*block.Header)
		if block.CopyHeader(hdr).Hash() != child.ParentHash {
			return fmt.Errorf("the stored header of block %d has another hash", number)
		}
		var err error
		if stored, err = ExecutedResultOfHeader(bc.chainConfig, tx, hdr); err != nil {
			return err
		}
		if !bc.chainConfig.IsDeferredExecution(hdr.Time) || number == 0 {
			again = stored // its own header has it
			return nil
		}
		if err := bc.CheckBlockBody(parent); err != nil {
			return err
		}
		ibs, ok := bc.StateAt(tx, number-1).(*state.IntraBlockState)
		if !ok || rawdb.StatePrunedBelow() > number {
			return fmt.Errorf("the state before block %d is not kept", number)
		}
		hashes := NewBlockHashes(hdr, func(hash types.Hash, n uint64) *block.Header { return rawdb.ReadHeader(tx, hash, n) })
		receipts, _, _, gas, err := NewStateProcessor(bc.chainConfig, bc, bc.engine).Process(parent, ibs, nil, nil, hashes.Get)
		if err := errors.Join(err, hashes.Err(), ibs.Error()); err != nil {
			return err
		}
		requests, set := ibs.BlockRequestsHash()
		if !set {
			requests = rawdb.EmptyRequestsHash
		}
		again = ExecutedResultFor(bc.chainConfig, number, types.Hash{}, receipts, gas, requests)
		return nil
	})
	if err != nil {
		return "", err
	}
	named := rawdb.ExecutedResult{Root: child.Root, ReceiptHash: child.ReceiptHash, Bloom: child.Bloom, GasUsed: child.GasUsed, RequestsHash: stored.RequestsHash}
	if RequestsHashDeferred(bc.chainConfig, child.Time) && child.RequestsHash != nil {
		named.RequestsHash = *child.RequestsHash
	}
	sameBut := func(r rawdb.ExecutedResult) bool { r.Root = again.Root; return r == again }
	if !sameBut(stored) && !sameBut(named) {
		return "", fmt.Errorf("block %d has a third result now, receipts %s gas %d", number, again.ReceiptHash.Hex(), again.GasUsed)
	}
	line := func(who string, r rawdb.ExecutedResult) string {
		return fmt.Sprintf("%s: receipts %s gas %d requests %s, the bloom is that of the refused header: %v",
			who, r.ReceiptHash.Hex(), r.GasUsed, r.RequestsHash.Hex(), r.Bloom == named.Bloom)
	}
	return fmt.Sprintf("the block that differs is its parent: %s number %d\nstate root by the refused header: %s\nstate root stored here: %s\n%s\n%s\n%s",
		child.ParentHash.Hex(), number, child.Root.Hex(), stored.Root.Hex(),
		line("by the refused header", named), line("stored here", stored), line("executed again", again)), nil
}
