// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// At the start a follower commits the blocks it has executed above its last
// commit, up to the highest certified one, when they reach over the undo window
// of the chain. The certificate is one in a stored header, or a peer's
// (commit_qc/1). Later a commit that far above the last one goes the same way
// (commitFar): the run of headers is compared with the last commit first and then
// committed in steps.

const (
	executedWindow = 256
	// One such commit takes in resumeStep to maxResumeStep blocks. Each commit
	// reads the headers above it, so a long run is not cut into the least steps.
	resumeStep    = 1024
	resumeSteps   = 64
	maxResumeStep = 4096
	// maxResumeWalk bounds the headers read from the executed head down.
	maxResumeWalk = 1 << 22
	// Peers that answer without a certificate for resumeAlarmAfter, in several
	// rounds, are an ERROR. Before that they may be behind themselves.
	resumeAlarmAfter = 10 * time.Minute
	// runRetryEvery is the least time from a run that failed to the next one that
	// a commit asks for: each reads the headers of the whole run.
	runRetryEvery = 10 * time.Second
)

// resumeRoundLimit bounds the time one round of asking peers takes.
var resumeRoundLimit = 30 * time.Second

var errRunWaits = errors.New("a commit far above the last one waits for its turn")

// CertifiedBlockSource asks peers for a commit certificate of the block or of a
// descendant, and reports how many answered and whether one verified.
type CertifiedBlockSource func(ctx context.Context, number uint64, hash types.Hash) (answers int, certified bool)

// SetCertifiedSource installs the source for blocks that no stored header
// certifies (sync.Service.CertifiedByPeers). Call before Start.
func (f *DecideFollower) SetCertifiedSource(src CertifiedBlockSource) { f.certifiedBy = src }

// executedRun is the upper end of the executed blocks above the last commit.
type executedRun struct {
	committed, applied uint64
	committedHash      types.Hash
	top                []types.Hash // the highest ones from applied down, at most executedWindow
	certified          int          // index in top of the highest that a header certifies, or -1
}

func (r *executedRun) number(i int) uint64 { return r.applied - uint64(i) }

// lastCommit returns the block of the last commit, a nil number if its header is
// not here.
func lastCommit(tx kv.Getter) (types.Hash, *uint64) {
	last := rawdb.ReadHotStuffCommittedHead(tx)
	head := rawdb.ReadHeaderNumber(tx, last)
	if head == nil { // none yet: genesis or the block of a snapshot
		last = rawdb.ReadHeadBlockHash(tx)
		head = rawdb.ReadHeaderNumber(tx, last)
	}
	return last, head
}

// uncommittedRun returns the executed blocks above the last commit when they
// reach over the window, else nil.
func (f *DecideFollower) uncommittedRun(tx kv.Getter) (*executedRun, error) {
	applied, hash, ok, err := rawdb.ReadQMDBApplied(tx)
	if err != nil || !ok {
		return nil, err
	}
	last, head := lastCommit(tx)
	if head == nil || applied < *head+executedWindow {
		return nil, nil
	}
	r := &executedRun{committed: *head, committedHash: last, applied: applied, certified: -1}
	named := make(map[types.Hash]*QuorumCertificate)
	for cur := types.Hash(hash); len(r.top) < executedWindow; {
		n := r.number(len(r.top))
		h := rawdb.ReadHeader(tx, cur, n)
		if h == nil || n == *head {
			break
		}
		r.top = append(r.top, cur)
		if qc := named[cur]; qc != nil {
			if f.checkQC(qc).Verdict == syncanchor.Verified {
				r.certified = len(r.top) - 1
				break
			}
			delete(named, cur)
		}
		if _, qc := decodeSyncHeaderQC(h.Extra); qc != nil && named[qc.BlockHash] == nil {
			named[qc.BlockHash] = qc
		}
		cur = h.ParentHash
	}
	return r, nil
}

