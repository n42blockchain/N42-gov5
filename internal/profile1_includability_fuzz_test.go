// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"
)

// Differential fuzz of the Profile-1 vote-time includability check against
// execution. Property: a block that passes the check (deferredTxPlan +
// checkSenderStates on the parent's post-state, the transaction part of
// CheckDeferredBlock) executes without error the way StateProcessor.Process
// runs it (block start system calls, ApplyTransaction per transaction, block
// end system calls). The generator builds adversarial blocks, not builder
// blocks: every P1 type, gas at the intrinsic/floor/state-gas/2^24/block
// edges, fee caps around the base fee, values at the balance edge, nonce gaps
// and duplicates, fresh recipients, reverting and value-forwarding
// contracts, 7002/7251 requests, creations near the size caps and EIP-7702
// authorization lists whose authorities are senders of the block (right and
// wrong nonces, self-sponsored, delegations to reverting or draining code).
//
// N42_ISOUND_FUZZ_BLOCKS sets the number of blocks (default 300, about a
// second); N42_ISOUND_FUZZ_SEED the seed (default fixed). Each distinct
// failure class is minimized and reported once.

// fzCheckPanics counts panics inside the vote check (reported by the tests).
var fzCheckPanics atomic.Int64

const (
	fzSenders = 12
	fzExtra   = 3 // authority-only keys
)

var (
	fzRevert    = types.Address{0x0e, 0x0e}
	fzForward   = types.Address{0x0f, 0x0f}
	fzDrain     = types.Address{0x0d, 0x0d}
	fzSelfDest  = types.Address{0x5d, 0x5d}
	fzSink      = types.Address{0x51, 0x51}
	fz7002      = types.HexToAddress("0x00000961Ef480Eb55e80D19ad83579A64c007002")
	fz7251      = types.HexToAddress("0x0000BBdDc7CE488642fb579F8B00f3a590007251")
	fzDelegator = "fuzz-delegated-sender"
)

type fzAccount struct {
	key     *ecdsa.PrivateKey
	addr    types.Address
	balance *uint256.Int
	nonce   uint64
}

type fzWorld struct {
	r        *v3Runner
	accounts []*fzAccount // senders first, then the authority-only keys, then the delegated sender
	labels   map[types.Address]string
	baseFee  uint64 // the block's base fee the generator aims its fee caps at
}

func fzBalanceFor(i int) *uint256.Int {
	switch i % 6 {
	case 0:
		return nil // absent
	case 1:
		return uint256.NewInt(1)
	case 2:
		return uint256.NewInt(21_000 * v3FeeCap)
	case 3:
		return uint256.NewInt(21_000*v3FeeCap - 1)
	case 4:
		return uint256.NewInt(oneEther)
	default:
		return new(uint256.Int).Mul(uint256.NewInt(oneEther), uint256.NewInt(100))
	}
}

func newFzWorld(t *testing.T) *fzWorld { return newFzWorldOn(t, nil) }

