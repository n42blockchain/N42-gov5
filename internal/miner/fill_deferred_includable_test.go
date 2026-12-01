// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"math/big"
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

// In-block credit (the vote check counts value paid to a sender before its
// first transaction): A funds an empty B, then B spends. Funded with exactly
// B's worst case (21000 * feeCap + value), both go in one block; one wei
// short, B is refused by the builder and by the vote check; with B picked
// before A (higher tip), B is refused.
func TestFillProfile1InBlockCredit(t *testing.T) {
	const feeCap = 1_000 // gwei
	worst := new(uint256.Int).Mul(uint256.NewInt(21_000), uint256.NewInt(feeCap*1_000_000_000))
	worst.Add(worst, ethWei(1))
	cases := []struct {
		name              string
		short             uint64
		fundTip, spendTip uint64
		want              int
	}{
		{"fund then spend, exact", 0, 9, 1, 2},
		{"fund then spend, one wei short", 1, 9, 1, 1},
		{"spend then fund", 0, 1, 9, 1},
	}
	for _, c := range cases {
		// B holds 1 wei, so it exists: a 21000-gas transfer to an absent
		// account runs out of gas under EIP-8037 (new-account state gas)
		// and credits nothing (TestFillProfile1CreditFromFailedTransfer).
		d := newTwoDimFixtureBalances(t, []string{"0xd3c21bcecceda1000000", "0x1"})
		w := mnTNewIdleWorker(t, d.f, &mnTStubTxsPool{})
		w.setCoinbase(d.f.Coinbase)
		b := d.addr[1]
		to := types.Address{0xbe, 0xef}
		fund := new(uint256.Int).SubUint64(worst, 1+c.short)
		fundTx := d.signTx(t, 0, 0, c.fundTip, 21_000, &b, fund, feeCap, nil)
		spendTx := d.signTx(t, 1, 0, c.spendTip, 21_000, &to, ethWei(1), feeCap, nil)
		built, soundErr, refusals, verdicts := d.propFill(t, w, map[types.Address][]*transaction.Transaction{
			d.addr[0]: {fundTx},
			b:         {spendTx},
		})
		t.Logf("%s: built %d, vote check %v, refusals %d", c.name, len(built), soundErr, len(refusals))
		if soundErr != nil {
			t.Fatalf("%s: built block fails the vote check: %v", c.name, soundErr)
		}
		if len(built) != c.want {
			t.Fatalf("%s: built %d, want %d", c.name, len(built), c.want)
		}
		if c.want == 2 {
			continue
		}
		// The vote check also refuses the spend where the builder met it
		// (after the funding, or first).
		if len(refusals) != 1 || refusals[0].tx.Hash() != spendTx.Hash() || verdicts[0] == nil {
			t.Fatalf("%s: want the spend refused by the builder and by the vote check; refusals %d", c.name, len(refusals))
		}
	}
}

// A gap in the follower's credit rule, pinned here: the vote check credits
// the value of every plain transfer to its recipient, whether or not the
// transfer will succeed. A 21000-gas transfer to an absent account runs out
// of gas under EIP-8037 (it also owes new-account state gas), so execution
// credits nothing, yet the vote check accepts a block where the recipient
// then spends the credit -- a block whose execution fails ("insufficient
// funds"). The builder is safe (execution refuses the spend), but a block
// from another builder would pass the vote and fail at execution.
func TestFillProfile1CreditFromFailedTransfer(t *testing.T) {
	const feeCap = 1_000 // gwei
	worst := new(uint256.Int).Mul(uint256.NewInt(21_000), uint256.NewInt(feeCap*1_000_000_000))
	d := newTwoDimFixtureBalances(t, []string{"0xd3c21bcecceda1000000", "0x0"})
	w := mnTNewIdleWorker(t, d.f, &mnTStubTxsPool{})
	w.setCoinbase(d.f.Coinbase)
	b := d.addr[1]
	to := types.Address{0xbe, 0xef}
	fundTx := d.signTx(t, 0, 0, 9, 21_000, &b, worst, feeCap, nil)
	spendTx := d.signTx(t, 1, 0, 1, 21_000, &to, uint256.NewInt(0), feeCap, nil)
	built, soundErr, refusals, _ := d.propFill(t, w, map[types.Address][]*transaction.Transaction{
		d.addr[0]: {fundTx},
		b:         {spendTx},
	})
	if soundErr != nil || len(built) != 1 || built[0].Hash() != fundTx.Hash() || len(refusals) != 0 {
		t.Fatalf("built %d (vote check %v, refusals %d), want the funding only, the spend refused by execution", len(built), soundErr, len(refusals))
	}
	gapErr := d.voteCheckWith(t, w, []*transaction.Transaction{fundTx, spendTx})
	t.Logf("vote check on [fund (fails in execution), spend]: %v", gapErr)
	if gapErr != nil {
		t.Logf("the credit gap is closed; update this test")
	}
}