// resume commits the executed blocks above the last commit when they reach over
// the window. It reports whether nothing is left to do. ask allows it to ask
// peers.
func (f *DecideFollower) resume(ctx context.Context, ask bool) bool {
	d, ok := f.chain.(followerChainDB)
	if !ok || d.DB() == nil {
		return true
	}
	var r *executedRun
	if err := d.DB().View(ctx, func(tx kv.Tx) (err error) {
		r, err = f.uncommittedRun(tx)
		return err
	}); err != nil {
		log.Warn("hotstuff: follower could not read its executed blocks", "err", err)
		return false
	}
	if r == nil {
		return true
	}
	at, answers := r.certified, 0
	if at < 0 && ask && f.certifiedBy != nil {
		at, answers = f.askForRun(ctx, r)
	}
	if at < 0 {
		if !ask {
			log.Warn("hotstuff: no stored header certifies the blocks executed above the last commit, asking peers",
				"committed", r.committed, "applied", r.applied)
		} else if answers == 0 {
			if ctx.Err() == nil && f.noPeerLog.Due(types.Hash{}) {
				log.Warn("hotstuff: no peer to ask for a certificate of the blocks executed above the last commit",
					"committed", r.committed, "applied", r.applied)
			}
		} else {
			if f.askedInVain == 0 {
				f.answeredSince = time.Now()
			}
			f.askedInVain++
			f.answersInVain += answers
			if time.Since(f.answeredSince) >= resumeAlarmAfter && f.rare.Due(types.Hash{}) {
				log.Error("hotstuff: peers have no certificate for the blocks this follower executed above its last commit; it keeps asking, "+
					"but if the peers are up to date, this data directory must be synced again",
					"committed", r.committed, "applied", r.applied, "rounds", f.askedInVain, "answers", f.answersInVain)
			}
		}
		return false
	}
	if f.certifiedSplit() != nil {
		return false
	}
	f.runMu.Lock()
	defer f.runMu.Unlock()
	return f.commitRun(ctx, d.DB(), r, at) == nil
}

// askForRun asks peers for a certificate of the executed head, then of blocks
// ever further below it, and returns the index in r.top of a certified one or
// -1, and the number of answers. A round that the time ends goes on at the next
// block in the next one.
func (f *DecideFollower) askForRun(ctx context.Context, r *executedRun) (index, answers int) {
	ctx, cancel := context.WithTimeout(ctx, resumeRoundLimit)
	defer cancel()
	var at []int
	for i := 0; i < len(r.top); i = 2*i + 1 {
		at = append(at, i)
	}
	for range at {
		if ctx.Err() != nil {
			break
		}
		i := at[f.askNext%len(at)]
		f.askNext++
		n, certified := f.certifiedBy(ctx, r.number(i), r.top[i])
		answers += n
		if certified {
			return i, answers
		}
	}
	return -1, answers
}

// resumeAgain asks peers, at intervals that double, as long as blocks wait for a
// certificate.
func (f *DecideFollower) resumeAgain(now time.Time) {
	if f.resumed || now.Before(f.resumeDue) {
		return
	}
	f.resumed = f.resume(f.ctx, true)
	f.resumeWait = min(max(2*f.resumeWait, followerTipPollMin), followerTipPollMax)
	f.resumeDue = time.Now().Add(f.resumeWait)
}

// resumeStepFor is the number of blocks one commit of a run takes in.
func resumeStepFor(run uint64) uint64 {
	return min(max(resumeStep, run/resumeSteps), maxResumeStep)
}

// commitFar commits the certified block hash if it is executed and more than the
// window above the last commit, else it does nothing. One run goes at a time, and
// after a failed one the next waits; the error is errRunWaits then. A block that is
// not executed is only compared with the committed chain. Every commit comes by here, and
// once certificates name two chains none is made.
func (f *DecideFollower) commitFar(hash types.Hash) error {
	d, ok := f.chain.(followerChainDB)
	if !ok || d.DB() == nil {
		return nil
	}
	if err := f.certifiedSplit(); err != nil {
		return err
	}
	if !f.runMu.TryLock() {
		return errRunWaits
	}
	defer f.runMu.Unlock()
	var (
		r          *executedRun
		unexecuted error
	)
	if err := d.DB().View(f.ctx, func(tx kv.Tx) error {
		n := rawdb.ReadHeaderNumber(tx, hash)
		last, head := lastCommit(tx)
		if n == nil || head == nil || *n <= *head+executedWindow {
			return nil
		}
		applied, _, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil {
			return err
		}
		if ok && applied < *n {
			unexecuted = fmt.Errorf("block %d is not executed yet, the executed head is %d", *n, applied)
			return nil
		}
		r = &executedRun{committed: *head, committedHash: last, applied: *n, top: []types.Hash{hash}}
		return nil
	}); err != nil {
		return err
	}
	if unexecuted != nil {
		if err := f.placeFar(hash, time.Now()); err != nil {
			return err
		}
		return unexecuted
	}
	if r == nil {
		return nil
	}
	if time.Now().Before(f.runDue) {
		return errRunWaits
	}
	err := f.commitRun(f.ctx, d.DB(), r, 0)
	if err != nil {
		f.runDue = time.Now().Add(runRetryEvery)
	}
	return err
}