// newFzWorldOn builds the world on base (nil: the P1 standard genesis).
func newFzWorldOn(t *testing.T, base *conf.Genesis) *fzWorld {
	t.Helper()
	alloc := map[types.Address]conf.GenesisAccount{}
	w := &fzWorld{labels: map[types.Address]string{}, baseFee: v3BaseFee}
	for i := 0; i < fzSenders+fzExtra+1; i++ {
		seed := fmt.Sprintf("fuzz-sender-%d", i)
		if i == fzSenders+fzExtra {
			seed = fzDelegator
		}
		key, addr := isoundKey(t, seed)
		a := &fzAccount{key: key, addr: addr, balance: new(uint256.Int)}
		bal := fzBalanceFor(i)
		if i >= fzSenders {
			bal = uint256.NewInt(oneEther)
		}
		if i%5 == 3 {
			a.nonce = 2
		}
		if bal != nil || a.nonce != 0 {
			if bal == nil {
				bal = new(uint256.Int)
			}
			a.balance.Set(bal)
			ga := conf.GenesisAccount{Balance: bal.Hex(), Nonce: a.nonce}
			if i == fzSenders+fzExtra {
				ga.Code = append(append([]byte{}, 0xef, 0x01, 0x00), fzRevert[:]...)
			}
			alloc[addr] = ga
		}
		w.accounts = append(w.accounts, a)
		w.labels[addr] = fmt.Sprintf("acct%d", i)
	}
	alloc[fzRevert] = conf.GenesisAccount{Balance: "0x0", Code: []byte{0x5f, 0x5f, 0xfd}}
	// CALL(gas, calldata[0:32] as address, callvalue, 0, 0, 0, 0)
	alloc[fzForward] = conf.GenesisAccount{Balance: "0x0", Code: []byte{0x5f, 0x5f, 0x5f, 0x5f, 0x34, 0x5f, 0x35, 0x5a, 0xf1, 0x00}}
	// CALL(gas, sink, selfbalance, 0, 0, 0, 0): drains whoever runs it.
	drain := append([]byte{0x5f, 0x5f, 0x5f, 0x5f, 0x47, 0x73}, fzSink[:]...)
	alloc[fzDrain] = conf.GenesisAccount{Balance: "0x0", Code: append(drain, 0x5a, 0xf1, 0x00)}
	// SELFDESTRUCT(calldata[0:32]): pays its balance to the given address.
	alloc[fzSelfDest] = conf.GenesisAccount{Balance: uint256.NewInt(oneEther).Hex(), Code: []byte{0x5f, 0x35, 0xff}}
	for addr, l := range map[types.Address]string{fzRevert: "REVERT", fzForward: "FORWARD", fzDrain: "DRAIN", fzSelfDest: "SELFDESTRUCT", fzSink: "SINK", fz7002: "7002", fz7251: "7251"} {
		w.labels[addr] = l
	}
	var r *v3Runner
	if base == nil {
		r, _ = newV3Runner(t, alloc)
	} else {
		for addr, acct := range alloc {
			base.Alloc[addr] = acct
		}
		r, _ = newV3RunnerFrom(t, base)
	}
	if err := r.tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r.tx = nil
	w.r = r
	return w
}

func (w *fzWorld) label(a *types.Address) string {
	if a == nil {
		return "CREATE"
	}
	if l, ok := w.labels[*a]; ok {
		return l
	}
	return "fresh:" + a.Hex()[:8]
}

// fzCheck is the transaction part of CheckDeferredBlock on the parent state.
func (w *fzWorld) check(hdr *block.Header, txs []*transaction.Transaction) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("CHECK PANIC: %v", p)
			fzCheckPanics.Add(1)
		}
	}()
	plan, err := deferredTxPlan(w.r.cfg, hdr, txs)
	if err != nil {
		return err
	}
	bc := &BlockChain{ChainDB: w.r.db, chainConfig: w.r.cfg}
	return bc.checkSenderStates(hdr.Number.Uint64(), plan)
}

// fzImport executes the block as StateProcessor.Process does, on a read
// transaction of the parent state; nothing is written.
func (w *fzWorld) importBlock(hdr *block.Header, txs []*transaction.Transaction) (int, error) {
	idx, err, _ := w.importStatuses(hdr, txs)
	return idx, err
}

// importStatuses is importBlock that also returns the receipt statuses of the
// transactions that applied.
func (w *fzWorld) importStatuses(hdr *block.Header, txs []*transaction.Transaction) (idx int, err error, st []uint64) {
	// Test-only: a panic is reported as a violation class, not a crash.
	defer func() {
		if p := recover(); p != nil {
			idx, err, st = -4, fmt.Errorf("PANIC: %v", p), nil
		}
	}()
	rtx, err := w.r.db.BeginRo(context.Background())
	if err != nil {
		return -1, err, nil
	}
	defer rtx.Rollback()
	cfg := w.r.cfg
	ibs := state.New(state.NewPlainStateReader(rtx))
	ibs.ApplyUnchangedAccountRule(cfg, hdr.Time)
	if err := ProcessExecutionBlockStart(hdr.ParentBeaconRoot, cfg, ibs, hdr, nil); err != nil {
		return -2, fmt.Errorf("block start: %w", err), nil
	}
	coinbase := hdr.Coinbase
	gp := new(common.GasPool).AddGas(hdr.GasLimit)
	var usedGas uint64
	hashFn := func(uint64) types.Hash { return types.Hash{} }
	receipts := make([]*block.Receipt, 0, len(txs))
	for i, tx := range txs {
		ibs.Prepare(tx.Hash(), types.Hash{}, i)
		receipt, _, err := ApplyTransaction(cfg, hashFn, nil, &coinbase, gp, ibs, state.NewNoopWriter(), hdr, tx, &usedGas, vm2.Config{})
		if err != nil {
			return i, err, statuses(receipts)
		}
		receipts = append(receipts, receipt)
	}
	if _, err := ProcessExecutionBlockEnd(receipts, cfg, ibs, hdr, nil); err != nil {
		return -3, fmt.Errorf("block end: %w", err), statuses(receipts)
	}
	return -1, nil, statuses(receipts)
}

