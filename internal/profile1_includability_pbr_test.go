// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"time"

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
)

// TestP1ParentBeaconRootMutationRefusedAtVoteAndImport: on a genesis with a
// committee pool, header N >= 2 must carry ParentBeaconRoot = Blake3(CE of
// N-1) (adapter.go:557-577). A leader-resealed header with any other value
// is refused by the vote (StaticHeaderCheck) and by import (VerifyHeader)
// alike. N42_ISOUND_PBR_BLOCKS sets the chain length (default 64).
func TestP1ParentBeaconRootMutationRefusedAtVoteAndImport(t *testing.T) {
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
	genesis := gblk.Header().(*block.Header)
	sks := v1SecretKeys(t)
	vs := profile1TestValidators(t)
	hs := hotstuff.New(cfg.HotStuff, cfg)
	cp := cfg.HotStuff.CommitteePool
	if cp == nil {
		t.Fatal("the genesis has no committee pool")
	}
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
	hs.SetCommitteeEvidence(pool, nil)
	identity := hotstuff.H2V4ChainIdentity{ChainID: cfg.ChainID.Uint64(), GenesisHash: genesis.Hash()}
	chain := &v1Chain{cfg: cfg, headers: []*block.Header{genesis}}
	leader := func(view uint64) int { return int(view % uint64(len(sks))) }
	reward := cfg.HotStuff.DevBlockReward.Amount()

	extraOf := func(view uint64, qc *hotstuff.QuorumCertificate) []byte {
		extra := append([]byte("N42H"), make([]byte, 8)...)
		for i := 0; i < 8; i++ {
			extra[4+i] = byte(view >> (8 * i))
		}
		if qc != nil {
			b, err := hotstuff.EncodeQC(qc)
			if err != nil {
				t.Fatal(err)
			}
			extra = append(extra, b...)
		}
		return append(extra, make([]byte, 96)...)
	}
	seal := func(h *block.Header, view uint64) *block.Header {
		h.ResetHashCache()
		digest := hs.SealHash(h)
		copy(h.Extra[len(h.Extra)-96:], sks[leader(view)].Sign(digest[:]).Marshal())
		h.ResetHashCache()
		return h
	}
	commitQC := func(view uint64, blockHash types.Hash) *hotstuff.QuorumCertificate {
		msg := hotstuff.H2V4CommitSigningMessage(identity, view, blockHash, types.Hash{})
		bitmap := make([]bool, len(sks))
		var sigs []blscommon.Signature
		for _, i := range []int{0, 1, 2} {
			bitmap[i] = true
			sigs = append(sigs, sks[i].Sign(msg))
		}
		return &hotstuff.QuorumCertificate{View: view, BlockHash: blockHash,
			AggregateSignature: bls.AggregateSignatures(sigs).Marshal(), Signers: bitmap}
	}
	child := func(parent *block.Header, view uint64, qc *hotstuff.QuorumCertificate) *block.Header {
		n := parent.Number.Uint64() + 1
		coinbase := types.HexToAddress(vs[leader(view)].Address)
		wh := hash.DeriveSha(block.Rewards{{Address: coinbase, Amount: reward}, {Address: *cfg.HotStuff.DevFaucetAddress, Amount: reward}})
		baseFee, _ := uint256.FromBig(misc.CalcBaseFee(cfg, parent))
		zero, slot, rq := uint64(0), n, hotstuff.Profile1RequestsHash
		pbr := new(types.Hash)
		if parent.Number.Uint64() > 0 {
			ce, err := pool.BuildSimulatedCE(parent.Number.Uint64(), parent.Hash(), parent.ReceiptHash)
			if err != nil {
				t.Fatal(err)
			}
			root := ce.BeaconRoot()
			pbr = &root
		}
		return &block.Header{
			ParentHash: parent.Hash(), Coinbase: coinbase, Root: genesis.Root,
			TxHash: block.TxRoot(nil), ReceiptHash: genesis.ReceiptHash, Bloom: genesis.Bloom,
			Difficulty: uint256.NewInt(0), Number: uint256.NewInt(n), GasLimit: cfg.HotStuff.GasLimit,
			Time: parent.Time + v1SlotSecs, Extra: extraOf(view, qc), BaseFee: baseFee,
			WithdrawalsHash: &wh, BlobGasUsed: &zero, ExcessBlobGas: &zero,
			ParentBeaconRoot: pbr, RequestsHash: &rq, SlotNumber: &slot,
			MobileRegistryRoot: new(types.Hash),
		}
	}
	vote := func(h *block.Header) error {
		return hs.StaticHeaderCheck(chain, h, time.Unix(int64(h.Time), 0))
	}
	imp := func(h *block.Header) error { return hs.VerifyHeader(chain, h, true) }

	blocks := int(fzEnvInt("N42_ISOUND_PBR_BLOCKS", 64))
	rnd := rand.New(rand.NewSource(fzEnvInt("N42_ISOUND_FUZZ_SEED", 20261201)))
	var mutated, voteRefused, importRefused, bothPassed int
	var pastEvidence []types.Hash
	parent := genesis
	var qc *hotstuff.QuorumCertificate
	for view := uint64(1); view <= uint64(blocks); view++ {
		honest := seal(child(parent, view, qc), view)
		if err := vote(honest); err != nil {
			t.Fatalf("honest block %d refused at the vote: %v", view, err)
		}
		if err := imp(honest); err != nil {
			t.Fatalf("honest block %d refused at import: %v", view, err)
		}
		if honest.Number.Uint64() >= 2 {
			want := *honest.ParentBeaconRoot
			for k := 0; k < 8; k++ {
				h := child(parent, view, qc)
				var name string
				switch k {
				case 0:
					h.ParentBeaconRoot, name = nil, "absent"
				case 1:
					h.ParentBeaconRoot, name = new(types.Hash), "zero"
				case 2:
					x := want
					x[rnd.Intn(32)] ^= byte(1 << rnd.Intn(8))
					h.ParentBeaconRoot, name = &x, "one bit flipped"
				case 3:
					var x types.Hash
					rnd.Read(x[:])
					h.ParentBeaconRoot, name = &x, "random"
				case 4:
					if len(pastEvidence) == 0 {
						continue
					}
					x := pastEvidence[rnd.Intn(len(pastEvidence))]
					h.ParentBeaconRoot, name = &x, "an older block's evidence"
				case 5:
					ce, err := pool.BuildSimulatedCE(parent.Number.Uint64(), parent.ParentHash, parent.ReceiptHash)
					if err != nil {
						t.Fatal(err)
					}
					x := ce.BeaconRoot()
					h.ParentBeaconRoot, name = &x, "evidence over the wrong parent hash"
				case 6:
					ce, err := pool.BuildSimulatedCE(parent.Number.Uint64()+1, parent.Hash(), parent.ReceiptHash)
					if err != nil {
						t.Fatal(err)
					}
					x := ce.BeaconRoot()
					h.ParentBeaconRoot, name = &x, "evidence at the wrong height"
				case 7:
					var rh types.Hash
					rnd.Read(rh[:])
					ce, err := pool.BuildSimulatedCE(parent.Number.Uint64(), parent.Hash(), rh)
					if err != nil {
						t.Fatal(err)
					}
					x := ce.BeaconRoot()
					h.ParentBeaconRoot, name = &x, "evidence over another receipts root"
				}
				if h.ParentBeaconRoot != nil && *h.ParentBeaconRoot == want {
					continue
				}
				seal(h, view)
				mutated++
				ve, ie := vote(h), imp(h)
				if ve != nil {
					voteRefused++
				}
				if ie != nil {
					importRefused++
				}
				if ve != nil && ie != nil && (!strings.Contains(ve.Error(), "ParentBeaconRoot") || !strings.Contains(ie.Error(), "ParentBeaconRoot")) {
					t.Errorf("block %d, parentBeaconRoot %s refused for another reason: vote %v, import %v", view, name, ve, ie)
				}
				if ve == nil || ie == nil {
					bothPassed++
					t.Errorf("block %d, parentBeaconRoot %s: vote %v, import %v", view, name, ve, ie)
				}
			}
			pastEvidence = append(pastEvidence, want)
		}
		chain.headers = append(chain.headers, honest)
		qc = commitQC(view, honest.Hash())
		parent = honest
	}
	t.Logf("%d blocks; %d resealed parentBeaconRoot mutations at blocks 2..%d: refused at the vote %d, at import %d, passed either side %d",
		blocks, mutated, blocks, voteRefused, importRefused, bothPassed)
}
