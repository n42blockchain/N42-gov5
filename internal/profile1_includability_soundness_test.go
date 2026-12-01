// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"crypto/ecdsa"
	"errors"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/state"
)

// Soundness probes for the Profile-1 vote-time includability check
// (CheckDeferredBlock -> deferredTxPlan + checkSenderStates): "a block that
// passes the check MUST be importable". Each probe builds a block on the P1
// standard genesis (Amsterdam active), runs the two functions the vote check
// runs on the parent's post-state, then executes the block the way
// StateProcessor.Process does (ApplyTransaction per transaction; an error
// there fails the block). Each shape here once passed the check and failed
// import; the final rule (no in-block credit, the authority rule, the
// calldata floor) refuses all of them.

func isoundKey(t *testing.T, seed string) (*ecdsa.PrivateKey, types.Address) {
	t.Helper()
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte(seed)))
	if err != nil {
		t.Fatal(err)
	}
	return key, crypto.PubkeyToAddress(key.PublicKey)
}

// isoundHeader is the next block's header on the runner's parent.
func isoundHeader(r *v3Runner) *block.Header {
	beaconRoot := types.Hash{}
	return &block.Header{
		ParentHash:       r.parent.Hash(),
		Coinbase:         r.coinbase,
		Number:           uint256.NewInt(r.parent.Number.Uint64() + 1),
		GasLimit:         r.parent.GasLimit,
		Time:             r.parent.Time + 1,
		BaseFee:          uint256.NewInt(v3BaseFee),
		Difficulty:       uint256.NewInt(0),
		ParentBeaconRoot: &beaconRoot,
	}
}

// isoundCheck runs the vote check's includability part on the parent's
// post-state: deferredTxPlan, then checkSenderStates (CheckDeferredBlock
// deferred_includable.go:95 and :123). The runner's write transaction is
// committed first so the check's read transactions see the parent state.
func isoundCheck(r *v3Runner, hdr *block.Header, txs []*transaction.Transaction) error {
	r.t.Helper()
	if err := r.tx.Commit(); err != nil {
		r.t.Fatal(err)
	}
	defer func() { r.tx = memdb.BeginRw(r.t, r.db) }()
	plan, err := deferredTxPlan(r.cfg, hdr, txs)
	if err != nil {
		return err
	}
	bc := &BlockChain{ChainDB: r.db, chainConfig: r.cfg}
	return bc.checkSenderStates(hdr.Number.Uint64(), plan)
}

// isoundImport executes txs as the block hdr on the parent's state, as
// StateProcessor.Process does (state_processor.go:291-297: an
// ApplyTransaction error fails the block). It returns the receipts of the
// transactions that applied, the index of the failing one (-1 if none) and
// its error, plus the post-state for inspection. Nothing is committed.
func isoundImport(r *v3Runner, hdr *block.Header, txs []*transaction.Transaction) ([]*block.Receipt, int, error, *state.IntraBlockState) {
	r.t.Helper()
	ibs := state.New(state.NewPlainStateReader(r.tx))
	ibs.SetRootComputer(r.rc)
	ibs.ApplyUnchangedAccountRule(r.cfg, hdr.Time)
	if err := ProcessExecutionBlockStart(hdr.ParentBeaconRoot, r.cfg, ibs, hdr, nil); err != nil {
		r.t.Fatalf("block start: %v", err)
	}
	coinbase := hdr.Coinbase
	gp := new(common.GasPool).AddGas(hdr.GasLimit)
	var usedGas uint64
	hashFn := func(uint64) types.Hash { return types.Hash{} }
	var receipts []*block.Receipt
	for i, tx := range txs {
		ibs.Prepare(tx.Hash(), types.Hash{}, i)
		receipt, _, err := ApplyTransaction(r.cfg, hashFn, nil, &coinbase, gp, ibs, state.NewNoopWriter(), hdr, tx, &usedGas, vm2.Config{})
		if err != nil {
			return receipts, i, err, ibs
		}
		receipts = append(receipts, receipt)
	}
	return receipts, -1, nil, ibs
}

