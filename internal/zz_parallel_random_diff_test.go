// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

// Randomised differential test: ProcessParallel (Block-STM) against the
// serial Process on generated blocks. Both paths run on the same database
// in a transaction that is always rolled back, with a fresh QMDB root
// computer loaded from the genesis state (as blockchain.go wires chain 94),
// and are compared on:
//
//	consensus  error parity, the QMDB state root (ibs.IntermediateRoot with
//	           the computer set), gas used, the receipt fields that go into
//	           the receipts root
//	db         the rows CommitBlock + WriteChangeSets + WriteHistory leave in
//	           Account, Storage, Code, the change sets and the history indexes
//	writer     the final account/code/slot/CreateContract values handed to
//	           the state writer
//	meta       derived receipt and log fields, the returned flat log list
//	ops        the writer's op multiset (originals, repeated or no-op calls)
//	botherr    both paths rejected the block (nothing compared)
//
// Configurations: shanghai (all forks to Shanghai at 0), osaka (chain 94's
// params/chainspecs/mainnet_qmdb_staggered.json with the block-numbered forks
// at 0 and without the two root rules, stamped after osakaTime:
// Prague/EIP-7702/EIP-7623 active) and
// osaka-collector (as osaka with an EIP-1559 fee collector) and osaka-p1
// (N42Profile=1, not run by default; see pdConfig) and
// osaka-netchange (as osaka with StorageNetChangeTime and
// UnchangedAccountNoOpTime at 0).
//
// Without a root computer ibs.IntermediateRoot() is GenerateRootHash, a hash
// over the IntraBlockState's dirty accounts only; the parallel fold leaves
// that set empty, so it returns keccak256 of nothing. Do not compare it.
//
// Knobs (all optional; the executor's own N42_* switches are read at package
// init, so run one process per setting):
//
//	N42_PDIFF_SEEDS    blocks per configuration (default 40)
//	N42_PDIFF_SEED0    first seed (default 1)
//	N42_PDIFF_CONFIG   comma list of shanghai, osaka, osaka-collector, osaka-p1, osaka-netchange (default: all but osaka-p1)
//	N42_PDIFF_MAXTX    upper bound on transactions per block (default 60)
//	N42_PDIFF_FAIL     categories that fail the test (default consensus,db,botherr)
//	N42_PDIFF_SHRINK   minimal repros printed per category (default 3, 0 none)
//	N42_PDIFF_VERBOSE  1 prints every differing seed
//	N42_PDIFF_DUMP     1 prints receipts and ordered writer ops of minimal repros
//	N42_PDIFF_BCQMDB   0 leaves the chain's QMDB switch off (default on)
//	N42_PDIFF_DETACH   1 sets SetDetachedPendingCredits(true) as the chain does
//	N42_PDIFF_SHAPE    transfers: plain EOA transfers only, most at exactly
//	                   21000 gas; transfers21k: all at 21000; lanes: all at
//	                   21000 with a nonzero value to an existing account that
//	                   sends nothing (what N42_EXEC_TRANSFER_LANES accepts);
//	                   default: mixed
//	N42_PDIFF_RCREC    1 records the root computer's input (diagnostic only:
//	                   the wrapper hides the computer's optional interfaces and
//	                   changes which seeds differ)

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// ---------------------------------------------------------------------------
// A small assembler for the test contracts.
// ---------------------------------------------------------------------------

type pdAsm struct {
	code   []byte
	labels map[string]int
	fix    map[int]string // offset of a PUSH2 operand -> label
}

func newPdAsm() *pdAsm { return &pdAsm{labels: map[string]int{}, fix: map[int]string{}} }

func (a *pdAsm) op(b ...byte) *pdAsm { a.code = append(a.code, b...); return a }
func (a *pdAsm) push1(v byte) *pdAsm { return a.op(0x60, v) }
func (a *pdAsm) push2(v uint16) *pdAsm {
	return a.op(0x61, byte(v>>8), byte(v))
}
func (a *pdAsm) pushN(b []byte) *pdAsm { // PUSH1..PUSH32
	return a.op(append([]byte{0x5f + byte(len(b))}, b...)...)
}
func (a *pdAsm) arg(i int) *pdAsm { return a.push1(byte(32 * i)).op(0x35) } // CALLDATALOAD(32*i)
func (a *pdAsm) label(n string) *pdAsm {
	a.labels[n] = len(a.code)
	return a.op(0x5b) // JUMPDEST
}
func (a *pdAsm) pushLabel(n string) *pdAsm {
	a.code = append(a.code, 0x61, 0, 0)
	a.fix[len(a.code)-2] = n
	return a
}
func (a *pdAsm) bytes() []byte {
	for off, n := range a.fix {
		p, ok := a.labels[n]
		if !ok {
			panic("label " + n)
		}
		a.code[off], a.code[off+1] = byte(p>>8), byte(p)
	}
	return a.code
}

// pdChildInit: SSTORE(0, 1), deploy runtime CALLER SELFDESTRUCT (0x33ff).
var pdChildInit = []byte{
	0x60, 0x01, 0x60, 0x00, 0x55, // SSTORE(0,1)
	0x61, 0x33, 0xff, 0x60, 0x00, 0x52, // MSTORE(0, 0x33ff)
	0x60, 0x02, 0x60, 0x1e, 0xf3, // RETURN(30, 2)
}

// Multitool contract: calldata word 0 selects the operation, words 1.. are
// its arguments. Unknown op: STOP. Empty calldata reads op 0 (an add of 0 to slot 0).
const (
	pdOpAdd        = 0  // SSTORE(w1, SLOAD(w1)+w2); LOG1(topic w1, data new value)
	pdOpAddRevert  = 1  // as 0, then REVERT
	pdOpAddInvalid = 2  // as 0, then INVALID (all gas)
	pdOpForward    = 3  // CALL(w1, value w2); SSTORE(0x100, success)
	pdOpBalance    = 4  // SSTORE(w2, BALANCE(w1))
	pdOpDestruct   = 5  // SELFDESTRUCT(w1)
	pdOpCreate2    = 6  // c = CREATE2(salt w1, pdChildInit); SSTORE(0x101, c); if w2 != 0: CALL(c)
	pdOpClear      = 7  // SSTORE(w1, 0)
	pdOpNested     = 8  // CALL(w1, data = calldata[64:]); SSTORE(0x102, success)
	pdOpCodeHash   = 10 // SSTORE(w2, EXTCODEHASH(w1))
	pdOpCoinbase   = 11 // SSTORE(0x103, SELFBALANCE); SSTORE(0x104, BALANCE(COINBASE))
)

