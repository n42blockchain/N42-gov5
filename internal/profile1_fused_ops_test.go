package internal

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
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
)

// Fused-ops vectors (fused-ops-v1): one Profile-1 block on the standard
// genesis that exercises the interpreter's static-jump fusion (vm/fuse.go).
// The block runs four ways and every observable output must be identical:
//
//	plain      GlobalCodeAnalysisCache nil: canFuse is false, plain view
//	traced     cache set, a no-op tracer attached: Debug disables fusion
//	fused      fresh cache: every contract runs through its fused view
//	fused-warm the cache the fused run filled: every view is a cache hit
//
// The expected values in the vector file come from the plain run.
// N42_FUSED_OPS_VECTORS_UPDATE=1 rewrites the file; N42_FUSED_OPS_VECTORS_MIRROR=<dir>
// also writes it (with README.md and SHA256SUMS) there.

const (
	fusedOpsDir       = "testdata/profile1/vectors/FUSED_OPS"
	fusedOpsFile      = "fused_ops_vectors.json"
	fusedOpsUpdateEnv = "N42_FUSED_OPS_VECTORS_UPDATE"
	fusedOpsMirrorEnv = "N42_FUSED_OPS_VECTORS_MIRROR"
	fusedOpsSHA       = "6e3e685b41792713ad8f1cd776113518724cabd9cab9db3c0c65fb34ba4e40da"
	fusedOpsTxGas     = 16_000_000
	fusedOpsAuthSeed  = "n42-fused-ops-authority"
)

// ---- a tiny assembler with labels ----

type foFix struct {
	at, n int
	label string
}

type foAsm struct {
	b      []byte
	labels map[string]int
	fix    []foFix
}

func newFoAsm() *foAsm { return &foAsm{labels: map[string]int{}} }

func (a *foAsm) op(bs ...byte) *foAsm { a.b = append(a.b, bs...); return a }

func (a *foAsm) rep(b byte, n int) *foAsm {
	for i := 0; i < n; i++ {
		a.b = append(a.b, b)
	}
	return a
}

// jd places a JUMPDEST and names its position.
func (a *foAsm) jd(name string) *foAsm { a.labels[name] = len(a.b); return a.op(0x5b) }

// at names the current position without emitting anything.
func (a *foAsm) at(name string) *foAsm { a.labels[name] = len(a.b); return a }

func (a *foAsm) p1(name string) *foAsm {
	a.fix = append(a.fix, foFix{len(a.b) + 1, 1, name})
	return a.op(0x60, 0)
}

func (a *foAsm) p2(name string) *foAsm {
	a.fix = append(a.fix, foFix{len(a.b) + 1, 2, name})
	return a.op(0x61, 0, 0)
}

// ret returns the one-byte value v as a 32-byte word.
func (a *foAsm) ret(v byte) *foAsm { return a.op(0x60, v, 0x5f, 0x52, 0x60, 0x20, 0x5f, 0xf3) }

// retTop returns the top of the stack as a 32-byte word.
func (a *foAsm) retTop() *foAsm { return a.op(0x5f, 0x52, 0x60, 0x20, 0x5f, 0xf3) }

func (a *foAsm) code() []byte {
	out := append([]byte(nil), a.b...)
	for _, f := range a.fix {
		pos, ok := a.labels[f.label]
		if !ok {
			panic("fused-ops asm: no label " + f.label)
		}
		if f.n == 1 {
			if pos > 0xff {
				panic("fused-ops asm: PUSH1 label out of range " + f.label)
			}
			out[f.at] = byte(pos)
		} else {
			out[f.at], out[f.at+1] = byte(pos>>8), byte(pos)
		}
	}
	return out
}

func (a *foAsm) pos(name string) int {
	pos, ok := a.labels[name]
	if !ok {
		panic("fused-ops asm: no label " + name)
	}
	return pos
}

// ---- contracts ----

type foContract struct {
	Name  string        `json:"name"`
	Addr  types.Address `json:"address"`
	Code  hexutil.Bytes `json:"code"`
	Desc  string        `json:"description"`
	Fused bool          `json:"fusable"`      // the code holds at least one fusable PUSH+JUMP(I)
	Raw   bool          `json:"rawSynthetic"` // a real 0x0c-0x0f byte at a code position
}

func foAddr(i int) types.Address {
	return types.BytesToAddress([]byte{0xf0, 0x5e, byte(i >> 8), byte(i)})
}

func word(v *uint256.Int) []byte { b := v.Bytes32(); return b[:] }

func wordU(v uint64) []byte { return word(uint256.NewInt(v)) }

// foDriverCode: input word0 target, word1 gStart, word2 gEnd (inclusive),
// word3 tag, word4 step, calldata[160:] is the inner call's input. For g from
// gStart to gEnd it CALLs target with gas g and stores, at slot tag<<32|g,
// success<<248 | gasConsumed<<192 | low 192 bits of keccak256(returndata),
// gasConsumed being GAS before the CALL's argument pushes minus GAS after it.
func foDriverCode() []byte {
	a := newFoAsm()
	a.op(0x60, 0x20, 0x35) // g = gStart
	a.jd("loop")
	a.op(0x80, 0x60, 0x40, 0x35, 0x10) // DUP1 gEnd LT -> gEnd < g
	a.p2("end").op(0x57)
	a.op(0x60, 0xa0, 0x36, 0x03, 0x60, 0xa0, 0x5f, 0x37) // CALLDATACOPY(0, 160, size-160)
	a.op(0x5a)                                           // gb
	a.op(0x5f, 0x5f, 0x60, 0xa0, 0x36, 0x03, 0x5f, 0x5f) // retLen retOff argsLen argsOff value
	a.op(0x5f, 0x35)                                     // addr
	a.op(0x87)                                           // DUP8 = g
	a.op(0xf1)                                           // CALL -> [g gb success]
	a.op(0x5a, 0x82, 0x03)                               // GAS DUP3 SUB -> used = gb - ga
	a.op(0x3d, 0x5f, 0x61, 0x10, 0x00, 0x3e)             // RETURNDATACOPY(0x1000, 0, rds)
	a.op(0x3d, 0x61, 0x10, 0x00, 0x20)                   // KECCAK256(0x1000, rds)
	a.op(0x77).rep(0xff, 24).op(0x16)                    // AND 2^192-1
	a.op(0x90, 0x60, 0xc0, 0x1b, 0x17)                   // SWAP1 used<<192 OR
	a.op(0x90, 0x60, 0xf8, 0x1b, 0x17)                   // SWAP1 success<<248 OR
	a.op(0x90, 0x50)                                     // SWAP1 POP -> [g v]
	a.op(0x81, 0x60, 0x60, 0x35, 0x60, 0x20, 0x1b, 0x17) // key = tag<<32 | g
	a.op(0x55)                                           // SSTORE(key, v)
	a.op(0x60, 0x80, 0x35, 0x01)                         // g += step
	a.p2("loop").op(0x56)
	a.jd("end").op(0x00)
	return a.code()
}

