// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"fmt"
	"sync"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// A follower compares each block just before it is executed, as a member does
// (pulled_blocks.go), with the highest certified block above its last commit whose header
// is here. A block beside it is refused. Blocks are compared by hash and height only.
//
// Verified certificates of blocks on two chains, or a certified range beside a certified
// block, are two commits. Which one is the right one can't be told here, so the follower
// executes and commits nothing more, and its finalized block stays. There is no halt file,
// as it signs nothing: a start finds it again as soon as both certificates are here, and
// the one of the executed chain is read from the stored headers.

// followerGate is what a follower knows of the certified blocks. mu may be held while the
// database is read; the chain is not called with it held.
type followerGate struct {
	mu      sync.Mutex
	blocks  pulledBlocks
	settled map[types.Hash]struct{} // certified, at or below the last commit and on its chain
	split   *consensus.ConflictingCommitError
}

// certifiedBlock is a certified block whose header is here.
type certifiedBlock struct {
	hash types.Hash
	num  uint64
}

func storedLink(tx kv.Getter) linkOf {
	return func(h types.Hash) (uint64, types.Hash, bool) {
		n := rawdb.ReadHeaderNumber(tx, h)
		if n == nil {
			return 0, types.Hash{}, false
		}
		hdr := rawdb.ReadHeader(tx, h, *n)
		if hdr == nil {
			return 0, types.Hash{}, false
		}
		return *n, hdr.ParentHash, true
	}
}

// certifiedHashes are the blocks named by a verified certificate.
func (n *namedBlocks) certifiedHashes() []types.Hash {
	n.mu.Lock()
	defer n.mu.Unlock()
	hashes := make([]types.Hash, 0, len(n.certified))
	for h := range n.certified {
		hashes = append(hashes, h)
	}
	return hashes
}

// highestCertified returns the highest certified block above the last commit, a zero number
// if there is none, and compares the others and the last commit with it. A difference is
// recorded in g.split. Caller must hold g.mu.
func (g *followerGate) highestCertified(tx kv.Getter, certified []types.Hash) (high certifiedBlock, err error) {
	last, head := lastCommit(tx)
	if head == nil {
		return high, nil
	}
	if len(g.settled) > 2*maxNamedBlocks {
		g.settled = nil
	}
	open := []certifiedBlock{{last, *head}}
	for _, h := range certified {
		if _, ok := g.settled[h]; ok {
			continue
		}
		n, _, ok := storedLink(tx)(h)
		if !ok {
			continue
		}
		if n > *head {
			open = append(open, certifiedBlock{h, n})
			if n > high.num {
				high = certifiedBlock{h, n}
			}
			continue
		}
		own, err := rawdb.ReadCanonicalHash(tx, n)
		if err != nil {
			return high, err
		}
		if own == (types.Hash{}) {
			continue // below a snapshot
		}
		if own != h {
			g.found(certifiedBlock{last, *head}, n, own, h, h)
			return high, nil
		}
		if g.settled == nil {
			g.settled = make(map[types.Hash]struct{})
		}
		g.settled[h] = struct{}{}
	}
	if high.num == 0 {
		return high, nil
	}
	for _, c := range open {
		if on, shown := g.blocks.commitAt(storedLink(tx), high.hash, high.num, c.num); shown && on != c.hash {
			g.found(c, c.num, c.hash, on, high.hash)
			return high, nil
		}
	}
	return high, nil
}

// found records that the chain of the certified block top has the block got at a height
// where the certified block c has want. Caller must hold g.mu.
func (g *followerGate) found(c certifiedBlock, at uint64, want, got, top types.Hash) {
	g.split = &consensus.ConflictingCommitError{
		Target: top, Height: at, Committed: want, Incoming: got, CommittedHead: c.hash, CommittedHeadNumber: c.num,
	}
	log.Error("hotstuff: verified certificates name blocks on two chains; this follower executes and commits nothing more, its finalized block stays",
		"certifiedBlock", c.hash, "certifiedNumber", c.num, "number", at, "own", want, "other", got, "otherCertifiedBlock", top,
		"executed", g.blocks.String())
}

