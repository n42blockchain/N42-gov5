// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal/blspool"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/params"
)

// MemberChain is a chain of n committed blocks and the block after them, with the keys
// of its four validators.
type MemberChain struct {
	Blocks   []*block.Block // block i+1
	Next     *block.Block   // carries no commit certificate
	Identity hotstuff.H2V4ChainIdentity
	later    uint64 // how many views Next comes later (Later)
	c        *cupChain
	b        *p1Builder
	// keys is the pool of every engine of the chain: to derive it takes seconds. It has a lock
	// of its own, and no test changes it.
	keys *blspool.Pool
}

func NewMemberChain(t *testing.T, n int) *MemberChain {
	c := buildCupChain(t, n)
	m := &MemberChain{Blocks: c.blocks, c: c,
		Identity: hotstuff.H2V4ChainIdentity{ChainID: c.cfg.ChainID.Uint64(), GenesisHash: c.genesis.Hash()}}
	m.keys = m.pool(t)
	m.b = &p1Builder{t: t, cfg: c.cfg, hs: c.hs, pool: m.keys, sks: v1SecretKeys(t), identity: m.Identity,
		signer: transaction.LatestSignerForChainID(c.cfg.ChainID), omitQC: map[uint64]bool{uint64(n) + 1: true}}
	m.Next = m.childAViewLater(n)
	return m
}

// childAViewLater is a block on block n, two views above it: views are heights in the
// chain, and child reads the parent's view from its extra.
func (m *MemberChain) childAViewLater(n int) *block.Block { return m.childInView(n, n+2) }

func (m *MemberChain) childInView(n, view int) *block.Block {
	last := m.Blocks[n-1].Header().(*block.Header)
	parent := block.CopyHeader(last)
	parent.Extra[4], parent.Extra[5] = byte(view-1), byte((view-1)>>8)
	parent.SetHash(last.Hash())
	return m.b.child(parent, m.c.results[n-1], nil)
}

// LaterViews is how many views Next of Later comes later, with the same leader.
const LaterViews = 4

// Later is the chain with Next of a later view. The certificate that Next is proposed on is
// then not of the view after the last block's, which is free for the commit of another
// block: one view has one certified block.
func (m *MemberChain) Later() *MemberChain {
	c := *m
	c.later = LaterViews
	c.Next = m.childInView(len(m.Blocks), len(m.Blocks)+2+LaterViews)
	return &c
}

// Refused is a block on the last one that names another result of it, and a block on that.
func (m *MemberChain) Refused() (refused, above *block.Block) {
	n := len(m.Blocks)
	r := m.c.results[n-1]
	r.GasUsed++
	refused = m.c.b.child(m.Blocks[n-1].Header().(*block.Header), r, nil)
	return refused, m.c.b.child(refused.Header().(*block.Header), m.c.results[n-1], nil)
}

// Short is the chain before its block n+1, which is Next then. The rest is above it.
func (m *MemberChain) Short(n int) (short *MemberChain, above []*block.Block) {
	c, s := *m.c, *m
	c.blocks = m.Blocks[:n]
	s.c, s.Blocks, s.Next = &c, c.blocks, m.Blocks[n]
	return &s, m.Blocks[n+1:]
}

// Sibling is a block beside Next that no member takes.
func (m *MemberChain) Sibling(i int) *block.Block {
	n := len(m.Blocks)
	r := m.c.results[n-1]
	r.GasUsed += uint64(1000 + i)
	return m.c.b.child(m.Blocks[n-1].Header().(*block.Header), r, nil)
}

// StoreResult writes the result of the last block, a wrong one or the true one.
func (m *MemberChain) StoreResult(t *testing.T, bc *BlockChain, wrong bool) {
	t.Helper()
	n := len(m.Blocks)
	r := m.c.results[n-1]
	if wrong {
		r.GasUsed++
	}
	if err := bc.ChainDB.Update(context.Background(), func(tx kv.RwTx) error {
		return rawdb.WriteExecutedResult(tx, m.Blocks[n-1].Hash(), r)
	}); err != nil {
		t.Fatal(err)
	}
}

// RefusedForTest reports how many blocks are kept as refused, and whether h is with its body.
func (bc *BlockChain) RefusedForTest(h types.Hash) (n int, body bool) {
	list, _ := bc.refused.all()
	for _, b := range list {
		body = body || b.hash == h && b.blk != nil
	}
	return len(list), body
}

// Beside is another block at height n, on the same parent as the committed one.
func (m *MemberChain) Beside(n int) *block.Block { return m.childAViewLater(n - 1) }