func pdMultitool() []byte {
	a := newPdAsm()
	a.push1(0).op(0x35) // op
	for _, k := range []byte{pdOpAdd, pdOpAddRevert, pdOpAddInvalid, pdOpForward, pdOpBalance, pdOpDestruct, pdOpCreate2, pdOpClear, pdOpNested, pdOpCodeHash, pdOpCoinbase} {
		a.op(0x80).push1(k).op(0x14).pushLabel("L" + strconv.Itoa(int(k))).op(0x57) // DUP1 PUSH k EQ PUSH2 L JUMPI
	}
	a.op(0x50, 0x00) // POP STOP

	add := func() {
		a.arg(1)                        // w1
		a.op(0x80, 0x54)                // DUP1 SLOAD            : w1 v
		a.arg(2).op(0x01)               // ADD                   : w1 v'
		a.op(0x80).push1(0).op(0x52)    // DUP1 MSTORE(0,v')  : w1 v'
		a.op(0x81, 0x55)                // DUP2 SSTORE(w1, v')   : w1
		a.push1(0x20).push1(0).op(0xa1) // LOG1(0, 32, w1)
	}
	a.label("L0").op(0x50)
	add()
	a.op(0x00)
	a.label("L1").op(0x50)
	add()
	a.push1(0).push1(0).op(0xfd)
	a.label("L2").op(0x50)
	add()
	a.op(0xfe)

	a.label("L3").op(0x50)
	a.push1(0).push1(0).push1(0).push1(0) // retSize retOff argsSize argsOff
	a.arg(2).arg(1).op(0x5a, 0xf1)        // value to GAS CALL
	a.push2(0x100).op(0x55, 0x00)

	a.label("L4").op(0x50)
	a.arg(1).op(0x31) // BALANCE(w1)
	a.arg(2).op(0x55, 0x00)

	a.label("L5").op(0x50)
	a.arg(1).op(0xff)

	a.label("L6").op(0x50)
	a.pushN(pdChildInit).push1(0).op(0x52)         // MSTORE(0, init) -> mem[16..32]
	a.arg(1).push1(16).push1(16).push1(0).op(0xf5) // CREATE2(value 0, off 16, size 16, salt w1)
	a.op(0x80).push2(0x101).op(0x55)               // DUP1 SSTORE(0x101, c) : c
	a.arg(2).op(0x15).pushLabel("L6end").op(0x57)  // if w2 == 0 skip
	a.push1(0).push1(0).push1(0).push1(0).push1(0) // c 0 0 0 0 0
	a.op(0x85, 0x5a, 0xf1, 0x50)                   // DUP6 GAS CALL POP : c
	a.label("L6end").op(0x50, 0x00)

	a.label("L7").op(0x50)
	a.push1(0).arg(1).op(0x55, 0x00)

	a.label("L8").op(0x50)
	a.push1(0x40).op(0x36, 0x03)                   // size = CALLDATASIZE - 64
	a.op(0x80).push1(0x40).push1(0).op(0x37)       // CALLDATACOPY(0, 64, size) : size
	a.push1(0).push1(0).op(0x82).push1(0).push1(0) // size 0 0 size 0 0
	a.arg(1).op(0x5a, 0xf1)                        // CALL(gas, w1, 0, 0, size, 0, 0) : size ok
	a.push2(0x102).op(0x55, 0x50, 0x00)

	a.label("L10").op(0x50)
	a.arg(1).op(0x3f) // EXTCODEHASH(w1)
	a.arg(2).op(0x55, 0x00)

	a.label("L11").op(0x50)
	a.op(0x47).push2(0x103).op(0x55)       // SSTORE(0x103, SELFBALANCE)
	a.op(0x41, 0x31).push2(0x104).op(0x55) // SSTORE(0x104, BALANCE(COINBASE))
	a.op(0x00)
	return a.bytes()
}

// ---------------------------------------------------------------------------
// The world: accounts present at genesis.
// ---------------------------------------------------------------------------

type pdWorld struct {
	db          kv.RwDB
	genesisRoot types.Hash
	name        string
	cfg         *params.ChainConfig
	time        uint64
	prague      bool
	coinbase    types.Address
	collector   *types.Address
	bc          *BlockChain

	senderKeys []*ecdsa.PrivateKey
	senders    []types.Address
	delegKeys  []*ecdsa.PrivateKey
	delegs     []types.Address
	// preDeleg is an EOA already delegated (code 0xef0100||tools[1]) at
	// genesis on Prague worlds, signed with delegKeys[len(delegs)]. It is
	// kept out of delegs so the random generator is unchanged.
	preDeleg types.Address
	tools    []types.Address // multitool contracts with storage and balance
	victims  []types.Address // multitool copies, selfdestruct targets
	hot      []types.Address // funded EOAs, shared recipients
	fresh    []types.Address // absent at genesis
	children []types.Address // CREATE2 children of tools (salt 0..2)
}

func pdAddr(tag byte, i int) types.Address {
	return types.BytesToAddress([]byte{0x7d, tag, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, byte(i >> 8), byte(i)})
}

func pdKey(tag byte, i int) *ecdsa.PrivateKey {
	seed := crypto.Keccak256([]byte(fmt.Sprintf("n42-pdiff-key-%d-%d", tag, i)))
	k, err := crypto.ToECDSA(seed)
	if err != nil {
		panic(err)
	}
	return k
}

func pdConfig(t *testing.T, name string) (*params.ChainConfig, uint64) {
	switch name {
	case "shanghai":
		return &params.ChainConfig{
			ChainID: big.NewInt(1337), Consensus: params.Faker,
			HomesteadBlock: big.NewInt(0), TangerineWhistleBlock: big.NewInt(0), SpuriousDragonBlock: big.NewInt(0),
			ByzantiumBlock: big.NewInt(0), ConstantinopleBlock: big.NewInt(0), PetersburgBlock: big.NewInt(0),
			IstanbulBlock: big.NewInt(0), BerlinBlock: big.NewInt(0), LondonBlock: big.NewInt(0), ShanghaiBlock: big.NewInt(0),
		}, 1000
	case "osaka", "osaka-collector", "osaka-p1", "osaka-netchange", "cancun-netchange", "osaka-touched":
		// Chain 94's forks (params/chainspecs/mainnet_qmdb_staggered.json)
		// with the block-numbered ones at 0, a Faker engine and a test chain
		// id; blocks are stamped after osakaTime and before mobileAnchorTime.
		raw, err := os.ReadFile("../params/chainspecs/mainnet_qmdb_staggered.json")
		require.NoError(t, err)
		c := new(params.ChainConfig)
		require.NoError(t, json.Unmarshal(raw, c))
		require.Equal(t, int64(94), c.ChainID.Int64())
		require.NotNil(t, c.OsakaTime)
		c.ChainID = big.NewInt(1337)
		c.Consensus = params.Faker
		c.ShanghaiBlock, c.CancunBlock = big.NewInt(0), big.NewInt(0)
		// The chain spec carries both root rules from genesis. Plain osaka is
		// the rule set without them, whose blocks run serial
		// (parallelRulesUnsupported), so clear them here.
		if name == "osaka" {
			c.StorageNetChangeTime, c.UnchangedAccountNoOpTime = nil, nil
			require.False(t, c.IsStorageNetChange(c.OsakaTime.Uint64()+1000))
		}
		if name == "osaka-netchange" {
			// Osaka with the net-change storage rule and the unchanged-account
			// rule from genesis: serial then drops slots a block leaves at
			// their old value.
			c.StorageNetChangeTime = big.NewInt(0)
			c.UnchangedAccountNoOpTime = big.NewInt(0)
		}
		if name == "osaka-touched" {
			// The storage rule alone: a touched account enters the root also
			// when it did not change.
			c.StorageNetChangeTime, c.UnchangedAccountNoOpTime = big.NewInt(0), nil
		}
		if name == "cancun-netchange" {
			// Both root rules without Prague: no block-end system call.
			tm := c.OsakaTime.Uint64() + 1000
			c.PragueTime, c.PectraTime, c.OsakaTime, c.FusakaTime, c.GlamsterdamTime = nil, nil, nil, nil, nil
			c.StorageNetChangeTime, c.UnchangedAccountNoOpTime = big.NewInt(0), big.NewInt(0)
			return c, tm
		}
		if name == "osaka-p1" {
			// Chain 94's rules under Standard Profile 1. Not run by default
			// and not a valid Profile 1 chain: the header has no
			// withdrawalsRoot, which serial refuses and the parallel path
			// does not check, and there is no amsterdamTime, with which a
			// real Profile 1 block always runs serial.
			c.N42Profile = params.N42Profile1
			require.True(t, c.IsProfile1())
		}
		if name == "osaka-collector" {
			col := pdAddr(0xfc, 0)
			c.Eip1559FeeCollector = &col
			c.Eip1559FeeCollectorTransition = big.NewInt(0)
		}
		return c, c.OsakaTime.Uint64() + 1000
	}
	t.Fatalf("unknown config %q", name)
	return nil, 0
}

