// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// What the disk guard (cmd/n42) asks of a node. None of these waits for the
// disk; ConsensusHeight and ConsensusView may wait for a lock.

package node

// SigningValidator reports whether this node holds a HotStuff consensus key.
func (n *Node) SigningValidator() bool {
	hs, ok := resolveHotStuffEngine(n.engine)
	return ok && hs.HasSigningKey()
}

// LatchSigningForDisk stops all consensus signing until the process ends.
func (n *Node) LatchSigningForDisk() {
	if hs, ok := resolveHotStuffEngine(n.engine); ok {
		hs.LatchDiskSpace()
	}
}

// ForkEvidenceUnwritten reports whether evidence of a fork is held and not yet on disk.
func (n *Node) ForkEvidenceUnwritten() bool {
	svc := n.guardedService.Load()
	return svc != nil && svc.EvidenceUnwritten()
}

// ConsensusHeight is the number of the current block, 0 without one.
func (n *Node) ConsensusHeight() uint64 {
	if bc := n.BlockChain(); bc != nil {
		if b := bc.CurrentBlock(); b != nil {
			return b.Number64().Uint64()
		}
	}
	return 0
}

// ConsensusView is the current HotStuff view, 0 without an engine.
func (n *Node) ConsensusView() uint64 {
	if hs, ok := resolveHotStuffEngine(n.engine); ok {
		if e := hs.Engine(); e != nil {
			return uint64(e.CurrentView())
		}
	}
	return 0
}
