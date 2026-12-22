// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/state"
)

// p1VectorRewards turns a vector's list back into rewards.
func p1VectorRewards(t *testing.T, v p1RewardVector) []*block.Reward {
	t.Helper()
	out := make([]*block.Reward, 0, len(v.Rewards))
	for _, it := range v.Rewards {
		amt, err := uint256.FromDecimal(it.AmountWei)
		if err != nil {
			t.Fatalf("%s: amount %q: %v", v.Name, it.AmountWei, err)
		}
		out = append(out, &block.Reward{Address: types.HexToAddress(it.Address), Amount: amt})
	}
	return out
}

// TestProfile1RewardVectorsMatchEngineBlocks builds blocks with the hotstuff
// engine's FinalizeAndAssemble on one state per config, in block-number
// order, and checks every vector against them: the rewards the engine
// returned and put in the body, the withdrawalsRoot it stamped, the balances
// it credited, and the import check (checkProfile1Rewards) accepting the
// vector's list and refusing mutated ones.
func TestProfile1RewardVectorsMatchEngineBlocks(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(p1RewardVecDir, p1RewardVecFile))
	if err != nil {
		t.Fatal(err)
	}
	var f p1RewardFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	configs := map[string]p1RewardNamedConfig{}
	for _, c := range p1RewardConfigs(t) {
		configs[c.meta.Name] = c
	}
	byConfig := map[string][]p1RewardVector{}
	for _, v := range f.Vectors {
		byConfig[v.Config] = append(byConfig[v.Config], v)
	}
	checked := 0
	for name, vs := range byConfig {
		nc, ok := configs[name]
		if !ok {
			t.Fatalf("vector config %q unknown", name)
		}
		cfg := nc.gen.Config
		sort.Slice(vs, func(i, j int) bool { return vs[i].Header.Number < vs[j].Header.Number })
		tx := memdb.BeginRw(t, memdb.NewTestDB(t))
		engine := p1RewardEngine(cfg)
		for _, v := range vs {
			coinbase := types.HexToAddress(v.Header.Coinbase)
			c := p1RewardCase{name: v.Name, number: v.Header.Number, coinbase: coinbase}
			header := p1RewardHeaderOf(nc.gen, c)
			if header.Time != v.Header.Timestamp {
				t.Fatalf("%s: header time %d, vector %d", v.Name, header.Time, v.Header.Timestamp)
			}
			want := p1VectorRewards(t, v)
			touched := map[types.Address]*uint256.Int{}
			before := state.New(state.NewPlainStateReader(tx))
			for _, r := range want {
				touched[r.Address] = before.GetBalance(r.Address).Clone()
			}
			touched[coinbase] = before.GetBalance(coinbase).Clone()

			ibs := state.New(state.NewPlainStateReader(tx))
			blk, rewards, _, err := engine.FinalizeAndAssemble(p1RewardChain{cfg: cfg}, header, ibs, nil, nil, nil)
			if err != nil {
				t.Fatalf("%s: finalize and assemble: %v", v.Name, err)
			}
			if err := ibs.CommitBlock(cfg.Rules(v.Header.Number), state.NewPlainStateWriter(tx, tx, v.Header.Number)); err != nil {
				t.Fatalf("%s: commit: %v", v.Name, err)
			}
			bh := blk.Header().(*block.Header)
			if bh.WithdrawalsHash == nil || *bh.WithdrawalsHash != v.WithdrawalsRoot {
				t.Fatalf("%s: engine withdrawalsRoot %v, vector %s", v.Name, bh.WithdrawalsHash, v.WithdrawalsRoot)
			}
			body := blk.Body().(*block.Body).Rewards
			for which, got := range map[string][]*block.Reward{"returned": rewards, "body": body} {
				if len(got) != len(want) {
					t.Fatalf("%s: %s %d rewards, vector %d", v.Name, which, len(got), len(want))
				}
				for i := range got {
					if got[i].Address != want[i].Address || !got[i].Amount.Eq(want[i].Amount) {
						t.Fatalf("%s: %s reward %d (%s, %s), vector (%s, %s)", v.Name, which, i,
							got[i].Address, got[i].Amount.Dec(), want[i].Address, want[i].Amount.Dec())
					}
				}
			}

			// Balances: each address gained the sum of its entries.
			after := state.New(state.NewPlainStateReader(tx))
			gain := map[types.Address]*uint256.Int{}
			for _, r := range want {
				if gain[r.Address] == nil {
					gain[r.Address] = new(uint256.Int)
				}
				gain[r.Address].Add(gain[r.Address], r.Amount)
			}
			for addr, b := range touched {
				d := new(uint256.Int).Sub(after.GetBalance(addr), b)
				g := gain[addr]
				if g == nil {
					g = new(uint256.Int)
				}
				if !d.Eq(g) {
					t.Fatalf("%s: %s gained %s, vector %s", v.Name, addr, d.Dec(), g.Dec())
				}
			}

			// Import: executed rewards and the vector body under the header root.
			if err := internal.CheckProfile1Rewards(cfg, bh, rewards, want); err != nil {
				t.Fatalf("%s: import refused the vector rewards: %v", v.Name, err)
			}
			for mname, bad := range p1RewardMutations(want) {
				if err := internal.CheckProfile1Rewards(cfg, bh, rewards, bad); !errors.Is(err, internal.ErrProfile1Rewards) {
					t.Fatalf("%s: mutated body %q: %v, want %v", v.Name, mname, err, internal.ErrProfile1Rewards)
				}
				// A proposer that commits to the mutated list in the header
				// and the body is refused against the executed rewards.
				root := hash.DeriveSha(block.Rewards(bad))
				h2 := block.CopyHeader(bh)
				h2.WithdrawalsHash = &root
				if err := internal.CheckProfile1Rewards(cfg, h2, rewards, bad); !errors.Is(err, internal.ErrProfile1Rewards) {
					t.Fatalf("%s: mutated header+body %q: %v, want %v", v.Name, mname, err, internal.ErrProfile1Rewards)
				}
			}
			checked++
		}
	}
	if checked != len(f.Vectors) {
		t.Fatalf("checked %d of %d vectors", checked, len(f.Vectors))
	}
}

