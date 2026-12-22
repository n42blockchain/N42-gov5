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

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// Vector V11 of the mixed production standard (Profile 1): the Osaka and
// Amsterdam execution set (MODEXP bounds and pricing, P256VERIFY, CLZ,
// DUPN/SWAPN/EXCHANGE, SLOTNUM, EIP-8038 access prices, EIP-8246
// SELFDESTRUCT, EIP-6110 deposit requests, the EIP-8037 transaction gas
// cap). One chain from the standard genesis plus the V3 test sender and the
// contracts listed in the file; every case is one block executed the way a
// Profile-1 import does (the V3 runner), with header.slotNumber = number
// (AM1). Per block the vector records the receipts root, the state root and
// the EIP-7685 requests; per transaction the status, gas and logs; and what
// each EIP requires, which the test asserts.
//
// N42_PROFILE1_VECTORS_UPDATE=1 rewrites testdata/profile1/vectors/V11;
// N42_PROFILE1_VECTORS_MIRROR=<dir> also writes the files to <dir>/V11.

type v11Header struct {
	Number           uint64        `json:"number"`
	Timestamp        uint64        `json:"timestamp"`
	SlotNumber       uint64        `json:"slotNumber"`
	ParentHash       types.Hash    `json:"parentHash"`
	Coinbase         types.Address `json:"coinbase"`
	GasLimit         uint64        `json:"gasLimit"`
	BaseFeePerGas    uint64        `json:"baseFeePerGas"`
	ParentBeaconRoot types.Hash    `json:"parentBeaconBlockRoot"`
}

type v11Tx struct {
	Description       string        `json:"description"`
	Raw               hexutil.Bytes `json:"raw"`
	Status            uint64        `json:"status"`
	GasUsed           uint64        `json:"gasUsed"`
	CumulativeGasUsed uint64        `json:"cumulativeGasUsed"`
	Logs              []v2Log       `json:"logs"`
	Expect            []string      `json:"expect"`
}

type v11Slot struct {
	Address types.Address `json:"address"`
	Slot    types.Hash    `json:"slot"`
	Value   types.Hash    `json:"value"`
}

type v11Block struct {
	Case         string          `json:"case"`
	Description  string          `json:"description"`
	Header       v11Header       `json:"header"`
	Txs          []v11Tx         `json:"transactions"`
	ReceiptsRoot types.Hash      `json:"receiptsRoot"`
	StateRoot    types.Hash      `json:"qmdbStateRoot"`
	Requests     []hexutil.Bytes `json:"requests"`
	RequestsHash types.Hash      `json:"requestsHash"`
	PostStorage  []v11Slot       `json:"postStorage,omitempty"`
	PostState    []v10PostState  `json:"postState,omitempty"`
}

type v11Refusal struct {
	Case        string        `json:"case"`
	Description string        `json:"description"`
	Raw         hexutil.Bytes `json:"raw"`
	Gas         uint64        `json:"gas"`
	Error       string        `json:"gov5Error"`
}

type v11LogCheck struct {
	Case     string        `json:"case"`
	Data     hexutil.Bytes `json:"data"`
	EIPValid bool          `json:"eip6110Valid"`
	Gov5     string        `json:"gov5Result"`
	Matches  bool          `json:"matchesEip"`
}

type v11File struct {
	Vector         string                                `json:"vector"`
	Standard       string                                `json:"standard"`
	Rules          []string                              `json:"rules"`
	Genesis        string                                `json:"genesis"`
	AllocAdded     map[types.Address]conf.GenesisAccount `json:"allocAdditions"`
	Contracts      map[string]types.Address              `json:"contracts"`
	GenesisRoot    types.Hash                            `json:"genesisQmdbStateRoot"`
	Blocks         []v11Block                            `json:"blocks"`
	Refusals       []v11Refusal                          `json:"refusals"`
	DepositLayouts []v11LogCheck                         `json:"depositLogLayouts"`
	Notes          []string                              `json:"notes"`
}

// v11Asm is a tiny EVM assembler for the vector contracts.
type v11Asm []byte

func (a v11Asm) op(b ...byte) v11Asm { return append(a, b...) }

func (a v11Asm) push(v []byte) v11Asm {
	if len(v) == 0 {
		return append(a, 0x5f)
	}
	a = append(a, byte(0x5f+len(v)))
	return append(a, v...)
}

func (a v11Asm) pushN(n uint64) v11Asm {
	if n == 0 {
		return append(a, 0x5f)
	}
	return a.push(new(big.Int).SetUint64(n).Bytes())
}

// v11ProberCode calls the precompile at calldata[0:32] with calldata[32:]
// through STATICCALL and logs (LOG0) [success, g0 - g1, g0, returndatasize,
// returndata...], g0/g1 being GAS read just before building the call
// arguments and just after the call. g0 - g1 = 118 + the gas the call
// consumed beyond its 100 warm access.
var v11ProberCode = v11Asm{}.
	op(0x36, 0x60, 0x20, 0x90, 0x03).                   // CALLDATASIZE PUSH1 32 SWAP1 SUB -> len
	op(0x80, 0x60, 0x20, 0x5f, 0x37).                   // DUP1 PUSH1 32 PUSH0 CALLDATACOPY
	op(0x5a).                                           // GAS -> g0
	op(0x5f, 0x5f, 0x83, 0x5f, 0x5f, 0x35, 0x5a, 0xfa). // PUSH0 PUSH0 DUP4 PUSH0 PUSH0 CALLDATALOAD GAS STATICCALL
	op(0x5a).                                           // GAS -> g1
	op(0x90, 0x5f, 0x52).                               // SWAP1 PUSH0 MSTORE (success)
	op(0x81, 0x60, 0x40, 0x52).                         // DUP2 PUSH1 64 MSTORE (g0)
	op(0x90, 0x03, 0x60, 0x20, 0x52).                   // SWAP1 SUB PUSH1 32 MSTORE (g0 - g1)
	op(0x3d, 0x60, 0x60, 0x52).                         // RETURNDATASIZE PUSH1 96 MSTORE
	op(0x3d, 0x5f, 0x60, 0x80, 0x3e).                   // RETURNDATACOPY(128, 0, size)
	op(0x3d, 0x60, 0x80, 0x01, 0x5f, 0xa0, 0x00)        // LOG0(0, 128 + size) STOP

