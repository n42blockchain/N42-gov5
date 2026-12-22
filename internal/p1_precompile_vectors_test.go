// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package internal

// Public upstream precompile vectors run through the Profile-1 execution
// path (chain 94): the EVM is built the way the P1 state processor builds it
// (NewEVMBlockContext + vm.NewEVM, no precompile registry, so the legacy
// rules-selected precompile set is the one exercised) and every vector is
// executed three ways:
//
//   direct: evm.Call from an EOA frame straight at the precompile address,
//           plus an out-of-gas probe at expected-1 for passing vectors;
//   registry: the same call on an EVM carrying precompiles.NewRegistry
//           (not production-wired; checked for agreement);
//   tx:     a signed type-2 transaction through ApplyTransaction to a proxy
//           contract that CALLs the precompile and returns the gas the CALL
//           consumed (measured with GAS), the CALL success flag and the
//           returndata.
//
// Vector sources and digests: testdata/p1precompiles/README.md.

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"sort"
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
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/internal/vm/precompiles"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

const (
	p1pcGethDir = "vm/testdata/precompiles"
	p1pcEESTDir = "testdata/p1precompiles/eest"

	// p1pcFailBudget is the gas handed to a vector that must fail; a failing
	// precompile consumes all of it.
	p1pcFailBudget = 1_000_000
	// p1pcTxGas is the gas limit of every proxy transaction: the EIP-7825
	// regular-gas cap (2^24), which Amsterdam keeps for execution gas.
	p1pcTxGas = 1 << 24
	// p1pcProxyOverhead is the gas the proxy spends between its two GAS
	// reads besides the precompile itself: PUSH0 PUSH0 DUP4 PUSH0 PUSH0
	// PUSH2 PUSH0 CALLDATALOAD (19), the warm CALL (100) and the second
	// GAS (2).
	p1pcProxyOverhead = 121
)

var (
	p1pcProxyAddr = types.HexToAddress("0x00000000000000000000000000000000000c0de1")
	p1pcCoinbase  = types.HexToAddress("0x1111111111111111111111111111111111111111")
)

// p1pcVector is one precompile call and its expected outcome.
type p1pcVector struct {
	Name     string
	Input    []byte
	Expected []byte
	Fail     bool   // the call must fail: all gas consumed, empty output
	Gas      uint64 // expected gas used when !Fail
}

// p1pcSuite is one vector file (or derived set) bound to an address.
type p1pcSuite struct {
	name    string
	addr    types.Address
	vectors []p1pcVector
}

type p1pcJSONVector struct {
	Input         string
	Expected      string
	ExpectedError string
	Name          string
	Gas           uint64
	GasNew        uint64
}

func p1pcAddr(b uint16) types.Address {
	var a types.Address
	binary.BigEndian.PutUint16(a[18:], b)
	return a
}

func p1pcHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func p1pcRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(path, ".gz") {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if raw, err = io.ReadAll(zr); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
	return raw
}

// p1pcLoad reads a geth/EEST-format vector file. A vector with
// ExpectedError must fail; gasOf, when set, replaces the file's Gas field
// (files priced for an older fork).
func p1pcLoad(t *testing.T, path string, gasOf func(input []byte) uint64) []p1pcVector {
	t.Helper()
	var raw []p1pcJSONVector
	if err := json.Unmarshal(p1pcRead(t, path), &raw); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	out := make([]p1pcVector, 0, len(raw))
	for _, r := range raw {
		v := p1pcVector{Name: r.Name, Input: p1pcHex(t, r.Input)}
		if r.ExpectedError != "" {
			v.Fail = true
		} else {
			v.Expected = p1pcHex(t, r.Expected)
			v.Gas = r.Gas
			if r.GasNew != 0 {
				v.Gas = r.GasNew
			}
			if gasOf != nil {
				v.Gas = gasOf(v.Input)
			}
		}
		out = append(out, v)
	}
	return out
}