func isoundDynamic(t *testing.T, r *v3Runner, key *ecdsa.PrivateKey, nonce uint64, to types.Address, value *uint256.Int, gas uint64, data []byte) *transaction.Transaction {
	t.Helper()
	chainID, _ := uint256.FromBig(r.cfg.ChainID)
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID: chainID, Nonce: nonce,
		GasTipCap: uint256.NewInt(v3TipCap), GasFeeCap: uint256.NewInt(v3FeeCap),
		Gas: gas, To: &to, Value: value, Data: data,
	}), r.signer, key)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func isoundSetCode(t *testing.T, r *v3Runner, key *ecdsa.PrivateKey, nonce uint64, to types.Address, value *uint256.Int, gas uint64, auths ...*transaction.Authorization) *transaction.Transaction {
	t.Helper()
	chainID, _ := uint256.FromBig(r.cfg.ChainID)
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.SetCodeTx{
		ChainID: chainID, Nonce: nonce,
		GasTipCap: uint256.NewInt(v3TipCap), GasFeeCap: uint256.NewInt(v3FeeCap),
		Gas: gas, To: &to, Value: value, AuthList: auths,
	}), r.signer, key)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func isoundAuth(t *testing.T, r *v3Runner, key *ecdsa.PrivateKey, nonce uint64, delegate types.Address) *transaction.Authorization {
	t.Helper()
	chainID, _ := uint256.FromBig(r.cfg.ChainID)
	return signAuthorization(t, key, &transaction.Authorization{ChainID: *chainID, Address: delegate, Nonce: nonce})
}

// refusedAndFails asserts the vote check refuses the block with an error
// containing why (wrapping sentinel when it is not nil), and that the block would indeed fail import at
// transaction wantIdx with an error wrapping want (the refusal is needed).
func refusedAndFails(t *testing.T, r *v3Runner, txs []*transaction.Transaction, why string, sentinel error, wantIdx int, want error) ([]*block.Receipt, *state.IntraBlockState) {
	t.Helper()
	hdr := isoundHeader(r)
	err := isoundCheck(r, hdr, txs)
	t.Logf("vote check: %v", err)
	if err == nil || !strings.Contains(err.Error(), why) {
		t.Fatalf("vote check: %v, want a refusal containing %q", err, why)
	}
	if sentinel != nil && !errors.Is(err, sentinel) {
		t.Fatalf("vote check: %v, want it to wrap %v", err, sentinel)
	}
	receipts, idx, err, ibs := isoundImport(r, hdr, txs)
	t.Logf("import: failing tx %d: %v", idx, err)
	if idx != wantIdx || !errors.Is(err, want) {
		t.Fatalf("import: failing tx %d err %v, want tx %d with %v", idx, err, wantIdx, want)
	}
	return receipts, ibs
}

const oneEther = 1_000_000_000_000_000_000

// Credit route 1: a 21,000-gas value transfer to a FRESH account. EIP-2780
// intrinsic gas is 12,000 + 3,000 + 6,000 = 21,000, so the check
// (deferredTxPlan IntrinsicGas, deferred_includable.go:267-272) and
// execution (state_transition_amsterdam.go:97-102) both accept it; at
// execution chargeCallRecipient (state_transition_amsterdam.go:273-279)
// needs the EIP-8037 new-account state gas 183,600, the budget is empty,
// the top frame halts and the snapshot is reverted: the receipt fails,
// 21,000 gas is charged, the value is NOT delivered. The check credited it
// (the old credit rule), so the payee's own transaction failed buyGas with
// insufficient funds and the block was invalid. No in-block credit is
// counted now: the spend is refused against B's parent balance.
func TestP1CreditToFreshAccountIsNotDelivered(t *testing.T) {
	payKey, payer := v3Key(t)
	bKey, b := isoundKey(t, "isound-fresh-B")
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{payer: {Balance: v3SenderBalanceWei}})

	glam := r.cfg.RulesWithTimestamp(1, r.parent.Time+1).IsGlamsterdam
	ig, err := IntrinsicGas(nil, nil, nil, false, true, true, true, true, glam, true, false)
	if err != nil || ig != 21_000 || !glam {
		t.Fatalf("intrinsic gas of a P1 value transfer %d (glamsterdam %v, err %v), want 21000", ig, glam, err)
	}
	txs := []*transaction.Transaction{
		isoundDynamic(t, r, payKey, 0, b, uint256.NewInt(oneEther), 21_000, nil), // fund fresh B
		isoundDynamic(t, r, bKey, 0, payer, uint256.NewInt(1), 21_000, nil),      // B spends the credit
	}
	receipts, ibs := refusedAndFails(t, r, txs, "exceeds balance", nil, 1, ErrInsufficientFunds)
	if receipts[0].Status != 0 || receipts[0].GasUsed != 21_000 {
		t.Fatalf("funding receipt status %d gasUsed %d, want a failed receipt charged 21000", receipts[0].Status, receipts[0].GasUsed)
	}
	if bal := ibs.GetBalance(b); !bal.IsZero() {
		t.Fatalf("B balance %s after the funding, want 0 (value not delivered)", bal)
	}

	// Control: with the new-account state gas the same block imports.
	r.tx.Rollback()
	r.tx = memdb.BeginRw(t, r.db)
	ok := []*transaction.Transaction{
		isoundDynamic(t, r, payKey, 0, b, uint256.NewInt(oneEther), 21_000+183_600, nil),
		isoundDynamic(t, r, bKey, 0, payer, uint256.NewInt(1), 21_000, nil),
	}
	if _, idx, err, _ := isoundImport(r, isoundHeader(r), ok); idx != -1 {
		t.Fatalf("control block failed at tx %d: %v", idx, err)
	}
}