type foSet struct {
	list   []*foContract
	byName map[string]*foContract
	asm    map[string]*foAsm
}

func (s *foSet) add(name, desc string, a *foAsm) *foContract {
	c := &foContract{Name: name, Addr: foAddr(len(s.list) + 1), Code: a.code(), Desc: desc}
	s.list = append(s.list, c)
	s.byName[name] = c
	s.asm[name] = a
	return c
}

func foContracts() *foSet {
	s := &foSet{byName: map[string]*foContract{}, asm: map[string]*foAsm{}}
	s.add("driver", "sweep driver: CALL target with gas g for g in [gStart, gEnd] by step, store success<<248|gasConsumed<<192|keccak(returndata)&(2^192-1) at slot tag<<32|g (see README)", newFoAsm().op(foDriverCode()...))
	s.add("p1-jump", "PUSH1 d JUMP INVALID d:JUMPDEST return 0x11", newFoAsm().p1("d").op(0x56, 0xfe).jd("d").ret(0x11))
	s.add("p2-jump", "PUSH2 d JUMP INVALID d:JUMPDEST return 0x12", newFoAsm().p2("d").op(0x56, 0xfe).jd("d").ret(0x12))
	s.add("p2-jump-far", "PUSH2 d JUMP with d > 255", newFoAsm().p2("d").op(0x56, 0xfe).rep(0, 300).jd("d").ret(0x13))
	s.add("p1-jumpi", "cond=calldata[0:32]; PUSH1 d JUMPI; not taken returns 0x21, taken 0x22", newFoAsm().op(0x5f, 0x35).p1("d").op(0x57).ret(0x21).jd("d").ret(0x22))
	s.add("p2-jumpi", "cond=calldata[0:32]; PUSH2 d JUMPI; not taken returns 0x23, taken 0x24", newFoAsm().op(0x5f, 0x35).p2("d").op(0x57).ret(0x23).jd("d").ret(0x24))
	s.add("p2-jumpi-far", "PUSH2 d JUMPI with d > 255; not taken 0x25, taken 0x26", newFoAsm().op(0x5f, 0x35).p2("d").op(0x57).ret(0x25).rep(0, 300).jd("d").ret(0x26))
	s.add("p1-jumpi-next", "cond=calldata; PUSH1 d JUMPI with d the JUMPDEST right after the JUMPI (taken and not-taken both reach it); returns 0x27", newFoAsm().op(0x5f, 0x35).p1("d").op(0x57).jd("d").ret(0x27))
	s.add("p2-jumpi-next", "the same with PUSH2; returns 0x28", newFoAsm().op(0x5f, 0x35).p2("d").op(0x57).jd("d").ret(0x28))
	s.add("loops", "two 2-iteration loops: a PUSH1 JUMPI exit test with a backward PUSH1 JUMP, and a backward PUSH2 JUMPI; returns 0x41",
		newFoAsm().op(0x60, 0x02).jd("t1").op(0x80, 0x15).p1("e1").op(0x57).op(0x60, 0x01, 0x90, 0x03).p1("t1").op(0x56).
			jd("e1").op(0x50, 0x60, 0x02).jd("t2").op(0x60, 0x01, 0x90, 0x03, 0x80).p2("t2").op(0x57).op(0x50).ret(0x41))
	for _, b := range []byte{0x0c, 0x0d, 0x0e, 0x0f, 0x21} {
		s.add(fmt.Sprintf("raw-%02x", b), fmt.Sprintf("PUSH1 1, then the raw byte 0x%02x as an opcode (undefined: exceptional halt, all gas consumed)", b), newFoAsm().op(0x60, 0x01, b).ret(0x51))
	}
	s.add("raw-after-jumpi", "cond=calldata; PUSH1 d JUMPI; raw 0x0e on the not-taken path; d returns 0x52", newFoAsm().op(0x5f, 0x35).p1("d").op(0x57, 0x0e).jd("d").ret(0x52))
	s.add("raw-unreached", "PUSH1 d JUMP over raw 0x0c 0x0d 0x0e 0x0f code bytes; returns 0x53", newFoAsm().p1("d").op(0x56, 0x0c, 0x0d, 0x0e, 0x0f).jd("d").ret(0x53))
	push32 := []byte{0x0c, 0x0d, 0x0e, 0x0f, 0x60, 0x05, 0x56, 0x61, 0x00, 0x05, 0x57, 0x5b, 0x0c, 0x5b, 0x0d, 0x5b, 0x0e, 0x5b, 0x0f, 0x5b, 0x60, 0x00, 0x56, 0x0c, 0x0d, 0x0e, 0x0f, 0x60, 0x0c, 0x57, 0x0e, 0x0f}
	s.add("pushdata", "0x0c-0x0f and PUSH/JUMP/JUMPDEST-shaped bytes inside PUSH1/2/3/4/32 data (never fused, never remapped); returns their sum",
		newFoAsm().op(0x63, 0x0c, 0x0d, 0x0e, 0x0f).op(0x60, 0x0c, 0x01).op(0x61, 0x0e, 0x0f, 0x01).op(0x62, 0x60, 0x05, 0x56, 0x01).op(0x7f).op(push32...).op(0x01).retTop())
	s.add("pushdata-dest-0c", "PUSH1 0x0c JUMP: the immediate byte is 0x0c and the destination is the JUMPDEST at 12; returns 0x54",
		newFoAsm().op(0x60, 0x0c, 0x56).rep(0, 9).jd("d").ret(0x54))
	s.add("pushdata-dest-0e0f", "PUSH2 0x0e0f JUMP: immediate bytes 0x0e 0x0f, destination the JUMPDEST at 0x0e0f; returns 0x55",
		newFoAsm().op(0x61, 0x0e, 0x0f, 0x56).rep(0, 0x0e0f-4).jd("d").ret(0x55))
	dyn := newFoAsm().op(0x5f, 0x35, 0x56, 0x00).
		at("s1op").p1("d1").at("s1jump").op(0x56, 0xfe).jd("d1").ret(0x61).
		at("s2pre").op(0x60, 0x01).at("s2op").p2("d2").at("s2jump").op(0x57, 0xfe).jd("d2").ret(0x62)
	s.add("dyn", "JUMP to calldata[0:32]; then two fused sequences (PUSH1 d1 JUMP, PUSH1 1 PUSH2 d2 JUMPI); the dynamic dests target the PUSH byte, the immediates and the JUMP/JUMPI byte of each (invalid jump) and d1/d2 (valid)", dyn)
	s.add("data-dest-p1", "PUSH1 4 JUMP where code[4] = 0x5b is PUSH1 data (not fused: invalid jump)", newFoAsm().op(0x60, 0x04, 0x56, 0x60, 0x5b).jd("real").ret(0x71))
	s.add("data-dest-p2", "PUSH2 5 JUMP where code[5] = 0x5b is PUSH2 data (invalid jump)", newFoAsm().op(0x61, 0x00, 0x05, 0x56, 0x61, 0x5b, 0x5b).jd("real").ret(0x72))
	s.add("data-dest-p1-jumpi", "PUSH1 1 PUSH1 6 JUMPI where code[6] = 0x5b is PUSH2 data (invalid jump)", newFoAsm().op(0x60, 0x01, 0x60, 0x06, 0x57, 0x61, 0x5b, 0x5b).jd("real").ret(0x73))
	s.add("stack-1023-p1j", "PUSH1 s JUMP over d:JUMPDEST POP POP return 0x74; s: 1023 x PUSH0 then a backward PUSH1 d JUMP (the PUSH reaches 1024 items: fine)", newFoAsm().p1("s").op(0x56).jd("d").op(0x50, 0x50).ret(0x74).jd("s").rep(0x5f, 1023).p1("d").op(0x56))
	s.add("stack-1024-p1j", "the same with 1024 x PUSH0 (the fused PUSH1 overflows)", newFoAsm().p1("s").op(0x56).jd("d").op(0x50, 0x50).ret(0x75).jd("s").rep(0x5f, 1024).p1("d").op(0x56))
	s.add("stack-1023-p2ji", "1022 x PUSH0, PUSH1 1, PUSH2 d JUMPI (1024 after the PUSH: fine); returns 0x76", newFoAsm().rep(0x5f, 1022).op(0x60, 0x01).p2("d").op(0x57).jd("d").ret(0x76))
	s.add("stack-1024-p2ji", "1023 x PUSH0, PUSH1 1, PUSH2 d JUMPI (the PUSH overflows)", newFoAsm().rep(0x5f, 1023).op(0x60, 0x01).p2("d").op(0x57).jd("d").ret(0x77))
	s.add("underflow-p1ji", "PUSH1 d JUMPI on an empty stack (unfused: PUSH ok, JUMPI underflows; fused: underflow before gas)", newFoAsm().p1("d").op(0x57).jd("d").ret(0x81))
	s.add("underflow-p2ji", "PUSH2 d JUMPI on an empty stack", newFoAsm().p2("d").op(0x57).jd("d").ret(0x82))
	s.add("dupn-0c", "EIP-8024 DUPN with immediate 0x0c (n=157; the immediate is a code position that the views remap) then PUSH1 d JUMP; returns 0xaa",
		newFoAsm().op(0x60, 0xaa).rep(0x5f, 156).op(0xe6, 0x0c).p1("d").op(0x56, 0xfe).jd("d").retTop())
	s.add("swapn-0f", "EIP-8024 SWAPN with immediate 0x0f (n=160) then PUSH2 d JUMP; returns 0xbb",
		newFoAsm().op(0x60, 0xbb).rep(0x5f, 159).op(0x60, 0xcc).op(0xe7, 0x0f).p2("d").op(0x56, 0xfe).jd("d").retTop())
	topic := bytes.Repeat([]byte{0xf5}, 32)
	s.add("log-after-jump", "PUSH1 d JUMP, LOG1(word 0xab, topic 0xf5..f5), return 0xab",
		newFoAsm().p1("d").op(0x56, 0xfe).jd("d").op(0x60, 0xab, 0x5f, 0x52, 0x7f).op(topic...).op(0x60, 0x20, 0x5f, 0xa1).ret(0xab))
	s.add("revert-after-jump", "PUSH2 d JUMP then REVERT with word 0xcc", newFoAsm().p2("d").op(0x56, 0xfe).jd("d").op(0x60, 0xcc, 0x5f, 0x52, 0x60, 0x20, 0x5f, 0xfd))
	s.add("factory-create2", "salt = SLOAD(0), SSTORE(0, salt+1), CREATE2(0, calldata, salt); returns the address (keccak(initcode) is the frame's CodeHash: fusion is on for this initcode)",
		newFoAsm().op(0x5f, 0x54, 0x80, 0x60, 0x01, 0x01, 0x5f, 0x55, 0x36, 0x5f, 0x5f, 0x37, 0x36, 0x5f, 0x5f, 0xf5).retTop())
	s.add("factory-create", "CREATE(0, calldata); returns the address (initcode CodeHash is zero: never fused)",
		newFoAsm().op(0x36, 0x5f, 0x5f, 0x37, 0x36, 0x5f, 0x5f, 0xf0).retTop())
	for _, c := range s.list {
		c.Fused, c.Raw = hasFusable(c.Code), hasRawSynthetic(c.Code)
	}
	return s
}

