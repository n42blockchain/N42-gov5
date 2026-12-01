// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/common/fixedgas"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// The cross-client Profile-1 includability vectors (n42-rs
// crates/n42/engine-types/testdata/p1_includability_vectors.json, generated
// at n42-rs e9662ee34, draft docs/P1_INCLUDABILITY_DRAFT.md at 96f21b1c6),
// run through gov5's vote check: the block decode the push path runs
// (transaction.DecodeEthereumTransaction, as common/block decodeBlockTxs
// does), then deferredTxPlan and checkSenderStates, exactly the two calls
// CheckDeferredBlock makes after its header checks. Each vector is compared
// by outcome and by check id. gov5 has no ids: p1InclGov5ID maps its refusals
// onto the draft's ids, in one place.

const (
	p1InclVectorsFile   = "p1_includability_vectors.json"
	p1InclVectorsSHA256 = "33f7bec5ecc86989cce3cc5875e66993cb3d815bd3487b5bf12299a5391229ec"
	p1InclSchema        = "n42-p1-includability-vectors-1"
)

type p1InclFile struct {
	Schema string `json:"schema"`
	Chain  struct {
		ChainID         uint64 `json:"chainId"`
		ExecutionGasCap uint64 `json:"executionGasCap"`
		MaxInitcodeSize int    `json:"maxInitcodeSize"`
	} `json:"chain"`
	CheckOrder []string       `json:"checkOrder"`
	Vectors    []p1InclVector `json:"vectors"`
}

type p1InclVector struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Header      struct {
		BaseFee   uint64 `json:"baseFeePerGas"`
		GasLimit  uint64 `json:"gasLimit"`
		Number    uint64 `json:"number"`
		Timestamp uint64 `json:"timestamp"`
	} `json:"header"`
	ParentState map[string]struct {
		Balance string `json:"balance"`
		Code    string `json:"code"`
		Nonce   string `json:"nonce"`
	} `json:"parentState"`
	Transactions []string `json:"transactions"`
	Expected     struct {
		Result string `json:"result"`
		Check  string `json:"check"`
		Index  *int   `json:"index"`
	} `json:"expected"`
}

// p1InclVerdict is one check's answer for a vector.
type p1InclVerdict struct {
	Result string // "accept" or "refuse"
	Check  string // the draft's check id of a refusal
	Err    error  // gov5's own refusal
}

func (v p1InclVerdict) String() string {
	if v.Result == "accept" {
		return "accept"
	}
	return "refuse/" + v.Check
}

