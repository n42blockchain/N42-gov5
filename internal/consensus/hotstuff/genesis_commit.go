// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Genesis as the last commit of a member that restarts before the first one, profile 1 only
// (ruling 60 point 1, the start rule).
//
// Blocks may have been executed, and built on, without a commit. So the head need not be
// genesis: it is enough that its headers lead down to genesis and none of them carries a
// CommitQC. The vote record has to be whole as far as the disk can tell, its last commit
// genesis, and there is neither a marker nor a block joined at. What is missing or cannot be
// read is not known, and the member waits for a verified commit.
//
// A vote floor above 0 stands for a record that was lost, whoever gave the floor, and it is
// kept in the record. Such a member does not know that nothing was committed.

package hotstuff

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// uncommittedChainReader is a CommittedChainReader that can tell a chain without any commit.
type uncommittedChainReader interface {
	// OnlyGenesisCommitted reports whether nothing here shows a commit above genesis. An
	// error says that it is not known.
	OnlyGenesisCommitted() (bool, error)
}

// genesisIsLastCommit is the start rule. A member that abstains signs nothing whatever it
// says (abstain.go). Caller must hold e.mu.
func (e *ConsensusEngine) genesisIsLastCommit() (bool, error) {
	if e.profile1() && (e.voteFloor != 0 || e.persistedCommitted.View != 0) {
		return false, nil
	}
	return e.onlyGenesisCommitted()
}

// onlyGenesisCommitted asks the chain. Caller must hold e.mu.
func (e *ConsensusEngine) onlyGenesisCommitted() (bool, error) {
	if c, ok := e.ch.chain.(uncommittedChainReader); ok && e.profile1() {
		return c.OnlyGenesisCommitted()
	}
	return e.ch.chain.AtGenesis()
}

// OnlyGenesisCommitted implements uncommittedChainReader: no marker, no block joined at, and
// both the head block and the last executed one are genesis or lead to it by headers without
// a CommitQC.
func (c *DBCommittedChain) OnlyGenesisCommitted() (only bool, err error) {
	err = c.db.View(c.ctx, func(tx kv.Tx) error {
		if raw, err := rawdb.ReadHotStuffCommittedHeadRaw(tx); err != nil || len(raw) != 0 {
			return err
		}
		if _, joined, err := rawdb.ReadSnapshotBounds(tx); err != nil || joined {
			return err
		}
		genesis, err := rawdb.ReadCanonicalHash(tx, 0)
		if err != nil {
			return err
		}
		if genesis == (types.Hash{}) {
			return errors.New("the row of genesis is missing")
		}
		heads := []types.Hash{rawdb.ReadHeadBlockHash(tx)}
		if heads[0] == (types.Hash{}) {
			return errors.New("the head block is not known")
		}
		if _, executed, ok, err := rawdb.ReadQMDBApplied(tx); err != nil {
			return err
		} else if ok && types.Hash(executed) != heads[0] {
			heads = append(heads, executed)
		}
		for _, h := range heads {
			if ok, err := uncommittedDownTo(tx, h, genesis); err != nil || !ok {
				return err
			}
		}
		only = true
		return nil
	})
	return only && err == nil, err
}

// uncommittedDownTo reports whether the headers lead from h down to genesis and none of
// them carries a CommitQC.
func uncommittedDownTo(tx kv.Tx, h, genesis types.Hash) (bool, error) {
	for steps := 0; h != genesis; steps++ {
		if steps > chMaxWalk {
			return false, fmt.Errorf("more than %d blocks above genesis without a commit", chMaxWalk)
		}
		n := rawdb.ReadHeaderNumber(tx, h)
		if n == nil {
			return false, fmt.Errorf("the header of block %x is missing", h)
		}
		hdr := rawdb.ReadHeader(tx, h, *n)
		if hdr == nil || block.CopyHeader(hdr).Hash() != h {
			return false, fmt.Errorf("the header %d of block %x is missing or not its own", *n, h)
		}
		if *n == 0 {
			return false, nil // another genesis
		}
		_, qc, _, err := decodeProfile1Extra(hdr.Extra)
		if err != nil {
			return false, fmt.Errorf("the header %d of block %x: %w", *n, h, err)
		}
		if qc != nil {
			return false, nil
		}
		h = hdr.ParentHash
	}
	return true, nil
}
