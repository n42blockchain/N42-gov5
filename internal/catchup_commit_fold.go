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

package internal

// Range catch-up: fold the header-QC canonical move into the block's own
// write transaction.
//
// A HotStuff chain imports every block as a side block; the canonical head
// moves only on a verified CommitQC. A catching-up node gets that QC from the
// header of a later block (the leader embeds its LastCommittedQC), and the
// executed hook used to canonicalize the QC's target in a SECOND MDBX write
// transaction per block (CommitToCanonicalWith), which serialised against
// the next block's write on the single MDBX writer: ~8.6 ms of writer time
// per block on the CU1 benchmark, out of ~39 ms.
//
// Here the QC carried by block N is verified before N is written, and when
// its target simply extends the committed head the move runs inside N's
// write transaction, through the same commitToCanonicalInTx the separate
// transaction runs. Anything else (no QC, a QC that does not verify in the
// commit domain, a target already canonical at a different hash, a target
// that does not descend from the committed head, a target off the applied
// lineage, a verification that has not finished in time) falls back to the
// unchanged separate-transaction path after the write. The resulting rows are
// the same either way; only the number of write transactions changes. The
// live path never folds: only the range catch-up insert sets the flag. Off by
// default (see catchUpFoldEnabled for the measurement).

import (
	"os"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/synclegacy"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// HeaderCommitCertifier is the consensus side of the fold. HotStuff's
// service implements it; the chain does not verify certificates itself.
type HeaderCommitCertifier interface {
	// CertifiedHeaderCommit returns the block a header extra's embedded
	// CommitQC certifies, and true only when that QC verifies in the commit
	// domain against its resolved validator set. It must not take any lock
	// the import path can hold, and must not touch the MDBX writer.
	CertifiedHeaderCommit(extra []byte) (types.Hash, bool)
	// CommitFromHeaderExtra is the unfolded path: canonicalize from the
	// header QC in a transaction of its own, with every guard and conflict
	// halt it has always had.
	CommitFromHeaderExtra(extra []byte)
}

// SetHeaderCommitCertifier attaches the certifier that lets a range
// catch-up import fold canonicalization into the block write.
func (bc *BlockChain) SetHeaderCommitCertifier(c HeaderCommitCertifier) {
	bc.headerCommitCertifier = c
}

// catchUpFoldEnabled reports whether range catch-up folds the canonical move
// into the block write. Off by default: N42_CATCHUP_FOLD_COMMIT=1 turns it on.
//
// Measured on CU1 (10,799 blocks, ~1,150 tx/block) the fold is SLOWER: 23.1
// against 26.3 blk/s. The separate CommitToCanonicalWith transaction was not
// on the import's critical path -- it ran while the next block executed, and
// the next write waited only ~1.3 ms for the writer. Folding it moves its
// transaction-lookup rows (~1,150 random-key inserts) into the block's own
// write and commit, which ARE on the critical path: block write 25.9 -> 32.0
// ms. It stays available for configurations where that trade differs.
func catchUpFoldEnabled() bool {
	switch os.Getenv("N42_CATCHUP_FOLD_COMMIT") {
	case "1", "true", "TRUE", "yes", "on":
		return true
	}
	return false
}

// InsertChainFoldCommits is the range catch-up insert: InsertChain (or, with
// authorized, InsertChainCatchUp) whose blocks fold the canonical move their
// header CommitQC certifies into their own write transaction.
func (bc *BlockChain) InsertChainFoldCommits(chain []block.IBlock, authorized bool) (int, error) {
	if len(chain) == 0 {
		return 0, nil
	}
	if !authorized {
		if err := checkContiguousInsert(chain); err != nil {
			return 0, err
		}
	}
	bc.lock.Lock()
	defer bc.lock.Unlock()
	if authorized && !synclegacy.FutureAuthority.On() {
		bc.futureQueuePassive = true
		defer func() { bc.futureQueuePassive = false }()
	}
	if bc.headerCommitCertifier != nil && bc.executedHook != nil && catchUpFoldEnabled() {
		bc.foldCatchUpCommits = true
		defer func() { bc.foldCatchUpCommits = false }()
	}
	return bc.insertChain(chain, authorized)
}

// foldVerifyWait bounds how long a block write waits for its header QC
// verification. The wait only exists so a pathological verification cannot
// stall the import (and it never runs while the MDBX writer is held); on a
// timeout the block falls back to the separate transaction.
const foldVerifyWait = 250 * time.Millisecond

// headerCommitFold is one block's fold: the verification started when the
// block entered the import loop, and the outcome of the in-transaction move.
type headerCommitFold struct {
	extra  []byte
	done   chan struct{}
	target types.Hash
	ok     bool

	// Set by applyHeaderCommitFold inside the write transaction.
	fallback bool
	applied  bool
	res      canonicalCommit
	dCanon   time.Duration
}

// startHeaderCommitFold starts verifying the header QC of a block about to be
// imported, or returns nil when this insert does not fold.
func (bc *BlockChain) startHeaderCommitFold(blk block.IBlock) *headerCommitFold {
	if !bc.foldCatchUpCommits || bc.headerCommitCertifier == nil {
		return nil
	}
	hdr, ok := blk.Header().(*block.Header)
	if !ok || hdr == nil || len(hdr.Extra) == 0 {
		return nil
	}
	f := &headerCommitFold{extra: hdr.Extra, done: make(chan struct{})}
	c := bc.headerCommitCertifier
	go func() {
		defer close(f.done)
		f.target, f.ok = c.CertifiedHeaderCommit(f.extra)
	}()
	return f
}

// await waits, bounded, for the verification. A timeout counts as "not
// verified", which sends the block down the fallback path.
func (f *headerCommitFold) await() {
	select {
	case <-f.done:
	case <-time.After(foldVerifyWait):
		// target/ok stay unread: the verifier goroutine may still write them.
		f.fallback = true
		log.Debug("catch-up commit fold: QC verification not ready, using the separate commit")
	}
}

// applyHeaderCommitFold runs inside the block's write transaction, after every
// block row is written. It moves the canonical head to the QC's target only
// when the target extends the committed head; otherwise it marks the fold for
// the fallback and writes nothing. It returns an error only for a failure of
// the move itself, which then fails the block's transaction like any other
// write error.
func (bc *BlockChain) applyHeaderCommitFold(tx kv.RwTx, f *headerCommitFold) error {
	if f.fallback {
		return nil
	}
	if !f.ok {
		// Not a verified CommitQC: the separate path re-checks and, exactly
		// as before, skips it.
		f.fallback = true
		return nil
	}
	target := f.target
	qcNum := rawdb.ReadHeaderNumber(tx, target)
	headHash := rawdb.ReadHeadBlockHash(tx)
	headNum := rawdb.ReadHeaderNumber(tx, headHash)
	if qcNum == nil || headNum == nil {
		f.fallback = true
		return nil
	}
	if *qcNum <= *headNum {
		// Already committed at or above the target's height. Agreement is a
		// no-op on the separate path too; anything else is that path's to
		// judge (legacy rewrite, conflict halt).
		if canon, err := rawdb.ReadCanonicalHash(tx, *qcNum); err != nil || canon != target {
			f.fallback = true
		}
		return nil
	}
	// The fast case: the committed head is the consensus floor and the
	// target descends from it through stored headers. Then the conflict
	// guard, the monotonicity guard and the canonical walk inside
	// commitToCanonicalInTx all take their plain forward branch.
	if floor := rawdb.ReadHotStuffCommittedHead(tx); floor != headHash {
		f.fallback = true
		return nil
	}
	if anc, ok := headerAncestorAt(tx, target, *qcNum, *headNum); !ok || anc != headHash {
		f.fallback = true
		return nil
	}
	if bc.qmdbEnabled {
		if err := requireAppliedCommitLineage(bc.ctx, tx, target, *qcNum); err != nil {
			f.fallback = true
			return nil
		}
	}
	start := time.Now()
	if err := bc.commitToCanonicalInTx(tx, target, bc.cachedCommitBlock(target), &f.res); err != nil {
		return err
	}
	f.dCanon = time.Since(start)
	f.applied = f.res.notify
	return nil
}

// finishHeaderCommitFold runs after the block write returned: it publishes a
// folded move, or hands the header QC to the separate path (also when the
// write itself failed, as the executed hook always did).
func (bc *BlockChain) finishHeaderCommitFold(f *headerCommitFold, writeErr error) {
	if f == nil {
		return
	}
	if writeErr != nil || f.fallback {
		go bc.headerCommitCertifier.CommitFromHeaderExtra(f.extra)
		return
	}
	if !f.applied {
		return
	}
	res := f.res
	bc.publishCanonicalHead(&res)
	bc.indexCanonicalCommit(&res)
	log.Debug("catch-up commit fold: canonical advanced in the block write",
		"number", res.number, "hash", res.blk.Hash(), "canon", f.dCanon)
	// The separate path notified from its own goroutine; keep these off the
	// import goroutine, which holds bc.lock.
	go bc.notifyCanonicalCommit(&res)
}