func pdNewWorld(t *testing.T, name string) *pdWorld {
	t.Helper()
	return pdNewWorldWith(t, name, false)
}

func pdNewWorldWith(t *testing.T, name string, emptyCoinbase bool) *pdWorld {
	cfg, tm := pdConfig(t, name)
	w := &pdWorld{name: name, cfg: cfg, time: tm, coinbase: pdAddr(0xcb, 0), collector: cfg.Eip1559FeeCollector}
	w.prague = cfg.RulesWithTimestamp(1, tm).IsPrague // chain 94 names it pectraTime
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db := memdb.NewTestDB(t)
	alloc := conf.GenesisAlloc{}
	rng := rand.New(rand.NewSource(424242))
	code := pdMultitool()
	for i := 0; i < 12; i++ {
		k := pdKey(1, i)
		w.senderKeys = append(w.senderKeys, k)
		w.senders = append(w.senders, crypto.PubkeyToAddress(k.PublicKey))
		alloc[w.senders[i]] = conf.GenesisAccount{Balance: "0xd3c21bcecceda1000000"} // 1e24
	}
	for i := 0; i < 4; i++ {
		k := pdKey(2, i)
		w.delegKeys = append(w.delegKeys, k)
		w.delegs = append(w.delegs, crypto.PubkeyToAddress(k.PublicKey))
		alloc[w.delegs[i]] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000"} // 1e20
	}
	storage := func() map[types.Hash]types.Hash {
		s := map[types.Hash]types.Hash{}
		for j := 0; j < 6; j++ {
			s[types.BytesToHash([]byte{byte(j)})] = types.BytesToHash([]byte{byte(rng.Intn(200) + 1), byte(j)})
		}
		return s
	}
	for i := 0; i < 3; i++ {
		w.tools = append(w.tools, pdAddr(0x70, i))
		alloc[w.tools[i]] = conf.GenesisAccount{Balance: "0xde0b6b3a7640000", Code: code, Storage: storage(), Nonce: 1}
	}
	for i := 0; i < 3; i++ {
		w.victims = append(w.victims, pdAddr(0x71, i))
		alloc[w.victims[i]] = conf.GenesisAccount{Balance: "0xde0b6b3a7640000", Code: code, Storage: storage(), Nonce: 1}
	}
	for i := 0; i < 3; i++ {
		w.hot = append(w.hot, pdAddr(0x80, i))
		alloc[w.hot[i]] = conf.GenesisAccount{Balance: "0x3e8"}
	}
	for i := 0; i < 4; i++ {
		w.fresh = append(w.fresh, pdAddr(0x90, i))
	}
	initHash := crypto.Keccak256(pdChildInit)
	for _, tool := range w.tools {
		for s := 0; s < 3; s++ {
			var salt [32]byte
			salt[31] = byte(s)
			w.children = append(w.children, crypto.CreateAddress2(tool, salt, initHash))
		}
	}
	alloc[w.coinbase] = conf.GenesisAccount{Balance: "0x64"}
	if w.prague {
		kp := pdKey(2, len(w.delegs))
		w.delegKeys = append(w.delegKeys, kp)
		w.preDeleg = crypto.PubkeyToAddress(kp.PublicKey)
		alloc[w.preDeleg] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000", Code: append([]byte{0xef, 0x01, 0x00}, w.tools[1][:]...)}
	}
	if w.prague {
		// The block end's EIP-7002/7251 system calls and EIP-2935 need their
		// contracts (without them both paths reject every block).
		for _, d := range PragueSystemContractDeployments() {
			alloc[d.Address] = d.Account
		}
		alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}
	}
	if w.collector != nil {
		alloc[*w.collector] = conf.GenesisAccount{Balance: "0x64"}
	}
	genesis := &GenesisBlock{GenesisConfig: &conf.Genesis{
		Config: cfg, Alloc: alloc, GasLimit: 30_000_000, Difficulty: uint256.NewInt(0), Timestamp: 1,
		BaseFee: uint256.NewInt(7), Coinbase: w.coinbase,
	}}
	var gb *block.Block
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		b, _, werr := genesis.Write(tx)
		gb = b
		return werr
	}))
	bcIface, err := NewBlockChain(context.Background(), gb, coreTFakerEngine{}, db, nil, cfg)
	require.NoError(t, err)
	w.bc = bcIface.(*BlockChain)
	t.Cleanup(func() { w.bc.Close() })
	w.db = db
	if emptyCoinbase {
		w.coinbase = pdAddr(0xce, 0) // stored as an empty account, not removed
		require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
			return state.NewPlainStateWriter(tx, tx, 0).UpdateAccountData(w.coinbase, &account.StateAccount{},
				&account.StateAccount{Initialised: true, CodeHash: types.BytesToHash(crypto.Keccak256(nil))})
		}))
	}
	// Seed a QMDB tree with the genesis state, as a QMDB chain holds it.
	rc := commitment.NewQMDBRootComputer()
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		accs := map[types.Address]*account.StateAccount{}
		sto := map[types.Address]map[types.Hash]*uint256.Int{}
		for _, row := range transferReadTable(t, tx, modules.Account) {
			var a account.StateAccount
			if err := a.DecodeForStorage(row.value); err != nil {
				return err
			}
			accs[types.BytesToAddress(row.key)] = &a
		}
		for _, row := range transferReadTable(t, tx, modules.Storage) {
			addr := types.BytesToAddress(row.key[:20])
			if sto[addr] == nil {
				sto[addr] = map[types.Hash]*uint256.Int{}
			}
			sto[addr][types.BytesToHash(row.key[20:52])] = new(uint256.Int).SetBytes(row.value)
		}
		root, err := rc.ComputeRoot(accs, sto)
		if err != nil {
			return err
		}
		w.genesisRoot = root
		_, err = rc.FlushTo(tx)
		return err
	}))
	rc.CommitFlushed()
	return w
}

// ---------------------------------------------------------------------------
// Transaction specs: nonces are assigned when a list is materialised, so a
// shrunk list stays valid.
// ---------------------------------------------------------------------------

type pdKind int

const (
	pdTransfer pdKind = iota
	pdCall
	pdCreate
	pdSetCode
)

type pdAuth struct {
	deleg  int
	target types.Address
	nonce  int // 0: the delegator's current nonce, 1: stale, 2: future
}

type pdSpec struct {
	kind    pdKind
	sender  int
	to      types.Address
	value   uint64
	data    []byte
	lowGas  uint64 // >0: gas = intrinsic + lowGas-1
	txType  int    // 0 legacy, 1 access list, 2 dynamic fee
	tip     uint64
	al      transaction.AccessList
	auths   []pdAuth
	exact   bool // gas = 21000 exactly (the transfer fast paths take only that)
	comment string
}