// hasRawSynthetic reports a real 0x0c-0x0f byte at a code position (the
// views remap it to 0x21). EIP-8024 immediates are code positions.
func hasRawSynthetic(code []byte) bool {
	for pc := 0; pc < len(code); pc++ {
		op := code[pc]
		if op >= 0x60 && op <= 0x7f {
			pc += int(op - 0x5f)
			continue
		}
		if op >= 0x0c && op <= 0x0f {
			return true
		}
	}
	return false
}

// hasFusable is fuseCode's rule restated: a PUSH1/PUSH2 at a code position,
// followed by JUMP/JUMPI, whose constant names a JUMPDEST at a code position.
func hasFusable(code []byte) bool {
	isCode := make([]bool, len(code))
	for pc := 0; pc < len(code); {
		isCode[pc] = true
		op := code[pc]
		if op >= 0x60 && op <= 0x7f {
			pc += int(op-0x5f) + 1
			continue
		}
		pc++
	}
	for pc := 0; pc < len(code); pc++ {
		if !isCode[pc] {
			continue
		}
		op := code[pc]
		n := 0
		switch op {
		case 0x60:
			n = 1
		case 0x61:
			n = 2
		default:
			continue
		}
		if pc+1+n >= len(code) || (code[pc+1+n] != 0x56 && code[pc+1+n] != 0x57) {
			continue
		}
		dest := int(code[pc+1])
		if n == 2 {
			dest = dest<<8 | int(code[pc+2])
		}
		if dest < len(code) && code[dest] == 0x5b && isCode[dest] {
			return true
		}
	}
	return false
}