// Credit route 2: the payment is a set-code transaction whose authorization
// the gas cannot cover. Intrinsic gas charges an authorization only
// TxAuthBaseCostEIP2780 (state_transition.go:299-310); the account-write and
// the EIP-8037 delegation/new-account state gas are runtime charges
// (state_transition_amsterdam.go:340-355). When they do not fit,
// executeCallAmsterdam reverts the snapshot and halts before the call
// (:241-244): the value to B is not delivered, though B already exists.
func TestP1CreditFromHaltedSetCodeTxIsNotDelivered(t *testing.T) {
	payKey, payer := v3Key(t)
	bKey, b := isoundKey(t, "isound-existing-B")
	zKey, _ := isoundKey(t, "isound-authority-Z")
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{
		payer: {Balance: v3SenderBalanceWei},
		b:     {Balance: "0x1"}, // exists: no new-account charge for the payment
	})
	auth := isoundAuth(t, r, zKey, 0, types.Address{0xcc})
	glam := r.cfg.RulesWithTimestamp(1, r.parent.Time+1).IsGlamsterdam
	ig, err := IntrinsicGas(nil, nil, transaction.AuthorizationList{auth}, false, true, true, true, true, glam, true, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("set-code payment intrinsic gas %d", ig)
	txs := []*transaction.Transaction{
		isoundSetCode(t, r, payKey, 0, b, uint256.NewInt(oneEther), ig, auth),
		isoundDynamic(t, r, bKey, 0, payer, uint256.NewInt(1), 21_000, nil),
	}
	receipts, ibs := refusedAndFails(t, r, txs, "exceeds balance", nil, 1, ErrInsufficientFunds)
	if receipts[0].Status != 0 {
		t.Fatalf("set-code payment receipt status %d, want failed", receipts[0].Status)
	}
	if bal := ibs.GetBalance(b); bal.Uint64() != 1 {
		t.Fatalf("B balance %s, want 1 wei (value not delivered)", bal)
	}
}

// Credit route 3: the payee becomes a delegated account inside the block and
// its delegate reverts the payment. It needs an authorization for B, which
// bumps B's nonce (state_transition_amsterdam.go:358), so B's own tx already
// fails on the nonce -- the same defect as TestP1AuthorizationBumpsSenderNonce.
// Shown here with the payment reverting too.
func TestP1CreditToInBlockDelegatedPayeeReverts(t *testing.T) {
	payKey, payer := v3Key(t)
	bKey, b := isoundKey(t, "isound-delegated-B")
	revert := types.Address{0x0e, 0x0e}
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{
		payer:  {Balance: v3SenderBalanceWei},
		b:      {Balance: "0x1"},
		revert: {Code: []byte{0x5f, 0x5f, 0xfd}}, // PUSH0 PUSH0 REVERT
	})
	txs := []*transaction.Transaction{
		isoundSetCode(t, r, payKey, 0, payer, uint256.NewInt(0), 1_000_000, isoundAuth(t, r, bKey, 0, revert)),
		isoundDynamic(t, r, payKey, 1, b, uint256.NewInt(oneEther), 100_000, nil),
		isoundDynamic(t, r, bKey, 0, payer, uint256.NewInt(1), 21_000, nil),
	}
	receipts, ibs := refusedAndFails(t, r, txs, "is an authority of an earlier authorization", ErrProfile1AuthorityIsSender, 2, ErrNonceTooLow)
	if receipts[1].Status != 0 {
		t.Fatalf("payment to the delegated B: status %d, want reverted", receipts[1].Status)
	}
	if bal := ibs.GetBalance(b); bal.Uint64() != 1 {
		t.Fatalf("B balance %s, want 1 wei (payment reverted)", bal)
	}
}