// p1RewardMutations are wrong reward lists derived from want.
func p1RewardMutations(want []*block.Reward) map[string][]*block.Reward {
	cp := func() []*block.Reward {
		out := make([]*block.Reward, len(want))
		for i, r := range want {
			out[i] = &block.Reward{Address: r.Address, Amount: r.Amount.Clone()}
		}
		return out
	}
	m := map[string][]*block.Reward{}
	extra := &block.Reward{Address: types.HexToAddress("0x00000000000000000000000000000000000000ee"), Amount: uint256.NewInt(1e9)}
	if len(want) == 0 {
		m["extra entry"] = []*block.Reward{extra}
		m["zero-amount entry"] = []*block.Reward{{Address: extra.Address, Amount: new(uint256.Int)}}
		return m
	}
	a := cp()
	a[0].Amount.AddUint64(a[0].Amount, 1)
	m["amount +1 wei"] = a
	b := cp()
	b[len(b)-1].Amount.SubUint64(b[len(b)-1].Amount, 1e9)
	m["amount -1 gwei"] = b
	c := cp()
	c[0].Address[19] ^= 1
	m["recipient changed"] = c
	m["entry dropped"] = cp()[:len(want)-1]
	m["entry added"] = append(cp(), extra)
	m["zero-amount entry added"] = append(cp(), &block.Reward{Address: extra.Address, Amount: new(uint256.Int)})
	if len(want) == 2 && want[0].Address != want[1].Address {
		d := cp()
		d[0], d[1] = d[1], d[0]
		m["order swapped"] = d
	}
	return m
}
