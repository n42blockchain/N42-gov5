// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"errors"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// propRefusal is a transaction the includability check refused during a
// fill, with the number of transactions packed before it.
type propRefusal struct {
	tx  *transaction.Transaction
	at  int
	err error
}

// propFill runs one Profile-1 fill of pending on a reused worker and
// returns the built transactions, the vote check's verdict on them, and for
// every transaction the includability check refused, the vote check's
// verdict on the block prefix packed before it plus that transaction.
func (d *twoDimFixture) propFill(t *testing.T, w *worker, pending map[types.Address][]*transaction.Transaction) (built []*transaction.Transaction, soundErr error, refusals []propRefusal, refusedVerdicts []error) {
	built, soundErr, refusals, refusedVerdicts, _ = d.propFillTimed(t, w, pending)
	return
}

// propFillTimed is propFill also returning the time fillTransactions took.
func (d *twoDimFixture) propFillTimed(t *testing.T, w *worker, pending map[types.Address][]*transaction.Transaction) (built []*transaction.Transaction, soundErr error, refusals []propRefusal, refusedVerdicts []error, fillDur time.Duration) {
	t.Helper()
	env, err := w.prepareWork(&generateParams{timestamp: uint64(time.Now().Unix()), coinbase: d.f.Coinbase})
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}
	rtx, err := d.f.DB.BeginRo(w.ctx)
	if err != nil {
		t.Fatalf("BeginRo: %v", err)
	}
	defer rtx.Rollback()
	reader := state.NewPlainStateReader(rtx)
	ibs := state.New(reader)
	env.header.GasLimit = p1BlockGasLimit
	env.gasPool = new(common.GasPool).AddGas(p1BlockGasLimit)
	w.chainConfig.N42Profile = params.N42Profile1
	defer func() { w.chainConfig.N42Profile = 0 }()
	w.txsPool = &mnTStubTxsPool{pending: pending}
	fillRefusalHook = func(tx *transaction.Transaction, at int, err error) {
		refusals = append(refusals, propRefusal{tx: tx, at: at, err: err})
	}
	defer func() { fillRefusalHook = nil }()
	getHeader := func(types.Hash, uint64) *block.Header { return nil }
	tFill := time.Now()
	if err := w.fillTransactions(nil, env, ibs, getHeader, nil, newBuildStallWatchdog(false, ""), nil); err != nil {
		t.Fatalf("fillTransactions: %v", err)
	}
	fillDur = time.Since(tFill)
	soundErr = internal.CheckDeferredTxs(w.chainConfig, env.header, env.txs, reader)
	for _, r := range refusals {
		cand := append(append([]*transaction.Transaction(nil), env.txs[:r.at]...), r.tx)
		refusedVerdicts = append(refusedVerdicts, internal.CheckDeferredTxs(w.chainConfig, env.header, cand, reader))
	}
	return env.txs, soundErr, refusals, refusedVerdicts, fillDur
}

// The property fixture's senders: tier 0 (empty) at i%9 == 0, the two
// richest tiers at i%9 >= 7.
var (
	propEmpty   = []int{0, 9, 18}
	propFunders = []int{7, 8, 16, 17, 25, 26}
)

// voteCheckWith runs the vote check's transaction rules on txs for a fresh
// Profile-1 block on the fixture head.
func (d *twoDimFixture) voteCheckWith(t *testing.T, w *worker, txs []*transaction.Transaction) error {
	t.Helper()
	env, err := w.prepareWork(&generateParams{timestamp: uint64(time.Now().Unix()), coinbase: d.f.Coinbase})
	if err != nil {
		t.Fatalf("prepareWork: %v", err)
	}
	rtx, err := d.f.DB.BeginRo(w.ctx)
	if err != nil {
		t.Fatalf("BeginRo: %v", err)
	}
	defer rtx.Rollback()
	env.header.GasLimit = p1BlockGasLimit
	w.chainConfig.N42Profile = params.N42Profile1
	defer func() { w.chainConfig.N42Profile = 0 }()
	return internal.CheckDeferredTxs(w.chainConfig, env.header, txs, state.NewPlainStateReader(rtx))
}

