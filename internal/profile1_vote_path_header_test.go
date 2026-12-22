// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal/blspool"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// TestP1VotePathHeaderShapes runs a pushed block through CheckDeferredBlock,
// the only source of the Round-1 vote on profile 1, with the real HotStuff
// engine, a stored parent and the genesis's committee pool, as a node wires
// them. The unchanged block passes; the same block resealed by its leader
// without a parentBeaconRoot, or with a quorum-signed certificate for view 0,
// is refused for good, and import's header check refuses it too.
func TestP1VotePathHeaderShapes(t *testing.T) {
	saved := block.UseEthereumTxRoot
	block.UseEthereumTxRoot = true
	defer func() { block.UseEthereumTxRoot = saved }()
	g := new(conf.Genesis)
	if err := json.Unmarshal(v1GenesisJSON(t), g); err != nil {
		t.Fatal(err)
	}
	cfg := g.Config
	gblk, _, err := (&GenesisBlock{GenesisConfig: g}).ToBlock()
	if err != nil {
		t.Fatal(err)
	}
	sks, vs := v1SecretKeys(t), profile1TestValidators(t)
	rc := commitment.NewQMDBRootComputer()
	// The chain's state is an empty tree: no block here has transactions.
	genesis := block.CopyHeader(gblk.Header().(*block.Header))
	genesis.Root = rc.Root()
	genesis.ResetHashCache()

	cp := cfg.HotStuff.CommitteePool
	seed, err := hexutil.Decode(cp.SeedHex)
	if err != nil || len(seed) != 32 {
		t.Fatalf("committee pool seed: %v", err)
	}
	pool, err := blspool.NewSimulatedPool(blspool.PoolConfig{
		Seed: [32]byte(seed), PoolSize: cp.PoolSize, CommitteeSize: cp.CommitteeSize, RampBlocks: cp.RampBlocks,
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := hotstuff.New(cfg.HotStuff, cfg)
	hs.SetCommitteeEvidence(pool, nil)

	headerCache, _ := lru.New[types.Hash, *block.Header](8)
	numberCache, _ := lru.New[types.Hash, uint64](8)
	bc := &BlockChain{
		ChainDB: memdb.NewTestDB(t), ctx: context.Background(), chainConfig: cfg, engine: hs,
		qmdbEnabled: true, qmdbRootComputer: rc, headerCache: headerCache, numberCache: numberCache,
	}
	result := rawdb.ExecutedResult{Root: genesis.Root, ReceiptHash: genesis.ReceiptHash, Bloom: genesis.Bloom, RequestsHash: hotstuff.Profile1RequestsHash}
	apply := func(h *block.Header) {
		t.Helper()
		tx, err := bc.ChainDB.BeginRw(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		n := h.Number.Uint64()
		rawdb.WriteHeader(tx, h)
		for _, err := range []error{
			rawdb.WriteCanonicalHash(tx, h.Hash(), n),
			rawdb.WriteExecutedResult(tx, h.Hash(), result),
			rawdb.WriteQMDBApplied(tx, n, h.Hash()),
			tx.Commit(),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	reward := cfg.HotStuff.DevBlockReward.Amount()
	leader := func(view uint64) int { return int(view % uint64(len(sks))) }
	rewardsOf := func(h *block.Header) []*block.Reward {
		return []*block.Reward{{Address: h.Coinbase, Amount: reward}, {Address: *cfg.HotStuff.DevFaucetAddress, Amount: reward}}
	}
	identity := hotstuff.H2V4ChainIdentity{ChainID: cfg.ChainID.Uint64(), GenesisHash: genesis.Hash()}
	commitQC := func(view uint64, h types.Hash) *hotstuff.QuorumCertificate {
		msg := hotstuff.H2V4CommitSigningMessage(identity, view, h, types.Hash{})
		bitmap := make([]bool, len(sks))
		var sigs []blscommon.Signature
		for _, i := range []int{0, 1, 2} {
			bitmap[i] = true
			sigs = append(sigs, sks[i].Sign(msg))
		}
		return &hotstuff.QuorumCertificate{View: view, BlockHash: h,
			AggregateSignature: bls.AggregateSignatures(sigs).Marshal(), Signers: bitmap}
	}
	// build is the block of height and view n on parent, sealed by the leader
	// after change.
	build := func(parent *block.Header, qc *hotstuff.QuorumCertificate, change func(*block.Header)) *block.Header {
		t.Helper()
		n := parent.Number.Uint64() + 1
		extra, err := hotstuff.BuildHeaderExtra(n, qc)
		if err != nil {
			t.Fatal(err)
		}
		baseFee, _ := uint256.FromBig(misc.CalcBaseFee(cfg, parent))
		var usedBlob, excessBlob uint64
		slot, rq, pbr := n, hotstuff.Profile1RequestsHash, types.Hash{}
		if n > 1 {
			ce, err := pool.BuildSimulatedCE(n-1, parent.Hash(), parent.ReceiptHash)
			if err != nil {
				t.Fatal(err)
			}
			pbr = ce.BeaconRoot()
		}
		h := &block.Header{
			ParentHash: parent.Hash(), Coinbase: types.HexToAddress(vs[leader(n)].Address), Root: result.Root,
			ReceiptHash: result.ReceiptHash, Bloom: result.Bloom,
			Difficulty: uint256.NewInt(0), Number: uint256.NewInt(n), GasLimit: cfg.HotStuff.GasLimit,
			Time: parent.Time + v1SlotSecs, Extra: extra, BaseFee: baseFee,
			BlobGasUsed: &usedBlob, ExcessBlobGas: &excessBlob, ParentBeaconRoot: &pbr,
			RequestsHash: &rq, SlotNumber: &slot, MobileRegistryRoot: new(types.Hash),
		}
		h.TxHash = block.TxRootAt(nil, h.Time)
		wh := hash.DeriveSha(block.Rewards(rewardsOf(h)))
		h.WithdrawalsHash = &wh
		if change != nil {
			change(h)
		}
		h.ResetHashCache()
		digest := hs.SealHash(h)
		copy(h.Extra[len(h.Extra)-96:], sks[leader(n)].Sign(digest[:]).Marshal())
		h.ResetHashCache()
		return h
	}

	apply(genesis)
	parent := genesis
	var parentQC *hotstuff.QuorumCertificate
	noRoot := func(h *block.Header) { h.ParentBeaconRoot = nil }
	for n := uint64(1); n <= 3; n++ {
		check := func(name string, h *block.Header, refusal string) {
			t.Helper()
			blk := block.NewBlockFromStorage(h.Hash(), h, &block.Body{Rewards: rewardsOf(h)})
			checked, retry, voteErr := bc.CheckDeferredBlock(blk)
			importErr := hs.VerifyHeader(bc, h, true)
			t.Logf("block %d %s: vote %v, import %v", n, name, voteErr, importErr)
			if !checked || retry {
				t.Errorf("block %d %s: checked=%v retry=%v, want a final verdict", n, name, checked, retry)
			}
			for _, err := range []error{voteErr, importErr} {
				if (err == nil) != (refusal == "") || (err != nil && !strings.Contains(err.Error(), refusal)) {
					t.Errorf("block %d %s: %v, want refusal %q", n, name, err, refusal)
				}
			}
		}
		honest := build(parent, parentQC, nil)
		check("unchanged", honest, "")
		check("without parentBeaconRoot", build(parent, parentQC, noRoot), "arentBeaconRoot")
		check("with a certificate for view 0", build(parent, commitQC(0, genesis.Hash()), nil), "view 0")
		apply(honest)
		parentQC, parent = commitQC(n, honest.Hash()), honest
	}
}