func (s pdSpec) String() string {
	k := [...]string{"transfer", "call", "create", "setcode"}[s.kind]
	return fmt.Sprintf("%s sender=%d to=%s value=%d type=%d tip=%d lowGas=%d exact=%v data=%x auths=%v %s",
		k, s.sender, s.to.Hex(), s.value, s.txType, s.tip, s.lowGas, s.exact, s.data, s.auths, s.comment)
}

func pdWords(ws ...any) []byte {
	var out []byte
	for _, w := range ws {
		var b [32]byte
		switch v := w.(type) {
		case int:
			b[31], b[30] = byte(v), byte(v>>8)
		case uint64:
			new(uint256.Int).SetUint64(v).WriteToSlice(b[:])
		case types.Address:
			copy(b[12:], v[:])
		case []byte:
			out = append(out, v...)
			continue
		}
		out = append(out, b[:]...)
	}
	return out
}

func (w *pdWorld) pick(rng *rand.Rand, pools ...[]types.Address) types.Address {
	p := pools[rng.Intn(len(pools))]
	return p[rng.Intn(len(p))]
}

// randomCallData builds a multitool call. depth 0 may nest one level.
func (w *pdWorld) randomCallData(rng *rand.Rand, self types.Address, sender types.Address, depth int) ([]byte, string) {
	everyone := []types.Address{w.coinbase, sender, self}
	if w.collector != nil {
		everyone = append(everyone, *w.collector)
	}
	slot := func() uint64 {
		if rng.Intn(8) == 0 {
			return uint64(0x100 + rng.Intn(5)) // the slots the contract writes itself
		}
		return uint64(rng.Intn(4))
	}
	small := func() uint64 { return []uint64{0, 1, 7, 1_000_000_000}[rng.Intn(4)] }
	switch r := rng.Intn(100); {
	case r < 22:
		return pdWords(pdOpAdd, slot(), small()+1), "add"
	case r < 27:
		return pdWords(pdOpAddRevert, slot(), 5), "add+revert"
	case r < 31:
		return pdWords(pdOpAddInvalid, slot(), 5), "add+invalid"
	case r < 43:
		return pdWords(pdOpForward, w.pick(rng, w.hot, w.fresh, everyone, w.tools, w.children, w.delegs), small()), "forward"
	case r < 53:
		return pdWords(pdOpBalance, w.pick(rng, w.hot, w.fresh, everyone, w.senders, w.children), slot()), "balance"
	case r < 60:
		return pdWords(pdOpDestruct, w.pick(rng, w.hot, w.fresh, everyone, w.tools)), "selfdestruct"
	case r < 68:
		return pdWords(pdOpCreate2, rng.Intn(3), rng.Intn(2)), "create2"
	case r < 73:
		return pdWords(pdOpClear, slot()), "clear"
	case r < 83 && depth == 0:
		inner, c := w.randomCallData(rng, self, sender, 1)
		return pdWords(pdOpNested, w.pick(rng, w.tools, w.victims, w.delegs, w.children), inner), "nested(" + c + ")"
	case r < 91:
		return pdWords(pdOpCodeHash, w.pick(rng, w.fresh, w.hot, w.children, w.victims, w.delegs, everyone), slot()), "codehash"
	default:
		return pdWords(pdOpCoinbase), "coinbase-balance"
	}
}

func (w *pdWorld) randomSpecs(rng *rand.Rand, maxTx int) []pdSpec {
	n := 5 + rng.Intn(maxTx-4)
	// A few senders carry most transactions: repeated senders.
	nActive := 1 + rng.Intn(len(w.senders))
	var specs []pdSpec
	for len(specs) < n {
		s := pdSpec{sender: rng.Intn(nActive), txType: rng.Intn(3), tip: uint64(rng.Intn(4))}
		sender := w.senders[s.sender]
		if pdShape == "transfers" || pdShape == "transfers21k" || pdShape == "lanes" {
			// Plain value transfers between EOAs only (the shape the
			// transfer fast path and N42_EXEC_TRANSFER_LANES take).
			s.kind, s.comment = pdTransfer, "eth"
			s.txType = []int{0, 2}[rng.Intn(2)]
			choices := [][]types.Address{w.hot, w.hot, w.senders, w.fresh, w.delegs, {sender}}
			if pdShape == "transfers" && rng.Intn(40) == 0 {
				choices = append(choices, []types.Address{w.coinbase}) // forces the serial fallback
			}
			s.to = w.pick(rng, choices...)
			s.value = []uint64{0, 1, 1000, 1_000_000_000_000_000}[rng.Intn(4)]
			if pdShape == "lanes" {
				// What the lanes accept: a nonzero value to an existing
				// codeless account that sends nothing in the block.
				s.to = w.pick(rng, w.hot, w.delegs)
				s.value = []uint64{1, 1000, 1_000_000_000_000_000}[rng.Intn(3)]
			}
			switch {
			case pdShape == "transfers21k" || pdShape == "lanes":
				s.exact = true // every transaction a plan transfer (the lanes' shape)
			case rng.Intn(30) == 0:
				s.lowGas = uint64(1 + rng.Intn(30_000))
			default:
				s.exact = rng.Intn(4) != 0
			}
			specs = append(specs, s)
			continue
		}
		switch r := rng.Intn(100); {
		case r < 30:
			s.kind = pdTransfer
			choices := [][]types.Address{w.hot, w.senders, w.fresh, w.tools, w.children, w.delegs, {sender}, {types.BytesToAddress([]byte{byte(1 + rng.Intn(10))})}}
			if rng.Intn(25) == 0 {
				choices = append(choices, []types.Address{w.coinbase}) // forces the serial fallback
			}
			if w.collector != nil && rng.Intn(25) == 0 {
				choices = append(choices, []types.Address{*w.collector})
			}
			s.to = w.pick(rng, choices...)
			s.value = []uint64{0, 1, 1000, 1_000_000_000_000_000}[rng.Intn(4)]
			s.comment = "eth"
		case r < 82:
			s.kind = pdCall
			s.to = w.pick(rng, w.tools, w.tools, w.victims, w.children, w.delegs)
			s.data, s.comment = w.randomCallData(rng, s.to, sender, 0)
			if rng.Intn(4) == 0 {
				s.value = uint64(rng.Intn(1000))
			}
		case r < 90:
			s.kind = pdCreate
			s.data = pdChildInit
			s.value = uint64(rng.Intn(3))
			s.comment = "create"
		default:
			if !w.prague {
				continue
			}
			s.kind = pdSetCode
			s.txType = 4
			s.to = w.pick(rng, w.delegs, w.tools, w.hot)
			if rng.Intn(2) == 0 {
				s.data, _ = w.randomCallData(rng, s.to, sender, 0)
			}
			for k := 0; k < 1+rng.Intn(2); k++ {
				target := w.tools[rng.Intn(len(w.tools))]
				if rng.Intn(5) == 0 {
					target = types.Address{} // clears the delegation
				}
				s.auths = append(s.auths, pdAuth{deleg: rng.Intn(len(w.delegs)), target: target, nonce: []int{0, 0, 0, 1, 2}[rng.Intn(5)]})
			}
			s.comment = "setcode"
		}
		if rng.Intn(10) == 0 {
			s.lowGas = uint64(1 + rng.Intn(30_000))
		}
		if s.txType == 1 && rng.Intn(2) == 0 {
			s.al = transaction.AccessList{{Address: w.pick(rng, w.tools, w.hot, w.fresh), StorageKeys: []types.Hash{types.BytesToHash([]byte{byte(rng.Intn(4))})}}}
		}
		specs = append(specs, s)
	}
	return specs
}