// p1InclGov5ID maps a refusal of gov5's vote check onto the draft's check
// ids. This is the ONLY place the mapping lives. gov5 reports a refusal as
// a wrapped sentinel where one exists, else as a fixed message; both are
// listed with the function (deferred_includable.go unless named) that
// returns them:
//
//	decode error (DecodeEthereumTransaction; the push path refuses the block
//	  at decodeBlockTxs, before the vote check runs)        -> tx_decode
//	  This includes "unsupported ethereum tx type": gov5's decoder knows no
//	  0x50 envelope, so an altSig transaction never reaches the type check.
//	ErrSetCodeTxCreate (deferredTxRules.check)              -> tx_decode
//	  Unreachable from the wire: the type-4 RLP has a non-optional `to`.
//	"tx %d is nil" (deferredTxPlan)                         -> tx_decode
//	ErrTxTypeNotSupported (CheckProfile1TxType)             -> tx_type
//	"blob transactions are not includable" (check)          -> tx_type
//	transaction.ErrInvalidChainId (transaction.Sender)      -> chain_id
//	any other transaction.Sender error (ErrInvalidSig ...)  -> signature
//	ErrTipAboveFeeCap (CheckEip1559TxGasFeeCap)             -> priority_fee_above_fee_cap
//	ErrFeeCapTooLow (CheckEip1559TxGasFeeCap)               -> fee_cap_below_base_fee
//	ErrEmptyAuthList (check)                                -> empty_authorization_list
//	ErrMaxInitCodeSizeExceeded (CheckProfile1InitCode)      -> initcode_size
//	"intrinsic gas %d exceeds gas limit", ErrGasUintOverflow -> intrinsic_gas
//	"exceeds its gas limit at tx" (check, a prefix sum)     -> block_gas
//	"has code" (deferredSenderAccount)                      -> sender_code
//	"state expects" (deferredSenderTx)                      -> nonce
//	"nonce at its maximum" (deferredSenderTx, stateful)     -> nonce_max
//	"cost overflows", "worst-case cost ... exceeds balance" -> balance
//
// gov5 has no floor_gas, execution_gas_cap or authority_is_sender refusal
// in the check, so no gov5 error maps to them. Anything else is "unmapped",
// which the test reports as a failure.
func p1InclGov5ID(err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, errP1InclDecode):
		return "tx_decode"
	case errors.Is(err, ErrSetCodeTxCreate), strings.Contains(msg, " is nil"):
		return "tx_decode"
	case errors.Is(err, ErrTxTypeNotSupported), strings.Contains(msg, "blob transactions are not includable"):
		return "tx_type"
	case errors.Is(err, transaction.ErrInvalidChainId):
		return "chain_id"
	case strings.Contains(msg, " sender: "):
		return "signature"
	case errors.Is(err, ErrTipAboveFeeCap):
		return "priority_fee_above_fee_cap"
	case errors.Is(err, ErrFeeCapTooLow):
		return "fee_cap_below_base_fee"
	case errors.Is(err, ErrEmptyAuthList):
		return "empty_authorization_list"
	case errors.Is(err, ErrMaxInitCodeSizeExceeded):
		return "initcode_size"
	case errors.Is(err, ErrGasUintOverflow), strings.Contains(msg, "intrinsic gas"):
		return "intrinsic_gas"
	case strings.Contains(msg, "exceeds its gas limit at tx"):
		return "block_gas"
	case strings.Contains(msg, " has code"):
		return "sender_code"
	case strings.Contains(msg, "state expects"):
		return "nonce"
	case strings.Contains(msg, "nonce at its maximum"):
		return "nonce_max"
	case strings.Contains(msg, "cost overflows"), strings.Contains(msg, "exceeds balance"):
		return "balance"
	}
	return "unmapped"
}

var errP1InclDecode = errors.New("transaction decode")

func loadP1InclVectors(t *testing.T) *p1InclFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(profile1Dir, p1InclVectorsFile))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != p1InclVectorsSHA256 {
		t.Fatalf("vector file sha256 %s, want %s", got, p1InclVectorsSHA256)
	}
	var f p1InclFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if f.Schema != p1InclSchema || len(f.Vectors) != 74 {
		t.Fatalf("schema %q with %d vectors, want %q with 74", f.Schema, len(f.Vectors), p1InclSchema)
	}
	return &f
}

// p1InclConfig is the Profile-1 standard genesis's chain config, checked
// against the vector file's chain section.
func p1InclConfig(t *testing.T, f *p1InclFile) *params.ChainConfig {
	t.Helper()
	g, err := loadProfile1Genesis(t, filepath.Join(profile1Dir, profile1StandardFile))
	if err != nil {
		t.Fatal(err)
	}
	cfg := g.Config
	if !cfg.IsProfile1() || cfg.ChainID.Uint64() != f.Chain.ChainID {
		t.Fatalf("standard genesis: profile1=%v chain id %v, vectors want %d", cfg.IsProfile1(), cfg.ChainID, f.Chain.ChainID)
	}
	return cfg
}

func (v *p1InclVector) header() *block.Header {
	beaconRoot := types.Hash{}
	return &block.Header{
		Number:           uint256.NewInt(v.Header.Number),
		Time:             v.Header.Timestamp,
		GasLimit:         v.Header.GasLimit,
		BaseFee:          uint256.NewInt(v.Header.BaseFee),
		Difficulty:       uint256.NewInt(0),
		Coinbase:         types.HexToAddress("0x00000000000000000000000000000000c0ffee01"),
		ParentBeaconRoot: &beaconRoot,
	}
}

// decode decodes the raw transactions as the block decode does; the first
// failure is the block's refusal.
func (v *p1InclVector) decode(t *testing.T) ([]*transaction.Transaction, int, error) {
	t.Helper()
	txs := make([]*transaction.Transaction, len(v.Transactions))
	for i, s := range v.Transactions {
		raw, err := hexutil.Decode(s)
		if err != nil {
			t.Fatalf("%s: tx %d hex: %v", v.Name, i, err)
		}
		tx, err := transaction.DecodeEthereumTransaction(raw)
		if err != nil {
			return nil, i, fmt.Errorf("%w: tx %d: %v", errP1InclDecode, i, err)
		}
		txs[i] = tx
	}
	return txs, -1, nil
}

