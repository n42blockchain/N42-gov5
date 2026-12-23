// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"fmt"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
)

var errNoTestNetwork = errors.New("no network in this test")

type noNetwork struct{}

func (noNetwork) SubscribeToTopic(string, ...pubsub.SubOpt) (*pubsub.Subscription, error) {
	return nil, errNoTestNetwork
}

// A node without a consensus engine that starts with executed blocks far above its
// last commit goes on with the next block. The last commit needs no certificate
// of its own.
func TestFollowerRestartsAboveItsCommit(t *testing.T) {
	const committed = 20
	c := buildCupChain(t, 330)
	for _, gap := range []int{200, 256, 257, 300} {
		t.Run(fmt.Sprint(gap), func(t *testing.T) {
			dir := cupScratch(t, "n")
			n := cupOpen(t, dir, c)
			top := committed + gap
			for i, b := range c.blocks[:top] {
				n.insert(t, b)
				if i == committed-1 {
					if err := n.bc.CommitToCanonical(b.Hash()); err != nil {
						t.Fatal(err)
					}
				}
			}
			n.bc.Close()
			n.db.Close()

			n = cupOpen(t, dir, c)
			n.bc.revertSpeculativeOnStartup()
			f, err := hotstuff.NewDecideFollower(c.hs, n.bc, noNetwork{},
				hotstuff.H2V4ChainIdentity{ChainID: c.cfg.ChainID.Uint64(), GenesisHash: c.genesis.Hash()})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Start(); !errors.Is(err, errNoTestNetwork) {
				t.Fatal(err)
			}
			t.Cleanup(f.Stop)
			at, head := int(n.bc.CurrentBlock().Number64().Uint64()), 0
			applied, _ := cupApplied(t, n)
			if head = int(applied); head-at >= 256 {
				t.Fatalf("applied %d, committed %d", head, at)
			}
			// What a catch-up does from the last commit.
			for _, b := range c.blocks[at : top+10] {
				if _, err := n.bc.InsertChainAuthorized([]block.IBlock{b}); err != nil {
					t.Fatalf("block %d: %v", b.Number64().Uint64(), err)
				}
			}
			last := c.blocks[top+9]
			if applied, h := cupApplied(t, n); int(applied) != top+10 || h != last.Hash() {
				t.Fatalf("applied %d, want %d", applied, top+10)
			}
			if err := n.bc.CommitToCanonical(last.Hash()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
