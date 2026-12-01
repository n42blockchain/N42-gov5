// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"math/big"
	"math/rand"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
)

// signTx signs a dynamic-fee transaction from sender i with an explicit
// value and fee cap.
func (d *twoDimFixture) signTx(t *testing.T, i int, nonce, tipGwei, gas uint64, to *types.Address, value *uint256.Int, feeCapGwei uint64, data []byte) *transaction.Transaction {
	t.Helper()
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID:   uint256.MustFromBig(d.f.Config.ChainID),
		Nonce:     nonce,
		GasTipCap: uint256.NewInt(tipGwei * 1_000_000_000),
		GasFeeCap: uint256.NewInt(feeCapGwei * 1_000_000_000),
		Gas:       gas,
		To:        to,
		Value:     value,
		Data:      data,
	}), transaction.LatestSignerForChainID(d.f.Config.ChainID), d.keys[i])
	if err != nil {
		t.Fatalf("SignTx: %v", err)
	}
	tx.SetFrom(d.addr[i])
	return tx
}

func ethWei(milli int64) *uint256.Int {
	v := new(big.Int).Mul(big.NewInt(milli), big.NewInt(1_000_000_000_000_000))
	return uint256.MustFromBig(v)
}

func hexWei(v *uint256.Int) string { return v.Hex() }

// The Profile-1 builder must never seal a block the followers' Round-1 vote
// check (CheckDeferredBlock: declared gas-limit sum, parent nonces, worst-
// case cost against the parent balance) refuses, and must still pack what
// that check allows.
func TestFillProfile1BlockPassesDeferredVoteCheck(t *testing.T) {
	to := types.Address{0xbe, 0xef}
	cases := []struct {
		name    string
		senders int
		build   func(d *twoDimFixture) map[types.Address][]*transaction.Transaction
		want    int
	}{
		{"three 170M transfers", 3, func(d *twoDimFixture) map[types.Address][]*transaction.Transaction {
			p := map[types.Address][]*transaction.Transaction{}
			for i := 0; i < 3; i++ {
				p[d.addr[i]] = []*transaction.Transaction{d.sign(t, i, 0, uint64(10-i), 170_000_000, &to, nil)}
			}
			return p
		}, 2},
		{"five 200M creates", 5, func(d *twoDimFixture) map[types.Address][]*transaction.Transaction {
			p := map[types.Address][]*transaction.Transaction{}
			for i := 0; i < 5; i++ {
				p[d.addr[i]] = []*transaction.Transaction{d.sign(t, i, 0, uint64(10-i), 200_000_000, nil, create64KInitcode)}
			}
			return p
		}, 2},
		{"five 110M creates", 5, func(d *twoDimFixture) map[types.Address][]*transaction.Transaction {
			p := map[types.Address][]*transaction.Transaction{}
			for i := 0; i < 5; i++ {
				p[d.addr[i]] = []*transaction.Transaction{d.sign(t, i, 0, uint64(10-i), 110_000_000, nil, create64KInitcode)}
			}
			return p
		}, 4},
		{"five 101M creates", 5, func(d *twoDimFixture) map[types.Address][]*transaction.Transaction {
			p := map[types.Address][]*transaction.Transaction{}
			for i := 0; i < 5; i++ {
				p[d.addr[i]] = []*transaction.Transaction{d.sign(t, i, 0, uint64(10-i), 101_000_000, nil, create64KInitcode)}
			}
			return p
		}, 4},
		{"480M transfer then two 21k transfers", 3, func(d *twoDimFixture) map[types.Address][]*transaction.Transaction {
			return map[types.Address][]*transaction.Transaction{
				d.addr[0]: {d.sign(t, 0, 0, 9, 480_000_000, &to, nil)},
				d.addr[1]: {d.sign(t, 1, 0, 2, 21_000, &to, nil)},
				d.addr[2]: {d.sign(t, 2, 0, 1, 21_000, &to, nil)},
			}
		}, 1},
	}
	violations := 0
	for _, c := range cases {
		d := newTwoDimFixture(t, c.senders)
		env := d.fill(t, c.build(d))
		t.Logf("%s: included %d, vote check: %v", c.name, len(env.txs), d.voteErr)
		if d.voteErr != nil {
			violations++
			t.Errorf("%s: built block fails the vote check: %v", c.name, d.voteErr)
		}
		if len(env.txs) != c.want {
			t.Errorf("%s: included %d, want %d", c.name, len(env.txs), c.want)
		}
	}
	t.Logf("fixed cases: %d of %d built blocks fail the vote check", violations, len(cases))
}