const pdBaseFee = 7

func (w *pdWorld) header(parent *block.Header) *block.Header {
	h := &block.Header{
		ParentHash: parent.Hash(), Number: new(uint256.Int).AddUint64(parent.Number, 1), GasLimit: parent.GasLimit,
		Time: w.time, Coinbase: w.coinbase, BaseFee: uint256.NewInt(pdBaseFee), Difficulty: uint256.NewInt(1),
	}
	if w.cfg.IsCancunAt(h.Number.Uint64(), h.Time) {
		var root types.Hash
		zero := uint64(0)
		h.ParentBeaconRoot, h.BlobGasUsed, h.ExcessBlobGas = &root, &zero, &zero
	}
	if w.cfg.IsPrague(h.Time) {
		// EIP-7685: both paths reject a block without it, or with another one.
		requests := ExecutionRequestsHash(nil)
		h.RequestsHash = &requests
	}
	return h
}

// materialise signs the specs, assigning sender nonces in order.
func (w *pdWorld) materialise(t *testing.T, header *block.Header, specs []pdSpec) []*transaction.Transaction {
	signer := transaction.MakeSignerWithTimestamp(w.cfg, header.Number.ToBig(), header.Time)
	chainID := uint256.MustFromBig(w.cfg.ChainID)
	rules := w.cfg.RulesWithTimestamp(header.Number.Uint64(), header.Time)
	nonces := map[types.Address]uint64{}
	delegNonce := map[int]uint64{}
	var txs []*transaction.Transaction
	for _, s := range specs {
		from := w.senders[s.sender]
		n := nonces[from]
		nonces[from] = n + 1
		var to *types.Address
		if s.kind != pdCreate {
			a := s.to
			to = &a
		}
		var auths transaction.AuthorizationList
		for _, a := range s.auths {
			an := delegNonce[a.deleg]
			switch a.nonce {
			case 1:
				an += 7 // never valid here
			case 2:
				an++
			}
			auth := &transaction.Authorization{ChainID: *chainID, Address: a.target, Nonce: an}
			h := auth.SigningHash()
			sig, err := crypto.Sign(h[:], w.delegKeys[a.deleg])
			require.NoError(t, err)
			auth.R, auth.S, auth.V = new(uint256.Int).SetBytes(sig[:32]), new(uint256.Int).SetBytes(sig[32:64]), uint256.NewInt(uint64(sig[64]))
			if a.nonce == 0 {
				delegNonce[a.deleg]++ // applied in order (a failed earlier one changes nothing below: a valid one is exact)
			}
			auths = append(auths, auth)
		}
		gas := uint64(500_000)
		if s.exact {
			gas = params.TxGas
		}
		if s.lowGas > 0 {
			isSelf := to != nil && *to == from
			ig, err := IntrinsicGas(s.data, s.al, auths, to == nil, rules.IsHomestead, rules.IsIstanbul, rules.IsShanghai, rules.IsPrague, rules.IsGlamsterdam, s.value != 0, isSelf)
			require.NoError(t, err)
			if rules.IsPrague {
				// EIP-7623: the calldata floor is the lower bound when larger.
				ig = max(ig, vm2.FloorDataGas(s.data, rules.IsGlamsterdam))
			}
			gas = ig + s.lowGas - 1
		}
		value := uint256.NewInt(s.value)
		var inner transaction.TxData
		switch s.txType {
		case 0:
			inner = &transaction.LegacyTx{Nonce: n, GasPrice: uint256.NewInt(pdBaseFee + s.tip), Gas: gas, To: to, Value: value, Data: s.data}
		case 1:
			inner = &transaction.AccessListTx{ChainID: chainID, Nonce: n, GasPrice: uint256.NewInt(pdBaseFee + s.tip), Gas: gas, To: to, Value: value, Data: s.data, AccessList: s.al}
		case 2:
			inner = &transaction.DynamicFeeTx{ChainID: chainID, Nonce: n, GasTipCap: uint256.NewInt(s.tip), GasFeeCap: uint256.NewInt(pdBaseFee + s.tip + 3), Gas: gas, To: to, Value: value, Data: s.data}
		case 4:
			inner = &transaction.SetCodeTx{ChainID: chainID, Nonce: n, GasTipCap: uint256.NewInt(s.tip), GasFeeCap: uint256.NewInt(pdBaseFee + s.tip + 3), Gas: gas, To: to, Value: value, Data: s.data, AuthList: auths}
		}
		signed, err := transaction.SignTx(transaction.NewTx(inner), signer, w.senderKeys[s.sender])
		require.NoError(t, err)
		txs = append(txs, signed)
	}
	return txs
}

// ---------------------------------------------------------------------------
// Running and comparing.
// ---------------------------------------------------------------------------

// pdRec records everything CommitBlock hands the writer and passes it on
// to the real writer (inner).
type pdRec struct {
	inner   state.StateWriter
	acc     map[types.Address]string
	code    map[types.Address]string
	slot    map[string]string
	created map[types.Address]int
	ops     []string
}

func newPdRec(inner state.StateWriter) *pdRec {
	return &pdRec{inner: inner, acc: map[types.Address]string{}, code: map[types.Address]string{}, slot: map[string]string{}, created: map[types.Address]int{}}
}

func pdAcc(a *account.StateAccount) string {
	if a == nil {
		return "nil"
	}
	return fmt.Sprintf("init=%v nonce=%d bal=%s root=%x code=%x", a.Initialised, a.Nonce, a.Balance.Hex(), a.Root[:4], a.CodeHash[:6])
}

func (r *pdRec) UpdateAccountData(a types.Address, orig, acc *account.StateAccount) error {
	r.acc[a] = pdAcc(acc)
	r.ops = append(r.ops, "acc "+a.Hex()+" "+pdAcc(orig)+" -> "+pdAcc(acc))
	return r.inner.UpdateAccountData(a, orig, acc)
}
func (r *pdRec) UpdateAccountCode(a types.Address, h types.Hash, code []byte) error {
	r.code[a] = fmt.Sprintf("%x:%x", h[:6], code)
	r.ops = append(r.ops, "code "+a.Hex()+" "+r.code[a])
	return r.inner.UpdateAccountCode(a, h, code)
}
func (r *pdRec) DeleteAccount(a types.Address, orig *account.StateAccount) error {
	r.acc[a] = "deleted"
	r.ops = append(r.ops, "del "+a.Hex()+" "+pdAcc(orig))
	return r.inner.DeleteAccount(a, orig)
}
func (r *pdRec) WriteAccountStorage(a types.Address, k types.Hash, orig, v uint256.Int) error {
	r.slot[a.Hex()+"/"+k.Hex()] = v.Hex()
	r.ops = append(r.ops, "slot "+a.Hex()+"/"+k.Hex()+" "+orig.Hex()+" -> "+v.Hex())
	return r.inner.WriteAccountStorage(a, k, orig, v)
}
func (r *pdRec) CreateContract(a types.Address) error {
	r.created[a]++
	r.ops = append(r.ops, "create "+a.Hex())
	return r.inner.CreateContract(a)
}

