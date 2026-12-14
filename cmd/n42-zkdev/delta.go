package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"sort"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// v1 is restricted to EOA transfers to 0x1234 and a single audited Paris
// bytecode. No BLOCKHASH, DIFFICULTY, SELFDESTRUCT or nested external calls.
// SHA256(solc 0.8.19 --evm-version paris --optimize --metadata-hash none).
const initSHA = "0f0b952b97525b85ddfed7374400df51df529b3254e3b32b57826f6cc53533c7"
const runtimeSHA = "2744ef166974ad6e6a8b6f064208f823356af28cc64725001af3836394b0832b"

func digest(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

type slot struct{ Key, Value types.Hash }
type change struct {
	Address           types.Address
	Nonce             uint64
	Balance, CodeHash types.Hash
	Code              []byte
	Slots             []slot
}

type snapshot struct {
	accounts map[types.Address]*account.StateAccount
	storage  map[types.Address]map[types.Hash]*uint256.Int
}

func readState(tx kv.Tx) (snapshot, error) {
	a, v, e := commitment.ParisPlainState(tx)
	return snapshot{a, v}, e
}

func (old snapshot) diff(tx kv.Tx) ([]change, error) {
	now, e := readState(tx)
	if e != nil {
		return nil, e
	}
	for a := range old.accounts {
		if now.accounts[a] == nil {
			return nil, errors.New("account deletion outside v1")
		}
	}
	var out []change
	for a, v := range now.accounts {
		prev := old.accounts[a]
		d := change{Address: a, Nonce: v.Nonce, Balance: v.Balance.Bytes32(), CodeHash: v.CodeHash}
		if !v.IsEmptyCodeHash() && (prev == nil || prev.CodeHash != v.CodeHash) {
			code, e := state.NewPlainStateReader(tx).ReadAccountCode(a, v.CodeHash)
			if e != nil {
				return nil, e
			}
			if crypto.Keccak256Hash(code) != v.CodeHash || digest(code) != runtimeSHA {
				return nil, errors.New("unapproved bytecode")
			}
			d.Code = bytes.Clone(code)
		}
		for k, val := range now.storage[a] {
			if before := old.storage[a][k]; before == nil || !before.Eq(val) {
				d.Slots = append(d.Slots, slot{k, val.Bytes32()})
			}
		}
		for k := range old.storage[a] {
			if now.storage[a][k] == nil {
				d.Slots = append(d.Slots, slot{Key: k})
			}
		}
		if prev != nil && prev.Equals(v) && len(d.Slots) == 0 {
			continue
		}
		sort.Slice(d.Slots, func(i, j int) bool { return bytes.Compare(d.Slots[i].Key[:], d.Slots[j].Key[:]) < 0 })
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].Address[:], out[j].Address[:]) < 0 })
	return out, nil
}

func (old snapshot) allow(b *block.Block, from types.Address, tx kv.Tx) error {
	if b.Coinbase() != from {
		return errors.New("coinbase")
	}
	sender := old.accounts[from]
	if sender == nil || !sender.IsEmptyCodeHash() {
		return errors.New("funded EOA missing")
	}
	for i, t := range b.Transactions() {
		if t.Nonce() != sender.Nonce+uint64(i) || t.From() == nil || *t.From() != from {
			return errors.New("transaction order or sender")
		}
		to := t.To()
		switch {
		case to == nil:
			if digest(t.Data()) != initSHA || !t.Value().IsZero() {
				return errors.New("unsupported creation")
			}
		case *to == types.HexToAddress("0x0000000000000000000000000000000000001234"):
			if len(t.Data()) != 0 {
				return errors.New("EOA data")
			}
			if acc := old.accounts[*to]; acc != nil && !acc.IsEmptyCodeHash() {
				return errors.New("EOA code")
			}
		default:
			acc := old.accounts[*to]
			if acc == nil || !t.Value().IsZero() {
				return errors.New("unsupported destination")
			}
			code, e := state.NewPlainStateReader(tx).ReadAccountCode(*to, acc.CodeHash)
			if e != nil || digest(code) != runtimeSHA || crypto.Keccak256Hash(code) != acc.CodeHash {
				return errors.New("unsupported contract")
			}
		}
	}
	return nil
}