// propPool is seed's random pending pool over the fixture's senders: 2-8
// senders, 1-5 transactions each with occasional nonce gaps, gas limits from
// 21k to 480M (many near the remaining declared sum), values against the
// balance tiers, transfers between the pool's senders (in-block credit),
// creations, and fee caps around the base fee.
func (d *twoDimFixture) propPool(t *testing.T, seed int64) map[types.Address][]*transaction.Transaction {
	rng := rand.New(rand.NewSource(seed))
	perm := rng.Perm(len(d.addr))
	n := 2 + rng.Intn(7)
	chosen := perm[:n]
	boundary := []uint64{480_000_000, 479_979_000, 240_000_000, 239_979_000, 240_021_000, 160_000_000, 159_986_000,
		120_000_000, 101_000_000, 110_000_000, 170_000_000, 200_000_000, 21_000, 21_001, 20_999, 53_000}
	values := []int64{0, 0, 1, 20, 50, 200, 1_000, 10_000, 600_000} // milli-ETH
	pending := map[types.Address][]*transaction.Transaction{}
	if rng.Intn(3) == 0 {
		// Fund-then-spend: a funded sender pays an empty one exactly the
		// worst case of the empty one's transactions, one wei less or one
		// more; one time in three the spender bids higher, so it is picked
		// before it is funded.
		funder := propFunders[rng.Intn(len(propFunders))]
		spender := propEmpty[rng.Intn(len(propEmpty))]
		spends := 1 + rng.Intn(2)
		feeCap := uint64(1 + rng.Intn(1_000))
		worst := new(uint256.Int)
		var spenderTxs []*transaction.Transaction
		spendTip, fundTip := uint64(1), uint64(31)
		if rng.Intn(3) == 0 {
			spendTip, fundTip = 31, 1
		}
		to := types.Address{0xbe, 0xef, 0xff}
		for k := 0; k < spends; k++ {
			gas := uint64(21_000 + rng.Intn(50_000))
			v := ethWei(int64(rng.Intn(3)))
			c := new(uint256.Int).Mul(uint256.NewInt(gas), uint256.NewInt(feeCap*1_000_000_000))
			worst.Add(worst, c.Add(c, v))
			spenderTxs = append(spenderTxs, d.signTx(t, spender, uint64(k), spendTip, gas, &to, v, feeCap, nil))
		}
		switch rng.Intn(3) {
		case 0:
			worst.SubUint64(worst, 1)
		case 1:
			worst.AddUint64(worst, 1)
		}
		sp := d.addr[spender]
		pending[d.addr[funder]] = []*transaction.Transaction{d.signTx(t, funder, 0, fundTip, 21_000, &sp, worst, 1_000, nil)}
		pending[sp] = spenderTxs
		// The random senders below are drawn from the others.
		var rest []int
		for _, i := range chosen {
			if i != funder && i != spender {
				rest = append(rest, i)
			}
		}
		chosen = rest
	}
	for _, i := range chosen {
		cnt := 1 + rng.Intn(5)
		tip := uint64(1 + rng.Intn(30))
		nonce := uint64(0)
		for k := 0; k < cnt; k++ {
			if rng.Intn(10) == 0 {
				nonce++ // gap
			}
			var gas uint64
			switch r := rng.Intn(10); {
			case r < 4:
				gas = 21_000 + uint64(rng.Intn(80_000))
			case r < 7:
				gas = 1_000_000 + uint64(rng.Int63n(479_000_000))
			default:
				gas = boundary[rng.Intn(len(boundary))]
			}
			value := ethWei(values[rng.Intn(len(values))])
			var to *types.Address
			var data []byte
			switch r := rng.Intn(20); {
			case r < 3:
				data = create64KInitcode
				value = uint256.NewInt(0)
			case r < 12:
				a := d.addr[chosen[rng.Intn(len(chosen))]]
				to = &a
			default:
				a := types.Address{0xbe, 0xef, byte(rng.Intn(256))}
				to = &a
			}
			feeCap := uint64(1 + rng.Intn(1_000))
			tipK := tip
			if rng.Intn(25) == 0 {
				tipK = feeCap + 1 // tip above the cap
			}
			pending[d.addr[i]] = append(pending[d.addr[i]], d.signTx(t, i, nonce, tipK, gas, to, value, feeCap, data))
			nonce++
		}
	}
	return pending
}