func statuses(receipts []*block.Receipt) []uint64 {
	out := make([]uint64, len(receipts))
	for i, r := range receipts {
		out[i] = r.Status
	}
	return out
}

// fzGen is one block's generator state.
type fzGen struct {
	w       *fzWorld
	rnd     *rand.Rand
	chainID *uint256.Int
	planned []uint64       // next nonce each account's own transactions use
	spent   []*uint256.Int // worst-case cost planned so far
	gasLeft uint64
	desc    map[*transaction.Transaction]string
	// m is the block's adversity: the chance each choice takes its edge or
	// invalid branch instead of the plain one.
	m        float64
	lastPaid int
}

func (g *fzGen) pick(n int) int { return g.rnd.Intn(n) }

func (g *fzGen) chance(p float64) bool { return g.rnd.Float64() < p }

// adv reports whether this choice takes its adversarial branch.
func (g *fzGen) adv() bool { return g.chance(g.m) }

func (g *fzGen) nonceFor(i int) uint64 {
	n := g.planned[i]
	switch {
	case !g.adv():
		g.planned[i]++
		return n
	case g.chance(0.4) && n > 0:
		return n - 1
	case g.chance(0.5):
		return n + 1
	default:
		return n
	}
}

func (g *fzGen) recipient(sender int) (*types.Address, []byte) {
	acc := g.w.accounts
	switch g.pick(11) {
	case 0, 1:
		a := acc[g.pick(fzSenders)].addr
		return &a, nil
	case 2:
		var a types.Address
		g.rnd.Read(a[:])
		return &a, nil
	case 3:
		a := fzRevert
		return &a, nil
	case 4:
		a := fzForward
		var target types.Hash
		copy(target[12:], acc[g.pick(fzSenders)].addr[:])
		return &a, target[:]
	case 5:
		a := fzSelfDest
		var target types.Hash
		copy(target[12:], acc[g.pick(fzSenders)].addr[:])
		return &a, target[:]
	case 6:
		a := fz7002
		if g.chance(0.5) {
			a = fz7251
		}
		data := make([]byte, 56+g.pick(3)*20)
		g.rnd.Read(data)
		return &a, data
	case 7:
		a := acc[fzSenders+fzExtra].addr // the delegated EOA (reverting delegate)
		return &a, nil
	case 8:
		a := acc[sender].addr
		return &a, nil
	case 9:
		a := fzDrain
		return &a, nil
	default:
		return nil, nil // creation
	}
}

func (g *fzGen) data(to *types.Address, base []byte) []byte {
	if to == nil {
		switch g.pick(5) {
		case 0:
			n := []int{1, 24_576, 65_536, 65_537}[g.pick(4)]
			return []byte{0x62, byte(n >> 16), byte(n >> 8), byte(n), 0x5f, 0xf3}
		case 1:
			n := []int{131_072, 131_073}[g.pick(2)]
			d := make([]byte, n)
			d[0] = 0x00 // STOP
			return d
		default:
			return []byte{0x60, 0x01, 0x5f, 0xf3} // deploy one byte
		}
	}
	if base != nil {
		return base
	}
	switch g.pick(6) {
	case 0, 1, 2:
		return nil
	case 3:
		d := make([]byte, 1+g.pick(300))
		g.rnd.Read(d)
		return d
	case 4:
		d := make([]byte, 1+g.pick(64))
		return d // zero bytes: floor-heavy relative to intrinsic
	default:
		if g.chance(0.05) {
			d := make([]byte, 262_000+g.pick(10_000))
			for i := range d {
				d[i] = 1
			}
			return d
		}
		d := make([]byte, 100+g.pick(2_000))
		g.rnd.Read(d)
		return d
	}
}

