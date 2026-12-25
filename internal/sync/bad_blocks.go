// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"errors"
	"slices"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/syncanchor"
)

// rejectBadBlock reports whether a block or its parent is already known bad.
// Parent-to-child propagation makes a fetched range collapse in one pass.
func (s *Service) rejectBadBlock(ctx context.Context, blk block.IBlock) bool {
	if blk == nil {
		return true
	}
	if s.hasBadBlock(blk.Hash()) {
		return true
	}
	if s.hasBadBlock(blk.ParentHash()) {
		s.setBadBranch(ctx, blk)
		return true
	}
	return false
}

// setBadBranch marks a block on a bad parent as bad.
func (s *Service) setBadBranch(ctx context.Context, blk block.IBlock) {
	s.noteRefusedBranch(blk)
	s.setBadBlockIf(ctx, blk.Hash(), func() bool { return s.badBlockCache.Contains(blk.ParentHash()) })
}

// forgetBadBlocks empties the list of bad blocks when the chain may take a refused block
// again. Its descendants are on the list too, and nothing else takes them off.
func (s *Service) forgetBadBlocks() {
	c, ok := s.cfg.chain.(interface{ RefusedBlocksAgain() uint64 })
	if !ok || c.RefusedBlocksAgain() == s.refusedAgain.Load() {
		return
	}
	s.badBlockLock.Lock()
	defer s.badBlockLock.Unlock()
	if n := c.RefusedBlocksAgain(); s.refusedAgain.Swap(n) != n {
		s.badBlockCache.Purge()
	}
}

// noteRefusedBranch gives the chain the headers of blocks on a refused one, which it never
// sees: a commit of one of them tells that the refused one is committed.
func (s *Service) noteRefusedBranch(blocks ...block.IBlock) {
	if c, ok := s.cfg.chain.(interface{ NoteRefusedBranch(...block.IBlock) }); ok {
		c.NoteRefusedBranch(blocks...)
	}
}

func (s *Service) filterBadBlocks(ctx context.Context, blocks []block.IBlock) []block.IBlock {
	filtered := make([]block.IBlock, 0, len(blocks))
	for _, blk := range blocks {
		if blk != nil && blk.Number64().IsZero() && s.profile1Chain() {
			continue // as in headerViewAtMost
		}
		if !s.rejectBadBlock(ctx, blk) {
			filtered = append(filtered, blk)
		}
	}
	return filtered
}

// insertCatchUpBlocks filters cached bad branches before insertion and records
// only deterministic execution failures. The returned index identifies the
// first unimported block in the filtered slice.
func (s *Service) insertCatchUpBlocks(ctx context.Context, blocks []block.IBlock, authorized bool) ([]block.IBlock, int, error) {
	return s.insertCatchUpBlocksMode(ctx, blocks, authorized, false)
}

// insertCatchUpBlocksAnchored is insertCatchUpBlocks for a range the anchor
// gate released in enforce mode (every block hash-linked to a verified
// CommitQC): with --sync.catchup-pipeline it is imported with each block's
// write overlapping the next block's execution (catchup_pipeline.go).
func (s *Service) insertCatchUpBlocksAnchored(ctx context.Context, blocks []block.IBlock, authorized bool) ([]block.IBlock, int, error) {
	return s.insertCatchUpBlocksMode(ctx, blocks, authorized, true)
}

func (s *Service) insertCatchUpBlocksMode(ctx context.Context, blocks []block.IBlock, authorized, anchored bool) ([]block.IBlock, int, error) {
	commits, n, err := s.newRangeCommits(anchored), 0, error(nil)
	s.noteCertifiedRange(blocks, anchored)
	if commits.below(blocks); commits.failed() == nil {
		blocks, n, err = s.insertCatchUpBlocksThen(ctx, blocks, authorized, anchored, commits)
		commits.commit() // the last ones, also of an insert that failed
	}
	if cerr := commits.failed(); cerr != nil {
		s.commitsRefused = true
		return blocks, n, cerr
	}
	if errors.Is(err, consensus.ErrMemberHalted) {
		s.commitsRefused = true
	}
	return blocks, n, err
}

// noteCertifiedRange tells the consensus service, or the source of the block names on a node
// without one, that every block of an anchored range is at or below a certified one.
func (s *Service) noteCertifiedRange(blocks []block.IBlock, anchored bool) {
	to, ok := s.cfg.blockImportNotifier.(CertifiedRangeTaker)
	if !ok {
		to, ok = s.cfg.blockNamer.(CertifiedRangeTaker)
	}
	if !ok || !anchored || len(blocks) == 0 {
		return
	}
	hashes := make([]types.Hash, len(blocks))
	for i, b := range blocks {
		hashes[i] = b.Hash()
	}
	to.NoteCertifiedRange(hashes, s.anchors.anchorOf(hashes[len(hashes)-1]))
}