// p1pcLoadKZG converts the EEST go-kzg-4844 verify_kzg_proof vectors into
// point-evaluation precompile calls. output true -> success; false or null
// (malformed point/field element) -> failure.
func p1pcLoadKZG(t *testing.T, path string, okOutput []byte) []p1pcVector {
	t.Helper()
	var raw []struct {
		Input struct {
			Commitment, Z, Y, Proof string
		}
		Output *bool
		Name   string
	}
	if err := json.Unmarshal(p1pcRead(t, path), &raw); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	out := make([]p1pcVector, 0, len(raw))
	for _, r := range raw {
		commitment := p1pcHex(t, r.Input.Commitment)
		v := p1pcVector{
			Name:  r.Name,
			Input: p1pcKZGInput(p1pcVersionedHash(commitment), p1pcHex(t, r.Input.Z), p1pcHex(t, r.Input.Y), commitment, p1pcHex(t, r.Input.Proof)),
		}
		if r.Output != nil && *r.Output {
			v.Expected, v.Gas = okOutput, 50000
		} else {
			v.Fail = true
		}
		out = append(out, v)
	}
	return out
}

func p1pcVersionedHash(commitment []byte) []byte {
	h := sha256.Sum256(commitment)
	h[0] = 0x01
	return h[:]
}

func p1pcKZGInput(parts ...[]byte) []byte {
	return bytes.Join(parts, nil)
}

// p1pcModexpGas is an independent EIP-2565 + EIP-7883 (Osaka) MODEXP gas
// oracle, used for vector files priced for an older fork. It is checked
// against the Osaka-priced upstream files before it is trusted.
func p1pcModexpGas(input []byte) uint64 {
	word := func(i int) *big.Int {
		b := make([]byte, 32)
		if i < len(input) {
			copy(b, input[i:])
		}
		return new(big.Int).SetBytes(b)
	}
	bl, el, ml := word(0), word(32), word(64)
	if !bl.IsUint64() || !el.IsUint64() || !ml.IsUint64() {
		return ^uint64(0)
	}
	baseLen, expLen, modLen := bl.Uint64(), el.Uint64(), ml.Uint64()
	// Exponent head: first min(32, expLen) bytes of the exponent.
	headLen := expLen
	if headLen > 32 {
		headLen = 32
	}
	head := make([]byte, headLen)
	if off := 96 + baseLen; off < uint64(len(input)) {
		copy(head, input[off:])
	}
	headBits := new(big.Int).SetBytes(head).BitLen()

	maxLen := baseLen
	if modLen > maxLen {
		maxLen = modLen
	}
	words := (maxLen + 7) / 8
	mult := new(big.Int).SetUint64(16)
	if maxLen > 32 {
		mult.SetUint64(words)
		mult.Mul(mult, mult)
		mult.Lsh(mult, 1)
	}
	var iter uint64
	switch {
	case expLen <= 32 && headBits == 0:
		iter = 0
	case expLen <= 32:
		iter = uint64(headBits - 1)
	default:
		iter = 16 * (expLen - 32)
		if headBits > 0 {
			iter += uint64(headBits - 1)
		}
	}
	if iter < 1 {
		iter = 1
	}
	gas := mult.Mul(mult, new(big.Int).SetUint64(iter))
	if !gas.IsUint64() {
		return ^uint64(0)
	}
	if g := gas.Uint64(); g > 500 {
		return g
	}
	return 500
}

func p1pcModexpInput(base, exp, mod []byte) []byte {
	enc := func(n int) []byte { return new(big.Int).SetInt64(int64(n)).FillBytes(make([]byte, 32)) }
	return bytes.Join([][]byte{enc(len(base)), enc(len(exp)), enc(len(mod)), base, exp, mod}, nil)
}

