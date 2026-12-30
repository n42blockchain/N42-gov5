// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"time"

	"github.com/n42blockchain/N42/common/block"
	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// ErrBuildPassed ends a leader build whose parent the committed chain passed.
// The block would compete with a committed one.
var ErrBuildPassed = errors.New("the committed chain passed the parent of this build")

// metricForkedFromApplied counts the ERROR "CONSENSUS STATE FORKED FROM APPLIED
// CHAIN": consensus named a branch that would revert a committed block. It is
// another alarm than hotstuff_committed_head_forked_total, which counts verified
// commits on different chains in the consensus engine.
//
// It counts refusals, not incidents: one build can give two, at the align and at
// the import of its parent, and a block queued with authority gives one at each
// retry. Without a conflict the line comes when
//   - the member started with a lock older than a commit that was in the database
//     before the first trigger;
//   - a block beside the parent was committed between the leader gate and the
//     miner's trigger, which each read the committed head;
//   - a block queued with authority, or fetched for a late proposal, is imported
//     after its sibling was committed, and its view isn't below the sibling's or
//     isn't known (lateProposal).
//
// The comparison of committed heads that the line asks for tells these from a fork.
var metricForkedFromApplied = prometheus.GetOrCreateCounter("chain_forked_from_applied_total", false)

// metricBuildPassed counts the builds, speculative ones too, that end quietly
// here or in the leader gate (hotstuff.Service.parentPassed).
var metricBuildPassed = prometheus.GetOrCreateCounter("leader_build_passed_total", false)

// leaderBuild is the build for which the applied state is moved now.
type leaderBuild struct {
	parent types.Hash
	base   rawdb.CommittedBase
}

// passed reports whether the committed chain passed the parent of the build, and
// logs by which block. A nil build, which is an import, never passes. The log does
// not name the lock or the view that this member leads: the chain knows neither.
func (b *leaderBuild) passed(tx kv.Tx) bool {
	if b == nil {
		return false
	}
	by, ok := rawdb.ReadParentPassed(tx, b.parent, b.base)
	if !ok {
		return false
	}
	var view uint64
	if h := rawdb.ReadHeader(tx, by.Hash, by.Number); h != nil {
		view, _ = deferredHeaderView(h.Extra)
	}
	metricBuildPassed.Inc()
	log.Info("leader build ends: a block committed meanwhile passed its parent",
		"parent", b.parent, "committedHeight", by.Number, "committedBlock", by.Hash, "committedView", view)
	return true
}

// CommittedBase is the committed head as the base of a build asked for now.
func (bc *BlockChain) CommittedBase() (base rawdb.CommittedBase) {
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error { base = rawdb.ReadCommittedBase(tx); return nil })
	return base
}

// lockForBuild takes the chain lock for b. The returned function gives it back.
func (bc *BlockChain) lockForBuild(b *leaderBuild) func() {
	// S11: the lock a leader build shares with import and write; see
	// AlignAppliedBranch.
	if buildStallDiagEnabled {
		t0 := time.Now()
		bc.lock.Lock()
		bc.buildStallLockWaitNs.Add(int64(time.Since(t0)))
	} else {
		bc.lock.Lock()
	}
	bc.leaderBuild = b
	return func() {
		bc.leaderBuild = nil
		bc.lock.Unlock()
	}
}

// AlignForBuild is AlignAppliedBranch for a leader build on parent, which is at
// number. It returns ErrBuildPassed if the committed chain passed the parent.
func (bc *BlockChain) AlignForBuild(number uint64, parent types.Hash, base rawdb.CommittedBase) error {
	defer bc.lockForBuild(&leaderBuild{parent: parent, base: base})()
	return bc.unwindForReimport(number+1, parent, true)
}

// ImportBuildParent is InsertChainAuthorized for the parent of a leader build. It
// returns ErrBuildPassed, and leaves the block alone, if the committed chain
// passed it.
func (bc *BlockChain) ImportBuildParent(parent block.IBlock, base rawdb.CommittedBase) error {
	b := &leaderBuild{parent: parent.Hash(), base: base}
	defer bc.lockForBuild(b)()
	passed := false
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error { passed = b.passed(tx); return nil }); err != nil {
		return err
	}
	if passed {
		return ErrBuildPassed
	}
	_, err := bc.insertChainNoted([]block.IBlock{parent}, true)
	return err
}

// lateProposal reports whether the block that is imported at height n was proposed
// in a lower view than the committed block there. n is at or below the committed head.
func (bc *BlockChain) lateProposal(tx kv.Tx, n uint64) bool {
	h, ok := bc.importing.(*block.Header)
	if !ok || h == nil {
		return false
	}
	hash, err := rawdb.ReadCanonicalHash(tx, n)
	if err != nil {
		return false
	}
	committed := rawdb.ReadHeader(tx, hash, n)
	if committed == nil {
		return false
	}
	own, ok := deferredHeaderView(h.Extra)
	view, known := deferredHeaderView(committed.Extra)
	return ok && known && own < view
}

// refuseCommittedRevert is the end of a branch switch that would revert a
// committed block, with the fields of the ERROR line. A leader build that the
// committed chain passed ends quietly, and a late proposal gives a warning;
// anything else that comes from consensus gives the alarm.
func (bc *BlockChain) refuseCommittedRevert(tx kv.Tx, n uint64, refused error, fields ...interface{}) error {
	if bc.leaderBuild.passed(tx) {
		return ErrBuildPassed
	}
	if bc.lateProposal(tx, n) {
		log.Warn("refusing a proposal that is older than the committed block at its height", fields...)
		return refused
	}
	metricForkedFromApplied.Inc()
	// Loud, not silent. When this fires for a CONSENSUS-authorized switch, the
	// node's consensus state and its applied chain have forked and block
	// production is wedged permanently — the failure that stopped a whole 7-node
	// fleet, visible only as a miner runLoop error. Name the condition and the
	// remedy here, where the condition is actually detected.
	log.Error("CONSENSUS STATE FORKED FROM APPLIED CHAIN: refusing to revert a committed block. "+
		"The consensus-mandated parent is on a branch that would roll back an already-committed "+
		"block, so this node cannot build or import on it and will stop producing. This normally "+
		"means the persisted HotStuff state points at a branch this node never applied. "+consensus.ForkedMemberAction+
		" Equal committed heads mean no fork; the node can be started again.",
		fields...)
	return refused
}