func (g *fzGen) accessList() transaction.AccessList {
	if !g.chance(0.3) {
		return nil
	}
	al := transaction.AccessList{}
	for i := 0; i <= g.pick(2); i++ {
		at := transaction.AccessTuple{Address: g.w.accounts[g.pick(len(g.w.accounts))].addr}
		for j := 0; j < g.pick(3); j++ {
			at.StorageKeys = append(at.StorageKeys, types.Hash{byte(j)})
		}
		al = append(al, at)
	}
	return al
}

func (g *fzGen) auths(sender int) (transaction.AuthorizationList, string) {
	var list transaction.AuthorizationList
	var desc []string
	for i := 0; i <= g.pick(3); i++ {
		ai := g.pick(fzSenders + fzExtra)
		if g.chance(0.3) {
			ai = sender // self-sponsored
		}
		n := g.planned[ai]
		if ai == sender {
			n++ // the sender's own nonce moves first
		}
		switch {
		case g.chance(0.6):
		case g.chance(0.5):
			n++
		case n > 0:
			n--
		}
		if g.chance(0.4) {
			// a generator that knows the rule: later transactions of the
			// authority use the bumped nonce
			g.planned[ai] = n + 1
		}
		chainID := *g.chainID
		switch g.pick(8) {
		case 0:
			chainID.Clear()
		case 1:
			chainID.AddUint64(&chainID, 1)
		}
		delegate := []types.Address{fzRevert, fzDrain, fzForward, {}}[g.pick(4)]
		a := signAuthorization(g.w.r.t, g.w.accounts[ai].key, &transaction.Authorization{ChainID: chainID, Address: delegate, Nonce: n})
		list = append(list, a)
		desc = append(desc, fmt.Sprintf("auth(acct%d nonce %d chain %s -> %s)", ai, n, chainID.Dec(), g.w.label(&delegate)))
	}
	return list, strings.Join(desc, " ")
}

func (g *fzGen) gas(from types.Address, to *types.Address, value *uint256.Int, data []byte, al transaction.AccessList, auths transaction.AuthorizationList) uint64 {
	hasValue := !value.IsZero()
	self := to != nil && *to == from
	ig, _ := IntrinsicGas(data, al, auths, to == nil, true, true, true, true, true, hasValue, self)
	floor, _ := floorDataGasAmsterdam(from, to, value, data, al)
	choices := []uint64{ig, ig - 1, floor, floor - 1, 21_000, 21_000 + 183_600, ig + uint64(g.pick(300_000)),
		max(ig, floor) + uint64(g.pick(400_000)), 1_000_000, 1<<24 + 1_000, g.gasLeft, g.gasLeft + 1}
	if g.adv() {
		return choices[g.pick(len(choices))]
	}
	gas := max(ig, floor) + uint64(g.pick(500_000))
	if to == nil || len(auths) > 0 || g.chance(0.3) {
		gas += 1_500_000 // room for state gas
	}
	return gas
}

func (g *fzGen) value(sender int, gas uint64, feeCap *uint256.Int) *uint256.Int {
	acc := g.w.accounts[sender]
	left := new(uint256.Int)
	if acc.balance.Gt(g.spent[sender]) {
		left.Sub(acc.balance, g.spent[sender])
	}
	gc := new(uint256.Int).Mul(uint256.NewInt(gas), feeCap)
	edge := new(uint256.Int)
	if left.Gt(gc) {
		edge.Sub(left, gc)
	}
	if !g.adv() {
		if g.chance(0.5) {
			return new(uint256.Int)
		}
		v := uint256.NewInt(uint64(1 + g.pick(1_000)))
		return v.Mul(v, uint256.NewInt(1_000_000_000_000_000)) // up to 1 ether
	}
	switch g.pick(7) {
	case 0, 1:
		return new(uint256.Int)
	case 2:
		return uint256.NewInt(1)
	case 3:
		return edge
	case 4:
		return new(uint256.Int).AddUint64(edge, 1)
	case 5:
		if edge.IsZero() {
			return edge
		}
		return new(uint256.Int).SubUint64(edge, 1)
	default:
		return uint256.NewInt(uint64(g.pick(1_000_000)) * 1_000_000_000_000)
	}
}

