package node

import (
	"context"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	n42sync "github.com/n42blockchain/N42/internal/sync"
	"github.com/n42blockchain/N42/params"
)

type unnamedTestChain struct {
	common.IBlockChain
	cfg *params.ChainConfig
}

func (c unnamedTestChain) Config() *params.ChainConfig          { return c.cfg }
func (c unnamedTestChain) CheckBlockHeader(block.IHeader) error { return nil }

func (unnamedTestChain) CurrentBlock() block.IBlock {
	return block.NewBlock(&block.Header{Number: uint256.NewInt(0), Difficulty: uint256.NewInt(0)}, nil)
}
func (c unnamedTestChain) GenesisBlock() block.IBlock { return c.CurrentBlock() }

// The sync service finds every connection the gate for unnamed blocks needs on
// the consensus service as the node builds it, with the node's p2p adapter, for
// a member and for a signer outside the set.
func TestUnnamedGateThroughAdapter(t *testing.T) {
	p1 := &params.ChainConfig{ChainID: big.NewInt(1), N42Profile: params.N42Profile1, Consensus: params.HotStuffConsensus}
	legacy := &params.ChainConfig{ChainID: big.NewInt(1), Consensus: params.HotStuffConsensus}
	for _, c := range []struct {
		name          string
		cfg           *params.ChainConfig
		member, gated bool
	}{
		{"profile 1, member", p1, true, true},
		{"profile 1, signer outside the set", p1, false, true},
		{"other chain", legacy, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, _ := hotstuffAdapterLiveServices(t)
			hs := hotstuff.New(&params.HotStuffConfig{EpochLength: 100}, c.cfg)
			sk, err := bls.RandKey()
			if err != nil {
				t.Fatal(err)
			}
			addr := types.Address{1}
			hs.Authorize(addr, sk)
			if !c.member {
				addr = types.Address{2}
			}
			if err := hs.InitEngine([]hotstuff.ValidatorInfo{{Address: addr, PublicKey: sk.PublicKey()}}, 0); err != nil {
				t.Fatal(err)
			}
			if !resolveConsensusRuntimePlan(hs).startHotStuffService {
				t.Fatal("the node does not start the consensus service")
			}
			cons := hotstuff.NewService(hs, newHotstuffP2PAdapterFor(a.P2P, c.cfg), nil, "gossip", "rpc")
			t.Cleanup(cons.Stop)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s, err := n42sync.NewService(ctx, n42sync.WithP2P(a.P2P), n42sync.WithChainService(unnamedTestChain{cfg: c.cfg}))
			if err != nil {
				t.Fatal(err)
			}
			s.SetBlockImportNotifier(cons)
			if got := s.UnnamedBlocksBounded(); got != c.gated {
				t.Fatalf("gate %v, want %v", got, c.gated)
			}
		})
	}
}

// A node without a consensus engine gets the names from the follower that the node
// starts; on another chain it starts none.
func TestUnnamedGateWithoutKey(t *testing.T) {
	for _, p1 := range []bool{true, false} {
		cfg := followerTestChainConfig()
		for i := range 4 {
			sk, err := bls.RandKey()
			if err != nil {
				t.Fatal(err)
			}
			cfg.HotStuff.Validators = append(cfg.HotStuff.Validators, params.HotStuffValidatorConfig{
				Address: types.Address{byte(i + 1)}.Hex(), BLSKey: hex.EncodeToString(sk.PublicKey().Marshal()),
			})
		}
		if !p1 {
			cfg.N42Profile = 0
		}
		a, _ := hotstuffAdapterLiveServices(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s, err := n42sync.NewService(ctx, n42sync.WithP2P(a.P2P), n42sync.WithChainService(unnamedTestChain{cfg: cfg}))
		if err != nil {
			t.Fatal(err)
		}
		n := &Node{config: &conf.Config{ChainCfg: cfg}, engine: hotstuff.New(cfg.HotStuff, cfg), blockChain: &internal.BlockChain{}, p2p: a.P2P, sync: s}
		if resolveConsensusRuntimePlan(n.engine).startHotStuffService {
			t.Fatal("a node without an engine starts the consensus service")
		}
		if err := n.startHotStuffDecideFollower(); err != nil {
			t.Fatal(err)
		}
		if n.hotstuffFollower != nil {
			t.Cleanup(n.hotstuffFollower.Stop)
		}
		if got := s.UnnamedBlocksBounded(); got != p1 || (n.hotstuffFollower != nil) != p1 {
			t.Fatalf("profile 1 %v: gate %v, follower %v", p1, got, n.hotstuffFollower != nil)
		}
	}
}
