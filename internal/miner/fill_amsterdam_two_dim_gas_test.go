// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"crypto/ecdsa"
	"errors"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// p1BlockGasLimit is the Profile-1 block gas limit (config.hotstuff.gasLimit).
const p1BlockGasLimit = 480_000_000

// create64KStateGas is the EIP-8037 state gas of one 65,536-byte deployment
// (TestProfile1DeploySizeBoundary pins it).
const create64KStateGas = 100_453_680

// create64KInitcode is PUSH3 0x010000, PUSH0, RETURN: it deploys 65,536 zero
// bytes.
var create64KInitcode = []byte{0x62, 0x01, 0x00, 0x00, 0x5f, 0xf3}

// twoDimFixture is a Glamsterdam (EIP-8037) chain with extra funded senders
// whose keys the test holds.
type twoDimFixture struct {
	f    *mnTChainFixture
	keys []*ecdsa.PrivateKey
	addr []types.Address
	// voteErr is the follower vote check's verdict on the last fill.
	voteErr error
	// tl is the fill timeline of the last fill.
	tl fillTimeline
	// untraced, when set, makes the reader the fill checks accounts through.
	untraced func(state.StateReader) state.StateReader
}

func newTwoDimFixture(t *testing.T, senders int) *twoDimFixture {
	t.Helper()
	balances := make([]string, senders)
	for i := range balances {
		balances[i] = "0xd3c21bcecceda1000000" // 1M ETH
	}
	return newTwoDimFixtureBalances(t, balances)
}

// newTwoDimFixtureBalances is newTwoDimFixture with one sender per balance
// (hex wei).
func newTwoDimFixtureBalances(t *testing.T, balances []string) *twoDimFixture {
	t.Helper()
	senders := len(balances)
	d := &twoDimFixture{}
	for i := 0; i < senders; i++ {
		k, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		d.keys = append(d.keys, k)
		d.addr = append(d.addr, crypto.PubkeyToAddress(k.PublicKey))
	}
	d.f = mnTNewChainFixtureWith(t, func(cfg *params.ChainConfig, alloc conf.GenesisAlloc) {
		zero := big.NewInt(0)
		cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime, cfg.OsakaTime, cfg.GlamsterdamTime = zero, zero, zero, zero, zero
		for _, dep := range internal.PragueSystemContractDeployments() {
			alloc[dep.Address] = dep.Account
		}
		alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}
		alloc[vm2.BuilderDepositRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
		alloc[vm2.BuilderExitRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
		for i, a := range d.addr {
			alloc[a] = conf.GenesisAccount{Balance: balances[i]}
		}
	})
	return d
}

// sign signs a dynamic-fee transaction from sender i. The tip orders the
// builder's picks (higher first).
func (d *twoDimFixture) sign(t *testing.T, i int, nonce, tipGwei, gas uint64, to *types.Address, data []byte) *transaction.Transaction {
	t.Helper()
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID:   uint256.MustFromBig(d.f.Config.ChainID),
		Nonce:     nonce,
		GasTipCap: uint256.NewInt(tipGwei * 1_000_000_000),
		GasFeeCap: uint256.NewInt(1_000 * 1_000_000_000),
		Gas:       gas,
		To:        to,
		Value:     uint256.NewInt(0),
		Data:      data,
	}), transaction.LatestSignerForChainID(d.f.Config.ChainID), d.keys[i])
	if err != nil {
		t.Fatalf("SignTx: %v", err)
	}
	tx.SetFrom(d.addr[i])
	return tx
}

// fill runs the builder's fill (worker.fillTransactions, the serial
// Glamsterdam path) over pending on a fresh 480M-gas Profile-1 block and
// returns the built environment.
func (d *twoDimFixture) fill(t *testing.T, pending map[types.Address][]*transaction.Transaction) *environment {
	t.Helper()
	w := mnTNewIdleWorker(t, d.f, &mnTStubTxsPool{})
	w.setCoinbase(d.f.Coinbase)
	ibs, env := mnTPrepareEnvAndState(t, w, d.f)
	if d.untraced != nil {
		env.untracedReader = d.untraced(ibs.GetStateReader())
	}
	// The fixture genesis carries 30M; the block under test carries the
	// Profile-1 limit, and the pool is sized from it as makeEnv does.
	env.header.GasLimit = p1BlockGasLimit
	env.gasPool = new(common.GasPool).AddGas(p1BlockGasLimit)
	// The fixture chain cannot start as Profile 1 (it implies deferred
	// execution); the fill reads the profile from the worker's config, which
	// the chain shares, so it is switched for the fill only.
	w.chainConfig.N42Profile = params.N42Profile1
	defer func() { w.chainConfig.N42Profile = 0 }()
	w.txsPool = &mnTStubTxsPool{pending: pending}
	getHeader := func(types.Hash, uint64) *block.Header { return nil }
	if err := w.fillTransactions(nil, env, ibs, getHeader, nil, newBuildStallWatchdog(false, ""), &d.tl); err != nil {
		t.Fatalf("fillTransactions: %v", err)
	}
	// The follower's Round-1 vote check (CheckDeferredBlock's transaction
	// rules) against the parent state the fill read.
	d.voteErr = internal.CheckDeferredTxs(w.chainConfig, env.header, env.txs, ibs.GetStateReader())
	return env
}