func (g *fzGen) tx() *transaction.Transaction {
	w := g.w
	sender := g.pick(fzSenders)
	if !g.adv() {
		sender = []int{4, 5, 10, 11}[g.pick(4)] // funded accounts
		if g.chance(0.3) {
			sender = g.lastPaid // spend what an earlier tx paid
		}
	}
	if g.chance(0.04 * g.m) {
		sender = fzSenders + fzExtra // the delegated EOA
	}
	acc := w.accounts[sender]
	typ := []byte{0, 1, 2, 2, 4, 4}[g.pick(6)]
	nonce := g.nonceFor(sender)
	base := uint256.NewInt(w.baseFee)
	feeCap := []*uint256.Int{new(uint256.Int).SubUint64(base, 1), base, uint256.NewInt(v3FeeCap), uint256.NewInt(3 * w.baseFee)}[g.pick(4)]
	if !g.adv() {
		feeCap = uint256.NewInt(v3FeeCap)
	}
	tip := []*uint256.Int{new(uint256.Int), uint256.NewInt(1), feeCap, new(uint256.Int).AddUint64(feeCap, 1)}[g.pick(4)]
	if !g.adv() {
		tip = new(uint256.Int).Set(feeCap)
	}
	to, base2 := g.recipient(sender)
	if typ == 4 && to == nil && g.chance(0.9) {
		a := w.accounts[g.pick(fzSenders)].addr
		to = &a
	}
	data := g.data(to, base2)
	if to != nil {
		for i, a := range w.accounts[:fzSenders] {
			if a.addr == *to {
				g.lastPaid = i
			}
		}
	}
	al := g.accessList()
	var auths transaction.AuthorizationList
	authDesc := ""
	if typ == 4 && g.chance(0.95) {
		auths, authDesc = g.auths(sender)
	}
	value := new(uint256.Int)
	gas := g.gas(acc.addr, to, value, data, al, auths)
	value = g.value(sender, gas, feeCap)
	if !value.IsZero() {
		gas = g.gas(acc.addr, to, value, data, al, auths)
	}
	if gas <= g.gasLeft {
		g.gasLeft -= gas
	} else {
		g.gasLeft = 0
	}
	cost := new(uint256.Int).Mul(uint256.NewInt(gas), feeCap)
	cost.Add(cost, value)
	g.spent[sender].Add(g.spent[sender], cost)

	var inner transaction.TxData
	switch typ {
	case 0:
		inner = &transaction.LegacyTx{Nonce: nonce, GasPrice: feeCap, Gas: gas, To: to, Value: value, Data: data}
	case 1:
		inner = &transaction.AccessListTx{ChainID: g.chainID, Nonce: nonce, GasPrice: feeCap, Gas: gas, To: to, Value: value, Data: data, AccessList: al}
	case 2:
		inner = &transaction.DynamicFeeTx{ChainID: g.chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: gas, To: to, Value: value, Data: data, AccessList: al}
	default:
		inner = &transaction.SetCodeTx{ChainID: g.chainID, Nonce: nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: gas, To: to, Value: value, Data: data, AccessList: al, AuthList: auths}
	}
	tx, err := transaction.SignTx(transaction.NewTx(inner), w.r.signer, acc.key)
	if err != nil {
		w.r.t.Fatal(err)
	}
	g.desc[tx] = fmt.Sprintf("acct%d type %d nonce %d to %s value %s gas %d feeCap %s tip %s data %dB al %d %s",
		sender, typ, nonce, w.label(to), value.Dec(), gas, feeCap.Dec(), tip.Dec(), len(data), len(al), authDesc)
	return tx
}

func (w *fzWorld) genBlock(rnd *rand.Rand, gasLimit uint64, desc map[*transaction.Transaction]string) []*transaction.Transaction {
	chainID, _ := uint256.FromBig(w.r.cfg.ChainID)
	g := &fzGen{w: w, rnd: rnd, chainID: chainID, gasLeft: gasLimit, desc: desc, m: []float64{0, 0.05, 0.15, 0.4}[rnd.Intn(4)], lastPaid: 5}
	for _, a := range w.accounts {
		g.planned = append(g.planned, a.nonce)
		g.spent = append(g.spent, new(uint256.Int))
	}
	n := 1 + rnd.Intn(10)
	txs := make([]*transaction.Transaction, 0, n)
	for i := 0; i < n; i++ {
		txs = append(txs, g.tx())
	}
	return txs
}