const v11ProbeOverhead = 18 // the stack ops and the second GAS inside g0 - g1

// v11ClzCode logs [CLZ(0), CLZ(1), CLZ(2^255), CLZ(2^256-1), gas of
// "PUSH1 1 CLZ POP" + 2].
var v11ClzCode = func() v11Asm {
	top := make([]byte, 32)
	top[0] = 0x80
	return v11Asm{}.
		op(0x5a, 0x60, 0x01, 0x1e, 0x50, 0x5a, 0x90, 0x03, 0x60, 0x80, 0x52). // measured CLZ -> mem[128]
		op(0x5f, 0x1e, 0x5f, 0x52).                                           // CLZ(0) -> mem[0]
		op(0x60, 0x01, 0x1e, 0x60, 0x20, 0x52).                               // CLZ(1) -> mem[32]
		push(top).op(0x1e, 0x60, 0x40, 0x52).                                 // CLZ(2^255) -> mem[64]
		push(bytes.Repeat([]byte{0xff}, 32)).op(0x1e, 0x60, 0x60, 0x52).      // CLZ(max) -> mem[96]
		op(0x60, 0xa0, 0x5f, 0xa0, 0x00)                                      // LOG0(0, 160) STOP
}()

// v11StackCode pushes 1..20, runs DUPN 17 (e6 80), SWAPN 18 (e7 81),
// EXCHANGE 2 3 (e8 9d), EXCHANGE 1 19 (e8 2f) and stores the 21 resulting
// stack items, top first, in slots 0..20.
var v11StackCode = func() v11Asm {
	a := v11Asm{}
	for i := uint64(1); i <= 20; i++ {
		a = a.pushN(i)
	}
	a = a.op(0xe6, 0x80, 0xe7, 0x81, 0xe8, 0x9d, 0xe8, 0x2f)
	for k := uint64(0); k <= 20; k++ {
		a = a.pushN(k).op(0x55)
	}
	return a.op(0x00)
}()

// v11StackWant is the stack v11StackCode leaves, top first, by the EIP-8024
// decoding: after the pushes item i (0 = top) is 20-i; DUPN 17 copies item
// 16 (4); SWAPN 18 swaps the top with item 18 (3); EXCHANGE 2 3 swaps items
// 2 and 3; EXCHANGE 1 19 swaps items 1 and 19.
func v11StackWant() []uint64 {
	s := []uint64{4}
	for i := uint64(0); i < 20; i++ {
		s = append(s, 20-i)
	}
	s[0], s[18] = s[18], s[0]
	s[2], s[3] = s[3], s[2]
	s[1], s[19] = s[19], s[1]
	return s
}

// v11GasProbe measures EIP-8038 prices with GAS deltas (each = the measured
// ops + 2) and logs the deltas as one LOG0.
func v11GasProbe(cold1, cold2, eoaC, eoaD, fresh types.Address) (v11Asm, []uint64, []string) {
	a := v11Asm{}
	var want []uint64
	var what []string
	n := 0
	measure := func(desc string, expect uint64, body v11Asm) {
		a = a.op(0x5a).op(body...).op(0x5a, 0x90, 0x03).pushN(uint64(32 * n)).op(0x52)
		want = append(want, expect)
		what = append(what, desc)
		n++
	}
	push := func(addr types.Address) v11Asm { return v11Asm{}.push(addr.Bytes()) }
	measure("BALANCE cold = COLD_ACCOUNT_ACCESS 3000 (+ PUSH20 3, POP 2, GAS 2)", 3000+7, push(cold1).op(0x31, 0x50))
	measure("BALANCE warm = WARM_ACCESS 100 (+7)", 100+7, push(cold1).op(0x31, 0x50))
	measure("EXTCODESIZE cold = 3000 + WARM_ACCESS 100 (+7)", 3100+7, push(cold2).op(0x3b, 0x50))
	measure("EXTCODESIZE warm = 100 + 100 (+7)", 200+7, push(cold2).op(0x3b, 0x50))
	measure("SLOAD cold = COLD_STORAGE_ACCESS 2100 (+7)", 2100+7, v11Asm{}.pushN(0x10).op(0x54, 0x50))
	measure("SLOAD warm = 100 (+7)", 100+7, v11Asm{}.pushN(0x10).op(0x54, 0x50))
	measure("SSTORE 5 -> 6, cold, original 5 = 2100 + STORAGE_WRITE 10000 (+ 2 PUSH1, GAS)", 12100+8, v11Asm{}.pushN(6).pushN(0x11).op(0x55))
	measure("SSTORE 6 -> 7, warm, dirty = 100 (+8)", 100+8, v11Asm{}.pushN(7).pushN(0x11).op(0x55))
	measure("SSTORE 0 -> 1, cold, new slot = 2100 + 10000 + state gas 64 x 1530 (EIP-8037, no reservoir: from gas_left) (+8)", 12100+97920+8, v11Asm{}.pushN(1).pushN(0x12).op(0x55))
	measure("CALL no value to a cold existing EOA = 3000 (+ 5 PUSH0, PUSH20, GAS, POP, GAS = 19)", 3000+19, v11Asm{}.op(0x5f, 0x5f, 0x5f, 0x5f, 0x5f).push(eoaC.Bytes()).op(0x5a, 0xf1, 0x50))
	measure("CALL 1 wei to a cold existing EOA = 3000 + CALL_VALUE 11300 - unused stipend 2300 (+ 4 PUSH0, PUSH1, PUSH20, GAS, POP, GAS = 20)", 12000+20, v11Asm{}.op(0x5f, 0x5f, 0x5f, 0x5f).pushN(1).push(eoaD.Bytes()).op(0x5a, 0xf1, 0x50))
	measure("CALL 1 wei to a cold empty account = 12000 + new-account state gas 120 x 1530 (+20)", 12000+183600+20, v11Asm{}.op(0x5f, 0x5f, 0x5f, 0x5f).pushN(1).push(fresh.Bytes()).op(0x5a, 0xf1, 0x50))
	a = a.pushN(uint64(32*n)).op(0x5f, 0xa0, 0x00)
	return a, want, what
}

