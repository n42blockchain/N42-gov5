// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// followerTestChain is the reward reader Finalize asserts on. The APoS reward
// module pays nothing on a chain without an Apos section, so its methods are
// never reached.
type followerTestChain struct {
	consensus.ChainHeaderReader
}

func (followerTestChain) GetDepositInfo(types.Address) (*uint256.Int, *uint256.Int, error) {
	return nil, nil, nil
}
func (followerTestChain) GetAccountRewardUnpaid(types.Address) (*uint256.Int, error) {
	return nil, nil
}

func followerTestChainConfig() *params.ChainConfig {
	faucet := types.HexToAddress("0x42e9819036f61bF665D5f727E8C03121f12f586e")
	return &params.ChainConfig{
		ChainID:    big.NewInt(1144),
		Consensus:  params.HotStuffConsensus,
		N42Profile: params.N42Profile1,
		HotStuff: &params.HotStuffConfig{
			DevBlockReward:   params.NewDevReward(1_000_000_000_000_000_000),
			DevFaucetAddress: &faucet,
		},
	}
}

// executeFollowerTestBlock runs the finalisation of an empty block 1 on a fresh
// state with engine and returns the rewards and the executed state root.
func executeFollowerTestBlock(t *testing.T, engine consensus.Engine) ([]*block.Reward, types.Hash) {
	t.Helper()
	tx := memdb.BeginRw(t, memdb.NewTestDB(t))
	ibs := state.New(state.NewPlainState(tx, 1))
	header := &block.Header{
		Number:     uint256.NewInt(1),
		Difficulty: uint256.NewInt(0),
		Coinbase:   types.HexToAddress("0x1111111111111111111111111111111111111111"),
		Time:       1,
	}
	rewards, _, err := engine.Finalize(followerTestChain{}, header, ibs, nil, nil)
	if err != nil {
		t.Fatalf("finalize block 1: %v", err)
	}
	root, ok := ibs.LastIntermediateRoot()
	if !ok {
		t.Fatal("finalize computed no executed root")
	}
	return rewards, root
}