// initcode deploying runtime, run after a prefix (the prefix must leave the
// stack empty and fall through).
func foInitcode(prefix *foAsm, runtime []byte) []byte {
	a := prefix
	a.op(0x60, byte(len(runtime))).p2("rt").op(0x5f, 0x39) // CODECOPY(0, rt, len)
	a.op(0x60, byte(len(runtime)), 0x5f, 0xf3)             // RETURN(0, len)
	a.at("rt").op(runtime...)
	return a.code()
}

// ---- the block ----

type foLog struct {
	Address types.Address `json:"address"`
	Topics  []types.Hash  `json:"topics"`
	Data    hexutil.Bytes `json:"data"`
}

type foExpected struct {
	Status            uint64         `json:"status"`
	GasUsed           uint64         `json:"gasUsed"`
	CumulativeGasUsed uint64         `json:"cumulativeGasUsed"`
	ReturnData        hexutil.Bytes  `json:"returnData"`
	ContractAddress   *types.Address `json:"contractAddress,omitempty"`
	Logs              []foLog        `json:"logs"`
}

type foTx struct {
	Index    int            `json:"index"`
	Name     string         `json:"name"`
	Kind     string         `json:"kind"`
	Target   *types.Address `json:"target,omitempty"`
	Input    hexutil.Bytes  `json:"input,omitempty"`
	Sweep    *foSweepSpec   `json:"sweep,omitempty"`
	Raw      hexutil.Bytes  `json:"raw"`
	Hash     types.Hash     `json:"hash"`
	Expected foExpected     `json:"expected"`
}

type foSweepSpec struct {
	Target types.Address `json:"target"`
	Case   string        `json:"case"`
	GStart uint64        `json:"gStart"`
	GEnd   uint64        `json:"gEnd"`
	Step   uint64        `json:"step"`
	Tag    uint64        `json:"tag"`
	Input  hexutil.Bytes `json:"innerInput"`
}

type foSweepPoint struct {
	Tag         uint64 `json:"tag"`
	G           uint64 `json:"g"`
	Success     bool   `json:"success"`
	GasConsumed uint64 `json:"gasConsumed"`
	RetHashLow  string `json:"returnDataKeccakLow192"`
}

type foWrite struct {
	Key   hexutil.Bytes `json:"key"`
	Value hexutil.Bytes `json:"value"`
}

type foHeader struct {
	BaseFee    uint64        `json:"baseFeePerGas"`
	Coinbase   types.Address `json:"coinbase"`
	GasLimit   uint64        `json:"gasLimit"`
	Number     uint64        `json:"number"`
	BeaconRoot types.Hash    `json:"parentBeaconBlockRoot"`
	ParentHash types.Hash    `json:"parentHash"`
	PrevRandao types.Hash    `json:"prevRandao"`
	Slot       uint64        `json:"slotNumber"`
	Timestamp  uint64        `json:"timestamp"`
}

type foVectors struct {
	Schema      string                                `json:"schema"`
	Description string                                `json:"description"`
	Genesis     map[string]any                        `json:"genesis"`
	Sender      map[string]string                     `json:"sender"`
	Authority   map[string]string                     `json:"authority"`
	Alloc       map[types.Address]conf.GenesisAccount `json:"allocAdditions"`
	Contracts   []*foContract                         `json:"contracts"`
	Header      foHeader                              `json:"header"`
	Txs         []foTx                                `json:"transactions"`
	Sweeps      []foSweepPoint                        `json:"sweepPoints"`
	GasUsed     uint64                                `json:"gasUsed"`
	Receipts    types.Hash                            `json:"receiptsRoot"`
	QMDBRoot    types.Hash                            `json:"qmdbStateRoot"`
	QMDBWrites  []foWrite                             `json:"qmdbWrites"`
	Modes       []string                              `json:"modesCompared"`
	Notes       []string                              `json:"notes"`
}

// foOutcome is everything a run produces that the comparison covers.
type foOutcome struct {
	Txs      []foExpected
	GasUsed  uint64
	Receipts types.Hash
	Root     types.Hash
	Writes   []foWrite
	Sweeps   []foSweepPoint
}

type foNoopTracer struct{}

func (foNoopTracer) CaptureTxStart(uint64) {}
func (foNoopTracer) CaptureTxEnd(uint64)   {}
func (foNoopTracer) CaptureStart(vm2.VMInterface, types.Address, types.Address, bool, []byte, uint64, *uint256.Int) {
}
func (foNoopTracer) CaptureEnd([]byte, uint64, error) {}
func (foNoopTracer) CaptureEnter(vm2.OpCode, types.Address, types.Address, []byte, uint64, *uint256.Int) {
}
func (foNoopTracer) CaptureExit([]byte, uint64, error) {}
func (foNoopTracer) CaptureState(uint64, vm2.OpCode, uint64, uint64, *vm2.ScopeContext, []byte, int, error) {
}
func (foNoopTracer) CaptureFault(uint64, vm2.OpCode, uint64, uint64, *vm2.ScopeContext, int, error) {}

type foPlan struct {
	set     *foSet
	alloc   map[types.Address]conf.GenesisAccount
	txs     []*transaction.Transaction
	meta    []foTx
	header  foHeader
	authKey string
	auth    types.Address
	auth2   types.Address
}

func foGenesis(t *testing.T, alloc map[types.Address]conf.GenesisAccount) *conf.Genesis {
	t.Helper()
	g, err := loadProfile1Genesis(t, filepath.Join(profile1Dir, profile1StandardFile))
	if err != nil {
		t.Fatal(err)
	}
	for addr, a := range alloc {
		g.Alloc[addr] = a
	}
	return g
}