// p1pcConfig is the chain-94 Profile-1 config: the repository's standard
// Profile-1 genesis config with chainId 94.
func p1pcConfig(t *testing.T) *params.ChainConfig {
	t.Helper()
	g := new(conf.Genesis)
	if err := json.Unmarshal(p1pcRead(t, filepath.Join("testdata", "profile1", "standard_genesis.json")), g); err != nil {
		t.Fatal(err)
	}
	cfg := g.Config
	cfg.ChainID = big.NewInt(94)
	if err := cfg.ValidateProfile1(); err != nil {
		t.Fatalf("chain-94 profile-1 config refused: %v", err)
	}
	if cfg.PQPrecompilesTime != nil || cfg.ContentStoreTime != nil || cfg.AIInferenceTime != nil || cfg.RandomnessTime != nil {
		t.Fatal("profile-1 config carries an N42 precompile activation")
	}
	r := cfg.RulesWithTimestamp(1, 1)
	if !r.IsOsaka || !r.IsPrague || !r.IsCancun || !r.IsGlamsterdam || r.IsFusaka || r.IsPQPrecompiles ||
		r.IsContentStore || r.IsAIInference || r.IsRandomness || r.IsNano || r.IsMoran || r.IsParlia {
		t.Fatalf("unexpected profile-1 rules: %+v", r)
	}
	return cfg
}

// p1pcEnv is one Profile-1 block worth of execution state.
type p1pcEnv struct {
	t      *testing.T
	cfg    *params.ChainConfig
	ibs    *state.IntraBlockState
	header *block.Header
	key    *ecdsa.PrivateKey
	eoa    types.Address
	signer transaction.Signer
	nonce  uint64
	txi    int
}

func p1pcNewEnv(t *testing.T, cfg *params.ChainConfig) *p1pcEnv {
	t.Helper()
	db := memdb.NewTestDB(t)
	txdb := memdb.BeginRw(t, db)
	ibs := state.New(state.NewPlainState(txdb, 1))
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	eoa := crypto.PubkeyToAddress(key.PublicKey)
	ibs.CreateAccount(eoa, false)
	ibs.AddBalance(eoa, new(uint256.Int).Mul(uint256.NewInt(1e18), uint256.NewInt(1e9)))
	ibs.CreateAccount(p1pcProxyAddr, true)
	ibs.SetCode(p1pcProxyAddr, p1pcProxyCode)
	ibs.SetNonce(p1pcProxyAddr, 1)
	excess := uint64(0)
	return &p1pcEnv{
		t: t, cfg: cfg, ibs: ibs, key: key, eoa: eoa,
		signer: transaction.LatestSignerForChainID(cfg.ChainID),
		header: &block.Header{
			Number:        uint256.NewInt(1),
			GasLimit:      60_000_000,
			Time:          1,
			BaseFee:       uint256.NewInt(7),
			Difficulty:    uint256.NewInt(0),
			Coinbase:      p1pcCoinbase,
			ExcessBlobGas: &excess,
		},
	}
}

func p1pcHashFn(uint64) types.Hash { return types.Hash{} }

// p1pcProxyCode: calldata = budget(32) || input. Copies input to memory,
// CALLs the target with gas = budget and returns
// (gasBefore-gasAfter)(32) || success(32) || returndata.
var p1pcProxyCode = []byte{
	0x60, 0x20, 0x36, 0x03, // PUSH1 32 CALLDATASIZE SUB          -> n
	0x80, 0x60, 0x20, 0x5f, 0x37, // DUP1 PUSH1 32 PUSH0 CALLDATACOPY  mem[0:n] = input
	0x5a,       // GAS                                   -> gA n
	0x5f, 0x5f, // PUSH0 PUSH0                           retLen retOff
	0x83,       // DUP4                                  argsLen = n
	0x5f, 0x5f, // PUSH0 PUSH0                           argsOff value
	0x61, 0x00, 0x00, // PUSH2 target (patched)
	0x5f, 0x35, // PUSH0 CALLDATALOAD                    gas = budget
	0xf1,             // CALL                                  -> ok gA n
	0x5a,             // GAS                                   -> gB ok gA n
	0x90,             // SWAP1                           -> ok gB gA n
	0x60, 0x20, 0x52, // PUSH1 32 MSTORE                 mem[32] = ok
	0x90,       // SWAP1                                 -> gA gB n
	0x03,       // SUB                                   -> gA-gB n
	0x5f, 0x52, // PUSH0 MSTORE                          mem[0] = gA-gB
	0x3d, 0x5f, 0x60, 0x40, 0x3e, // RETURNDATASIZE PUSH0 PUSH1 64 RETURNDATACOPY
	0x3d, 0x60, 0x40, 0x01, 0x5f, 0xf3, // RETURN(0, 64+RETURNDATASIZE)
}