func (m *MemberChain) pool(t *testing.T) *blspool.Pool {
	cp := m.c.cfg.HotStuff.CommitteePool
	seed, err := hexutil.Decode(cp.SeedHex)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := blspool.NewSimulatedPool(blspool.PoolConfig{Seed: [32]byte(seed), PoolSize: cp.PoolSize, CommitteeSize: cp.CommitteeSize, RampBlocks: cp.RampBlocks})
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

// engine is the engine of validator 0.
func (m *MemberChain) engine(t *testing.T) *hotstuff.HotStuff {
	cfg := m.c.cfg
	hs := hotstuff.New(cfg.HotStuff, cfg)
	hs.SetCommitteeEvidence(m.keys, nil)
	hs.SetRewardFunc(func(*params.ChainConfig, *state.IntraBlockState, *block.Header, consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
		return nil, nil, nil
	})
	hs.Authorize(types.HexToAddress(cfg.HotStuff.Validators[0].Address), m.b.sks[0])
	if err := hs.InitEngineFromConfig(); err != nil {
		t.Fatal(err)
	}
	if err := hs.EnableH2V4(m.Identity); err != nil {
		t.Fatal(err)
	}
	return hs
}

// Dir is the directory of a chain that executed the first n blocks and committed those at
// the heights commits.
func (m *MemberChain) Dir(t *testing.T, n int, commits ...int) string {
	dir := cupScratch(t, "n")
	node := cupOpen(t, dir, m.c)
	for i, b := range m.Blocks[:n] {
		node.insert(t, b)
		if slices.Contains(commits, i+1) {
			if err := node.bc.CommitToCanonical(b.Hash()); err != nil {
				t.Fatal(err)
			}
		}
	}
	node.bc.Close()
	node.db.Close()
	return dir
}

// OpenDir opens a directory of Dir. The caller closes chain and database.
func (m *MemberChain) OpenDir(t *testing.T, dir string) (*BlockChain, kv.RwDB, *hotstuff.HotStuff) {
	c := *m.c
	c.hs = m.engine(t)
	n := cupOpen(t, dir, &c)
	return n.bc, n.db, c.hs
}

// Fork is another block at height n and a child of it.
func (m *MemberChain) Fork(t *testing.T, n int) (beside, child *block.Block) {
	return m.ForkLater(t, n, 1)
}

// ForkLater is Fork with the child that many views after the block.
func (m *MemberChain) ForkLater(t *testing.T, n int, views byte) (beside, child *block.Block) {
	node := cupOpen(t, cupScratch(t, "f"), m.c)
	for _, b := range m.Blocks[:n-1] {
		node.insert(t, b)
	}
	saved := m.b.omitQC
	defer func() { m.b.omitQC = saved }()
	m.b.omitQC = map[uint64]bool{uint64(n): true, uint64(n) + 1: true}
	beside = m.Beside(n)
	res := node.insert(t, beside)
	parent := block.CopyHeader(beside.Header().(*block.Header))
	parent.Extra = slices.Clone(parent.Extra)
	parent.Extra[4] += views - 1 // child reads its parent's view there
	parent.SetHash(beside.Hash())
	child = m.b.child(parent, res, nil)
	node.bc.Close()
	node.db.Close()
	return beside, child
}

// Open returns the chain on disk that executed and committed the blocks and then lost
// what miss says, and the engine of validator 0.
func (m *MemberChain) Open(t *testing.T, miss MissingHeaders) (*BlockChain, kv.RwDB, *hotstuff.HotStuff) {
	c := *m.c
	c.hs = m.engine(t)
	bc := openMissingHeaders(t, &c, miss)
	return bc, bc.ChainDB, c.hs
}

// CommitQC and PrepareQC are certificates of three validators.
func (m *MemberChain) CommitQC(view uint64, h types.Hash) *hotstuff.QuorumCertificate {
	return m.b.commitQC(view, h, 1, 2, 3)
}

func (m *MemberChain) PrepareQC(view uint64, h types.Hash) hotstuff.QuorumCertificate {
	msg := hotstuff.H2V4VoteSigningMessage(m.Identity, view, h)
	var sigs []bls.Signature
	for _, i := range []int{1, 2, 3} {
		sigs = append(sigs, m.b.sks[i].Sign(msg))
	}
	return hotstuff.QuorumCertificate{View: view, BlockHash: h,
		AggregateSignature: bls.AggregateSignatures(sigs).Marshal(), Signers: []bool{false, true, true, true}}
}

// Propose is the proposal of Next in its view, n+2 or that of Later, on a certificate of its parent of the
// view before.
func (m *MemberChain) Propose() *hotstuff.Proposal {
	return m.ProposeBlock(uint64(len(m.Blocks))+2+m.later, m.Next)
}

// ProposeBlock is the proposal of b in view, on a certificate of its parent of the view
// before.
func (m *MemberChain) ProposeBlock(view uint64, b *block.Block) *hotstuff.Proposal {
	h, leader := b.Hash(), view%4
	return &hotstuff.Proposal{View: view, BlockHash: h, Proposer: hotstuff.ValidatorIndex(leader),
		JustifyQC: m.PrepareQC(view-1, b.ParentHash()),
		Signature: m.b.sks[leader].Sign(hotstuff.H2V4ProposalSigningMessage(m.Identity, view, h, types.Hash{})).Marshal()}
}

// TimeoutOn is the Timeout of member 1 in the view of a certificate for b's parent, which
// it carries. A member of an earlier view enters the next one by it.
func (m *MemberChain) TimeoutOn(view uint64, b *block.Block) *hotstuff.TimeoutMessage {
	return &hotstuff.TimeoutMessage{View: view, HighQC: m.PrepareQC(view, b.ParentHash()), Sender: 1,
		Signature: m.b.sks[1].Sign(hotstuff.H2V4TimeoutSigningMessage(m.Identity, view)).Marshal()}
}

// RaceEnabledForTest is raceEnabled.
func RaceEnabledForTest() bool { return raceEnabled }
