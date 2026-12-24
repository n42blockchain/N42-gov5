// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"github.com/n42blockchain/N42/common/block"
)

// SetExecuteGate installs may, which is asked about each block just before it is executed,
// whatever road it came by: a push, a fetch by hash, the future queue, a pulled range, one
// by one or pipelined, a side chain, and a block built here before its state is written. On
// an error neither the block nor the state of its parent is touched, and the import returns
// the error; it is no fault of the block. may runs with the chain lock held and must not
// wait for the chain. Nil takes the gate away.
//
// Every function that executes a block or writes a built one has to ask
// (TestEveryRoadAsksTheGate).
func (bc *BlockChain) SetExecuteGate(may func(header block.IHeader) error) {
	if may == nil {
		bc.executeGate.Store(nil)
		return
	}
	bc.executeGate.Store(&may)
}

// mayExecute asks the gate about blk. Caller holds bc.lock.
func (bc *BlockChain) mayExecute(blk block.IBlock) error {
	may := bc.executeGate.Load()
	if may == nil {
		return nil
	}
	if n := blk.Number64(); n != nil && bc.qmdbEnabled && bc.HasAppliedBlock(blk.Hash(), n.Uint64()) {
		return nil // executed before
	}
	return (*may)(blk.Header())
}