func foBuildPlan(t *testing.T) *foPlan {
	t.Helper()
	set := foContracts()
	p := &foPlan{set: set, alloc: map[types.Address]conf.GenesisAccount{}}
	for _, c := range set.list {
		p.alloc[c.Addr] = conf.GenesisAccount{Balance: "0x0", Code: c.Code, Nonce: 1}
	}
	authKey, err := crypto.ToECDSA(crypto.Keccak256([]byte(fusedOpsAuthSeed)))
	if err != nil {
		t.Fatal(err)
	}
	p.auth = crypto.PubkeyToAddress(authKey.PublicKey)
	p.authKey = fmt.Sprintf("keccak256(%q)", fusedOpsAuthSeed)
	// A second authority delegated already in the genesis (designator code).
	p.auth2 = types.BytesToAddress([]byte{0xa2, 0x77, 0x02})
	p.alloc[p.auth2] = conf.GenesisAccount{Balance: "0x0", Code: append([]byte{0xef, 0x01, 0x00}, set.byName["p1-jumpi"].Addr[:]...), Nonce: 0}

	_, sender := v3Key(t)
	p.alloc[sender] = conf.GenesisAccount{Balance: v3SenderBalanceWei}

	r, _ := newV3RunnerFrom(t, foGenesis(t, p.alloc))
	add := func(tx *transaction.Transaction, m foTx) {
		raw, err := transaction.EncodeEthereumTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		m.Index, m.Raw, m.Hash = len(p.txs), raw, tx.Hash()
		p.txs = append(p.txs, tx)
		p.meta = append(p.meta, m)
	}
	call := func(name, cname string, input []byte, gas uint64) {
		to := set.byName[cname].Addr
		add(r.sign(&to, uint256.NewInt(0), gas, input), foTx{Name: name, Kind: "CALL", Target: &to, Input: input})
	}
	callAddr := func(name string, to types.Address, input []byte, gas uint64) {
		add(r.sign(&to, uint256.NewInt(0), gas, input), foTx{Name: name, Kind: "CALL", Target: &to, Input: input})
	}
	create := func(name string, initcode []byte, gas uint64) types.Address {
		addr := crypto.CreateAddress(r.sender, r.nonce)
		add(r.sign(nil, uint256.NewInt(0), gas, initcode), foTx{Name: name, Kind: "CREATE", Input: initcode})
		return addr
	}
	tag := uint64(0)
	sweep := func(name string, target types.Address, input []byte, gStart, gEnd, step uint64) {
		if step == 0 {
			step = 1
		}
		// At most 100 points per transaction (each point is a new slot, and a
		// failing point consumes its whole g).
		per := uint64(10_000_000) / (gEnd + 120_000)
		if per > 100 {
			per = 100
		}
		for lo := gStart; lo <= gEnd; lo += per * step {
			hi := lo + (per-1)*step
			if hi > gEnd {
				hi = gEnd
			}
			tag++
			data := append(append(append(append(append(wordU(0), wordU(lo)...), wordU(hi)...), wordU(tag)...), wordU(step)...), input...)
			copy(data[0:32], word(new(uint256.Int).SetBytes(target[:])))
			drv := set.byName["driver"].Addr
			spec := &foSweepSpec{Target: target, Case: name, GStart: lo, GEnd: hi, Step: step, Tag: tag, Input: input}
			add(r.sign(&drv, uint256.NewInt(0), fusedOpsTxGas, data), foTx{Name: fmt.Sprintf("sweep %s [%d..%d/%d]", name, lo, hi, step), Kind: "SWEEP", Target: &drv, Input: data, Sweep: spec})
		}
	}
	one := wordU(1)
	zero := wordU(0)
	high := word(new(uint256.Int).Lsh(uint256.NewInt(1), 255))

	// 1. Each contract called directly with ample gas.
	for _, c := range set.list {
		switch c.Name {
		case "driver", "factory-create2", "factory-create", "dyn":
			continue
		case "p1-jumpi", "p2-jumpi", "p2-jumpi-far", "p1-jumpi-next", "p2-jumpi-next", "raw-after-jumpi":
			call(c.Name+" cond=0", c.Name, zero, 100_000)
			call(c.Name+" cond=1", c.Name, one, 100_000)
			call(c.Name+" cond=2^255", c.Name, high, 100_000)
		default:
			call(c.Name, c.Name, nil, 100_000)
		}
	}
	// 2. Dynamic jumps into each part of the fused sequences.
	da := set.asm["dyn"]
	dynDests := []struct {
		name string
		pos  int
	}{
		{"onto PUSH1 op", da.pos("s1op")}, {"onto PUSH1 immediate", da.pos("s1op") + 1}, {"onto JUMP byte", da.pos("s1jump")}, {"valid d1", da.pos("d1")},
		{"onto PUSH1 1 before", da.pos("s2pre")}, {"onto PUSH2 op", da.pos("s2op")}, {"onto PUSH2 immediate hi", da.pos("s2op") + 1},
		{"onto PUSH2 immediate lo", da.pos("s2op") + 2}, {"onto JUMPI byte", da.pos("s2jump")}, {"valid d2", da.pos("d2")},
	}
	for _, d := range dynDests {
		call("dyn "+d.name, "dyn", wordU(uint64(d.pos)), 100_000)
	}
	// 3. EIP-7702: a SetCode transaction delegates the authority to p2-jumpi
	// and calls it in the same transaction; later calls hit the delegated code.
	chainID, _ := uint256.FromBig(r.cfg.ChainID)
	authKey2, _ := crypto.ToECDSA(crypto.Keccak256([]byte(fusedOpsAuthSeed)))
	auth := signAuthorization(t, authKey2, &transaction.Authorization{ChainID: *chainID, Address: set.byName["p2-jumpi"].Addr, Nonce: 0})
	authTo := p.auth
	sc, err := transaction.SignTx(transaction.NewTx(&transaction.SetCodeTx{
		ChainID: chainID, Nonce: r.nonce, GasTipCap: uint256.NewInt(v3TipCap), GasFeeCap: uint256.NewInt(v3FeeCap),
		Gas: 1_000_000, To: &authTo, Value: uint256.NewInt(0), Data: one,
		AuthList: transaction.AuthorizationList{auth},
	}), r.signer, r.key)
	if err != nil {
		t.Fatal(err)
	}
	r.nonce++
	add(sc, foTx{Name: "7702 set-code to p2-jumpi, call authority cond=1", Kind: "SETCODE", Target: &authTo, Input: one})
	callAddr("7702 authority cond=0", p.auth, zero, 100_000)
	callAddr("7702 authority cond=1", p.auth, one, 100_000)
	callAddr("7702 genesis-delegated authority (to p1-jumpi) cond=1", p.auth2, one, 100_000)
	callAddr("7702 genesis-delegated authority (to p1-jumpi) cond=0", p.auth2, zero, 100_000)
	// 4. CREATE: top-level initcode with fusable sequences (never fused:
	// zero CodeHash), with raw 0x0c (fails), with 0x0c-0x0f in push data
	// deploying a runtime that holds a raw 0x0d; and the same initcodes
	// through CREATE2 (fused) and CREATE factories.
	icFused := foInitcode(newFoAsm().p1("a").op(0x56, 0xfe).jd("a").op(0x60, 0x02).jd("b").op(0x60, 0x01, 0x90, 0x03, 0x80).p2("b").op(0x57, 0x50), set.byName["p1-jumpi"].Code)
	icRaw := foInitcode(newFoAsm().p1("a").op(0x56, 0xfe).jd("a").op(0x60, 0x01, 0x0c, 0x50), set.byName["p1-jump"].Code)
	icPush := foInitcode(newFoAsm().op(0x63, 0x0c, 0x0d, 0x0e, 0x0f, 0x50).p2("a").op(0x56).jd("a"), set.byName["raw-0d"].Code)
	icEmpty := newFoAsm().p1("a").op(0x56, 0xfe).jd("a").op(0x60, 0x02).jd("b").op(0x60, 0x01, 0x90, 0x03, 0x80).p2("b").op(0x57, 0x50).op(0x5f, 0x5f, 0xf3).code()
	icRevert := newFoAsm().p1("a").op(0x56, 0xfe).jd("a").op(0x60, 0x02).jd("b").op(0x60, 0x01, 0x90, 0x03, 0x80).p2("b").op(0x57, 0x50).op(0x60, 0x20, 0x5f, 0xfd).code()
	created := create("create initcode fused-shape -> p1-jumpi runtime", icFused, 1_000_000)
	create("create initcode raw 0x0c (fails)", icRaw, 1_000_000)
	createdRaw := create("create initcode 0x0c-0x0f push data -> raw-0d runtime", icPush, 1_000_000)
	callAddr("created p1-jumpi cond=1", created, one, 100_000)
	callAddr("created p1-jumpi cond=0", created, zero, 100_000)
	callAddr("created raw-0d runtime", createdRaw, nil, 100_000)
	for _, ic := range []struct {
		name string
		code []byte
	}{{"fused-shape", icFused}, {"raw 0x0c", icRaw}, {"push data", icPush}, {"fused-shape empty runtime", icEmpty}, {"fused-shape revert", icRevert}} {
		call("factory-create2 "+ic.name, "factory-create2", ic.code, 2_000_000)
		call("factory-create "+ic.name, "factory-create", ic.code, 2_000_000)
	}

	// 5. Gas sweeps: each case at every gas value from 0 to past its full
	// cost (the windows were set from a calibration run of this block).
	A := func(n string) types.Address { return set.byName[n].Addr }
	sweep("p1-jump", A("p1-jump"), nil, 0, 40, 1)
	sweep("p2-jump", A("p2-jump"), nil, 0, 40, 1)
	sweep("p2-jump-far", A("p2-jump-far"), nil, 0, 40, 1)
	for _, n := range []string{"p1-jumpi", "p2-jumpi", "p2-jumpi-far", "p1-jumpi-next", "p2-jumpi-next", "raw-after-jumpi"} {
		sweep(n+" cond=0", A(n), zero, 0, 45, 1)
		sweep(n+" cond=1", A(n), one, 0, 45, 1)
	}
	sweep("loops", A("loops"), nil, 0, 200, 1)
	for _, b := range []string{"raw-0c", "raw-0d", "raw-0e", "raw-0f", "raw-21"} {
		sweep(b, A(b), nil, 0, 12, 1)
	}
	sweep("raw-unreached", A("raw-unreached"), nil, 0, 40, 1)
	sweep("pushdata", A("pushdata"), nil, 0, 60, 1)
	sweep("pushdata-dest-0c", A("pushdata-dest-0c"), nil, 0, 40, 1)
	sweep("pushdata-dest-0e0f", A("pushdata-dest-0e0f"), nil, 0, 40, 1)
	for _, d := range dynDests {
		sweep("dyn "+d.name, A("dyn"), wordU(uint64(d.pos)), 0, 45, 1)
	}
	for _, n := range []string{"data-dest-p1", "data-dest-p2", "data-dest-p1-jumpi", "underflow-p1ji", "underflow-p2ji"} {
		sweep(n, A(n), nil, 0, 25, 1)
	}
	for _, n := range []string{"stack-1023-p1j", "stack-1024-p1j", "stack-1023-p2ji", "stack-1024-p2ji"} {
		sweep(n+" low", A(n), nil, 0, 5, 1)
		sweep(n+" edge", A(n), nil, 2040, 2100, 1)
	}
	sweep("dupn-0c low", A("dupn-0c"), nil, 0, 5, 1)
	sweep("dupn-0c edge", A("dupn-0c"), nil, 300, 360, 1)
	sweep("swapn-0f low", A("swapn-0f"), nil, 0, 5, 1)
	sweep("swapn-0f edge", A("swapn-0f"), nil, 320, 380, 1)
	sweep("log-after-jump", A("log-after-jump"), nil, 0, 1300, 13)
	sweep("revert-after-jump", A("revert-after-jump"), nil, 0, 40, 1)
	sweep("7702 authority cond=1", p.auth, one, 0, 45, 1)
	sweep("7702 authority cond=0", p.auth, zero, 0, 45, 1)
	sweep("7702 genesis-delegated cond=1", p.auth2, one, 0, 45, 1)
	sweep("created p1-jumpi cond=1", created, one, 0, 45, 1)
	sweep("factory-create2 fused-shape coarse", A("factory-create2"), icFused, 0, 400_000, 20000)
	sweep("factory-create fused-shape coarse", A("factory-create"), icFused, 0, 400_000, 20000)
	sweep("factory-create2 raw coarse", A("factory-create2"), icRaw, 0, 400_000, 20000)
	sweep("factory-create2 empty-runtime coarse", A("factory-create2"), icEmpty, 100_000, 300_000, 4000)
	sweep("factory-create empty-runtime coarse", A("factory-create"), icEmpty, 100_000, 300_000, 4000)
	// Initcode that ends in REVERT creates no account, so no state gas is
	// charged after it and the factory's gas consumed shows whether the
	// initcode reverted (leftover returned) or ran out of gas (all consumed).
	sweep("factory-create2 revert-initcode coarse", A("factory-create2"), icRevert, 30_000, 230_000, 4000)
	sweep("factory-create revert-initcode coarse", A("factory-create"), icRevert, 30_000, 230_000, 4000)

	p.header = foHeader{
		BaseFee:    v3BaseFee,
		Coinbase:   r.coinbase,
		GasLimit:   r.parent.GasLimit,
		Number:     1,
		ParentHash: r.parent.Hash(),
		PrevRandao: types.HexToHash("0x7ae189458dd60871ddfabfa8ce965cdf28c90373d431a9a49dd6289c1e620960"),
		Slot:       1,
		Timestamp:  r.parent.Time + 1,
	}
	return p
}