// v11DepositLog is a DepositEvent's data in the mainnet deposit contract
// ABI: five offsets (0xa0, 0x100, 0x140, 0x180, 0x200), then each bytes
// field as length word + right-padded value.
func v11DepositLog(pubkey, cred []byte, amountGwei uint64, sig []byte, index uint64) []byte {
	word := func(n uint64) []byte { return uint256.NewInt(n).PaddedBytes(32) }
	pad := func(b []byte) []byte { return append(append([]byte{}, b...), make([]byte, (32-len(b)%32)%32)...) }
	le := func(n uint64) []byte { b := make([]byte, 8); binary.LittleEndian.PutUint64(b, n); return b }
	var d []byte
	for _, off := range []uint64{0xa0, 0x100, 0x140, 0x180, 0x200} {
		d = append(d, word(off)...)
	}
	for _, f := range [][]byte{pubkey, cred, le(amountGwei), sig, le(index)} {
		d = append(d, word(uint64(len(f)))...)
		d = append(d, pad(f)...)
	}
	return d
}

// v11DepositCode emits LOG1(DepositEvent signature) with the given data.
func v11DepositCode(data []byte) []byte {
	const head = 46
	a := v11Asm{}.op(0x61, byte(len(data)>>8), byte(len(data))).op(0x60, head, 0x5f, 0x39).
		push(vm2.DepositEventSignature.Bytes()).op(0x61, byte(len(data)>>8), byte(len(data))).op(0x5f, 0xa1, 0x00)
	if len(a) != head {
		panic("deposit code head")
	}
	return append(a, data...)
}

// v11Modexp builds a MODEXP input.
func v11Modexp(base, exp, mod []byte) []byte {
	in := uint256.NewInt(uint64(len(base))).PaddedBytes(32)
	in = append(in, uint256.NewInt(uint64(len(exp))).PaddedBytes(32)...)
	in = append(in, uint256.NewInt(uint64(len(mod))).PaddedBytes(32)...)
	in = append(in, base...)
	in = append(in, exp...)
	return append(in, mod...)
}

func v11Fill(n int, b byte) []byte { return bytes.Repeat([]byte{b}, n) }