// fzClass names a failure: the sentinel the execution error wraps, else the
// message's first words.
func fzClass(idx int, err error) string {
	sentinels := []error{ErrNonceTooLow, ErrNonceTooHigh, ErrNonceMax, ErrInsufficientFunds, ErrInsufficientFundsForTransfer,
		ErrFloorDataGas, ErrIntrinsicGas, ErrGasLimitTooHigh, ErrSenderNoEOA, ErrMaxInitCodeSizeExceeded, ErrFeeCapTooLow,
		ErrTipAboveFeeCap, ErrSetCodeTxCreate, ErrEmptyAuthList, common.ErrGasLimitReached, ErrGasUintOverflow}
	for _, s := range sentinels {
		if errors.Is(err, s) {
			return s.Error()
		}
	}
	msg := err.Error()
	if len(msg) > 48 {
		msg = msg[:48]
	}
	if idx < -1 {
		return "block-level: " + msg
	}
	return msg
}

// fzViolation reports whether txs pass the check and fail import, and how.
func (w *fzWorld) violation(hdr *block.Header, txs []*transaction.Transaction) (string, int, error, bool) {
	if err := w.check(hdr, txs); err != nil {
		return "", 0, nil, false
	}
	idx, err := w.importBlock(hdr, txs)
	if err == nil {
		return "", 0, nil, false
	}
	return fzClass(idx, err), idx, err, true
}

// shape is a minimized block's signature: per transaction its type, the
// recipient's kind, whether it pays value and how it ended (ok, failed
// receipt, or the failing transaction).
func (w *fzWorld) shape(txs []*transaction.Transaction, st []uint64, failAt int) string {
	parts := make([]string, len(txs))
	for i, tx := range txs {
		kind := w.label(tx.To())
		if strings.HasPrefix(kind, "acct") {
			kind = "acct"
		}
		if strings.HasPrefix(kind, "fresh") {
			kind = "fresh"
		}
		if tx.To() != nil {
			if from, err := transaction.Sender(w.r.signer, tx); err == nil && from == *tx.To() {
				kind = "self"
			}
		}
		if len(tx.AuthList()) > 0 {
			kind += "+auth"
		}
		end := "?"
		switch {
		case i == failAt:
			end = "ERR"
		case i < len(st) && st[i] == 1:
			end = "ok"
		case i < len(st):
			end = "failed"
		}
		v := ""
		if tx.Value() != nil && !tx.Value().IsZero() {
			v = "+value"
		}
		parts[i] = fmt.Sprintf("t%d->%s%s:%s", tx.Type(), kind, v, end)
	}
	return strings.Join(parts, " ")
}

// rootCause names which candidate rule would refuse a violating block:
// "credit" (the block passes only with in-block credits; sub-tagged by why
// the paying transaction did not deliver), "authority-is-sender" (an
// authorization's authority sends a transaction in the block), "floor"
// (a gas limit below the EIP-7623/7976 floor, or the floor or intrinsic
// cost above 2^24). None of them: "UNEXPLAINED", a new class.
func (w *fzWorld) rootCause(hdr *block.Header, txs []*transaction.Transaction, st []uint64, failAt int) string {
	var causes []string
	signer := w.r.signer
	senders := map[types.Address]bool{}
	for _, tx := range txs {
		if from, err := transaction.Sender(signer, tx); err == nil {
			senders[from] = true
		}
	}
	for _, tx := range txs {
		for _, a := range tx.AuthList() {
			if a == nil {
				continue
			}
			if auth, err := a.RecoverSigner(); err == nil && senders[auth] {
				causes = append(causes, "authority-is-sender")
				goto floor
			}
		}
	}
floor:
	for _, tx := range txs {
		from, _ := transaction.Sender(signer, tx)
		v := tx.Value()
		if v == nil {
			v = new(uint256.Int)
		}
		ig, _ := IntrinsicGas(tx.Data(), tx.AccessList(), tx.AuthList(), tx.To() == nil, true, true, true, true, true, !v.IsZero(), tx.To() != nil && *tx.To() == from)
		fl, _ := floorDataGasAmsterdam(from, tx.To(), v, tx.Data(), tx.AccessList())
		if tx.Gas() < fl || max(ig, fl) > 1<<24 {
			causes = append(causes, "floor")
			break
		}
	}
	if plan, err := deferredTxPlan(w.r.cfg, hdr, txs); err == nil {
		credited := false
		for _, sd := range plan {
			if !sd.credit.IsZero() {
				credited = true
			}
			sd.credit.Clear()
		}
		bc := &BlockChain{ChainDB: w.r.db, chainConfig: w.r.cfg}
		if credited && bc.checkSenderStates(hdr.Number.Uint64(), plan) != nil {
			causes = append(causes, "credit("+w.creditWhy(txs, st, failAt)+")")
		}
	}
	if len(causes) == 0 {
		return "UNEXPLAINED " + w.shape(txs, st, failAt)
	}
	return strings.Join(causes, "+")
}