// A node that does not mine (no --engine.miner) must execute a
// profile-1 block with the B6 rewards exactly as a validator does: the reward
// function is the engine's from construction, not from the mining path.
func TestHotStuffFollowerExecutesBlockRewards(t *testing.T) {
	cfg := followerTestChainConfig()
	follower, err := resolveN42ConsensusEngine(&conf.Config{ChainCfg: cfg}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// The validator's engine as the mining path wired it before the reward
	// function moved to construction.
	validator := hotstuff.New(cfg.HotStuff, cfg)
	validator.SetRewardFunc(func(chainCfg *params.ChainConfig, ibs *state.IntraBlockState, header *block.Header, chain consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
		return apos.DoReward(chainCfg, ibs, header, chain)
	})

	wantRewards, wantRoot := executeFollowerTestBlock(t, validator)
	gotRewards, gotRoot := executeFollowerTestBlock(t, follower)
	if gotRoot != wantRoot {
		t.Fatalf("follower executed root %x, validator %x", gotRoot, wantRoot)
	}
	if len(gotRewards) != 2 || len(wantRewards) != 2 {
		t.Fatalf("rewards: follower %d, validator %d, want coinbase and faucet", len(gotRewards), len(wantRewards))
	}
	for i := range wantRewards {
		if gotRewards[i].Address != wantRewards[i].Address || !gotRewards[i].Amount.Eq(wantRewards[i].Amount) {
			t.Fatalf("reward %d: follower %+v, validator %+v", i, gotRewards[i], wantRewards[i])
		}
	}
}

// A node without a validator key runs no consensus engine; on profile 1 it
// still resolves the fixed validator set (so it can authenticate cohort
// reporters), while a legacy chain keeps exposing none.
func TestResolveBridgeValidatorSetProfile1WithoutEngine(t *testing.T) {
	cfg := followerTestChainConfig()
	for i := 0; i < 4; i++ {
		sk, err := bls.RandKey()
		if err != nil {
			t.Fatal(err)
		}
		cfg.HotStuff.Validators = append(cfg.HotStuff.Validators, params.HotStuffValidatorConfig{
			Address: types.BytesToAddress([]byte{byte(i + 1)}).Hex(),
			BLSKey:  hex.EncodeToString(sk.PublicKey().Marshal()),
		})
	}
	vs := resolveBridgeValidatorSet(hotstuff.New(cfg.HotStuff, cfg))
	if vs == nil || vs.Len() != 4 {
		t.Fatalf("profile-1 follower validator set = %v, want the 4 genesis validators", vs)
	}
	legacy := *cfg
	legacy.N42Profile = 0
	if vs := resolveBridgeValidatorSet(hotstuff.New(legacy.HotStuff, &legacy)); vs != nil {
		t.Fatal("legacy follower must not expose a validator set without its engine")
	}
}

// The start of a follower names by index each validator whose key file is in place,
// readable or not, whatever the etherbase is. The line holds nothing of the key and no
// path.
func TestIdleValidatorKeyLine(t *testing.T) {
	cfg := followerTestChainConfig()
	addr := func(i int) types.Address { return types.Address{0xab, byte(i + 1)} }
	for i := range 4 {
		sk, err := bls.RandKey()
		if err != nil {
			t.Fatal(err)
		}
		cfg.HotStuff.Validators = append(cfg.HotStuff.Validators, params.HotStuffValidatorConfig{
			Address: addr(i).Hex(), BLSKey: hex.EncodeToString(sk.PublicKey().Marshal()),
		})
	}
	name := func(i int, prefix string) string {
		return "bls_" + prefix + hex.EncodeToString(addr(i).Bytes()) + ".key"
	}
	for _, c := range []struct {
		name    string
		files   []string
		want    []int
		profile uint64
	}{
		{"no key", nil, nil, params.N42Profile1},
		{"a key", []string{name(2, "")}, []int{2}, params.N42Profile1},
		{"with 0x", []string{name(0, "0x")}, []int{0}, params.N42Profile1},
		{"two keys", []string{name(1, ""), name(3, "")}, []int{1, 3}, params.N42Profile1},
		{"of no member", []string{name(8, "")}, nil, params.N42Profile1},
		{"another chain", []string{name(2, "")}, nil, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range c.files {
				if err := os.WriteFile(filepath.Join(dir, f), []byte("5ec5e7 no key"), 0o000); err != nil {
					t.Fatal(err)
				}
			}
			chainCfg := *cfg
			chainCfg.N42Profile = c.profile
			a, _ := hotstuffAdapterLiveServices(t)
			n := &Node{config: &conf.Config{ChainCfg: &chainCfg}, engine: hotstuff.New(chainCfg.HotStuff, &chainCfg),
				blockChain: &internal.BlockChain{}, p2p: a.P2P, keyDir: dir}
			lines := testlog.Lines(t, "key file", func() {
				if err := n.startHotStuffDecideFollower(); err != nil {
					t.Error(err)
				}
			})
			if n.hotstuffFollower != nil {
				t.Cleanup(n.hotstuffFollower.Stop)
			}
			if len(lines) != len(c.want) {
				t.Fatalf("lines %q, want validators %v", lines, c.want)
			}
			for i, l := range lines {
				if !strings.Contains(l, "level=warning") || !strings.Contains(l, fmt.Sprintf("validator=%d", c.want[i])) {
					t.Fatalf("line %q, want validator %d", l, c.want[i])
				}
				for _, secret := range []string{"5ec5e7", dir, "bls_", strings.ToLower(hex.EncodeToString(addr(c.want[i]).Bytes()))} {
					if strings.Contains(strings.ToLower(l), strings.ToLower(secret)) {
						t.Fatalf("line %q shows %q", l, secret)
					}
				}
			}
		})
	}
}
