// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"context"
	"fmt"

	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
)

// takeVoidViews puts the void views of the chain (--consensus.void-views, or the ones
// this data directory has already) in force, before a stored block is executed or
// anything is taken from the network. Every profile-1 node has them, with a key or
// without.
func (n *Node) takeVoidViews() error {
	var given *hotstuff.VoidViews
	if s := n.config.NodeCfg.ConsensusVoidViews; s != "" {
		v, err := hotstuff.ParseVoidViews(s)
		if err != nil {
			return err
		}
		given = &v
	}
	hs, ok := resolveHotStuffEngine(n.engine)
	if !ok || n.config.ChainCfg == nil || !n.config.ChainCfg.IsProfile1() {
		if given != nil {
			return fmt.Errorf("%w: this is no profile-1 chain", hotstuff.ErrVoidViews)
		}
		return nil
	}
	var v *hotstuff.VoidViews
	var head hotstuff.VoidHead
	if err := n.db.Update(context.Background(), func(tx kv.RwTx) error {
		a, err := snapshotjoin.ReadStoredAnchor(tx)
		if err != nil {
			return err
		}
		if a == nil {
			a = &snapshotjoin.Anchor{}
		}
		v, head, err = hotstuff.TakeVoidViews(tx, given, a.QC, a.Headers)
		return err
	}); err != nil || v == nil {
		return err
	}
	log.Info(fmt.Sprintf("void views %d to %d after head %d:%#x", v.Low+1, v.High, v.Number, v.Hash[:]))
	switch head {
	case hotstuff.VoidHeadBelow:
		log.Warn(fmt.Sprintf("void views: head %d is below this store and was not checked", v.Number))
	case hotstuff.VoidHeadNotHere:
		log.Warn(fmt.Sprintf("void views: head %d or its CommitQC is not here", v.Number))
	}
	hs.SetVoidViews(*v, head != hotstuff.VoidHeadNotHere, func(error) {
		// The line that names the values is written already.
		if err := n.Close(); err != nil {
			log.Error("Stop the node over wrong void views", "err", err)
		}
	})
	bc, ok := n.blockChain.(*internal.BlockChain)
	if !ok {
		return fmt.Errorf("%w: concrete blockchain unavailable", hotstuff.ErrVoidViews)
	}
	bc.SetHeaderRefusal(hs.RefusesHeader)
	return nil
}