// certifiedSplit compares the certified blocks with one another and returns the difference
// if they are on two chains.
func (f *DecideFollower) certifiedSplit() error {
	d, ok := f.chain.(followerChainDB)
	if !ok || d.DB() == nil {
		return nil
	}
	g := &f.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.split == nil {
		if err := d.DB().View(context.Background(), func(tx kv.Tx) error {
			_, err := g.highestCertified(tx, f.named.certifiedHashes())
			return err
		}); err != nil {
			return err
		}
	}
	if g.split != nil {
		return g.split
	}
	return nil
}

// noteExecuted takes up the highest certificate in the headers of the blocks executed above
// the last commit.
func (f *DecideFollower) noteExecuted() {
	d, ok := f.chain.(followerChainDB)
	if !ok || d.DB() == nil {
		return
	}
	if err := d.DB().View(context.Background(), func(tx kv.Tx) error {
		n, applied, ok, err := rawdb.ReadQMDBApplied(tx)
		_, head := lastCommit(tx)
		if err != nil || !ok || head == nil {
			return err
		}
		h := types.Hash(applied)
		for steps := 0; n > *head && steps < executedWindow; steps++ {
			hdr := rawdb.ReadHeader(tx, h, n)
			if hdr == nil {
				return nil
			}
			if _, qc := decodeSyncHeaderQC(hdr.Extra); qc != nil && f.checkQC(qc).Verdict == syncanchor.Verified {
				f.note(qc)
				return nil
			}
			h, n = hdr.ParentHash, n-1
		}
		return nil
	}); err != nil {
		log.Warn("hotstuff: follower could not read the headers of its executed blocks", "err", err)
	}
}

// NoteCertifiedRange implements sync.CertifiedRangeTaker.
func (f *DecideFollower) NoteCertifiedRange(hashes []types.Hash, _ types.Hash) {
	f.gate.mu.Lock()
	defer f.gate.mu.Unlock()
	f.gate.blocks.noteCertified(hashes, namedCert{}, nil)
}

// MayExecuteBlock is the chain's execute gate: nil lets the block through.
func (f *DecideFollower) MayExecuteBlock(header block.IHeader) error {
	hdr, ok := header.(*block.Header)
	d, hasDB := f.chain.(followerChainDB)
	if !ok || hdr == nil || !hasDB || d.DB() == nil || hdr.Number == nil || !hdr.Number.IsUint64() || hdr.Number.IsZero() {
		return nil // refused by the import
	}
	h, num := block.CopyHeader(hdr).Hash(), hdr.Number.Uint64()
	g := &f.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	var beside error
	if g.split == nil {
		if err := d.DB().View(context.Background(), func(tx kv.Tx) error {
			high, err := g.highestCertified(tx, f.named.certifiedHashes())
			if err != nil || g.split != nil || high.num == 0 {
				return err
			}
			at, want, got, err := g.blocks.compare(storedLink(tx), high.hash, high.num, h, hdr.ParentHash, num)
			if beside = err; err == nil || got == (types.Hash{}) {
				return nil
			}
			if top := g.blocks.certifiedTop(h); top != (types.Hash{}) {
				g.found(high, at, want, got, top)
			} else if g.blocks.sayOnce(high.hash, got) {
				log.Warn("hotstuff: a block's chain is beside a certified block, it is not executed",
					"certifiedBlock", high.hash, "certifiedNumber", high.num, "number", at, "block", got)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("%w: compare with the certified blocks: %w", consensus.ErrInternal, err)
		}
	}
	if g.split != nil {
		return fmt.Errorf("%w: %w", consensus.ErrMemberHalted, g.split)
	}
	if beside == nil {
		g.blocks.add(h, hdr.ParentHash, num)
	}
	return beside
}
