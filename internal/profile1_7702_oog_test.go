package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"
)

// The n42-p1-7702-oog/1 vector of n42-rs: a type-4 transaction on chain 94
// whose gas limit is exactly the intrinsic cost. Its single valid
// authorization's runtime charge runs out of gas, so the top frame halts and
// the delegation is rolled back. The contrast case (500k gas) applies it; one
// gas under the intrinsic cost is refused.
//
// Genesis: the vector names the secret chain-94 genesis; it is not used. The
// Profile-1 standard genesis is loaded, its chainId set to 94 and the
// vector's pre-state added to the alloc.

const p17702OOGFile = "testdata/profile1/vectors/P1_7702_OOG/p1_7702_oog_vector.json"
const p17702OOGSHA = "ddd46cf5fd546feb5ddc5afa2d9ce7911fa8daa82b61bb39aa224434174a0f3c"

type p17702Acct struct {
	Balance string        `json:"balance"`
	Code    hexutil.Bytes `json:"code"`
	Nonce   uint64        `json:"nonce"`
}

type p17702Case struct {
	GasLimit uint64                       `json:"gasLimit"`
	GasUsed  uint64                       `json:"gasUsed"`
	Hash     types.Hash                   `json:"hash"`
	Logs     int                          `json:"logs"`
	Post     map[types.Address]p17702Acct `json:"post"`
	Raw      hexutil.Bytes                `json:"raw"`
	Status   uint64                       `json:"status"`
	// Block is new in format /2: one block holding the transaction alone.
	Block struct {
		GasUsed        uint64     `json:"gasUsed"`
		ReceiptsRoot   types.Hash `json:"receiptsRoot"`
		RegularGasUsed uint64     `json:"regularGasUsed"`
		StateGasUsed   uint64     `json:"stateGasUsed"`
	} `json:"block"`
}

type p17702Vec struct {
	Format string `json:"format"`
	Env    struct {
		BaseFee       uint64        `json:"baseFee"`
		Coinbase      types.Address `json:"coinbase"`
		ExcessBlobGas uint64        `json:"excessBlobGas"`
		GasLimit      uint64        `json:"gasLimit"`
		Number        uint64        `json:"number"`
		BeaconRoot    types.Hash    `json:"parentBeaconRoot"`
		Timestamp     uint64        `json:"timestamp"`
	} `json:"env"`
	Expected     p17702Case `json:"expected"`
	Contrast     p17702Case `json:"contrast"`
	IntrinsicGas uint64     `json:"intrinsicGas"`
	Under        struct {
		GasLimit uint64        `json:"gasLimit"`
		Raw      hexutil.Bytes `json:"raw"`
		Refused  string        `json:"refused"`
	} `json:"oneUnderIntrinsic"`
	Pre map[types.Address]p17702Acct `json:"pre"`
	Tx  struct {
		AuthorizationList []struct {
			Address   types.Address `json:"address"`
			Authority types.Address `json:"authority"`
		} `json:"authorizationList"`
		Sender types.Address `json:"sender"`
		To     types.Address `json:"to"`
	} `json:"tx"`
}

func loadP17702OOG(t *testing.T) *p17702Vec {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(p17702OOGFile))
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != p17702OOGSHA {
		t.Fatalf("vector file sha256 %x, want %s", sum, p17702OOGSHA)
	}
	v := new(p17702Vec)
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
	if v.Format != "n42-p1-7702-oog/2" {
		t.Fatalf("format %q", v.Format)
	}
	return v
}

// p17702Result is what one block with the vector transaction produced.
type p17702Result struct {
	receipt *block.Receipt
	gasUsed uint64 // block gas
	// EIP-8037 block counters: execution and state gas.
	execGas, stateGas uint64
	// Post state after the transaction, before the block-end system calls
	// and the reward (the vector's executor runs neither).
	post map[types.Address]p17702Acct
	// Post state after the whole block, committed.
	postBlock    map[types.Address]p17702Acct
	root         types.Hash
	receiptsRoot types.Hash
}

func p17702Account(ibs *state.IntraBlockState, a types.Address) p17702Acct {
	return p17702Acct{Balance: hexutil.EncodeBig(ibs.GetBalance(a).ToBig()), Code: ibs.GetCode(a), Nonce: ibs.GetNonce(a)}
}

