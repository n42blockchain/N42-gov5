package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// The p1-no-0302-v1 vector file of n42-26: one block on the Profile-1
// standard genesis; 0x0302 must behave as an ordinary empty account, equal to
// its 0x0101 control twin.

const no0302File = "testdata/profile1/vectors/P1_NO_0302/p1_no_0302_vectors.json"
const no0302SHA = "511f2efee8670bd666fb2762bb3482fccbc02fc9edaec84ce6df0ccdfb12410d"

type no0302Log struct {
	Address types.Address `json:"address"`
	Topics  []types.Hash  `json:"topics"`
	Data    hexutil.Bytes `json:"data"`
}

type no0302Tx struct {
	Name     string        `json:"name"`
	Raw      hexutil.Bytes `json:"raw"`
	Hash     types.Hash    `json:"hash"`
	Target   types.Address `json:"target"`
	Expected struct {
		CumulativeGasUsed uint64        `json:"cumulativeGasUsed"`
		ExecutionGas      uint64        `json:"executionGas"`
		StateGas          uint64        `json:"stateGas"`
		GasUsed           uint64        `json:"gasUsed"`
		Status            uint64        `json:"status"`
		ReturnData        hexutil.Bytes `json:"returnData"`
		Logs              []no0302Log   `json:"logs"`
	} `json:"expected"`
}

type no0302Acct struct {
	Address types.Address             `json:"address"`
	Balance string                    `json:"balanceWei"`
	Nonce   uint64                    `json:"nonce"`
	CodeHsh types.Hash                `json:"codeHash"`
	Storage map[types.Hash]types.Hash `json:"storage"`
}

type no0302Vec struct {
	Alloc map[types.Address]struct {
		Balance string        `json:"balance"`
		Code    hexutil.Bytes `json:"code"`
		Nonce   uint64        `json:"nonce"`
	} `json:"allocAdditions"`
	GasUsed uint64 `json:"gasUsed"`
	Header  struct {
		BaseFee    uint64        `json:"baseFeePerGas"`
		Coinbase   types.Address `json:"coinbase"`
		GasLimit   uint64        `json:"gasLimit"`
		Number     uint64        `json:"number"`
		BeaconRoot types.Hash    `json:"parentBeaconBlockRoot"`
		ParentHash types.Hash    `json:"parentHash"`
		PrevRandao types.Hash    `json:"prevRandao"`
		Slot       uint64        `json:"slotNumber"`
		Timestamp  uint64        `json:"timestamp"`
	} `json:"header"`
	Genesis struct {
		Hash types.Hash `json:"genesisHash"`
		Root types.Hash `json:"genesisQmdbStateRoot"`
	} `json:"genesis"`
	PostState  []no0302Acct `json:"postState"`
	QMDBRoot   types.Hash   `json:"qmdbStateRoot"`
	QMDBWrites []struct {
		Key   hexutil.Bytes `json:"key"`
		Value hexutil.Bytes `json:"value"`
	} `json:"qmdbWrites"`
	ReceiptsRoot types.Hash `json:"receiptsRoot"`
	Txs          []no0302Tx `json:"transactions"`
}