// insertCatchUpBlocksThen inserts blocks and tells commits of each one executed.
func (s *Service) insertCatchUpBlocksThen(ctx context.Context, blocks []block.IBlock, authorized, anchored bool, commits *rangeCommits) ([]block.IBlock, int, error) {
	blocks = s.filterBadBlocks(ctx, blocks)
	if len(blocks) == 0 {
		return blocks, 0, nil
	}
	// Insert one block at a time, driving the consensus engine via
	// NotifyBlockImported after each. A BULK insert verifies every header up-front
	// against the engine's CURRENT validator set, so a range that crosses an
	// epoch-boundary validator-set change (reconfiguration) fails to verify the
	// post-boundary blocks — their QC carries a signer bitmap sized to the NEW set
	// while the engine still holds the OLD one, and the batch never advances the
	// engine's epoch mid-way. Advancing the view/epoch and applying the staged
	// reconfiguration after each block, before the next block's header is verified,
	// mirrors the live push path and lets a lagging node catch up ACROSS
	// reconfigurations. Verify/execute of a single sequential block is equivalent
	// to the batch; only the ordering relative to engine advancement changes.
	notifier := s.cfg.blockImportNotifier
	if release := s.deferCatchUpHistory(blocks); release != nil {
		defer release()
	}
	stopPrewarm := s.prewarmCatchUpHeaders(blocks)
	defer stopPrewarm()
	total, start := 0, 0
	if anchored {
		if pc, ok := s.cfg.chain.(catchUpPipeliner); ok && pc.CatchUpPipelineEnabled() {
			n, err := s.insertCatchUpPipelined(pc, blocks, authorized, commits)
			total, start = n, n
			if err != nil && !errors.Is(err, internal.ErrCatchUpPipeFallback) {
				if errors.Is(err, consensus.ErrExecutionInvalid) && n < len(blocks) {
					s.setBadBlock(ctx, blocks[n].Hash())
					s.noteRefusedBranch(blocks[n+1:]...)
				}
				if n < len(blocks) {
					err = noteWrongCopy(blocks[n], err)
				}
				return blocks, total, err
			}
		}
	}
	for i := start; i < len(blocks); i++ {
		var (
			imported int
			err      error
		)
		one := blocks[i : i+1]
		if authorized {
			imported, err = s.insertCatchUpAuthorized(one)
		} else {
			imported, err = s.cfg.chain.InsertChain(one)
		}
		if imported > 0 {
			total++
			commits.executed(blocks[i])
			if notifier != nil {
				// Applies any epoch-boundary reconfig this block crosses, so the
				// NEXT block's header verifies against the correct set.
				notifier.NotifyBlockImported(blocks[i].Hash(), blocks[i].TxHash())
			}
		}
		if err != nil {
			if errors.Is(err, consensus.ErrExecutionInvalid) {
				s.setBadBlock(ctx, blocks[i].Hash())
				s.noteRefusedBranch(blocks[i+1:]...)
			}
			return blocks, total, noteWrongCopy(blocks[i], err)
		}
		if err := commits.failed(); err != nil {
			return blocks, total, err
		}
	}
	return blocks, total, nil
}

// wrongCopy is the error of an import that ended at a copy with a wrong body. It
// keeps the copy, since a range may begin with blocks held from another peer.
type wrongCopy struct {
	error
	blk block.IBlock
}

func (w *wrongCopy) Unwrap() error { return w.error }

func noteWrongCopy(blk block.IBlock, err error) error {
	if errors.Is(err, internal.ErrWrongBody) {
		return &wrongCopy{err, blk}
	}
	return err
}

// sentWrongCopy reports whether err is about a wrong copy among the blocks that
// a peer sent.
func sentWrongCopy[B block.IBlock](err error, sent []B) bool {
	var w *wrongCopy
	return errors.As(err, &w) && slices.ContainsFunc(sent, func(b B) bool { return block.IBlock(b) == w.blk })
}

// headerPrewarmer is implemented by a chain whose consensus engine can run
// header signature checks ahead of the one-block-at-a-time import.
type headerPrewarmer interface {
	PrewarmHeaders(headers []block.IHeader)
}

// prewarmCatchUpHeaders starts the header signature checks of a catch-up
// batch in the background, ahead of the per-block insert loop below (whose
// VerifyHeader then finds them cached instead of running two BLS pairings
// a block in series with execution). The returned function waits for the
// prewarm, so a batch never outlives its import.
func (s *Service) prewarmCatchUpHeaders(blocks []block.IBlock) (wait func()) {
	p, ok := s.cfg.chain.(headerPrewarmer)
	if !ok || len(blocks) < 2 {
		return func() {}
	}
	headers := make([]block.IHeader, 0, len(blocks))
	for _, b := range blocks {
		headers = append(headers, b.Header())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.PrewarmHeaders(headers)
	}()
	return func() { <-done }
}

// catchUpDeferHistoryMinBlocks is the smallest catch-up batch that defers its
// history: a node a few blocks behind is effectively at the head, and its
// history should stay inline.
const catchUpDeferHistoryMinBlocks = 16

// catchUpHistoryDeferrer is implemented by a chain that can stage the
// changesets and history of a range catch-up (--sync.defer-history).
type catchUpHistoryDeferrer interface {
	DeferHistoryForCatchUp() (release func())
}

// deferCatchUpHistory asks the chain to defer history for this batch. Only an
// anchor-enforced range catch-up qualifies: its blocks are authenticated by a
// CommitQC, so they are final and the deferral never meets a reorg in the
// common case (an unwind still restores staged rows first). Returns nil when
// the batch does not qualify or the feature is off.
func (s *Service) deferCatchUpHistory(blocks []block.IBlock) (release func()) {
	if len(blocks) < catchUpDeferHistoryMinBlocks || syncanchor.Current() != syncanchor.Enforce {
		return nil
	}
	d, ok := s.cfg.chain.(catchUpHistoryDeferrer)
	if !ok {
		return nil
	}
	return d.DeferHistoryForCatchUp()
}