// insertRaw assembles txs into a child of the fixture head carrying the
// Profile-1 gas limit, without executing them, and imports it through
// BlockChain.InsertChain.
func (d *twoDimFixture) insertRaw(t *testing.T, txs []*transaction.Transaction) error {
	t.Helper()
	bc := d.f.Chain
	parent := bc.CurrentBlock()
	ph := parent.Header().(*block.Header)
	header := &block.Header{
		ParentHash: parent.Hash(),
		Number:     new(uint256.Int).AddUint64(ph.Number, 1),
		GasLimit:   p1BlockGasLimit,
		Time:       ph.Time + 10,
		Coinbase:   d.f.Coinbase,
		BaseFee:    uint256.NewInt(1),
		Difficulty: uint256.NewInt(1),
		GasUsed:    uint64(len(txs)) * create64KStateGas,
	}
	if err := d.f.Engine.Prepare(bc, header); err != nil {
		t.Fatal(err)
	}
	blk := block.NewBlockFromReceipt(header, txs, nil, nil, nil)
	_, err := bc.InsertChain([]block.IBlock{blk})
	return err
}

// Five pending 65,536-byte creations, 100,453,680 state gas each (502.3M in
// all, above the 480M limit). Under deferred execution the builder admits a
// transaction only while the DECLARED gas limits of the block stay within
// the header's limit (the follower vote check, AM19), and then by EIP-8037
// (CheckGasAmsterdam(min(gas, 2^24), gas)):
//   - gas 200M: two (400M declared; a third would declare 600M, which
//     the two-dimension rule alone admitted);
//   - gas 110M: after four, 480M - 401.8M = 78.2M < 110M, so four fit
//     (440M declared).
//
// The refused ones are skipped (account popped) and the build succeeds.
func TestFillTransactionsProfile1StateGasDimension(t *testing.T) {
	for _, c := range []struct {
		gas  uint64
		want int
	}{
		{200_000_000, 2},
		{110_000_000, 4},
	} {
		d := newTwoDimFixture(t, 5)
		pending := map[types.Address][]*transaction.Transaction{}
		for i := 0; i < 5; i++ {
			pending[d.addr[i]] = []*transaction.Transaction{d.sign(t, i, 0, uint64(10-i), c.gas, nil, create64KInitcode)}
		}
		env := d.fill(t, pending)
		if d.voteErr != nil {
			t.Fatalf("gas %d: built block fails the vote check: %v", c.gas, d.voteErr)
		}
		exec, st := env.gasPool.AmsterdamCounters()
		t.Logf("gas %d: included %d, exec %d, state %d, header gasUsed %d", c.gas, len(env.txs), exec, st, env.header.GasUsed)
		if len(env.txs) != c.want {
			t.Fatalf("gas %d: included %d creations, want %d", c.gas, len(env.txs), c.want)
		}
		for i, rc := range env.receipts {
			if rc.Status != 1 {
				t.Fatalf("gas %d: creation %d failed", c.gas, i)
			}
		}
		if wantState := uint64(c.want) * create64KStateGas; st != wantState || env.header.GasUsed != wantState {
			t.Fatalf("gas %d: state %d header %d, want %d", c.gas, st, env.header.GasUsed, wantState)
		}
		// The highest tips went in; the rest were skipped, not executed.
		for i, tx := range env.txs {
			if *tx.From() != d.addr[i] {
				t.Fatalf("gas %d: tx %d from %s, want sender %d", c.gas, i, tx.From(), i)
			}
		}
	}
}

// A block carrying all five creations is refused at import: the fourth (gas
// 200M) or fifth (gas 110M) fails the EIP-8037 inclusion check and the
// whole block is invalid with ErrGasLimitReached.
func TestInsertChainRefusesStateGasOverflow(t *testing.T) {
	for _, gas := range []uint64{200_000_000, 110_000_000} {
		d := newTwoDimFixture(t, 5)
		txs := make([]*transaction.Transaction, 0, 5)
		for i := 0; i < 5; i++ {
			txs = append(txs, d.sign(t, i, 0, 1, gas, nil, create64KInitcode))
		}
		err := d.insertRaw(t, txs)
		t.Logf("gas %d: import error: %v", gas, err)
		if !errors.Is(err, internal.ErrGasLimitReached) {
			t.Fatalf("gas %d: import err = %v, want ErrGasLimitReached", gas, err)
		}
	}
}

// A plain transfer with gas limit 1e9 (above the 480M block limit; below
// EIP-8037's 2^32-1 per-transaction cap) never fits the state dimension.
// The builder skips its sender's account (the sender's next nonce is left
// out with it) and packs the other senders; a block that includes it is
// refused at import.
func TestProfile1TransferAboveBlockGasLimit(t *testing.T) {
	d := newTwoDimFixture(t, 2)
	to := types.Address{0xbe, 0xef}
	huge := d.sign(t, 0, 0, 9, 1_000_000_000, &to, nil)
	next := d.sign(t, 0, 1, 9, 21_000, &to, nil)
	other := d.sign(t, 1, 0, 1, 21_000, &to, nil)
	env := d.fill(t, map[types.Address][]*transaction.Transaction{
		d.addr[0]: {huge, next},
		d.addr[1]: {other},
	})
	if len(env.txs) != 1 || env.txs[0].Hash() != other.Hash() {
		t.Fatalf("included %d txs, want only the other sender's transfer", len(env.txs))
	}

	err := d.insertRaw(t, []*transaction.Transaction{huge})
	t.Logf("import error: %v", err)
	if !errors.Is(err, internal.ErrGasLimitReached) {
		t.Fatalf("import err = %v, want ErrGasLimitReached", err)
	}
}