// runP17702 executes raw as the only transaction of a block on the chain-94
// Profile-1 genesis, through the same path as the P1 block runner:
// 4788/2935, ApplyTransaction, 7002/7251, reward, QMDB root.
func runP17702(t *testing.T, v *p17702Vec, raw []byte, want types.Hash) (*p17702Result, error) {
	t.Helper()
	g, err := loadProfile1Genesis(t, filepath.Join(profile1Dir, profile1StandardFile))
	if err != nil {
		t.Fatal(err)
	}
	g.Config.ChainID = big.NewInt(94)
	for addr, a := range v.Pre {
		g.Alloc[addr] = conf.GenesisAccount{Balance: a.Balance, Code: a.Code, Nonce: a.Nonce}
	}
	r, _ := newV3RunnerFrom(t, g)
	tx, err := transaction.DecodeEthereumTransaction(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if tx.Hash() != want {
		t.Errorf("tx hash %s, vector %s", tx.Hash(), want)
	}
	beacon := v.Env.BeaconRoot
	header := &block.Header{
		ParentHash:       r.parent.Hash(),
		Coinbase:         v.Env.Coinbase,
		Number:           uint256.NewInt(v.Env.Number),
		GasLimit:         v.Env.GasLimit,
		Time:             v.Env.Timestamp,
		BaseFee:          uint256.NewInt(v.Env.BaseFee),
		Difficulty:       uint256.NewInt(0),
		ParentBeaconRoot: &beacon,
	}
	ibs := state.New(state.NewPlainStateReader(r.tx))
	ibs.SetRootComputer(r.rc)
	ibs.ApplyUnchangedAccountRule(r.cfg, header.Time)
	if err := ProcessExecutionBlockStart(header.ParentBeaconRoot, r.cfg, ibs, header, nil); err != nil {
		t.Fatal(err)
	}
	accts := []types.Address{v.Env.Coinbase, v.Tx.Sender}
	for _, a := range v.Tx.AuthorizationList {
		accts = append(accts, a.Authority)
	}
	before := map[types.Address]p17702Acct{}
	for _, a := range accts {
		before[a] = p17702Account(ibs, a)
	}
	gp := new(common.GasPool).AddGas(header.GasLimit)
	var usedGas uint64
	coinbase := header.Coinbase
	ibs.Prepare(tx.Hash(), types.Hash{}, 0)
	rc, _, err := ApplyTransaction(r.cfg, func(uint64) types.Hash { return types.Hash{} }, nil, &coinbase, gp, ibs, state.NewNoopWriter(), header, tx, &usedGas, vm2.Config{})
	if err != nil {
		return nil, err
	}
	out := &p17702Result{receipt: rc, post: map[types.Address]p17702Acct{}, postBlock: map[types.Address]p17702Acct{}}
	for _, a := range accts {
		out.post[a] = p17702Account(ibs, a)
	}
	// The block-start system calls must not have touched the vector accounts.
	for a, b := range before {
		if a != v.Env.Coinbase && (b.Nonce != v.Pre[a].Nonce || len(b.Code) != len(v.Pre[a].Code)) {
			t.Errorf("%s changed before the transaction: %+v", a, b)
		}
	}
	if _, err := ProcessExecutionBlockEnd([]*block.Receipt{rc}, r.cfg, ibs, header, nil); err != nil {
		t.Fatal(err)
	}
	ibs.AddBalance(coinbase, r.reward)
	ibs.AddBalance(r.faucet, r.reward)
	ibs.ApplyUnchangedAccountRule(r.cfg, header.Time)
	ibs.SetRootComputer(r.rc)
	out.root = ibs.IntermediateRoot()
	out.receiptsRoot = ReceiptsRootFor(r.cfg, header.Number.Uint64(), []*block.Receipt{rc})
	out.gasUsed = HeaderGasUsed(r.cfg, header, gp, rc.CumulativeGasUsed)
	out.execGas, out.stateGas = gp.AmsterdamCounters()
	if err := ibs.CommitBlock(r.cfg.Rules(header.Number.Uint64()), state.NewPlainStateWriter(r.tx, r.tx, header.Number.Uint64())); err != nil {
		t.Fatal(err)
	}
	post := state.New(state.NewPlainStateReader(r.tx))
	for _, a := range accts {
		out.postBlock[a] = p17702Account(post, a)
	}
	return out, nil
}

func checkP17702Case(t *testing.T, name string, c p17702Case, coinbase types.Address, res *p17702Result) {
	t.Helper()
	rc := res.receipt
	report := func(field string, ok bool, got, want any) {
		verdict := "PASS"
		if !ok {
			verdict = "FAIL"
			t.Errorf("%s %s: got %v, want %v", name, field, got, want)
		}
		t.Logf("%s %-28s got=%v want=%v", verdict, name+" "+field, got, want)
	}
	report("status", rc.Status == c.Status, rc.Status, c.Status)
	report("gasUsed", rc.GasUsed == c.GasUsed, rc.GasUsed, c.GasUsed)
	report("cumulativeGasUsed", rc.CumulativeGasUsed == c.GasUsed, rc.CumulativeGasUsed, c.GasUsed)
	report("logs", len(rc.Logs) == c.Logs, len(rc.Logs), c.Logs)
	for a, w := range c.Post {
		g, ok := res.post[a]
		if !ok {
			continue
		}
		report(a.Hex()[:10]+" balance", g.Balance == hexutil.EncodeBig(mustBig(t, w.Balance)), g.Balance, w.Balance)
		report(a.Hex()[:10]+" nonce", g.Nonce == w.Nonce, g.Nonce, w.Nonce)
		report(a.Hex()[:10]+" code", hex.EncodeToString(g.Code) == hex.EncodeToString(w.Code), hexutil.Bytes(g.Code), w.Code)
	}
	if res.execGas+res.stateGas != rc.GasUsed {
		t.Errorf("%s: execution gas %d + state gas %d != gasUsed %d", name, res.execGas, res.stateGas, rc.GasUsed)
	}
	t.Logf("%s execution gas %d, state gas %d", name, res.execGas, res.stateGas)
	report("block gasUsed", res.gasUsed == c.Block.GasUsed, res.gasUsed, c.Block.GasUsed)
	report("block receiptsRoot", res.receiptsRoot == c.Block.ReceiptsRoot, res.receiptsRoot, c.Block.ReceiptsRoot)
	report("block regular gas", res.execGas == c.Block.RegularGasUsed, res.execGas, c.Block.RegularGasUsed)
	report("block state gas", res.stateGas == c.Block.StateGasUsed, res.stateGas, c.Block.StateGasUsed)
	t.Logf("%s qmdb root %s (informational; the vector gives none)", name, res.root)
	for a, g := range res.postBlock {
		t.Logf("%s after block end + reward: %s balance=%s nonce=%d code=%s", name, a, g.Balance, g.Nonce, hexutil.Bytes(g.Code))
		// System calls and the reward must not change the authority or sender.
		if w := res.post[a]; a != coinbase && (g.Balance != w.Balance || g.Nonce != w.Nonce || string(g.Code) != string(w.Code)) {
			t.Errorf("%s %s changed at block end: %+v -> %+v", name, a, w, g)
		}
	}
}

func mustBig(t *testing.T, s string) *big.Int {
	t.Helper()
	b, err := hexutil.DecodeBig(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestProfile17702OOGVector(t *testing.T) {
	v := loadP17702OOG(t)
	if v.Expected.GasLimit != v.IntrinsicGas || v.Under.GasLimit != v.IntrinsicGas-1 {
		t.Fatalf("vector gas limits %d/%d vs intrinsic %d", v.Expected.GasLimit, v.Under.GasLimit, v.IntrinsicGas)
	}

	t.Run("intrinsic", func(t *testing.T) {
		tx, err := transaction.DecodeEthereumTransaction(v.Expected.Raw)
		if err != nil {
			t.Fatal(err)
		}
		hasValue := tx.Value() != nil && !tx.Value().IsZero()
		got, err := IntrinsicGas(tx.Data(), tx.AccessList(), tx.AuthList(), tx.To() == nil, true, true, true, true, true, hasValue, false)
		if err != nil {
			t.Fatal(err)
		}
		if got != v.IntrinsicGas {
			t.Errorf("intrinsic gas %d, vector %d", got, v.IntrinsicGas)
		}
		t.Logf("intrinsic gas %d", got)
	})

	t.Run("oneUnderIntrinsic", func(t *testing.T) {
		tx, err := transaction.DecodeEthereumTransaction(v.Under.Raw)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runP17702(t, v, v.Under.Raw, tx.Hash())
		if !errors.Is(err, ErrIntrinsicGas) {
			t.Fatalf("err = %v, want ErrIntrinsicGas", err)
		}
		t.Logf("state transition refused: %v (n42-rs: %s)", err, v.Under.Refused)
	})

	t.Run("expected", func(t *testing.T) {
		res, err := runP17702(t, v, v.Expected.Raw, v.Expected.Hash)
		if err != nil {
			t.Fatal(err)
		}
		checkP17702Case(t, "expected", v.Expected, v.Env.Coinbase, res)
	})

	t.Run("contrast", func(t *testing.T) {
		res, err := runP17702(t, v, v.Contrast.Raw, v.Contrast.Hash)
		if err != nil {
			t.Fatal(err)
		}
		checkP17702Case(t, "contrast", v.Contrast, v.Env.Coinbase, res)
		auth := v.Tx.AuthorizationList[0]
		want := append([]byte{0xef, 0x01, 0x00}, auth.Address.Bytes()...)
		if got := res.post[auth.Authority].Code; string(got) != string(want) {
			t.Errorf("delegation %x, want %x", got, want)
		}
	})
}