func (old snapshot) apply(tx kv.RwTx, n uint64, diff []change) error {
	writer := state.NewPlainStateWriter(tx, tx, n)
	for i, d := range diff {
		a := d.Address
		if i > 0 && bytes.Compare(diff[i-1].Address[:], a[:]) >= 0 {
			return errors.New("address order")
		}
		orig := old.accounts[a]
		v := account.NewAccount()
		v.Initialised = true
		v.Balance.SetBytes(d.Balance[:])
		v.Nonce = d.Nonce
		v.CodeHash = d.CodeHash
		if v.IsEmptyCodeHash() && v.Nonce == 0 && v.Balance.IsZero() {
			return errors.New("empty account")
		}
		if len(d.Code) > 0 {
			if digest(d.Code) != runtimeSHA || crypto.Keccak256Hash(d.Code) != d.CodeHash || orig != nil {
				return errors.New("code hash or overwrite")
			}
			if e := writer.CreateContract(a); e != nil {
				return e
			}
			if e := writer.UpdateAccountCode(a, d.CodeHash, d.Code); e != nil {
				return e
			}
		} else if orig == nil && !v.IsEmptyCodeHash() || orig != nil && orig.CodeHash != v.CodeHash {
			return errors.New("missing code or code deletion")
		}
		if orig == nil {
			zero := account.NewAccount()
			orig = &zero
		}
		for j, x := range d.Slots {
			if j > 0 && bytes.Compare(d.Slots[j-1].Key[:], x.Key[:]) >= 0 {
				return errors.New("slot order")
			}
			if v.IsEmptyCodeHash() || x.Key != (types.Hash{}) {
				return errors.New("unsupported slot")
			}
			before := old.storage[a][x.Key]
			if before == nil {
				before = new(uint256.Int)
			}
			val := new(uint256.Int).SetBytes(x.Value[:])
			if before.Eq(val) {
				return errors.New("unchanged slot")
			}
			if e := writer.WriteAccountStorage(a, x.Key, *before, *val); e != nil {
				return e
			}
		}
		if e := writer.UpdateAccountData(a, orig, &v); e != nil {
			return e
		}
	}
	if e := writer.WriteChangeSets(); e != nil {
		return e
	}
	if e := writer.WriteHistory(); e != nil {
		return e
	}
	canonical, e := old.diff(tx)
	if e != nil {
		return e
	}
	if !bytes.Equal(encode(canonical), encode(diff)) {
		return errors.New("nonminimal or conflicting delta")
	}
	return nil
}

type event struct {
	Address types.Address
	Topics  []types.Hash
	Data    []byte
}

type result struct {
	Status, Cumulative uint64
	Logs               []event
}

func pack(rs block.Receipts) []result {
	var out []result
	for _, r := range rs {
		v := result{Status: r.Status, Cumulative: r.CumulativeGasUsed}
		for _, l := range r.Logs {
			v.Logs = append(v.Logs, event{l.Address, l.Topics, l.Data})
		}
		out = append(out, v)
	}
	return out
}

func unpack(b *block.Block, raw []result) (block.Receipts, error) {
	if len(raw) != len(b.Transactions()) {
		return nil, errors.New("receipt count")
	}
	var rs block.Receipts
	var gas uint64
	var index uint
	for i, v := range raw {
		t := b.Transactions()[i]
		if v.Status > 1 || v.Cumulative <= gas || v.Cumulative-gas > t.Gas() || v.Status == 0 && len(v.Logs) != 0 {
			return nil, errors.New("invalid receipt")
		}
		r := &block.Receipt{Status: v.Status, CumulativeGasUsed: v.Cumulative, GasUsed: v.Cumulative - gas, TxHash: t.Hash(), BlockHash: b.Hash(), BlockNumber: b.Number64(), TransactionIndex: uint(i)}
		if t.To() == nil {
			r.ContractAddress = crypto.CreateAddress(*t.From(), t.Nonce())
		}
		for _, l := range v.Logs {
			if len(l.Topics) > 4 {
				return nil, errors.New("too many topics")
			}
			r.Logs = append(r.Logs, &block.Log{Address: l.Address, Topics: l.Topics, Data: l.Data, BlockNumber: b.Number64(), BlockHash: b.Hash(), TxHash: t.Hash(), TxIndex: uint(i), Index: index})
			index++
		}
		gas = v.Cumulative
		r.Bloom = block.CreateBloom(block.Receipts{r})
		rs = append(rs, r)
	}
	return rs, nil
}