func TestProfile1No0302Vectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.FromSlash(no0302File))
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != no0302SHA {
		t.Fatalf("vector file sha256 %x, want %s", sum, no0302SHA)
	}
	var v no0302Vec
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	g, err := loadProfile1Genesis(t, filepath.Join(profile1Dir, profile1StandardFile))
	if err != nil {
		t.Fatal(err)
	}
	for addr, a := range v.Alloc {
		g.Alloc[addr] = conf.GenesisAccount{Balance: a.Balance, Code: a.Code, Nonce: a.Nonce}
	}
	r, groot := newV3RunnerFrom(t, g)
	if groot != v.Genesis.Root {
		t.Errorf("genesis qmdb root %s, vector %s", groot, v.Genesis.Root)
	}
	if r.parent.Hash() != v.Genesis.Hash || r.parent.Hash() != v.Header.ParentHash {
		t.Logf("NOTE genesis hash %s (vector genesisHash %s, header.parentHash %s); alloc additions change the genesis root so the hash is for the plain standard genesis", r.parent.Hash(), v.Genesis.Hash, v.Header.ParentHash)
	}
	if r.coinbase != v.Header.Coinbase {
		t.Errorf("runner coinbase %s, vector %s", r.coinbase, v.Header.Coinbase)
	}
	if r.parent.Time+1 != v.Header.Timestamp {
		t.Errorf("genesis time+1 = %d, vector timestamp %d", r.parent.Time+1, v.Header.Timestamp)
	}
	slot := v.Header.Slot
	prev := v.Header.PrevRandao
	beacon := v.Header.BeaconRoot
	header := &block.Header{
		ParentHash:       r.parent.Hash(),
		Coinbase:         v.Header.Coinbase,
		Number:           uint256.NewInt(v.Header.Number),
		GasLimit:         v.Header.GasLimit,
		Time:             v.Header.Timestamp,
		BaseFee:          uint256.NewInt(v.Header.BaseFee),
		Difficulty:       uint256.NewInt(0),
		MixDigest:        prev,
		ParentBeaconRoot: &beacon,
		SlotNumber:       &slot,
	}
	// Decode the raw transactions; the sender key in the runner is not used.
	rwtx := r.tx
	txs := make([]*transaction.Transaction, len(v.Txs))
	for i, tv := range v.Txs {
		tx, err := transaction.DecodeEthereumTransaction(tv.Raw)
		if err != nil {
			t.Fatalf("tx %d decode: %v", i, err)
		}
		if tx.Hash() != tv.Hash {
			t.Errorf("tx %d hash %s, vector %s", i, tx.Hash(), tv.Hash)
		}
		txs[i] = tx
	}

	// Mirror of v3Runner.execute with per-tx return data captured.
	ibs := state.New(state.NewPlainStateReader(rwtx))
	ibs.SetRootComputer(r.rc)
	ibs.ApplyUnchangedAccountRule(r.cfg, header.Time)
	if err := ProcessExecutionBlockStart(header.ParentBeaconRoot, r.cfg, ibs, header, nil); err != nil {
		t.Fatal(err)
	}
	gp := new(common.GasPool).AddGas(header.GasLimit)
	var usedGas uint64
	hashFn := func(uint64) types.Hash { return types.Hash{} }
	coinbase := header.Coinbase
	receipts := make([]*block.Receipt, 0, len(txs))
	rets := make([][]byte, len(txs))
	for i, tx := range txs {
		ibs.Prepare(tx.Hash(), types.Hash{}, i)
		rc, ret, err := ApplyTransaction(r.cfg, hashFn, nil, &coinbase, gp, ibs, state.NewNoopWriter(), header, tx, &usedGas, vm2.Config{})
		if err != nil {
			t.Fatalf("tx %d: %v", i, err)
		}
		receipts = append(receipts, rc)
		rets[i] = ret
	}
	requests, err := ProcessExecutionBlockEnd(receipts, r.cfg, ibs, header, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = requests
	ibs.AddBalance(coinbase, r.reward)
	ibs.AddBalance(r.faucet, r.reward)
	ibs.ApplyUnchangedAccountRule(r.cfg, header.Time)
	ibs.SetRootComputer(r.rc)
	root := ibs.IntermediateRoot()
	accounts, storage := ibs.LastRootDirtySet()

	// Per transaction.
	var prevCum uint64
	for i, tv := range v.Txs {
		rc := receipts[i]
		e := tv.Expected
		if rc.Status != e.Status {
			t.Errorf("%s: status %d, want %d", tv.Name, rc.Status, e.Status)
		}
		if rc.CumulativeGasUsed != e.CumulativeGasUsed {
			t.Errorf("%s: cumulativeGasUsed %d, want %d", tv.Name, rc.CumulativeGasUsed, e.CumulativeGasUsed)
		}
		if got := rc.CumulativeGasUsed - prevCum; got != e.GasUsed {
			t.Errorf("%s: gasUsed %d, want %d", tv.Name, got, e.GasUsed)
		}
		if rc.GasUsed != e.GasUsed {
			t.Errorf("%s: receipt.GasUsed %d, want %d", tv.Name, rc.GasUsed, e.GasUsed)
		}
		prevCum = rc.CumulativeGasUsed
		if string(rets[i]) != string(e.ReturnData) {
			t.Errorf("%s: returnData %x, want %x", tv.Name, rets[i], []byte(e.ReturnData))
		}
		if len(rc.Logs) != len(e.Logs) {
			t.Errorf("%s: %d logs, want %d", tv.Name, len(rc.Logs), len(e.Logs))
		} else {
			for j, l := range rc.Logs {
				w := e.Logs[j]
				if l.Address != w.Address || string(l.Data) != string(w.Data) || len(l.Topics) != len(w.Topics) {
					t.Errorf("%s: log %d %+v, want %+v", tv.Name, j, l, w)
					continue
				}
				for k := range l.Topics {
					if l.Topics[k] != w.Topics[k] {
						t.Errorf("%s: log %d topic %d %s, want %s", tv.Name, j, k, l.Topics[k], w.Topics[k])
					}
				}
			}
		}
	}
	// executionGas + stateGas == gasUsed is a property of the vector (schema
	// split): gov5 exposes only gasUsed and the block gas, checked below.
	for _, tv := range v.Txs {
		if tv.Expected.ExecutionGas+tv.Expected.StateGas != tv.Expected.GasUsed {
			t.Logf("NOTE %s: executionGas %d + stateGas %d != gasUsed %d", tv.Name, tv.Expected.ExecutionGas, tv.Expected.StateGas, tv.Expected.GasUsed)
		}
	}
	if got := ReceiptsRootFor(r.cfg, header.Number.Uint64(), receipts); got != v.ReceiptsRoot {
		t.Errorf("receiptsRoot %s, want %s", got, v.ReceiptsRoot)
	} else {
		t.Logf("receiptsRoot %s", got)
	}
	t.Logf("gov5 receiptsRoot %s", ReceiptsRootFor(r.cfg, header.Number.Uint64(), receipts))
	if hg := HeaderGasUsed(r.cfg, header, gp, receipts[len(receipts)-1].CumulativeGasUsed); hg != v.GasUsed {
		t.Errorf("block gasUsed %d, want %d", hg, v.GasUsed)
	} else {
		t.Logf("block gasUsed %d", hg)
	}
	if root != v.QMDBRoot {
		t.Errorf("qmdbStateRoot %s, want %s", root, v.QMDBRoot)
	}

	// QMDB write set.
	want := map[string]string{}
	for _, w := range v.QMDBWrites {
		want[hex.EncodeToString(w.Key)] = hex.EncodeToString(w.Value)
	}
	have := map[string]string{}
	for _, op := range v3AccountOps(accounts) {
		if op.Op == "write" {
			have[hex.EncodeToString(op.KeyHash[:])] = hex.EncodeToString(op.QMDBValue)
		} else {
			have[hex.EncodeToString(op.KeyHash[:])] = "delete"
		}
	}
	for _, op := range v3StorageOps(storage) {
		if op.Op == "write" {
			have[hex.EncodeToString(op.KeyHash[:])] = hex.EncodeToString(op.Value[:])
		} else {
			have[hex.EncodeToString(op.KeyHash[:])] = "delete"
		}
	}
	for k, w := range want {
		if h, ok := have[k]; !ok {
			t.Errorf("qmdb write %s missing in gov5 (want %s)", k, w)
		} else if h != w {
			t.Errorf("qmdb write %s = %s, want %s", k, h, w)
		}
	}
	for k, h := range have {
		if _, ok := want[k]; !ok {
			t.Errorf("qmdb write %s = %s only in gov5", k, h)
		}
	}

	// Post state.
	post := state.New(state.NewPlainStateReader(rwtx))
	_ = post
	if err := ibs.CommitBlock(r.cfg.Rules(header.Number.Uint64()), state.NewPlainStateWriter(rwtx, rwtx, header.Number.Uint64())); err != nil {
		t.Fatal(err)
	}
	post = state.New(state.NewPlainStateReader(rwtx))
	for _, a := range v.PostState {
		bal := post.GetBalance(a.Address).Dec()
		if bal != a.Balance {
			t.Errorf("post %s: balance %s, want %s", a.Address, bal, a.Balance)
		}
		if n := post.GetNonce(a.Address); n != a.Nonce {
			t.Errorf("post %s: nonce %d, want %d", a.Address, n, a.Nonce)
		}
		if ch := post.GetCodeHash(a.Address); ch != a.CodeHsh {
			t.Errorf("post %s: codeHash %s, want %s", a.Address, ch, a.CodeHsh)
		}
		for k, w := range a.Storage {
			kk := k
			var got uint256.Int
			post.GetState(a.Address, &kk, &got)
			if got.Bytes32() != [32]byte(w) {
				t.Errorf("post %s slot %s: %x, want %s", a.Address, k, got.Bytes32(), w)
			}
		}
	}

	// Core claim: each 0x0302 case equals its 0x0101 twin.
	n := len(v.Txs) / 2
	for i := 0; i < n; i++ {
		a, b := receipts[i], receipts[i+n]
		if a.Status != b.Status || a.GasUsed != b.GasUsed || string(rets[i]) != string(rets[i+n]) || len(a.Logs) != len(b.Logs) {
			t.Errorf("twin %s vs %s differ: status %d/%d gas %d/%d ret %x/%x logs %d/%d", v.Txs[i].Name, v.Txs[i+n].Name,
				a.Status, b.Status, a.GasUsed, b.GasUsed, rets[i], rets[i+n], len(a.Logs), len(b.Logs))
		}
		t.Logf("twin %-24s == %-22s status=%d gas=%d ret=%x", v.Txs[i].Name, v.Txs[i+n].Name, a.Status, a.GasUsed, rets[i])
	}
}