// placeFar returns the conflict of hash with the committed chain, if the chain shows
// one. It looks at one block at intervals of runRetryEvery at least, as it reads the
// headers of the whole distance. Caller must hold f.runMu.
func (f *DecideFollower) placeFar(hash types.Hash, now time.Time) error {
	lc, ok := f.chain.(CommitLineageChecker)
	if !ok || now.Sub(f.placed[hash]) < runRetryEvery {
		return nil
	}
	if f.placed == nil || len(f.placed) >= 2*decideFollowerMaxPending {
		f.placed = make(map[types.Hash]time.Time)
	}
	f.placed[hash] = now
	if _, err := lc.CommitLineage(hash); isCommitConflict(err) {
		return err
	}
	return nil
}

// commitRun commits the certified block r.top[at] and, in steps before it, its
// ancestors above the last commit. The run must lead down to that commit: its
// headers are compared before the first step. A failure is logged here. Caller must
// hold f.runMu.
func (f *DecideFollower) commitRun(ctx context.Context, db kv.RoDB, r *executedRun, at int) error {
	type target struct {
		number uint64
		hash   types.Hash
	}
	from, to, hash := r.committed, r.number(at), r.top[at]
	if to-from > maxResumeWalk {
		if f.rare.Due(r.committedHash) {
			log.Error("hotstuff: follower has executed too many blocks above its last commit and cannot commit them; this data directory must be synced again",
				"committed", from, "certified", to)
		}
		return fmt.Errorf("%d blocks above the last commit are too many", to-from)
	}
	step := resumeStepFor(to - from)
	targets := []target{{to, hash}}
	err := db.View(ctx, func(tx kv.Tx) error {
		cur := hash
		for n := to; n > from; n-- {
			if n != to && (n-from)%step == 0 {
				targets = append(targets, target{n, cur})
			}
			if n%1024 == 0 && ctx.Err() != nil {
				return ctx.Err()
			}
			h := rawdb.ReadHeader(tx, cur, n)
			if h == nil {
				return fmt.Errorf("the header of block %d %x is missing", n, cur[:8])
			}
			cur = h.ParentHash
		}
		if cur != r.committedHash {
			return &consensus.ConflictingCommitError{
				Target: hash, TargetNumber: to, Height: from, Committed: r.committedHash, Incoming: cur,
				CommittedHead: r.committedHash, CommittedHeadNumber: from,
			}
		}
		return nil
	})
	if err == nil {
		log.Info("hotstuff: follower commits the blocks it has executed above its last commit",
			"from", from, "to", to, "steps", len(targets))
	}
	for i := len(targets) - 1; i >= 0 && err == nil; i-- {
		if err = ctx.Err(); err != nil {
			break
		}
		if err = f.chain.CommitToCanonical(targets[i].hash); err == nil {
			log.Info("hotstuff: follower committed a step of its executed blocks",
				"number", targets[i].number, "hash", targets[i].hash, "stepsLeft", i)
		}
	}
	var ce *consensus.ConflictingCommitError
	switch {
	case ctx.Err() != nil: // the node stops
	case errors.As(err, &ce):
		f.logConflict(ce, hash)
	case err != nil && f.rare.Due(r.committedHash):
		log.Error("hotstuff: follower could not commit its executed blocks", "committed", from, "certified", to, "err", err)
	}
	return err
}