// parentDB writes the vector's parent state to plain state in a fresh
// database (an absent account reads as nonce 0, balance 0, no code).
func (v *p1InclVector) parentDB(t *testing.T, cfg *params.ChainConfig) kv.RwDB {
	t.Helper()
	db := memdb.NewTestDB(t)
	tx := memdb.BeginRw(t, db)
	ibs := state.New(state.NewPlainStateReader(tx))
	for a, acc := range v.ParentState {
		addr := types.HexToAddress(a)
		bal, err := uint256.FromHex(acc.Balance)
		if err != nil {
			t.Fatalf("%s: balance %q: %v", v.Name, acc.Balance, err)
		}
		nonce, err := hexutil.DecodeUint64(acc.Nonce)
		if err != nil {
			t.Fatalf("%s: nonce %q: %v", v.Name, acc.Nonce, err)
		}
		code, err := hexutil.Decode(acc.Code)
		if err != nil {
			t.Fatalf("%s: code %q: %v", v.Name, acc.Code, err)
		}
		ibs.CreateAccount(addr, false)
		ibs.AddBalance(addr, bal)
		ibs.SetNonce(addr, nonce)
		if len(code) > 0 {
			ibs.SetCode(addr, code)
		}
	}
	if err := ibs.FinalizeTx(cfg.Rules(v.Header.Number), state.NewPlainStateWriter(tx, tx, v.Header.Number)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return db
}

// p1InclGov5Check runs the vector through gov5's vote check.
func p1InclGov5Check(t *testing.T, cfg *params.ChainConfig, v *p1InclVector) p1InclVerdict {
	t.Helper()
	txs, _, err := v.decode(t)
	if err == nil {
		hdr := v.header()
		var plan []*deferredSender
		plan, err = deferredTxPlan(cfg, hdr, txs)
		if err == nil {
			db := v.parentDB(t, cfg)
			bc := &BlockChain{ChainDB: db, chainConfig: cfg}
			err = bc.checkSenderStates(hdr.Number.Uint64(), plan)
		}
	}
	if err == nil {
		return p1InclVerdict{Result: "accept"}
	}
	return p1InclVerdict{Result: "refuse", Check: p1InclGov5ID(err), Err: err}
}

// p1InclGov5Execute runs the vector's block through gov5's executor, as
// StateProcessor.Process applies transactions (an ApplyTransaction error
// fails the block), on the vector's parent state. It returns the failing
// index (-1 when every transaction applies) and its error. The block's
// start and end system calls are left out: they touch only the system
// contracts.
func p1InclGov5Execute(t *testing.T, cfg *params.ChainConfig, v *p1InclVector) (int, error) {
	t.Helper()
	txs, i, err := v.decode(t)
	if err != nil {
		return i, err
	}
	db := v.parentDB(t, cfg)
	tx := memdb.BeginRw(t, db)
	defer tx.Rollback()
	hdr := v.header()
	ibs := state.New(state.NewPlainStateReader(tx))
	ibs.ApplyUnchangedAccountRule(cfg, hdr.Time)
	coinbase := hdr.Coinbase
	gp := new(common.GasPool).AddGas(hdr.GasLimit)
	var usedGas uint64
	hashFn := func(uint64) types.Hash { return types.Hash{} }
	for i, t2 := range txs {
		ibs.Prepare(t2.Hash(), types.Hash{}, i)
		if _, _, err := ApplyTransaction(cfg, hashFn, nil, &coinbase, gp, ibs, state.NewNoopWriter(), hdr, t2, &usedGas, vm2.Config{}); err != nil {
			return i, err
		}
	}
	return -1, nil
}

// p1InclKnownMismatch is gov5's answer where its OUTCOME differs from a
// vector, at this branch's base (fix/p1-builder-includability 8e387c3e; the
// pin 9d2c521a answers the same). Coordinator ruling 2026-12-01: the outcome
// binds; a refusal's id must be one of the conditions the block really
// violates (p1InclViolations), exact for a single-fault vector, any member
// of the set for a multi-fault one; gov5's order is not restructured. Each
// entry is a finding, not a patch. A change to gov5's check that moves any
// of these fails the test until the table follows.
var p1InclKnownMismatch = map[string]string{
	// O1 (ruled: refused under chain_id): the signer falls back to Homestead.
	"refuse_legacy_without_chain_id": "accept",
	// floor_gas and execution_gas_cap: not in the check (gov5 shape 5).
	"refuse_floor_gas_short":                      "accept",
	"gov5_shape5_gas_between_intrinsic_and_floor": "accept",
	"refuse_execution_gas_over_cap":               "accept",
	"gov5_shape5_floor_over_cap":                  "accept",
	// authority_is_sender: not in the check (gov5 shapes 3 and 4).
	"refuse_authority_then_sender":                   "accept",
	"refuse_sender_then_authority":                   "accept",
	"refuse_sender_then_authority_next_nonce":        "accept",
	"refuse_self_sponsored_authorization":            "accept",
	"refuse_self_sponsored_authorization_alone":      "accept",
	"gov5_shape4_authority_then_sender":              "accept",
	"gov5_shape4_self_sponsored":                     "accept",
	"gov5_shape3_credit_to_payee_delegated_in_block": "accept",
	// The in-block credit (gov5 shapes 1 and 2).
	"refuse_fund_then_spend":                    "accept",
	"refuse_fund_then_spend_partial":            "accept",
	"gov5_shape1_credit_to_fresh_account":       "accept",
	"gov5_shape2_credit_from_underfunded_type4": "accept",
}

// p1InclMultiFault is the local table of the vectors whose block violates
// more than one condition, with every id it violates (sorted), until the
// vector schema lists them (rs's schema bump). The test re-derives each set
// with p1InclViolations and fails if the table and the derivation disagree,
// or if a multi-fault vector is missing here.
var p1InclMultiFault = map[string][]string{
	"refuse_tx_type_altsig": {"tx_decode", "tx_type"}, // ruled: an unknown type byte accepts either
	// Without calldata the floor IS the EIP-2780 base, so gas under the
	// intrinsic gas is under the floor as well.
	"refuse_intrinsic_transfer_short":      {"floor_gas", "intrinsic_gas"},
	"refuse_intrinsic_self_transfer_short": {"floor_gas", "intrinsic_gas"},
	"order_transaction_lowest_index":       {"fee_cap_below_base_fee", "floor_gas", "intrinsic_gas"},
	// An absent sender has balance 0, so it cannot pay either.
	"refuse_nonce_unknown_sender": {"balance", "nonce"},
	// carol (balance 0 at the parent) spends the payment she received.
	"gov5_shape3_credit_to_payee_delegated_in_block": {"authority_is_sender", "balance"},
	// The order vectors: two faults each by construction.
	"order_envelope_before_transaction":  {"chain_id", "fee_cap_below_base_fee"},
	"order_within_transaction":           {"fee_cap_below_base_fee", "priority_fee_above_fee_cap"},
	"order_transaction_before_block_gas": {"block_gas", "priority_fee_above_fee_cap"},
	"order_block_gas_before_state":       {"block_gas", "nonce"},
	"order_authority_before_state":       {"authority_is_sender", "nonce"},
	"order_code_before_nonce":            {"nonce", "sender_code"},
	"order_state_before_balance":         {"balance", "nonce"},
}

// p1InclSet returns the ids a refusal of v may report: every condition the
// block really violates.
func p1InclSet(t *testing.T, cfg *params.ChainConfig, v *p1InclVector) []string {
	t.Helper()
	ids := p1InclViolations(t, cfg, v)
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// p1InclViolations evaluates every condition of the draft's section 3.2
// independently (no early exit, no order), with the coordinator's rulings:
// a legacy transaction without a chain id violates chain_id; an authority
// is recovered iff y-parity is 0/1, 0 < r < n, 0 < s <= n/2
// (Authorization.RecoverSigner); sums are computed without wrap. The gas
// numbers come from gov5's executor functions (p1InclGas). A transaction
// that does not decode, or whose sender does not recover, contributes its
// stage-0 ids only.
func p1InclViolations(t *testing.T, cfg *params.ChainConfig, v *p1InclVector) map[string]bool {
	t.Helper()
	ids := map[string]bool{}
	hdr := v.header()
	signer := transaction.LatestSignerForChainID(cfg.ChainID)
	type sent struct {
		from types.Address
		tx   *transaction.Transaction
	}
	var txs []sent
	declared := new(big.Int)
	for _, s := range v.Transactions {
		raw, err := hexutil.Decode(s)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := transaction.DecodeEthereumTransaction(raw)
		if err != nil {
			ids["tx_decode"] = true
			if len(raw) > 0 && raw[0] < 0x7f && !transaction.Profile1TxTypeAllowed(raw[0]) {
				ids["tx_type"] = true // an unknown or refused type byte
			}
			continue
		}
		declared.Add(declared, new(big.Int).SetUint64(tx.Gas()))
		if !transaction.Profile1TxTypeAllowed(tx.Type()) {
			ids["tx_type"] = true
		}
		from, err := transaction.Sender(signer, tx)
		switch {
		case errors.Is(err, transaction.ErrInvalidChainId):
			ids["chain_id"] = true
			// The signature on its own terms, under the chain id it names.
			if _, serr := transaction.Sender(transaction.LatestSignerForChainID(tx.ChainId().ToBig()), tx); serr != nil {
				ids["signature"] = true
			}
			continue
		case err != nil:
			ids["signature"] = true
			continue
		}
		if tx.Type() == transaction.LegacyTxType && !tx.Protected() {
			ids["chain_id"] = true
		}
		feeCap, tip := tx.GasFeeCap(), tx.GasTipCap()
		if feeCap == nil {
			feeCap = tx.GasPrice()
		}
		if tip == nil {
			tip = feeCap
		}
		if tip.Gt(feeCap) {
			ids["priority_fee_above_fee_cap"] = true
		}
		if feeCap.Lt(hdr.BaseFee) {
			ids["fee_cap_below_base_fee"] = true
		}
		if tx.Type() == transaction.SetCodeTxType && len(tx.AuthList()) == 0 {
			ids["empty_authorization_list"] = true
		}
		if tx.To() == nil && len(tx.Data()) > params.MaxInitCodeSizeEIP7954 {
			ids["initcode_size"] = true
		}
		if tx.Nonce() == ^uint64(0) {
			ids["nonce_max"] = true
		}
		ig, fl := p1InclGas(t, from, tx.To(), tx.Value(), tx.Data(), tx.AccessList(), tx.AuthList())
		if ig > tx.Gas() {
			ids["intrinsic_gas"] = true
		}
		if fl > tx.Gas() {
			ids["floor_gas"] = true
		}
		if max(ig, fl) > fixedgas.MaxTxnGasLimit {
			ids["execution_gas_cap"] = true
		}
		txs = append(txs, sent{from, tx})
	}
	if declared.Cmp(new(big.Int).SetUint64(hdr.GasLimit)) > 0 {
		ids["block_gas"] = true
	}
	senders := map[types.Address]bool{}
	for _, s := range txs {
		senders[s.from] = true
	}
	for _, s := range txs {
		for _, a := range s.tx.AuthList() {
			if a == nil {
				continue
			}
			if authority, err := a.RecoverSigner(); err == nil && senders[authority] {
				ids["authority_is_sender"] = true
			}
		}
	}
	// Parent state: code, the nonce sequence, and the worst case against
	// the parent balance only, per sender.
	type acct struct {
		nonce   uint64
		balance *big.Int
		code    bool
	}
	parent := map[types.Address]acct{}
	for a, acc := range v.ParentState {
		bal, err := uint256.FromHex(acc.Balance)
		if err != nil {
			t.Fatal(err)
		}
		nonce, err := hexutil.DecodeUint64(acc.Nonce)
		if err != nil {
			t.Fatal(err)
		}
		code, err := hexutil.Decode(acc.Code)
		if err != nil {
			t.Fatal(err)
		}
		parent[types.HexToAddress(a)] = acct{nonce, bal.ToBig(), len(code) > 0}
	}
	next := map[types.Address]uint64{}
	cost := map[types.Address]*big.Int{}
	for _, s := range txs {
		p, ok := parent[s.from]
		if !ok {
			p = acct{balance: new(big.Int)}
		}
		if p.code {
			ids["sender_code"] = true
		}
		n, seen := next[s.from]
		if !seen {
			n = p.nonce
		}
		if s.tx.Nonce() != n {
			ids["nonce"] = true
		}
		next[s.from] = s.tx.Nonce() + 1
		feeCap := s.tx.GasFeeCap()
		if feeCap == nil {
			feeCap = s.tx.GasPrice()
		}
		c := new(big.Int).Mul(new(big.Int).SetUint64(s.tx.Gas()), feeCap.ToBig())
		if val := s.tx.Value(); val != nil {
			c.Add(c, val.ToBig())
		}
		if cost[s.from] == nil {
			cost[s.from] = new(big.Int)
		}
		cost[s.from].Add(cost[s.from], c)
		if cost[s.from].Cmp(p.balance) > 0 {
			ids["balance"] = true
		}
	}
	return ids
}

func p1InclContains(set []string, id string) bool {
	for _, s := range set {
		if s == id {
			return true
		}
	}
	return false
}

// TestP1IncludabilityVectors compares gov5's vote check with every vector:
// the outcome must match, and a refusal's id must be in the vector's
// acceptable set (exact for a single-fault vector). Outcome mismatches are
// pinned to p1InclKnownMismatch.
func TestP1IncludabilityVectors(t *testing.T) {
	f := loadP1InclVectors(t)
	cfg := p1InclConfig(t, f)
	var match int
	var report []string
	seen := map[string]bool{}
	for i := range f.Vectors {
		v := &f.Vectors[i]
		seen[v.Name] = true
		set := p1InclSet(t, cfg, v)
		// The derivation against the vector itself and the local table.
		if (v.Expected.Result == "accept") != (len(set) == 0) {
			t.Errorf("%s: derived violations %v, vector expects %s", v.Name, set, v.Expected.Result)
		}
		if v.Expected.Result == "refuse" && !p1InclContains(set, v.Expected.Check) {
			t.Errorf("%s: vector id %s not among the derived violations %v", v.Name, v.Expected.Check, set)
		}
		listed, isMulti := p1InclMultiFault[v.Name]
		if isMulti != (len(set) > 1) || (isMulti && strings.Join(listed, ",") != strings.Join(set, ",")) {
			t.Errorf("%s: derived violations %v, local multi-fault table %v", v.Name, set, listed)
		}
		got := p1InclGov5Check(t, cfg, v)
		if got.Check == "unmapped" {
			t.Errorf("%s: gov5 refusal not mapped to an id: %v", v.Name, got.Err)
		}
		if got.Result == v.Expected.Result && (got.Result == "accept" || p1InclContains(set, got.Check)) {
			match++
			if known, ok := p1InclKnownMismatch[v.Name]; ok {
				t.Errorf("%s: now matches (%s in %v); listed as a known mismatch %s", v.Name, got, set, known)
			}
			continue
		}
		report = append(report, fmt.Sprintf("%-48s want %s in %v, gov5 %s (%v)", v.Name, v.Expected.Result, set, got, got.Err))
		if known := p1InclKnownMismatch[v.Name]; known != got.String() {
			t.Errorf("%s: want %s in %v, gov5 %s, known mismatch %q: %v", v.Name, v.Expected.Result, set, got, known, got.Err)
		}
	}
	for name := range p1InclKnownMismatch {
		if !seen[name] {
			t.Errorf("known mismatch %s names no vector", name)
		}
	}
	sort.Strings(report)
	t.Logf("gov5 vote check vs %d vectors (outcome, and id in the violated set): %d match, %d differ", len(f.Vectors), match, len(report))
	for _, line := range report {
		t.Log(line)
	}
}

// TestP1IncludabilityVectorsExecute runs every vector through gov5's
// executor and logs, beside the check's verdict, whether the block applies:
// a vector the check accepts and the executor fails is a "passes and
// fails" block (the gate vote_gate_executed is what refuses it).
func TestP1IncludabilityVectorsExecute(t *testing.T) {
	f := loadP1InclVectors(t)
	cfg := p1InclConfig(t, f)
	var passFail []string
	for i := range f.Vectors {
		v := &f.Vectors[i]
		check := p1InclGov5Check(t, cfg, v)
		idx, err := p1InclGov5Execute(t, cfg, v)
		exec := "applies"
		if err != nil {
			exec = fmt.Sprintf("fails at tx %d: %v", idx, err)
		}
		t.Logf("%-48s want %-36s check %-28s exec %s", v.Name, p1InclVerdict{Result: v.Expected.Result, Check: v.Expected.Check}, check, exec)
		if check.Result == "accept" && err != nil {
			passFail = append(passFail, v.Name)
		}
		if v.Expected.Result == "accept" && err != nil {
			t.Errorf("%s: an accept vector fails gov5's executor at tx %d: %v", v.Name, idx, err)
		}
	}
	sort.Strings(passFail)
	t.Logf("passes gov5's check, fails gov5's executor: %d %v", len(passFail), passFail)
}

// p1InclGas is gov5's executor gas for a transaction on Profile 1: the
// intrinsic gas and the EIP-7623 floor as EIP-7976/7981 set it, from the
// two functions transitionAmsterdam calls (IntrinsicGas with Amsterdam on,
// floorDataGasAmsterdam).
func p1InclGas(t *testing.T, from types.Address, to *types.Address, value *uint256.Int, data []byte, al transaction.AccessList, auths transaction.AuthorizationList) (intrinsic, floor uint64) {
	t.Helper()
	create := to == nil
	hasValue := value != nil && !value.IsZero()
	self := !create && *to == from
	intrinsic, err := IntrinsicGas(data, al, auths, create, true, true, true, true, true, hasValue, self)
	if err != nil {
		t.Fatal(err)
	}
	if value == nil {
		value = new(uint256.Int)
	}
	floor, err = floorDataGasAmsterdam(from, to, value, data, al)
	if err != nil {
		t.Fatal(err)
	}
	return intrinsic, floor
}

// TestP1IncludabilityGasNumbers re-derives the draft's gas numbers from
// gov5's own executor functions, then checks each boundary vector's gas
// limit against what gov5 computes for that very transaction.
func TestP1IncludabilityGasNumbers(t *testing.T) {
	from := types.HexToAddress("0x00000000000000000000000000000000000a11ce")
	other := types.HexToAddress("0x0000000000000000000000000000000000000b0b")
	one := uint256.NewInt(1)
	key := types.Hash{1}
	al := transaction.AccessList{{Address: other, StorageKeys: []types.Hash{key}}}
	auth := transaction.AuthorizationList{&transaction.Authorization{}}

	check := func(name string, got, want uint64) {
		t.Helper()
		if got != want {
			t.Errorf("%s: gov5 %d, draft %d", name, got, want)
		} else {
			t.Logf("%-58s %d", name, got)
		}
	}
	// EIP-2780: 12,000 base + 3,000 recipient + 6,000 value. The recipient's
	// existence does not enter the intrinsic gas; a fresh recipient's
	// account creation is EIP-8037 state gas, charged at runtime.
	ig, _ := p1InclGas(t, from, &other, one, nil, nil, nil)
	check("intrinsic: value transfer to another account", ig, 21_000)
	ig, _ = p1InclGas(t, from, &other, nil, nil, nil, nil)
	check("intrinsic: zero-value call to another account", ig, 15_000)
	ig, _ = p1InclGas(t, from, &from, nil, nil, nil, nil)
	check("intrinsic: self-transfer, zero value", ig, 12_000)
	ig, _ = p1InclGas(t, from, &from, one, nil, nil, nil)
	check("intrinsic: self-transfer with value", ig, 12_000)
	// One address with one storage key: (2,900 + 20*64) + (2,000 + 32*64).
	ig, fl := p1InclGas(t, from, &other, one, nil, al, nil)
	check("intrinsic: value transfer + access list {1 address, 1 key}", ig, 29_228)
	check("floor: the same (21,000 + (20+32)*4*16)", fl, 24_328)
	ig, _ = p1InclGas(t, from, &other, nil, nil, nil, auth)
	check("intrinsic: zero-value set-code to another, 1 authorization", ig, 22_816)
	// The floor: 64 gas per calldata byte, zero or not, on the 2780 base.
	nz := make([]byte, 256)
	for i := range nz {
		nz[i] = 0xff
	}
	ig, fl = p1InclGas(t, from, &other, nil, nz, nil, nil)
	check("floor: 256 non-zero bytes, zero-value call", fl, 31_384)
	check("intrinsic: the same (15,000 + 256*16)", ig, 19_096)
	_, fl = p1InclGas(t, from, &other, nil, make([]byte, 256), nil, nil)
	check("floor: 256 zero bytes, zero-value call", fl, 31_384)
	// The regular-gas cap (EIP-8037) binds max(intrinsic, floor).
	check("execution cap (fixedgas.MaxTxnGasLimit)", fixedgas.MaxTxnGasLimit, 1<<24)
	n := (fixedgas.MaxTxnGasLimit - 15_000) / 64
	_, fl = p1InclGas(t, from, &other, nil, make([]byte, n), nil, nil)
	check(fmt.Sprintf("floor: %d bytes (largest under the cap)", n), fl, 16_777_176)
	_, fl = p1InclGas(t, from, &other, nil, make([]byte, n+1), nil, nil)
	check(fmt.Sprintf("floor: %d bytes (one over)", n+1), fl, 16_777_240)
	check("initcode cap (params.MaxInitCodeSizeEIP7954)", params.MaxInitCodeSizeEIP7954, 131_072)

	// Each boundary vector's gas against gov5's numbers for its own
	// transaction: an accept vector's gas is exactly gov5's bound, a refuse
	// vector's one under (or, for the cap, gov5's floor is above 2^24).
	f := loadP1InclVectors(t)
	cfg := p1InclConfig(t, f)
	if err := CheckProfile1InitCode(cfg, true, true, 131_072); err != nil {
		t.Errorf("initcode of 131,072 bytes refused: %v", err)
	}
	if err := CheckProfile1InitCode(cfg, true, true, 131_073); !errors.Is(err, ErrMaxInitCodeSizeExceeded) {
		t.Errorf("initcode of 131,073 bytes: %v", err)
	}
	byName := map[string]*p1InclVector{}
	for i := range f.Vectors {
		byName[f.Vectors[i].Name] = &f.Vectors[i]
	}
	type bound struct {
		vector string
		floor  bool   // the binding bound is the floor, not the intrinsic gas
		delta  uint64 // gas limit = bound - delta
	}
	for _, b := range []bound{
		{"accept_intrinsic_transfer_exact", false, 0}, {"refuse_intrinsic_transfer_short", false, 1},
		{"accept_intrinsic_self_transfer_exact", false, 0}, {"refuse_intrinsic_self_transfer_short", false, 1},
		{"accept_intrinsic_access_list_exact", false, 0}, {"refuse_intrinsic_access_list_short", false, 1},
		{"accept_intrinsic_authorization_exact", false, 0}, {"refuse_intrinsic_authorization_short", false, 1},
		{"accept_floor_gas_exact", true, 0}, {"refuse_floor_gas_short", true, 1},
		{"accept_execution_gas_at_cap", true, 0}, {"refuse_execution_gas_over_cap", true, 0},
		{"accept_initcode_at_cap", true, 0}, // a creation: 24,000 + 131,072*64
	} {
		v := byName[b.vector]
		txs, _, err := v.decode(t)
		if err != nil {
			t.Fatal(err)
		}
		tx := txs[0]
		signer := transaction.MakeSignerWithTimestamp(cfg, uint256.NewInt(v.Header.Number).ToBig(), v.Header.Timestamp)
		sender, err := transaction.Sender(signer, tx)
		if err != nil {
			t.Fatal(err)
		}
		ig, fl := p1InclGas(t, sender, tx.To(), tx.Value(), tx.Data(), tx.AccessList(), tx.AuthList())
		want := ig
		if b.floor {
			want = fl
		}
		t.Logf("%-40s gas %d, gov5 intrinsic %d floor %d, %d calldata bytes, value %v", b.vector, tx.Gas(), ig, fl, len(tx.Data()), tx.Value())
		for _, e := range tx.AccessList() {
			t.Logf("%-40s access list: %s keys %v", b.vector, e.Address, e.StorageKeys)
		}
		if tx.Gas() != want-b.delta {
			t.Errorf("%s: gas %d, gov5's bound %d - %d", b.vector, tx.Gas(), want, b.delta)
		}
	}
}