type pdOut struct {
	err    error
	rc     block.Receipts
	logs   []*block.Log
	nopay  map[types.Address]*uint256.Int
	gas    uint64
	rec    *pdRec
	root   types.Hash          // the QMDB state root after the block
	tables map[string][]string // persisted rows after CommitBlock + change sets + history
	rcIn   []string            // root computer input (N42_PDIFF_RCREC=1)
}

// pdReceiptConsensus holds the receipt fields that enter the receipts root
// and the bloom; pdReceiptMeta the derived fields.
func pdReceiptConsensus(r *block.Receipt) string {
	var b strings.Builder
	fmt.Fprintf(&b, "type=%d post=%x status=%d cum=%d bloom=%x logs=%d", r.Type, r.PostState, r.Status, r.CumulativeGasUsed, crypto.Keccak256(r.GetBloom().Bytes()), len(r.Logs))
	for _, l := range r.Logs {
		fmt.Fprintf(&b, " | addr=%s topics=%v data=%x", l.Address.Hex(), l.Topics, l.Data)
	}
	return b.String()
}

func pdReceiptMeta(r *block.Receipt) string {
	var b strings.Builder
	bn := "nil"
	if r.BlockNumber != nil {
		bn = r.BlockNumber.Hex()
	}
	fmt.Fprintf(&b, "gas=%d tx=%s contract=%s bh=%s bn=%s idx=%d", r.GasUsed, r.TxHash.Hex(), r.ContractAddress.Hex(), r.BlockHash.Hex(), bn, r.TransactionIndex)
	for _, l := range r.Logs {
		b.WriteString(" | " + pdLog(l))
	}
	return b.String()
}

func pdLog(l *block.Log) string {
	bn := "nil"
	if l.BlockNumber != nil {
		bn = l.BlockNumber.Hex()
	}
	return fmt.Sprintf("addr=%s topics=%v data=%x bn=%s tx=%s txi=%d bh=%s i=%d rm=%v", l.Address.Hex(), l.Topics, l.Data, bn, l.TxHash.Hex(), l.TxIndex, l.BlockHash.Hex(), l.Index, l.Removed)
}

// pdRootRec records what the state hands the root computer and forwards it
// (N42_PDIFF_RCREC=1, a diagnostic: it hides the computer's optional
// interfaces, so the state takes the plain ComputeRoot path).
type pdRootRec struct {
	inner state.RootComputer
	in    []string
}

func (r *pdRootRec) ComputeRoot(accounts map[types.Address]*account.StateAccount, storage map[types.Address]map[types.Hash]*uint256.Int) (types.Hash, error) {
	for a, acc := range accounts {
		r.in = append(r.in, "account "+a.Hex()+" "+pdAcc(acc))
	}
	for a, m := range storage {
		for k, v := range m {
			val := "nil"
			if v != nil {
				val = v.Hex()
			}
			r.in = append(r.in, "storage "+a.Hex()+"/"+k.Hex()+" "+val)
		}
	}
	sort.Strings(r.in)
	return r.inner.ComputeRoot(accounts, storage)
}

var (
	pdRCRec  = os.Getenv("N42_PDIFF_RCREC") == "1"
	pdBCQMDB = os.Getenv("N42_PDIFF_BCQMDB") != "0"
)

var pdTables = []string{modules.Account, modules.Storage, modules.Code, modules.AccountChangeSet, modules.StorageChangeSet, modules.AccountsHistory, modules.StorageHistory}

var errPdRollback = fmt.Errorf("pdiff: roll back")

// run executes blk on the world's genesis state the way block import does on
// a QMDB chain (root computer set on the state before execution, root taken
// after it, CommitBlock into a PlainStateWriter with change sets and
// history), reads the persisted tables back, and rolls everything back.
func (w *pdWorld) run(t *testing.T, blk *block.Block, parallel bool) pdOut {
	var o pdOut
	proc := NewStateProcessor(w.cfg, w.bc, coreTFakerEngine{})
	hf := func(uint64) types.Hash { return types.Hash{} }
	header := blk.Header().(*block.Header)
	err := w.db.Update(context.Background(), func(tx kv.RwTx) error {
		rc := commitment.NewQMDBRootComputer()
		if err := rc.LoadFrom(tx); err != nil {
			return err
		}
		rc.SetCold(tx)
		defer rc.SetCold(nil)
		if pdBCQMDB {
			// As a QMDB node's chain holds it: the parallel workers' reads
			// go through the tree when N42_STATE_READ_QMDB is on.
			w.bc.SetQMDBRootComputer(rc)
		}
		if got := rc.Root(); got != w.genesisRoot {
			return fmt.Errorf("reloaded QMDB root %x, seeded %x", got, w.genesisRoot)
		}
		reader := state.NewPlainStateReader(tx)
		ibs := state.New(reader)
		var rrec *pdRootRec
		if pdRCRec {
			rrec = &pdRootRec{inner: rc}
			ibs.SetRootComputer(rrec)
		} else {
			ibs.SetRootComputer(rc)
		}
		ibs.ApplyUnchangedAccountRule(w.cfg, header.Time)
		if pdDetach {
			ibs.SetDetachedPendingCredits(true)
		}
		if parallel {
			o.rc, o.nopay, o.logs, o.gas, o.err = proc.ProcessParallel(blk, ibs, reader, state.NewNoopWriter(), hf)
		} else {
			o.rc, o.nopay, o.logs, o.gas, o.err = proc.Process(blk, ibs, reader, state.NewNoopWriter(), hf)
		}
		if o.err != nil {
			return errPdRollback
		}
		o.root = ibs.IntermediateRoot()
		if rrec != nil {
			o.rcIn = rrec.in
		}
		writer := state.NewPlainStateWriter(tx, tx, header.Number.Uint64())
		o.rec = newPdRec(writer)
		if err := ibs.CommitBlock(w.cfg.RulesWithTimestamp(header.Number.Uint64(), header.Time), o.rec); err != nil {
			return err
		}
		if err := writer.WriteChangeSets(); err != nil {
			return err
		}
		if err := writer.WriteHistory(); err != nil {
			return err
		}
		o.tables = map[string][]string{}
		for _, name := range pdTables {
			for _, row := range transferReadTable(t, tx, name) {
				o.tables[name] = append(o.tables[name], fmt.Sprintf("%x=%x", row.key, row.value))
			}
		}
		return errPdRollback
	})
	if err != errPdRollback {
		require.NoError(t, err)
	}
	return o
}

// Difference categories, in order of severity.
const (
	pdConsensus = "consensus" // state root, gas, receipt fields in the receipts root, error parity
	pdDB        = "db"        // persisted rows: plain state, code, change sets, history
	pdWriter    = "writer"    // what CommitBlock handed the writer (final maps)
	pdMeta      = "meta"      // derived receipt/log fields, the returned flat log list
	pdOps       = "ops"       // writer op multiset (originals, repeated or no-op calls)
	pdBothErr   = "botherr"   // both paths rejected the block: nothing compared
)

var pdCategories = []string{pdConsensus, pdDB, pdWriter, pdMeta, pdOps, pdBothErr}

type pdDiffs map[string][]string

func (d pdDiffs) add(cat, line string) { d[cat] = append(d[cat], line) }

func (d pdDiffs) String() string {
	var b strings.Builder
	for _, c := range pdCategories {
		for _, l := range d[c] {
			b.WriteString("\n  [" + c + "] " + l)
		}
	}
	return b.String()
}