// Property over thousands of seeded pools, both directions:
//   - soundness: every built block passes the follower vote check;
//   - exactness: every transaction the builder's includability check refused
//     makes the vote check fail when added, at the point it was refused, to
//     the block packed so far (the check refuses nothing the followers would
//     accept).
//
// N42_TEST_FILL_INCL_OFF=1 runs the unfixed builder (no check).
func TestFillProfile1PropertyDeferredVoteCheck(t *testing.T) {
	seeds := 5_000
	if testing.Short() {
		seeds = 300
	}
	if os.Getenv("N42_TEST_FILL_INCL_OFF") == "1" {
		fillIncludabilityOff = true
		defer func() { fillIncludabilityOff = false }()
	}
	tiers := []int64{0, 1, 20, 50, 200, 1_000, 10_000, 500_000, 1_000_000_000} // milli-ETH
	balances := make([]string, 27)
	for i := range balances {
		balances[i] = hexWei(ethWei(tiers[i%len(tiers)]))
		if tiers[i%len(tiers)] == 0 {
			// 1 wei: the account exists, so a 21000-gas transfer to it
			// succeeds (TestFillProfile1CreditFromFailedTransfer).
			balances[i] = "0x1"
		}
	}
	d := newTwoDimFixtureBalances(t, balances)
	w := mnTNewIdleWorker(t, d.f, &mnTStubTxsPool{})
	w.setCoinbase(d.f.Coinbase)

	start := time.Now()
	var unsound, inexact, packed, refused int
	reasons := map[string]int{}
	for seed := int64(0); seed < int64(seeds); seed++ {
		built, soundErr, refusals, verdicts := d.propFill(t, w, d.propPool(t, seed))
		packed += len(built)
		refused += len(refusals)
		if soundErr != nil {
			unsound++
			if unsound <= 5 {
				t.Logf("seed %d: built block (%d txs) fails the vote check: %v", seed, len(built), soundErr)
			}
		}
		for _, r := range refusals {
			reasons[propReason(r.err)]++
		}
		for k, v := range verdicts {
			if v == nil {
				inexact++
				if inexact <= 5 {
					t.Logf("seed %d: refused tx (nonce %d gas %d) at %d passes the vote check", seed, refusals[k].tx.Nonce(), refusals[k].tx.Gas(), refusals[k].at)
				}
			}
		}
	}
	t.Logf("%d seeds in %v: %d txs packed, %d checker refusals; unsound blocks %d, inexact refusals %d",
		seeds, time.Since(start).Round(time.Millisecond), packed, refused, unsound, inexact)
	t.Logf("refusals by reason: %v", reasons)
	if unsound != 0 || inexact != 0 {
		t.Fatalf("unsound blocks %d, inexact refusals %d", unsound, inexact)
	}
}

func propReason(err error) string {
	switch {
	case errors.Is(err, internal.ErrGasLimitReached):
		return "gasSum"
	case errors.Is(err, internal.ErrNonceTooLow):
		return "nonceLow"
	case errors.Is(err, internal.ErrNonceTooHigh):
		return "nonceHigh"
	case errors.Is(err, internal.ErrFeeCapTooLow):
		return "feeCap"
	case strings.Contains(err.Error(), "exceeds balance"):
		return "balance"
	case strings.Contains(err.Error(), "intrinsic gas"):
		return "intrinsic"
	}
	return "other"
}