// TestProfile1VectorV11 generates and checks the V11 Osaka/Amsterdam vector.
func TestProfile1VectorV11(t *testing.T) {
	_, sender := v3Key(t)
	var (
		eoa1    = types.HexToAddress("0x00000000000000000000000000000000000000e1")
		eoaC    = types.HexToAddress("0x00000000000000000000000000000000000000ec")
		eoaD    = types.HexToAddress("0x00000000000000000000000000000000000000ed")
		cold1   = types.HexToAddress("0x00000000000000000000000000000000000000a1")
		cold2   = types.HexToAddress("0x00000000000000000000000000000000000000a2")
		fresh   = types.HexToAddress("0x00000000000000000000000000000000000000a3")
		prober  = types.HexToAddress("0x000000000000000000000000000000000000c101")
		clz     = types.HexToAddress("0x000000000000000000000000000000000000c102")
		stackC  = types.HexToAddress("0x000000000000000000000000000000000000c103")
		badDupn = types.HexToAddress("0x000000000000000000000000000000000000c104")
		slotnum = types.HexToAddress("0x000000000000000000000000000000000000c105")
		probe   = types.HexToAddress("0x000000000000000000000000000000000000c106")
		factory = types.HexToAddress("0x000000000000000000000000000000000000c107")
		deposit = params.MainnetDepositContractAddress
		modexp  = types.BytesToAddress([]byte{5})
		p256    = types.HexToAddress("0x0000000000000000000000000000000000000100")
	)
	probeCode, probeWant, probeWhat := v11GasProbe(cold1, cold2, eoaC, eoaD, fresh)
	pubkey, cred, sig := v11Fill(48, 0xa1), append([]byte{0x01}, append(make([]byte, 11), sender.Bytes()...)...), v11Fill(96, 0xb2)
	const depositGwei, depositIndex = 32_000_000_000, 7
	depositData := v11DepositLog(pubkey, cred, depositGwei, sig, depositIndex)
	// factory: CREATE(3 wei, initcode "PUSH20 0x..e1 SELFDESTRUCT"), then
	// CALL the new account with 4 wei.
	childInit := append(append([]byte{0x73}, eoa1.Bytes()...), 0xff)
	factoryCode := v11Asm{}.push(childInit).op(0x5f, 0x52).
		pushN(uint64(len(childInit))).pushN(uint64(32-len(childInit))).pushN(3).op(0xf0).
		op(0x5f, 0x5f, 0x5f, 0x5f).pushN(4).op(0x85, 0x5a, 0xf1, 0x00)
	slotHash := func(n uint64) types.Hash { return types.Hash(uint256.NewInt(n).Bytes32()) }
	alloc := map[types.Address]conf.GenesisAccount{
		sender:  {Balance: v3SenderBalanceWei},
		eoaC:    {Balance: "0x1"},
		eoaD:    {Balance: "0x1"},
		cold2:   {Balance: "0x1"},
		prober:  {Balance: "0x0", Code: v11ProberCode, Nonce: 1},
		clz:     {Balance: "0x0", Code: v11ClzCode, Nonce: 1},
		stackC:  {Balance: "0x0", Code: v11StackCode, Nonce: 1},
		badDupn: {Balance: "0x0", Code: []byte{0xe6, 0x5b}, Nonce: 1},
		slotnum: {Balance: "0x0", Code: []byte{0x4b, 0x43, 0x55, 0x00}, Nonce: 1},
		probe: {Balance: "0x3e8", Code: probeCode, Nonce: 1, Storage: map[types.Hash]types.Hash{
			slotHash(0x10): slotHash(1), slotHash(0x11): slotHash(5)}},
		factory: {Balance: "0x3e8", Code: factoryCode, Nonce: 1},
		deposit: {Balance: "0x0", Code: v11DepositCode(depositData), Nonce: 1},
	}
	r, groot := newV3Runner(t, alloc)
	out := v11File{
		Vector:   "V11",
		Standard: "N42 mixed production standard profile 1; vector V11 (Osaka/Amsterdam execution set)",
		Rules: []string{
			"EIP-7823: MODEXP base, exponent and modulus lengths must each be <= 1024 bytes; otherwise the call fails and consumes all gas given to it.",
			"EIP-7883: MODEXP gas = max(500, mult_complexity x iteration_count); mult_complexity = 16 if max(baseLen, modLen) <= 32 else 2 x ceil(max/8)^2; iteration_count = max(1, bitlen(exp) - 1) for expLen <= 32, else 16 x (expLen - 32) + max(0, bitlen(first 32 exponent bytes) - 1) (0 when expLen <= 32 and exp = 0, then raised to 1).",
			"EIP-7951: P256VERIFY at 0x100, gas 6900; input exactly 160 bytes (h, r, s, qx, qy); output 32-byte 1 on success, empty on any failure; never reverts; failure costs the same gas.",
			"EIP-7939: CLZ (0x1e), gas 5; CLZ(0) = 256.",
			"EIP-8024: DUPN 0xe6 / SWAPN 0xe7 (immediate x, n = (x + 145) % 256, x in 0..90 or 128..255) and EXCHANGE 0xe8 (k = x ^ 143, q, r = divmod(k, 16): (q+1, r+1) if q < r else (r+1, 29-q)); 3 gas each; an invalid immediate halts exceptionally.",
			"EIP-7843: SLOTNUM (0x4b), gas 2, pushes the block's slot number; Profile 1 AM1: slotNumber = block number.",
			"EIP-8038: COLD_ACCOUNT_ACCESS 3000, WARM_ACCESS 100, COLD_STORAGE_ACCESS 2100, ACCOUNT_WRITE 9000, STORAGE_WRITE 10000, CREATE_ACCESS 12000, STORAGE_CLEAR_REFUND 11616, CALL_VALUE = ACCOUNT_WRITE + 2300, ACCESS_LIST_ADDRESS_COST 2900, ACCESS_LIST_STORAGE_KEY_COST 2000; EXTCODESIZE/EXTCODECOPY add WARM_ACCESS. EIP-7981 adds 64 gas per access-list byte (20 per address, 32 per key). EIP-2780: intrinsic = TX_BASE_COST 12000 + COLD_ACCOUNT_ACCESS 3000 (not for self/creation) + TX_VALUE_COST 6000 (nonzero value).",
			"EIP-8037: state gas 1530 per byte (new slot 64 bytes, new account 120 bytes); tx.gas may exceed the EIP-7825 cap (16,777,216), the excess becoming the state-gas reservoir; tx.gas <= TX_MAX_TOTAL_GAS_LIMIT = 2^32 - 1.",
			"EIP-8246: SELFDESTRUCT never burns; an account marked for destruction keeps its balance as a balance-only account at transaction end. EIP-6780: an account not created in the same transaction only has its balance moved.",
			"EIP-6110: DepositEvent logs of the deposit contract (0x00000000219ab540356cbb839cbe05303d7705fa, topic 0x649bbc62...38c5) become request type 0x00 entries pubkey(48) || withdrawal_credentials(32) || amount(8, LE gwei) || signature(96) || index(8, LE); the log data must be 576 bytes with offsets 160/256/320/384/512 and sizes 48/32/8/96/8, else the block is invalid. EIP-7685: requestsHash = sha256(concat(sha256(type || data))) over non-empty requests in type order.",
		},
		Genesis:     "internal/testdata/profile1/standard_genesis.json",
		AllocAdded:  alloc,
		GenesisRoot: groot,
		Contracts: map[string]types.Address{
			"prober: STATICCALL(calldata[0:32], calldata[32:]); LOG0 [success, g0-g1, g0, returndatasize, returndata]": prober,
			"clz: LOG0 [CLZ(0), CLZ(1), CLZ(2^255), CLZ(2^256-1), gas of PUSH1 CLZ POP + 2]":                           clz,
			"stack: PUSH1 1..20, DUPN 17, SWAPN 18, EXCHANGE 2 3, EXCHANGE 1 19; slots 0..20 = stack top first":        stackC,
			"badDupn: DUPN with immediate 0x5b (invalid)":                                                              badDupn,
			"slotnum: SSTORE(NUMBER, SLOTNUM)":                                                                         slotnum,
			"probe: EIP-8038 GAS-delta probe (slots 0x10 = 1, 0x11 = 5 at genesis); LOG0 of the deltas":                probe,
			"factory: CREATE(3 wei, initcode SELFDESTRUCT(0x..e1)); CALL(new account, 4 wei)":                          factory,
			"deposit: emits one DepositEvent (mainnet ABI layout)":                                                     deposit,
		},
		Notes: []string{
			"Generated by gov5 TestProfile1VectorV11 (internal/profile1_v11_test.go) with the V3 runner (EIP-4788/2935 at block start, the transactions, EIP-7002/7251 and the EIP-6110 log scan at block end, A8 reward, A9, D5); header.slotNumber = header.number (AM1); blocks run in order on one chain.",
			"Transactions are signed by the V3 test sender (key = keccak256(\"n42-profile1-vectors-sender\")), dynamic fee, tip 1 gwei, fee cap 2 gwei, base fee 1 gwei.",
			"requests/requestsHash are the block's own EIP-7685 result; on Profile 1 the NEXT header carries that requestsHash (AM25, deferred).",
			"expect lists what the EIPs require of each transaction; the test asserts every line.",
		},
	}

	type txc struct {
		desc   string
		tx     *transaction.Transaction
		status uint64
		check  func(rc *block.Receipt) []string // returns the expectations it asserted
	}
	var cur *v11Block
	run := func(name, desc string, txs ...txc) *v11Block {
		t.Helper()
		number := r.parent.Number.Uint64() + 1
		slot := number
		zero := types.Hash{}
		header := &block.Header{
			ParentHash: r.parent.Hash(), Coinbase: r.coinbase, Number: uint256.NewInt(number), GasLimit: r.parent.GasLimit,
			Time: r.parent.Time + 1, BaseFee: uint256.NewInt(v3BaseFee), Difficulty: uint256.NewInt(0),
			ParentBeaconRoot: &zero, SlotNumber: &slot,
		}
		list := make([]*transaction.Transaction, len(txs))
		for i, c := range txs {
			list[i] = c.tx
		}
		root, _, _, raw := r.execute(name, header, list)
		header.Root = root
		r.parent = header
		b := v11Block{Case: name, Description: desc, StateRoot: root,
			Header: v11Header{Number: number, Timestamp: header.Time, SlotNumber: slot, ParentHash: header.ParentHash,
				Coinbase: header.Coinbase, GasLimit: header.GasLimit, BaseFeePerGas: v3BaseFee},
			ReceiptsRoot: ReceiptsRootFor(r.cfg, number, r.lastReceipts),
			Requests:     append([]hexutil.Bytes{}, r.lastRequests...),
			RequestsHash: ExecutionRequestsHash(r.lastRequests),
		}
		for i, rc := range r.lastReceipts {
			logs := []v2Log{}
			for _, l := range rc.Logs {
				logs = append(logs, v2Log{Address: l.Address, Topics: append([]types.Hash{}, l.Topics...), Data: append(hexutil.Bytes{}, l.Data...)})
			}
			if rc.Status != txs[i].status {
				t.Errorf("%s tx %d (%s): status %d, want %d", name, i, txs[i].desc, rc.Status, txs[i].status)
			}
			expect := []string{"status " + map[uint64]string{0: "0", 1: "1"}[txs[i].status]}
			if txs[i].check != nil {
				expect = append(expect, txs[i].check(rc)...)
			}
			b.Txs = append(b.Txs, v11Tx{Description: txs[i].desc, Raw: raw[i], Status: rc.Status, GasUsed: rc.GasUsed,
				CumulativeGasUsed: rc.CumulativeGasUsed, Logs: logs, Expect: expect})
		}
		out.Blocks = append(out.Blocks, b)
		cur = &out.Blocks[len(out.Blocks)-1]
		return cur
	}
	view := func() *state.IntraBlockState { return state.New(state.NewPlainStateReader(r.tx)) }
	readSlot := func(addr types.Address, n uint64) uint64 {
		var v uint256.Int
		k := slotHash(n)
		view().GetState(addr, &k, &v)
		cur.PostStorage = append(cur.PostStorage, v11Slot{Address: addr, Slot: k, Value: types.Hash(v.Bytes32())})
		return v.Uint64()
	}
	word := func(data []byte, i int) *uint256.Int {
		if len(data) < 32*(i+1) {
			return new(uint256.Int)
		}
		return new(uint256.Int).SetBytes(data[32*i : 32*(i+1)])
	}
	const gas = 10_000_000
	u := uint256.NewInt
	callP := func(target types.Address, input []byte) []byte {
		return append(append(make([]byte, 12), target.Bytes()...), input...)
	}
	// probeCheck asserts a prober log: success, returned data and the gas
	// the precompile consumed (allGas: all gas forwarded to it).
	probeCheck := func(desc string, success bool, ret []byte, pgas uint64, allGas bool) func(rc *block.Receipt) []string {
		return func(rc *block.Receipt) []string {
			if len(rc.Logs) != 1 {
				t.Errorf("%s: %d logs", desc, len(rc.Logs))
				return nil
			}
			d := rc.Logs[0].Data
			ok, delta, g0, rds := !word(d, 0).IsZero(), word(d, 1).Uint64(), word(d, 2).Uint64(), word(d, 3).Uint64()
			want := v11ProbeOverhead + 100 + pgas
			exp := []string{}
			if allGas {
				avail := g0 - 16 - 100
				want = v11ProbeOverhead + 100 + avail - avail/64
				exp = append(exp, "the call consumes all gas forwarded to it")
			} else {
				exp = append(exp, "precompile gas "+uint256.NewInt(pgas).Dec())
			}
			if ok != success || delta != want || rds != uint64(len(ret)) || (len(d) >= 128 && !bytes.Equal(d[128:], ret)) {
				t.Errorf("%s: success %v delta %d rds %d ret %x; want %v %d %d %x", desc, ok, delta, rds, d[min(128, len(d)):], success, want, len(ret), ret)
			}
			return append(exp, "success "+map[bool]string{true: "1", false: "0"}[success], "output "+hexutil.Encode(ret))
		}
	}

	// MODEXP.
	modexpOut := func(base, exp, mod []byte) []byte {
		b, e, m := new(big.Int).SetBytes(base), new(big.Int).SetBytes(exp), new(big.Int).SetBytes(mod)
		return new(big.Int).Exp(b, e, m).FillBytes(make([]byte, len(mod)))
	}
	m2b, m2e, m2m := v11Fill(64, 0x07), v11Fill(32, 0xff), append(v11Fill(63, 0xe5), 0x0b)
	m3b, m3e, m3m := v11Fill(32, 0x09), append(append(make([]byte, 31), 0x01), v11Fill(32, 0x33)...), append(v11Fill(31, 0xd1), 0x0f)
	m4b, m4e, m4m := v11Fill(1024, 0x5a), []byte{0x03}, append(v11Fill(1023, 0xc3), 0x01)
	run("modexp", "MODEXP (0x05) through the prober: EIP-7883 gas for four sizes (the last at the EIP-7823 bound, 1024 bytes) and the EIP-7823 bound exceeded on each length field (1025 bytes): failure, all forwarded gas consumed, no output.",
		txc{"1/1/1 bytes: 3^5 mod 7; complexity 16 x iterations 2 = 32 -> minimum 500", r.sign(&prober, u(0), gas, callP(modexp, v11Modexp([]byte{3}, []byte{5}, []byte{7}))), 1,
			probeCheck("modexp-min", true, []byte{5}, 500, false)},
		txc{"64/32/64 bytes, exp 2^256-1: 2 x 8^2 = 128 x 255 = 32640", r.sign(&prober, u(0), gas, callP(modexp, v11Modexp(m2b, m2e, m2m))), 1,
			probeCheck("modexp-64", true, modexpOut(m2b, m2e, m2m), 32640, false)},
		txc{"32/64/32 bytes, exponent head 1: 16 x (16 x 32 + 0) = 8192", r.sign(&prober, u(0), gas, callP(modexp, v11Modexp(m3b, m3e, m3m))), 1,
			probeCheck("modexp-longexp", true, modexpOut(m3b, m3e, m3m), 8192, false)},
		txc{"1024/1/1024 bytes (at the bound), exp 3: 2 x 128^2 = 32768 x 1", r.sign(&prober, u(0), gas, callP(modexp, v11Modexp(m4b, m4e, m4m))), 1,
			probeCheck("modexp-1024", true, modexpOut(m4b, m4e, m4m), 32768, false)},
		txc{"base length 1025: over the EIP-7823 bound", r.sign(&prober, u(0), gas, callP(modexp, v11Modexp(v11Fill(1025, 1), []byte{1}, []byte{7}))), 1,
			probeCheck("modexp-base-1025", false, nil, 0, true)},
		txc{"exponent length 1025: over the bound", r.sign(&prober, u(0), gas, callP(modexp, v11Modexp([]byte{2}, v11Fill(1025, 1), []byte{7}))), 1,
			probeCheck("modexp-exp-1025", false, nil, 0, true)},
		txc{"modulus length 1025: over the bound", r.sign(&prober, u(0), gas, callP(modexp, v11Modexp([]byte{2}, []byte{1}, v11Fill(1025, 7)))), 1,
			probeCheck("modexp-mod-1025", false, nil, 0, true)},
	)

	// P256VERIFY: the first valid and the first invalid case of
	// internal/vm/testdata/precompiles/p256Verify.json.
	valid := hexutil.MustDecode("0x" + "4cee90eb86eaa050036147a12d49004b6b9c72bd725d39d4785011fe190f0b4da73bd4903f0ce3b639bbbf6e8e80d16931ff4bcf5993d58468e8fb19086e8cac36dbcd03009df8c59286b162af3bd7fcc0450c9aa81be5d10d312af6c66b1d604aebd3099c618202fcfe16ae7770b0c49ab5eadf74b754204a3bb6060e44eff37618b065f9832de4ca6ca971a7a1adc826d0f7c00181a5fb2ddf79ae00b4e10e")
	invalid := hexutil.MustDecode("0x" + "bb5a52f42f9c9261ed4361f59422a1e30036e7c32b270c8807a419feca605023d45c5740946b2a147f59262ee6f5bc90bd01ed280528b62b3aed5fc93f06f739b329f479a2bbd0a5c384ee1493b1f5186a87139cac5df4087c134b49156847db2927b10512bae3eddcfe467828128bad2903269919f7086069c8c4df6c732838c7787964eaac00e5921fb1498a60f4606766b3d9685001558d1a974e7341513e")
	one := make([]byte, 32)
	one[31] = 1
	run("p256verify", "P256VERIFY (0x100) through the prober: a valid signature returns 32-byte 1, an invalid one (r + n) and a 159-byte input return empty; 6900 gas in every case, never a failed call.",
		txc{"valid signature", r.sign(&prober, u(0), gas, callP(p256, valid)), 1, probeCheck("p256-valid", true, one, 6900, false)},
		txc{"invalid signature (r modified by the group order)", r.sign(&prober, u(0), gas, callP(p256, invalid)), 1, probeCheck("p256-invalid", true, nil, 6900, false)},
		txc{"159-byte input", r.sign(&prober, u(0), gas, callP(p256, valid[:159])), 1, probeCheck("p256-short", true, nil, 6900, false)},
	)

	// CLZ, DUPN/SWAPN/EXCHANGE.
	run("clz-and-stack-ops", "CLZ of 0, 1, 2^255 and 2^256-1, and the gas of CLZ (5); a contract running DUPN 17, SWAPN 18, EXCHANGE 2 3 and EXCHANGE 1 19 on 1..20 and storing the stack; DUPN with the invalid immediate 0x5b halts.",
		txc{"clz", r.sign(&clz, u(0), gas, nil), 1, func(rc *block.Receipt) []string {
			want := []uint64{256, 255, 0, 0, 3 + 5 + 2 + 2}
			for i, w := range want {
				if len(rc.Logs) != 1 || word(rc.Logs[0].Data, i).Uint64() != w {
					t.Errorf("clz word %d: want %d (%v)", i, w, rc.Logs)
				}
			}
			return []string{"log [256, 255, 0, 0, 12]: CLZ(0)=256, CLZ(1)=255, CLZ(2^255)=0, CLZ(max)=0; PUSH1 3 + CLZ 5 + POP 2 + GAS 2 = 12"}
		}},
		txc{"stack ops", r.sign(&stackC, u(0), gas, nil), 1, nil},
		txc{"DUPN 0x5b", r.sign(&badDupn, u(0), 100_000, nil), 0, func(rc *block.Receipt) []string {
			return []string{"exceptional halt: no logs"}
		}},
	)
	stackWant := v11StackWant()
	for k, w := range stackWant {
		if got := readSlot(stackC, uint64(k)); got != w {
			t.Errorf("stack slot %d = %d, EIP-8024 decoding gives %d", k, got, w)
		}
	}

	// SLOTNUM in two blocks.
	for i := 0; i < 2; i++ {
		b := run("slotnum-"+string(rune('a'+i)), "slotnum stores SLOTNUM at slot NUMBER; header.slotNumber = number (AM1).",
			txc{"slotnum", r.sign(&slotnum, u(0), gas, nil), 1, nil})
		if got := readSlot(slotnum, b.Header.Number); got != b.Header.Number {
			t.Errorf("SLOTNUM in block %d stored %d", b.Header.Number, got)
		}
	}

	// EIP-8038 prices and the access-list intrinsic.
	probeTx := r.sign(&probe, u(0), gas, nil)
	al := transaction.AccessList{{Address: cold1, StorageKeys: []types.Hash{slotHash(1)}}}
	chainID, _ := uint256.FromBig(r.cfg.ChainID)
	alTx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID: chainID, Nonce: r.nonce, GasTipCap: u(v3TipCap), GasFeeCap: u(v3FeeCap), Gas: 100_000, To: &eoa1, Value: u(0), AccessList: al,
	}), r.signer, r.key)
	if err != nil {
		t.Fatal(err)
	}
	r.nonce++
	alWant := uint64(12000 + 3000 + 2900 + 20*64 + 2000 + 32*64)
	run("eip8038-access-costs", "GAS-delta probe of the EIP-8038 prices (each delta = price + the listed stack-op overhead), and a zero-value transfer with an access list of one address and one key: intrinsic 12000 + 3000 + (2900 + 20 x 64) + (2000 + 32 x 64) = 23228.",
		txc{"probe", probeTx, 1, func(rc *block.Receipt) []string {
			if len(rc.Logs) != 3 { // the 1-wei CALLs to eoaD and to fresh each emit an EIP-7708 log first
				t.Errorf("probe: %d logs", len(rc.Logs))
				return nil
			}
			d := rc.Logs[len(rc.Logs)-1].Data
			for i, w := range probeWant {
				if got := word(d, i).Uint64(); got != w {
					t.Errorf("probe %d (%s): delta %d, want %d", i, probeWhat[i], got, w)
				}
			}
			return probeWhat
		}},
		txc{"zero-value transfer with an access list", alTx, 1, func(rc *block.Receipt) []string {
			if rc.GasUsed != alWant {
				t.Errorf("access list tx gasUsed %d, want %d", rc.GasUsed, alWant)
			}
			return []string{"gasUsed 23228 (EIP-2780 + EIP-8038 + EIP-7981; the EIP-7976 floor with no calldata is lower)"}
		}},
	)

	// EIP-8246 cases V10 does not have.
	sdRuntime := []byte{0x62, 0x5f, 0x35, 0xff, 0x5f, 0x52, 0x60, 0x03, 0x60, 0x1d, 0xf3} // returns code 5f35ff: SELFDESTRUCT(calldata[0:32])
	sdAddr := crypto.CreateAddress(sender, r.nonce)
	child := crypto.CreateAddress(factory, 1)
	run("selfdestruct-8246", "A contract created by tx 0 (5 wei, runtime SELFDESTRUCT(calldata[0:32])) self-destructs in tx 1 of the same block to 0x..e1: not the creating transaction, so only the balance moves (EIP-6780), code stays; tx 2 sends it 7 wei and it self-destructs to itself: nothing changes (EIP-8246). Tx 3: factory creates a child with 3 wei whose initcode self-destructs to 0x..e1, then sends the child 4 wei in the same transaction: the child ends as a balance-only account holding 4 wei (EIP-8246, no burn).",
		txc{"create the self-destructing contract with 5 wei", r.sign(nil, u(5), gas, sdRuntime), 1, nil},
		txc{"SELFDESTRUCT -> 0x..e1 in a later tx of the same block", r.sign(&sdAddr, u(0), gas, v10Word(eoa1)), 1, func(rc *block.Receipt) []string {
			if len(rc.Logs) != 1 || rc.Logs[0].Address != vm2.TransferLogAddress {
				t.Errorf("sd later tx: logs %v", rc.Logs)
			}
			return []string{"one EIP-7708 log: contract -> 0x..e1, 5 wei"}
		}},
		txc{"7 wei to the contract, SELFDESTRUCT -> itself", r.sign(&sdAddr, u(7), gas, v10Word(sdAddr)), 1, func(rc *block.Receipt) []string {
			if len(rc.Logs) != 1 {
				t.Errorf("sd self: logs %v", rc.Logs)
			}
			return []string{"one EIP-7708 log (the transaction's 7 wei), none for the SELFDESTRUCT"}
		}},
		txc{"factory: create child (3 wei, self-destructs to 0x..e1), then send it 4 wei", r.sign(&factory, u(0), gas, nil), 1, func(rc *block.Receipt) []string {
			if len(rc.Logs) != 3 {
				t.Errorf("factory: logs %v", rc.Logs)
			}
			return []string{"three EIP-7708 logs: factory -> child 3, child -> 0x..e1 3, factory -> child 4"}
		}},
	)
	{
		ibs := view()
		for _, w := range []v10PostState{
			{Address: sdAddr, Exists: true, Balance: "7", Nonce: 1, HasCode: true},
			{Address: child, Exists: true, Balance: "4"},
		} {
			have := v10PostState{Address: w.Address, Exists: ibs.Exist(w.Address)}
			if have.Exists {
				have.Balance, have.Nonce, have.HasCode = ibs.GetBalance(w.Address).Dec(), ibs.GetNonce(w.Address), len(ibs.GetCode(w.Address)) > 0
			}
			if have != w {
				t.Errorf("selfdestruct-8246 post state %+v, want %+v", have, w)
			}
			cur.PostState = append(cur.PostState, have)
		}
	}

	// EIP-6110 deposit request.
	b := run("deposit-request", "A call to the deposit contract address, whose alloc code emits one DepositEvent in the mainnet ABI layout: the block yields one type-0x00 request.",
		txc{"call the deposit contract", r.sign(&deposit, u(0), gas, nil), 1, nil})
	le := func(n uint64) []byte { x := make([]byte, 8); binary.LittleEndian.PutUint64(x, n); return x }
	wantReq := append([]byte{0x00}, pubkey...)
	wantReq = append(wantReq, cred...)
	wantReq = append(wantReq, le(depositGwei)...)
	wantReq = append(wantReq, sig...)
	wantReq = append(wantReq, le(depositIndex)...)
	inner := sha256.Sum256(wantReq)
	wantHash := types.Hash(sha256.Sum256(inner[:]))
	if len(b.Requests) != 1 || !bytes.Equal(b.Requests[0], wantReq) || b.RequestsHash != wantHash {
		t.Errorf("deposit requests %x hash %s; want [%x] %s", b.Requests, b.RequestsHash, wantReq, wantHash)
	}
	b.Txs[0].Expect = append(b.Txs[0].Expect, "requests = [0x00 || pubkey || credentials || amount LE || signature || index LE] (193 bytes)", "requestsHash = sha256(sha256(request))")

	// EIP-6110 layout rules applied to synthetic logs.
	layout := func(name string, data []byte, eipValid bool) {
		_, err := CollectDepositExecutionRequests(block.Receipts{{Logs: []*block.Log{{Address: deposit, Topics: []types.Hash{vm2.DepositEventSignature}, Data: data}}}}, deposit)
		res := "accepted"
		if err != nil {
			res = "rejected: " + err.Error()
		}
		out.DepositLayouts = append(out.DepositLayouts, v11LogCheck{Case: name, Data: data, EIPValid: eipValid, Gov5: res, Matches: eipValid == (err == nil)})
	}
	layout("mainnet layout", depositData, true)
	bad := append([]byte{}, depositData...)
	copy(bad[0:32], uint256.NewInt(0xc0).PaddedBytes(32))
	layout("pubkey offset 0xc0 instead of 0xa0 (fields where the parser expects them)", bad, false)
	layout("576 bytes plus 32 trailing bytes (608)", append(append([]byte{}, depositData...), make([]byte, 32)...), false)
	layout("575 bytes", depositData[:575], false)

	// EIP-8037 transaction gas: above the EIP-7825 cap is fine, the block
	// gas limit (480M) binds before TX_MAX_TOTAL_GAS_LIMIT (2^32 - 1).
	run("tx-gas-above-7825-cap", "A plain 1-wei transfer with gas 20,000,000 (> EIP-7825's 16,777,216): valid under EIP-8037, gasUsed 21000.",
		txc{"gas 20M", r.sign(&eoa1, u(1), 20_000_000, nil), 1, nil})
	run("tx-gas-equals-block-limit", "A plain 1-wei transfer with gas = the block gas limit (480,000,000): valid.",
		txc{"gas 480M", r.sign(&eoa1, u(1), r.parent.GasLimit, nil), 1, nil})
	refuse := func(name, desc string, txGas uint64) {
		t.Helper()
		tx := r.sign(&eoa1, u(1), txGas, nil)
		r.nonce--
		number := r.parent.Number.Uint64() + 1
		slot := number
		zero := types.Hash{}
		header := &block.Header{ParentHash: r.parent.Hash(), Coinbase: r.coinbase, Number: uint256.NewInt(number), GasLimit: r.parent.GasLimit,
			Time: r.parent.Time + 1, BaseFee: uint256.NewInt(v3BaseFee), Difficulty: uint256.NewInt(0), ParentBeaconRoot: &zero, SlotNumber: &slot}
		ibs := view()
		gp := new(common.GasPool).AddGas(header.GasLimit)
		var used uint64
		coinbase := header.Coinbase
		ibs.Prepare(tx.Hash(), types.Hash{}, 0)
		_, _, err := ApplyTransaction(r.cfg, func(uint64) types.Hash { return types.Hash{} }, nil, &coinbase, gp, ibs, state.NewNoopWriter(), header, tx, &used, vm2.Config{})
		if err == nil {
			t.Errorf("%s: applied", name)
			return
		}
		enc, _ := transaction.EncodeEthereumTransaction(tx)
		out.Refusals = append(out.Refusals, v11Refusal{Case: name, Description: desc, Raw: enc, Gas: txGas, Error: err.Error()})
	}
	refuse("gas-block-limit-plus-1", "gas 480,000,001 in an empty block: more than the block gas pool, refused (the EIP-8037 cap 2^32-1 is not reached).", r.parent.GasLimit+1)
	refuse("gas-tx-max-total-plus-1", "gas 2^32 (TX_MAX_TOTAL_GAS_LIMIT + 1): also over the block limit; gov5 reports the EIP-8037 cap.", params.MaxTxTotalGasEIP8037+1)

	if t.Failed() {
		return
	}
	writeProfile1Vector(t, "V11", "osaka_amsterdam.json", out)
	mirrorProfile1File(t, "V11", "README.md")
}