// pdDiff lists every difference between the serial (s) and parallel (p) runs.
func pdDiff(s, p pdOut) pdDiffs {
	d := pdDiffs{}
	if (s.err == nil) != (p.err == nil) {
		d.add(pdConsensus, fmt.Sprintf("error: serial %v parallel %v", s.err, p.err))
		return d
	}
	if s.err != nil {
		d.add(pdBothErr, fmt.Sprintf("both runs failed: serial %v parallel %v", s.err, p.err))
		return d
	}
	if s.root != p.root {
		d.add(pdConsensus, fmt.Sprintf("state root: serial %x parallel %x", s.root, p.root))
	}
	if pdRCRec {
		sm, pm := map[string]bool{}, map[string]bool{}
		for _, x := range s.rcIn {
			sm[x] = true
		}
		for _, x := range p.rcIn {
			pm[x] = true
		}
		for _, x := range s.rcIn {
			if !pm[x] {
				d.add(pdConsensus, "root input only in serial:   "+x)
			}
		}
		for _, x := range p.rcIn {
			if !sm[x] {
				d.add(pdConsensus, "root input only in parallel: "+x)
			}
		}
	}
	if s.gas != p.gas {
		d.add(pdConsensus, fmt.Sprintf("gas: serial %d parallel %d", s.gas, p.gas))
	}
	if len(s.rc) != len(p.rc) {
		d.add(pdConsensus, fmt.Sprintf("receipts: serial %d parallel %d", len(s.rc), len(p.rc)))
	} else {
		for i := range s.rc {
			if a, b := pdReceiptConsensus(s.rc[i]), pdReceiptConsensus(p.rc[i]); a != b {
				d.add(pdConsensus, fmt.Sprintf("receipt %d:\n    serial   %s\n    parallel %s", i, a, b))
			}
			if a, b := pdReceiptMeta(s.rc[i]), pdReceiptMeta(p.rc[i]); a != b {
				d.add(pdMeta, fmt.Sprintf("receipt %d metadata:\n    serial   %s\n    parallel %s", i, a, b))
			}
		}
	}
	// The flat log list: serial builds it from a map, so compare it as a
	// multiset and report its order separately.
	sortedLogs := func(ls []*block.Log) []string {
		out := make([]string, len(ls))
		for i, l := range ls {
			out[i] = pdLog(l)
		}
		sort.Strings(out)
		return out
	}
	if a, b := sortedLogs(s.logs), sortedLogs(p.logs); strings.Join(a, "\n") != strings.Join(b, "\n") {
		d.add(pdMeta, fmt.Sprintf("flat logs differ as a multiset: serial %d parallel %d", len(a), len(b)))
	}
	np := func(m map[types.Address]*uint256.Int) string {
		var ks []string
		for k, v := range m {
			ks = append(ks, k.Hex()+"="+v.Hex())
		}
		sort.Strings(ks)
		return strings.Join(ks, ",")
	}
	if a, b := np(s.nopay), np(p.nopay); a != b {
		d.add(pdConsensus, "nopay: serial {"+a+"} parallel {"+b+"}")
	}
	cmpMap := func(cat, what string, a, b map[string]string) {
		for k, v := range a {
			if pv, ok := b[k]; !ok || pv != v {
				if !ok {
					pv = "<absent>"
				}
				d.add(cat, fmt.Sprintf("%s %s: serial {%s} parallel {%s}", what, k, v, pv))
			}
		}
		for k, v := range b {
			if _, ok := a[k]; !ok {
				d.add(cat, fmt.Sprintf("%s %s: serial {<absent>} parallel {%s}", what, k, v))
			}
		}
	}
	for _, name := range pdTables {
		// Change-set tables are dup-sorted: compare whole rows.
		rows := func(o pdOut) map[string]string {
			m := map[string]string{}
			for _, r := range o.tables[name] {
				m[r] = "present"
			}
			return m
		}
		cmpMap(pdDB, name, rows(s), rows(p))
	}
	str := func(m map[types.Address]string) map[string]string {
		o := make(map[string]string, len(m))
		for k, v := range m {
			o[k.Hex()] = v
		}
		return o
	}
	cr := func(m map[types.Address]int) map[string]string {
		o := make(map[string]string, len(m))
		for k := range m {
			o[k.Hex()] = "yes"
		}
		return o
	}
	cmpMap(pdWriter, "account", str(s.rec.acc), str(p.rec.acc))
	cmpMap(pdWriter, "code", str(s.rec.code), str(p.rec.code))
	cmpMap(pdWriter, "slot", s.rec.slot, p.rec.slot)
	cmpMap(pdWriter, "createContract", cr(s.rec.created), cr(p.rec.created))
	so, po := append([]string(nil), s.rec.ops...), append([]string(nil), p.rec.ops...)
	sort.Strings(so)
	sort.Strings(po)
	if strings.Join(so, "\n") != strings.Join(po, "\n") {
		i, j := 0, 0
		for i < len(so) || j < len(po) {
			switch {
			case j >= len(po) || (i < len(so) && so[i] < po[j]):
				d.add(pdOps, "only in serial:   "+so[i])
				i++
			case i >= len(so) || po[j] < so[i]:
				d.add(pdOps, "only in parallel: "+po[j])
				j++
			default:
				i++
				j++
			}
		}
	}
	return d
}

type pdCase struct {
	blk        *block.Block
	txs        []*transaction.Transaction
	applicable bool
	genErr     error
}

// build materialises specs into a block on the world's genesis. The header's
// GasUsed comes from a serial dry run; a list the dry run rejects is a
// generator bug (genErr).
func (w *pdWorld) build(t *testing.T, specs []pdSpec) pdCase {
	parent := w.bc.CurrentBlock().Header().(*block.Header)
	header := w.header(parent)
	txs := w.materialise(t, header, specs)
	var gas uint64
	var genErr error
	require.NoError(t, w.bc.ChainDB.View(context.Background(), func(tx kv.Tx) error {
		ibs := state.New(state.NewPlainStateReader(tx))
		if err := ProcessExecutionBlockStart(header.ParentBeaconRoot, w.cfg, ibs, header, coreTFakerEngine{}); err != nil {
			genErr = err
			return nil
		}
		gp := new(common.GasPool)
		gp.AddGas(header.GasLimit)
		hf := func(uint64) types.Hash { return types.Hash{} }
		for i, txn := range txs {
			ibs.Prepare(txn.Hash(), types.Hash{}, i)
			if _, _, err := ApplyTransaction(w.cfg, hf, coreTFakerEngine{}, nil, gp, ibs, state.NewNoopWriter(), header, txn, &gas, vm2.Config{}); err != nil {
				genErr = fmt.Errorf("tx %d (%s): %w", i, specs[i], err)
				return nil
			}
		}
		return nil
	}))
	header.GasUsed = gas
	blk := block.NewBlockFromReceipt(header, txs, nil, nil, nil).(*block.Block)
	proc := NewStateProcessor(w.cfg, w.bc, coreTFakerEngine{})
	return pdCase{blk: blk, txs: txs, applicable: proc.ParallelApplicable(blk), genErr: genErr}
}

func (w *pdWorld) check(t *testing.T, specs []pdSpec) (pdCase, pdDiffs, [2]bool) {
	c := w.build(t, specs)
	if c.genErr != nil {
		return c, nil, [2]bool{}
	}
	s, p := w.run(t, c.blk, false), w.run(t, c.blk, true)
	return c, pdDiff(s, p), [2]bool{pdLogsInOrder(s.logs), pdLogsInOrder(p.logs)}
}