// foRun executes the plan's block on a fresh chain in the given mode.
func foRun(t *testing.T, p *foPlan, mode string, cache *vm2.CodeAnalysisCache) foOutcome {
	t.Helper()
	saved := vm2.GlobalCodeAnalysisCache
	defer func() { vm2.GlobalCodeAnalysisCache = saved }()
	vm2.GlobalCodeAnalysisCache = cache
	cfg := vm2.Config{}
	if mode == "traced" {
		cfg = vm2.Config{Debug: true, Tracer: foNoopTracer{}}
	}

	r, _ := newV3RunnerFrom(t, foGenesis(t, p.alloc))
	h := p.header
	slot, prev, beacon := h.Slot, h.PrevRandao, h.BeaconRoot
	header := &block.Header{
		ParentHash: r.parent.Hash(), Coinbase: h.Coinbase, Number: uint256.NewInt(h.Number), GasLimit: h.GasLimit,
		Time: h.Timestamp, BaseFee: uint256.NewInt(h.BaseFee), Difficulty: uint256.NewInt(0), MixDigest: prev,
		ParentBeaconRoot: &beacon, SlotNumber: &slot,
	}
	ibs := state.New(state.NewPlainStateReader(r.tx))
	ibs.SetRootComputer(r.rc)
	ibs.ApplyUnchangedAccountRule(r.cfg, header.Time)
	if err := ProcessExecutionBlockStart(header.ParentBeaconRoot, r.cfg, ibs, header, nil); err != nil {
		t.Fatal(err)
	}
	gp := new(common.GasPool).AddGas(header.GasLimit)
	var usedGas uint64
	hashFn := func(uint64) types.Hash { return types.Hash{} }
	coinbase := header.Coinbase
	var out foOutcome
	receipts := make([]*block.Receipt, 0, len(p.txs))
	for i, tx := range p.txs {
		ibs.Prepare(tx.Hash(), types.Hash{}, i)
		rc, ret, err := ApplyTransaction(r.cfg, hashFn, nil, &coinbase, gp, ibs, state.NewNoopWriter(), header, tx, &usedGas, cfg)
		if err != nil {
			t.Fatalf("%s: tx %d (%s): %v", mode, i, p.meta[i].Name, err)
		}
		receipts = append(receipts, rc)
		e := foExpected{Status: rc.Status, GasUsed: rc.GasUsed, CumulativeGasUsed: rc.CumulativeGasUsed, ReturnData: append(hexutil.Bytes{}, ret...), Logs: []foLog{}}
		if rc.ContractAddress != (types.Address{}) {
			a := rc.ContractAddress
			e.ContractAddress = &a
		}
		for _, l := range rc.Logs {
			e.Logs = append(e.Logs, foLog{Address: l.Address, Topics: append([]types.Hash{}, l.Topics...), Data: append(hexutil.Bytes{}, l.Data...)})
		}
		out.Txs = append(out.Txs, e)
	}
	if _, err := ProcessExecutionBlockEnd(receipts, r.cfg, ibs, header, nil); err != nil {
		t.Fatal(err)
	}
	ibs.AddBalance(coinbase, r.reward)
	ibs.AddBalance(r.faucet, r.reward)
	ibs.ApplyUnchangedAccountRule(r.cfg, header.Time)
	ibs.SetRootComputer(r.rc)
	out.Root = ibs.IntermediateRoot()
	accounts, storage := ibs.LastRootDirtySet()
	out.Receipts = ReceiptsRootFor(r.cfg, header.Number.Uint64(), receipts)
	out.GasUsed = HeaderGasUsed(r.cfg, header, gp, receipts[len(receipts)-1].CumulativeGasUsed)
	for _, op := range v3AccountOps(accounts) {
		w := foWrite{Key: append(hexutil.Bytes{}, op.KeyHash[:]...)}
		if op.Op == "write" {
			w.Value = append(hexutil.Bytes{}, op.QMDBValue...)
		}
		out.Writes = append(out.Writes, w)
	}
	drv := p.set.byName["driver"].Addr
	for _, op := range v3StorageOps(storage) {
		w := foWrite{Key: append(hexutil.Bytes{}, op.KeyHash[:]...)}
		if op.Op == "write" {
			w.Value = append(hexutil.Bytes{}, op.Value[:]...)
		}
		out.Writes = append(out.Writes, w)
		if op.Address == drv && op.Op == "write" {
			k := new(uint256.Int).SetBytes(op.Slot[:])
			v := op.Value
			out.Sweeps = append(out.Sweeps, foSweepPoint{
				Tag:         new(uint256.Int).Rsh(k, 32).Uint64(),
				G:           k.Uint64() & 0xffffffff,
				Success:     v[0] == 1,
				GasConsumed: new(big.Int).SetBytes(v[1:8]).Uint64(),
				RetHashLow:  hex.EncodeToString(v[8:]),
			})
		}
	}
	sort.Slice(out.Writes, func(i, j int) bool { return bytes.Compare(out.Writes[i].Key, out.Writes[j].Key) < 0 })
	sort.Slice(out.Sweeps, func(i, j int) bool {
		if out.Sweeps[i].Tag != out.Sweeps[j].Tag {
			return out.Sweeps[i].Tag < out.Sweeps[j].Tag
		}
		return out.Sweeps[i].G < out.Sweeps[j].G
	})
	return out
}

func foJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestProfile1FusedOpsVectors(t *testing.T) {
	p := foBuildPlan(t)

	plain := foRun(t, p, "plain", nil)
	traced := foRun(t, p, "traced", vm2.NewCodeAnalysisCache(8192))
	cache := vm2.NewCodeAnalysisCache(8192)
	fused := foRun(t, p, "fused", cache)
	if cache.Size() == 0 {
		t.Fatal("fused run left the code analysis cache empty: fusion was not exercised")
	}
	warm := foRun(t, p, "fused-warm", cache)

	ref := foJSON(t, plain)
	for _, m := range []struct {
		name string
		o    foOutcome
	}{{"traced", traced}, {"fused", fused}, {"fused-warm", warm}} {
		if got := foJSON(t, m.o); !bytes.Equal(got, ref) {
			for i := range plain.Txs {
				if a, b := foJSON(t, plain.Txs[i]), foJSON(t, m.o.Txs[i]); !bytes.Equal(a, b) {
					t.Errorf("%s: tx %d %s differs:\n plain %s\n %s %s", m.name, i, p.meta[i].Name, a, m.name, b)
				}
			}
			t.Errorf("%s run differs from the plain run (root %s vs %s, receipts %s vs %s, %d vs %d writes, %d vs %d sweep points)",
				m.name, m.o.Root, plain.Root, m.o.Receipts, plain.Receipts, len(m.o.Writes), len(plain.Writes), len(m.o.Sweeps), len(plain.Sweeps))
		}
	}

	// Sanity of the cases themselves.
	for i, m := range p.meta {
		e := plain.Txs[i]
		switch {
		case m.Kind == "SWEEP" && e.Status != 1:
			t.Errorf("%s: sweep transaction failed", m.Name)
		}
	}
	points := map[uint64][]foSweepPoint{}
	for _, sp := range plain.Sweeps {
		points[sp.Tag] = append(points[sp.Tag], sp)
	}
	for _, m := range p.meta {
		if m.Sweep == nil {
			continue
		}
		want := (m.Sweep.GEnd-m.Sweep.GStart)/m.Sweep.Step + 1
		if got := uint64(len(points[m.Sweep.Tag])); got != want {
			t.Errorf("%s: %d sweep points, want %d", m.Name, got, want)
		}
	}
	if t.Failed() {
		return
	}

	_, sender := v3Key(t)
	v := foVectors{
		Schema: "n42-p1-fused-ops-vectors-1",
		Description: "Static-jump fusion (gov5 internal/vm/fuse.go) must be invisible. One block on the Profile-1 standard genesis " +
			"with contracts whose code holds raw 0x0c-0x0f opcodes, 0x0c-0x0f inside PUSH data, every fusable shape " +
			"(PUSH1/PUSH2 x JUMP/JUMPI taken/not-taken), dynamic jumps into the middle of fused sequences, JUMPDEST bytes inside push data, " +
			"stack-limit and stack-underflow edges on the fused PUSH, EIP-8024 immediates 0x0c/0x0f, an EIP-7702 delegated authority " +
			"and CREATE/CREATE2 initcode holding fusable sequences and raw 0x0c. A driver contract CALLs each case with gas g " +
			"for every g in a window and stores the outcome per g. Expected values come from the plain (unfused) interpreter; gov5 checks " +
			"that the traced, fused (cold cache) and fused (warm cache) runs are byte-identical.",
		Genesis: map[string]any{
			"file":                 "gov5 internal/testdata/profile1/standard_genesis.json",
			"sha256":               fileSHA(t, filepath.Join(profile1Dir, profile1StandardFile)),
			"chainId":              1144,
			"n42Profile":           1,
			"amsterdamTime":        0,
			"note":                 "allocAdditions are added to the standard genesis alloc; the block's parentHash is the hash of that modified genesis",
			"genesisQmdbStateRoot": "",
		},
		Sender:     map[string]string{"address": sender.Hex(), "secretKey": fmt.Sprintf("keccak256(%q) (gov5's V3 test sender)", v3SenderSeed)},
		Authority:  map[string]string{"address": p.auth.Hex(), "secretKey": p.authKey, "genesisDelegated": p.auth2.Hex()},
		Alloc:      p.alloc,
		Contracts:  p.set.list,
		Header:     p.header,
		Sweeps:     plain.Sweeps,
		GasUsed:    plain.GasUsed,
		Receipts:   plain.Receipts,
		QMDBRoot:   plain.Root,
		QMDBWrites: plain.Writes,
		Modes:      []string{"plain (GlobalCodeAnalysisCache nil)", "traced (no-op tracer, Debug)", "fused (fresh cache)", "fused-warm (cache reused)"},
		Notes: []string{
			"Sweep slot layout: key = tag<<32 | g; value byte 0 = CALL success, bytes 1..7 = gas consumed (GAS before pushing the CALL arguments minus GAS after the CALL), bytes 8..31 = low 192 bits of keccak256(returndata).",
			"Sweep transactions: input word0 target, word1 gStart, word2 gEnd, word3 tag, word4 step, then the inner call input.",
			"A failing inner frame (OOG, undefined opcode, invalid jump, stack under/overflow) consumes all g; the per-g gasConsumed shows it.",
			"Top-level CREATE initcode has a zero CodeHash and is never fused; CREATE2 initcode runs with CodeHash keccak256(initcode) and is fused.",
			"Factory sweeps: on Profile 1 (EIP-8037) the creating frame is charged the new account's state gas, so below the factory's threshold the factory frame itself runs out of gas and above it the initcode runs with ample gas; the initcode's interior out-of-gas points are not reachable through a factory. The interior out-of-gas behaviour of the fused loop is the same code path as for calls and is covered by the call sweeps.",
			"The authority (EIP-7702) is delegated to p2-jumpi by a type-4 transaction in this block; the genesis-delegated authority holds the designator for p1-jumpi from genesis.",
		},
	}
	_, groot := newV3RunnerFrom(t, foGenesis(t, p.alloc))
	v.Genesis["genesisQmdbStateRoot"] = groot.Hex()
	for i := range p.meta {
		m := p.meta[i]
		m.Expected = plain.Txs[i]
		v.Txs = append(v.Txs, m)
	}
	enc, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	enc = append(enc, '\n')
	sum := sha256.Sum256(enc)
	t.Logf("cases: %d transactions, %d sweep points; receiptsRoot %s qmdbRoot %s gasUsed %d sha256 %x", len(v.Txs), len(v.Sweeps), v.Receipts, v.QMDBRoot, v.GasUsed, sum)

	path := filepath.Join(fusedOpsDir, fusedOpsFile)
	if os.Getenv(fusedOpsUpdateEnv) != "" {
		if err := os.MkdirAll(fusedOpsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, enc, 0o644); err != nil {
			t.Fatal(err)
		}
		if dir := os.Getenv(fusedOpsMirrorEnv); dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, fusedOpsFile), enc, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	have, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if hs := sha256.Sum256(have); fusedOpsSHA != "" && hex.EncodeToString(hs[:]) != fusedOpsSHA {
		t.Fatalf("vector file sha256 %x, pinned %s", hs, fusedOpsSHA)
	}
	if !bytes.Equal(have, enc) {
		t.Fatalf("%s differs from the regenerated vectors (sha256 %x); rerun with %s=1 if the change is intended", path, sum, fusedOpsUpdateEnv)
	}
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