// creditWhy says why a payment to the failing transaction's sender was not
// delivered.
func (w *fzWorld) creditWhy(txs []*transaction.Transaction, st []uint64, failAt int) string {
	if failAt < 0 || failAt >= len(txs) {
		return "?"
	}
	payee, _ := transaction.Sender(w.r.signer, txs[failAt])
	rtx, err := w.r.db.BeginRo(context.Background())
	if err != nil {
		return "?"
	}
	defer rtx.Rollback()
	acc, _ := state.NewPlainStateReader(rtx).ReadAccountData(payee)
	fresh := acc == nil
	for i := 0; i < failAt && i < len(st); i++ {
		tx := txs[i]
		if tx.To() == nil || *tx.To() != payee || tx.Value() == nil || tx.Value().IsZero() || st[i] == 1 {
			continue
		}
		switch {
		case len(tx.AuthList()) > 0:
			return "payment by a halted set-code tx"
		case fresh:
			return "payment to a fresh account OOG on new-account state gas"
		default:
			return "payment failed"
		}
	}
	return "payment delivered, balance lowered otherwise"
}

// minimize drops transactions while the block still violates with class.
func (w *fzWorld) minimize(hdr *block.Header, txs []*transaction.Transaction, class string) []*transaction.Transaction {
	for changed := true; changed; {
		changed = false
		for i := len(txs) - 1; i >= 0; i-- {
			cand := append(append([]*transaction.Transaction{}, txs[:i]...), txs[i+1:]...)
			if len(cand) == 0 {
				continue
			}
			if c, _, _, bad := w.violation(hdr, cand); bad && c == class {
				txs, changed = cand, true
			}
		}
	}
	return txs
}

func fzEnvInt(name string, def int64) int64 {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func TestP1IncludabilityDifferentialFuzz(t *testing.T) {
	blocks := fzEnvInt("N42_ISOUND_FUZZ_BLOCKS", 300)
	seed := fzEnvInt("N42_ISOUND_FUZZ_SEED", 20261201)
	w := newFzWorld(t)
	hdr := isoundHeader(w.r)
	rnd := rand.New(rand.NewSource(seed))
	type found struct {
		count int
		first []string
		err   string
	}
	classes := map[string]*found{}
	raw := map[string]int{}
	var passed, refused int
	start := time.Now()
	for b := int64(0); b < blocks; b++ {
		desc := map[*transaction.Transaction]string{}
		txs := w.genBlock(rnd, hdr.GasLimit, desc)
		if err := w.check(hdr, txs); err != nil {
			refused++
			continue
		}
		passed++
		idx, err := w.importBlock(hdr, txs)
		if err == nil {
			continue
		}
		class := fzClass(idx, err)
		raw[class]++
		if raw[class] > 200 {
			continue // shapes of this class already sampled
		}
		min := w.minimize(hdr, txs, class)
		midx, merr, st := w.importStatuses(hdr, min)
		key := class + " | " + w.rootCause(hdr, min, st, midx)
		f := classes[key]
		if f == nil {
			f = &found{err: fmt.Sprintf("tx %d: %v", midx, merr)}
			for _, tx := range min {
				f.first = append(f.first, desc[tx])
			}
			classes[key] = f
		}
		f.count++
	}
	t.Logf("seed %d: %d blocks in %s, %d passed the check, %d refused", seed, blocks, time.Since(start).Round(time.Millisecond), passed, refused)
	for c, n := range raw {
		t.Logf("raw class %q: %d violating blocks", c, n)
	}
	names := make([]string, 0, len(classes))
	for c := range classes {
		names = append(names, c)
	}
	sort.Strings(names)
	for _, c := range names {
		f := classes[c]
		t.Errorf("VIOLATION class %q: %d blocks passed the check and failed import; minimized (%s):\n  %s", c, f.count, f.err, strings.Join(f.first, "\n  "))
	}
}