const p1pcProxyTargetOffset = 16

func p1pcProxyFor(addr types.Address) []byte {
	code := append([]byte(nil), p1pcProxyCode...)
	copy(code[p1pcProxyTargetOffset:p1pcProxyTargetOffset+2], addr[18:])
	return code
}

type p1pcResult struct {
	ok  bool
	out []byte
	gas uint64
	err string
}

func (r p1pcResult) String() string {
	return fmt.Sprintf("ok=%v gas=%d out=%x err=%s", r.ok, r.gas, r.out, r.err)
}

// direct runs evm.Call from the EOA with budget gas on a fresh P1 EVM built
// as the P1 processor builds it (vm.NewEVM: no registry, legacy set).
func (e *p1pcEnv) direct(addr types.Address, input []byte, budget uint64) p1pcResult {
	return e.directWith(nil, addr, input, budget)
}

// directWith is direct on an EVM carrying the given precompile registry
// (nil = the production legacy lookup).
func (e *p1pcEnv) directWith(reg vm2.PrecompileRegistry, addr types.Address, input []byte, budget uint64) p1pcResult {
	blockCtx := NewEVMBlockContext(e.header, p1pcHashFn, nil, e.cfg, &p1pcCoinbase)
	txCtx := evmtypes.TxContext{Origin: e.eoa, GasPrice: uint256.NewInt(7)}
	evm := vm2.NewEVMWithPrecompiles(blockCtx, txCtx, e.ibs, e.cfg, vm2.Config{}, reg)
	ret, left, err := evm.Call(vm2.AccountRef(e.eoa), addr, input, budget, new(uint256.Int), false)
	r := p1pcResult{ok: err == nil, out: ret, gas: budget - left}
	if err != nil {
		r.err = err.Error()
	}
	return r
}

// viaTx sends a signed transaction to the proxy through ApplyTransaction.
func (e *p1pcEnv) viaTx(addr types.Address, input []byte, budget uint64) p1pcResult {
	e.ibs.SetCode(p1pcProxyAddr, p1pcProxyFor(addr))
	data := append(new(uint256.Int).SetUint64(budget).PaddedBytes(32), input...)
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID: uint256.MustFromBig(e.cfg.ChainID), Nonce: e.nonce,
		GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(100),
		Gas: p1pcTxGas, To: &p1pcProxyAddr, Value: new(uint256.Int), Data: data,
	}), e.signer, e.key)
	if err != nil {
		e.t.Fatal(err)
	}
	tx.SetFrom(e.eoa)
	e.ibs.Prepare(tx.Hash(), types.Hash{}, e.txi)
	e.txi++
	gp := new(common.GasPool).AddGas(e.header.GasLimit)
	var used uint64
	receipt, ret, err := ApplyTransaction(e.cfg, p1pcHashFn, nil, &p1pcCoinbase, gp, e.ibs, state.NewNoopWriter(), e.header, tx, &used, vm2.Config{})
	if err != nil {
		return p1pcResult{err: "tx rejected: " + err.Error()}
	}
	e.nonce++
	if receipt.Status != block.ReceiptStatusSuccessful || len(ret) < 64 {
		return p1pcResult{err: fmt.Sprintf("proxy failed: status %d ret %x", receipt.Status, ret)}
	}
	g := new(big.Int).SetBytes(ret[:32])
	r := p1pcResult{ok: ret[63] == 1, out: ret[64:]}
	if g.IsUint64() && g.Uint64() >= p1pcProxyOverhead {
		r.gas = g.Uint64() - p1pcProxyOverhead
	} else {
		r.err = "bad gas measurement " + g.String()
	}
	return r
}