// pdLogsInOrder reports whether a flat log list is in block order.
func pdLogsInOrder(ls []*block.Log) bool {
	for i := 1; i < len(ls); i++ {
		if ls[i].TxIndex < ls[i-1].TxIndex {
			return false
		}
	}
	return true
}

// pdWorst is the most severe category present (or "").
func pdWorst(d pdDiffs) string {
	for _, c := range pdCategories {
		if len(d[c]) > 0 {
			return c
		}
	}
	return ""
}

// shrink removes specs one at a time while the block still runs on the
// parallel path and still shows a difference of category cat.
func (w *pdWorld) shrink(t *testing.T, specs []pdSpec, cat string) []pdSpec {
	cur := append([]pdSpec(nil), specs...)
	for changed := true; changed; {
		changed = false
		for i := 0; i < len(cur) && len(cur) > 5; i++ {
			cand := append(append([]pdSpec(nil), cur[:i]...), cur[i+1:]...)
			c, d, _ := w.check(t, cand)
			if c.genErr == nil && c.applicable && len(d[cat]) > 0 {
				cur, changed = cand, true
				i--
			}
		}
	}
	return cur
}

func pdEnvInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

var pdDetach = os.Getenv("N42_PDIFF_DETACH") == "1"

// pdShape: N42_PDIFF_SHAPE=transfers generates plain EOA transfers only.
var pdShape = os.Getenv("N42_PDIFF_SHAPE")

func TestParallelRandomDiff(t *testing.T) {
	seeds := pdEnvInt("N42_PDIFF_SEEDS", 40)
	seed0 := pdEnvInt("N42_PDIFF_SEED0", 1)
	maxTx := pdEnvInt("N42_PDIFF_MAXTX", 60)
	// Categories that fail the test; the others are logged.
	failOn := map[string]bool{pdConsensus: true, pdDB: true, pdBothErr: true}
	if v := os.Getenv("N42_PDIFF_FAIL"); v != "" {
		failOn = map[string]bool{}
		for _, c := range strings.Split(v, ",") {
			failOn[c] = true
		}
	}
	shrinkMax := pdEnvInt("N42_PDIFF_SHRINK", 3) // minimal repros per category
	verbose := os.Getenv("N42_PDIFF_VERBOSE") == "1"
	configs := []string{"shanghai", "osaka", "osaka-collector", "osaka-netchange", "cancun-netchange", "osaka-touched"}
	if c := os.Getenv("N42_PDIFF_CONFIG"); c != "" && c != "all" {
		configs = strings.Split(c, ",")
	}
	for _, name := range configs {
		t.Run(name, func(t *testing.T) {
			w := pdNewWorld(t, name)
			var applicable, fallback, genErrs, txTotal, serialLogOrder, parallelLogOrder int
			byCat := map[string][]int{}
			shrunk := map[string]int{}
			rerun0 := parallelFeeReruns.Load()
			fast0, direct0, plan0 := fastTransfers.Load(), directTransfers.Load(), planTransfers.Load()
			lu0, ld0, lc0, lm0 := TransferLanesStats()
			kinds := map[string]int{}
			for seed := seed0; seed < seed0+seeds; seed++ {
				rng := rand.New(rand.NewSource(int64(seed)))
				specs := w.randomSpecs(rng, maxTx)
				c, d, order := w.check(t, specs)
				if c.genErr != nil {
					genErrs++
					t.Logf("seed %d: generator produced an invalid block: %v", seed, c.genErr)
					continue
				}
				txTotal += len(specs)
				for _, s := range specs {
					kinds[strings.SplitN(s.comment, "(", 2)[0]]++
				}
				if c.applicable {
					applicable++
				} else {
					fallback++
				}
				if !order[0] {
					serialLogOrder++
				}
				if !order[1] {
					parallelLogOrder++
				}
				for _, cat := range pdCategories {
					if len(d[cat]) > 0 {
						byCat[cat] = append(byCat[cat], seed)
					}
				}
				worst := pdWorst(d)
				if worst == "" {
					continue
				}
				msg := fmt.Sprintf("seed %d (%s, %d txs, parallel path %v): %s", seed, name, len(specs), c.applicable, d)
				if failOn[worst] {
					t.Error(msg)
				} else if verbose {
					t.Log(msg)
				}
				// One minimal repro per category, up to shrinkMax per category.
				for _, cat := range pdCategories {
					if len(d[cat]) == 0 || cat == pdBothErr || !c.applicable || shrunk[cat] >= shrinkMax || (!failOn[cat] && !verbose && shrunk[cat] >= 1) {
						continue
					}
					shrunk[cat]++
					min := w.shrink(t, specs, cat)
					mc, md, _ := w.check(t, min)
					if os.Getenv("N42_PDIFF_DUMP") == "1" && mc.genErr == nil {
						for _, par := range []bool{false, true} {
							o := w.run(t, mc.blk, par)
							var st []string
							for _, r := range o.rc {
								st = append(st, fmt.Sprintf("status=%d gas=%d", r.Status, r.GasUsed))
							}
							t.Logf("  dump parallel=%v root=%x receipts=%v\n    ops in order:\n      %s", par, o.root, st, strings.Join(o.rec.ops, "\n      "))
						}
					}
					var lines []string
					for i, s := range min {
						lines = append(lines, fmt.Sprintf("    tx %d: %s", i, s))
					}
					t.Logf("seed %d minimal for [%s] (%d txs):\n%s\n  differences:%s", seed, cat, len(min), strings.Join(lines, "\n"), md)
				}
			}
			t.Logf("SUMMARY %s: seeds %d..%d, %d txs, %d blocks on the parallel path, %d serial fallback, %d fee reruns, %d invalid (generator); seeds with differences by category: consensus %d, db %d, writer %d, meta %d, ops %d, both rejected %d; flat logs out of block order: serial %d, parallel %d; kinds %v",
				name, seed0, seed0+seeds-1, txTotal, applicable, fallback, parallelFeeReruns.Load()-rerun0, genErrs,
				len(byCat[pdConsensus]), len(byCat[pdDB]), len(byCat[pdWriter]), len(byCat[pdMeta]), len(byCat[pdOps]), len(byCat[pdBothErr]),
				serialLogOrder, parallelLogOrder, kinds)
			lu, ld, lc, lm := TransferLanesStats()
			t.Logf("PATHS %s: transfers fast %d direct %d plan %d; lanes used %d declined %d checked %d mismatches %d",
				name, fastTransfers.Load()-fast0, directTransfers.Load()-direct0, planTransfers.Load()-plan0, lu-lu0, ld-ld0, lc-lc0, lm-lm0)
			for _, cat := range pdCategories {
				if len(byCat[cat]) > 0 {
					t.Logf("SEEDS %s [%s]: %v", name, cat, byCat[cat])
				}
			}
			require.Zero(t, genErrs, "generator produced invalid blocks")
			// Blocks under rules the parallel path does not support run
			// serial on both sides; under the others most must not.
			if name == "shanghai" || name == "osaka" {
				require.Zero(t, applicable, "blocks under unsupported rules took the parallel path")
			} else if seeds >= 20 { // a few seeds may all fall back
				require.Greater(t, applicable, fallback, "too few blocks took the parallel path")
			}
		})
	}
}