// Execution charges a transfer its USED gas at the effective price, so a
// sender holding 1.5 times one transfer's worst case (21000 * feeCap) can
// run two; the vote check charges both their worst case against the parent
// balance and refuses the block. The builder takes one.
func TestFillProfile1BalanceWorstCase(t *testing.T) {
	worst := new(uint256.Int).Mul(uint256.NewInt(21_000), uint256.NewInt(1_000*1_000_000_000))
	bal := new(uint256.Int).Div(new(uint256.Int).Mul(worst, uint256.NewInt(3)), uint256.NewInt(2))
	d := newTwoDimFixtureBalances(t, []string{hexWei(bal), "0xd3c21bcecceda1000000"})
	to := types.Address{0xbe, 0xef}
	zero := uint256.NewInt(0)
	env := d.fill(t, map[types.Address][]*transaction.Transaction{
		d.addr[0]: {d.signTx(t, 0, 0, 5, 21_000, &to, zero, 1_000, nil), d.signTx(t, 0, 1, 5, 21_000, &to, zero, 1_000, nil)},
		d.addr[1]: {d.signTx(t, 1, 0, 1, 21_000, &to, zero, 1_000, nil)},
	})
	t.Logf("included %d, vote check: %v", len(env.txs), d.voteErr)
	if d.voteErr != nil {
		t.Fatalf("built block fails the vote check: %v", d.voteErr)
	}
	if len(env.txs) != 2 {
		t.Fatalf("included %d, want 2 (sender 0's first transfer and sender 1's)", len(env.txs))
	}
}

// Randomized: senders with mixed balances, gas limits, values, transfers to
// each other (in-block credit) and creations. Every built block passes the
// vote check.
func TestFillProfile1RandomBlocksPassDeferredVoteCheck(t *testing.T) {
	trials := 24
	if testing.Short() {
		trials = 6
	}
	gasChoices := []uint64{21_000, 50_000, 1_000_000, 50_000_000, 101_000_000, 110_000_000, 170_000_000, 200_000_000, 480_000_000}
	balChoices := []int64{50, 500, 20_000, 1_000_000_000} // milli-ETH
	valChoices := []int64{0, 10, 300, 10_000}             // milli-ETH
	rng := rand.New(rand.NewSource(20261201))
	violations, packed := 0, 0
	for trial := 0; trial < trials; trial++ {
		const senders = 6
		balances := make([]string, senders)
		for i := range balances {
			balances[i] = hexWei(ethWei(balChoices[rng.Intn(len(balChoices))]))
		}
		d := newTwoDimFixtureBalances(t, balances)
		pending := map[types.Address][]*transaction.Transaction{}
		for i := 0; i < senders; i++ {
			n := 1 + rng.Intn(4)
			tip := uint64(1 + rng.Intn(20))
			for nonce := 0; nonce < n; nonce++ {
				gas := gasChoices[rng.Intn(len(gasChoices))]
				var to *types.Address
				var data []byte
				value := ethWei(valChoices[rng.Intn(len(valChoices))])
				switch r := rng.Intn(10); {
				case r < 2 && gas >= 1_000_000:
					data = create64KInitcode
					value = uint256.NewInt(0)
				case r < 6:
					a := d.addr[rng.Intn(senders)]
					to = &a
				default:
					a := types.Address{0xbe, 0xef, byte(rng.Intn(256))}
					to = &a
				}
				feeCap := uint64(10 + rng.Intn(1_000))
				pending[d.addr[i]] = append(pending[d.addr[i]], d.signTx(t, i, uint64(nonce), tip, gas, to, value, feeCap, data))
			}
		}
		env := d.fill(t, pending)
		packed += len(env.txs)
		if d.voteErr != nil {
			violations++
			t.Logf("trial %d: %d txs, vote check: %v", trial, len(env.txs), d.voteErr)
		}
	}
	t.Logf("random: %d of %d built blocks fail the vote check (%d txs packed)", violations, trials, packed)
	if violations != 0 {
		t.Fatalf("%d of %d built blocks fail the vote check", violations, trials)
	}
}