// check compares one result with the vector; budget is what was handed in.
func p1pcCheck(v p1pcVector, budget uint64, r p1pcResult) string {
	if v.Fail {
		if r.ok || len(r.out) != 0 || r.gas != budget {
			return fmt.Sprintf("want failure (gas %d, empty output), got %s", budget, r)
		}
		return ""
	}
	if !r.ok || !bytes.Equal(r.out, v.Expected) || r.gas != v.Gas {
		return fmt.Sprintf("want ok gas=%d out=%x, got %s", v.Gas, v.Expected, r)
	}
	return ""
}

func p1pcShortHex(b []byte) string {
	h := hex.EncodeToString(b)
	if len(h) > 1024 {
		return fmt.Sprintf("%s...(%d bytes)", h[:1024], len(b))
	}
	return h
}

func TestP1PrecompileVectors(t *testing.T) {
	cfg := p1pcConfig(t)
	env := p1pcNewEnv(t, cfg)

	geth := func(f string) string { return filepath.Join(p1pcGethDir, f) }
	eest := func(f string) string { return filepath.Join(p1pcEESTDir, f) }

	// Point-evaluation success output (FIELD_ELEMENTS_PER_BLOB || BLS_MODULUS)
	// from the upstream geth vector.
	pe := p1pcLoad(t, geth("pointEvaluation.json"), nil)
	kzgOK := pe[0].Expected

	var suites []p1pcSuite
	add := func(name string, addr uint16, vs []p1pcVector) {
		suites = append(suites, p1pcSuite{name: name, addr: p1pcAddr(addr), vectors: vs})
	}

	// EIP-2537 (geth core/vm/testdata/precompiles). G1MUL/G2MUL vectors run
	// against the MSM addresses (k=1), as in geth's Prague tests.
	for _, s := range []struct {
		file string
		addr uint16
	}{
		{"blsG1Add", 0x0b}, {"blsG1Mul", 0x0c}, {"blsG1MultiExp", 0x0c},
		{"blsG2Add", 0x0d}, {"blsG2Mul", 0x0e}, {"blsG2MultiExp", 0x0e},
		{"blsPairing", 0x0f}, {"blsMapG1", 0x10}, {"blsMapG2", 0x11},
	} {
		add("geth/"+s.file, s.addr, p1pcLoad(t, geth(s.file+".json"), nil))
		add("geth/fail-"+s.file, s.addr, p1pcLoad(t, geth("fail-"+s.file+".json"), nil))
	}
	// EIP-2537 (EEST tests/prague/eip2537_bls_12_381_precompiles/vectors).
	for _, s := range []struct {
		file string
		addr uint16
	}{
		{"add_G1_bls", 0x0b}, {"mul_G1_bls", 0x0c}, {"msm_G1_bls", 0x0c},
		{"add_G2_bls", 0x0d}, {"mul_G2_bls", 0x0e}, {"msm_G2_bls", 0x0e},
		{"pairing_check_bls", 0x0f}, {"map_fp_to_G1_bls", 0x10}, {"map_fp2_to_G2_bls", 0x11},
	} {
		f := s.file + ".json"
		if strings.HasPrefix(s.file, "msm_") {
			f += ".gz"
		}
		add("eest/eip2537/"+s.file, s.addr, p1pcLoad(t, eest("eip2537/"+f), nil))
		add("eest/eip2537/fail-"+s.file, s.addr, p1pcLoad(t, eest("eip2537/fail-"+s.file+".json"), nil))
	}

	// EIP-4844 point evaluation.
	add("geth/pointEvaluation", 0x0a, pe)
	kzg := p1pcLoadKZG(t, eest("eip4844/go_kzg_4844_verify_kzg_proof.json"), kzgOK)
	add("eest/eip4844/go_kzg_4844_verify_kzg_proof", 0x0a, kzg)
	add("derived/pointEvaluation", 0x0a, p1pcDerivedKZG(pe[0]))

	// EIP-7951 P256VERIFY.
	add("geth/p256Verify", 0x100, p1pcLoad(t, geth("p256Verify.json"), nil))
	p256Files, err := filepath.Glob(eest("eip7951/*.json"))
	if err != nil || len(p256Files) == 0 {
		t.Fatalf("no EIP-7951 vectors: %v", err)
	}
	sort.Strings(p256Files)
	for _, f := range p256Files {
		add("eest/eip7951/"+strings.TrimSuffix(filepath.Base(f), ".json"), 0x100, p1pcLoad(t, f, nil))
	}
	add("derived/p256Verify", 0x100, p1pcDerivedP256(p1pcLoad(t, geth("p256Verify.json"), nil)))

	// MODEXP: Osaka-priced files keep their gas; older-fork files take the
	// oracle's Osaka price (validated below against the Osaka files).
	add("geth/modexp_eip7883", 0x05, p1pcLoad(t, geth("modexp_eip7883.json"), nil))
	add("eest/eip7883/vectors", 0x05, p1pcLoad(t, eest("eip7883/vectors.json"), nil))
	add("eest/eip7883/legacy", 0x05, p1pcLoad(t, eest("eip7883/legacy.json"), p1pcModexpGas))
	add("geth/modexp_eip2565(osaka-priced)", 0x05, p1pcLoad(t, geth("modexp_eip2565.json"), p1pcModexpGas))
	add("geth/modexp(osaka-priced)", 0x05, p1pcLoad(t, geth("modexp.json"), p1pcModexpGas))
	add("derived/modexp-eip7823", 0x05, p1pcDerivedModexp())

	// Pre-Cancun precompiles at Osaka/Istanbul prices.
	add("geth/ecRecover", 0x01, p1pcLoad(t, geth("ecRecover.json"), nil))
	add("derived/ecRecover", 0x01, p1pcDerivedEcrecover(p1pcLoad(t, geth("ecRecover.json"), nil)))
	add("geth/bn256Add", 0x06, p1pcLoad(t, geth("bn256Add.json"), nil))
	add("geth/bn256ScalarMul", 0x07, p1pcLoad(t, geth("bn256ScalarMul.json"), nil))
	add("geth/bn256Pairing", 0x08, p1pcLoad(t, geth("bn256Pairing.json"), nil))
	suites = append(suites, p1pcDerivedBN254(p1pcLoad(t, geth("bn256Pairing.json"), nil))...)
	add("geth/blake2F", 0x09, p1pcLoad(t, geth("blake2F.json"), nil))
	add("geth/fail-blake2f", 0x09, p1pcLoad(t, geth("fail-blake2f.json"), nil))

	// The MODEXP oracle must reproduce every Osaka-priced upstream gas value
	// before its prices for older-fork files mean anything.
	for _, f := range []string{geth("modexp_eip7883.json"), eest("eip7883/vectors.json")} {
		for _, v := range p1pcLoad(t, f, nil) {
			if !v.Fail && p1pcModexpGas(v.Input) != v.Gas {
				t.Errorf("modexp gas oracle disagrees with %s/%s: oracle %d, upstream %d", f, v.Name, p1pcModexpGas(v.Input), v.Gas)
			}
		}
	}

	// The registry and the legacy lookup must expose the same address set.
	rules := cfg.RulesWithTimestamp(env.header.Number.Uint64(), env.header.Time)
	registry := precompiles.NewRegistry(rules)
	legacy := vm2.ActivePrecompiles(rules)
	if got := registry.ActivePrecompiles(); len(got) != len(legacy) {
		t.Errorf("registry exposes %d precompiles, legacy set %d", len(got), len(legacy))
	}
	for _, a := range legacy {
		if !registry.Has(a) {
			t.Errorf("legacy precompile %x missing from the registry", a)
		}
	}
	t.Logf("P1 active precompiles (legacy set): %d addresses", len(legacy))

	var summary, txSkipped []string
	totalRun, totalPass := 0, 0
	for _, s := range suites {
		pass := 0
		for _, v := range s.vectors {
			budget := uint64(p1pcFailBudget)
			if !v.Fail {
				budget = v.Gas + 50_000
			}
			var why []string
			if msg := p1pcCheck(v, budget, env.direct(s.addr, v.Input, budget)); msg != "" {
				why = append(why, "direct evm.Call: "+msg)
			}
			// The (not production-wired) precompiles.Registry must agree.
			if msg := p1pcCheck(v, budget, env.directWith(registry, s.addr, v.Input, budget)); msg != "" {
				why = append(why, "direct evm.Call, precompiles.Registry lookup: "+msg)
			}
			if !v.Fail && v.Gas > 0 {
				// One gas short: the call must fail and consume everything.
				short := v.Gas - 1
				if msg := p1pcCheck(p1pcVector{Fail: true}, short, env.direct(s.addr, v.Input, short)); msg != "" {
					why = append(why, "direct evm.Call at gas-1: "+msg)
				}
			}
			// What the proxy can forward inside one capped transaction:
			// the cap less the P1 intrinsic gas and the proxy's own steps,
			// then the 63/64 rule.
			// A transaction whose Amsterdam calldata floor exceeds the cap
			// cannot exist at all.
			var avail uint64
			txData := append(make([]byte, 32), v.Input...)
			intrinsic, err1 := IntrinsicGas(txData, nil, nil, false, true, true, true, true, true, false, false)
			floor, err2 := floorDataGasAmsterdam(env.eoa, &p1pcProxyAddr, new(uint256.Int), txData, nil)
			if err1 == nil && err2 == nil && intrinsic+10_000 < p1pcTxGas && floor <= p1pcTxGas {
				avail = (p1pcTxGas - intrinsic - 10_000) * 63 / 64
			}
			txBudget := budget
			if txBudget > avail && !v.Fail {
				txBudget = v.Gas
			}
			if txBudget <= avail {
				if msg := p1pcCheck(v, txBudget, env.viaTx(s.addr, v.Input, txBudget)); msg != "" {
					why = append(why, "tx CALL via proxy: "+msg)
				}
			} else {
				txSkipped = append(txSkipped, fmt.Sprintf("%s/%s (gas %d, input %d bytes)", s.name, v.Name, v.Gas, len(v.Input)))
			}
			if len(why) == 0 {
				pass++
				continue
			}
			t.Errorf("%s: %s FAILED\n  input: %s\n  %s", s.name, v.Name, p1pcShortHex(v.Input), strings.Join(why, "\n  "))
		}
		totalRun += len(s.vectors)
		totalPass += pass
		summary = append(summary, fmt.Sprintf("%s @%#x: run %d, pass %d", s.name, s.addr[18:], len(s.vectors), pass))
	}
	for _, line := range summary {
		t.Log(line)
	}
	for _, line := range txSkipped {
		t.Logf("tx mode not applicable (call or its calldata floor cannot fit one transaction under the 2^24 cap; direct mode ran): %s", line)
	}
	t.Logf("TOTAL: run %d, pass %d (tx + direct modes: legacy rules-selected set, registry nil as in the P1 processor; registry mode: precompiles.NewRegistry)", totalRun, totalPass)
}
