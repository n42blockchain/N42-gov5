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
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/modules/state"
)

// Vector V10 of the mixed production standard (Profile 1): EIP-7708 ETH
// transfer logs. One chain from the standard genesis plus the V3 test sender
// and a few pre-deployed contracts; every case is one block executed the way
// a Profile-1 import does (the V3 runner). Per transaction the vector records
// the receipt status, cumulative gas and the full log list; per block the
// receipts root and the QMDB state root. Each transaction also carries the
// transfer logs EIP-7708 (with EIP-8246) requires, and the test fails if
// gov5's logs differ from them.
//
// N42_PROFILE1_VECTORS_UPDATE=1 rewrites testdata/profile1/vectors/V10;
// N42_PROFILE1_VECTORS_MIRROR=<dir> also writes the files to <dir>/V10.

// v10Transfer is one EIP-7708 Transfer log the EIP requires.
type v10Transfer struct {
	From   types.Address `json:"from"`
	To     types.Address `json:"to"`
	Amount string        `json:"amountWei"`
}

type v10Tx struct {
	Description       string        `json:"description"`
	Raw               hexutil.Bytes `json:"raw"`
	Status            uint64        `json:"status"`
	CumulativeGasUsed uint64        `json:"cumulativeGasUsed"`
	Logs              []v2Log       `json:"logs"`
	Expected          []v10Transfer `json:"expectedTransferLogs"`
}

type v10Case struct {
	Case         string         `json:"case"`
	Description  string         `json:"description"`
	Header       v3Header       `json:"header"`
	Txs          []v10Tx        `json:"transactions"`
	ReceiptsRoot types.Hash     `json:"receiptsRoot"`
	StateRoot    types.Hash     `json:"qmdbStateRoot"`
	PostState    []v10PostState `json:"postState,omitempty"`
}

// v10PostState is an account after the block (exists = false: absent from
// state).
type v10PostState struct {
	Address types.Address `json:"address"`
	Exists  bool          `json:"exists"`
	Balance string        `json:"balanceWei,omitempty"`
	Nonce   uint64        `json:"nonce,omitempty"`
	HasCode bool          `json:"hasCode,omitempty"`
}

type v10File struct {
	Vector      string                                `json:"vector"`
	Standard    string                                `json:"standard"`
	Rules       []string                              `json:"rules"`
	Genesis     string                                `json:"genesis"`
	AllocAdded  map[types.Address]conf.GenesisAccount `json:"allocAdditions"`
	Contracts   map[string]types.Address              `json:"contracts"`
	GenesisRoot types.Hash                            `json:"genesisQmdbStateRoot"`
	Cases       []v10Case                             `json:"cases"`
	Notes       []string                              `json:"notes"`
}

// v10CallCode: CALL(gas, addr = calldata[0:32], value = calldata[32:64], no
// args, no return) then STOP.
var v10CallCode = []byte{0x5f, 0x5f, 0x5f, 0x5f, 0x60, 0x20, 0x35, 0x5f, 0x35, 0x5a, 0xf1, 0x00}

// v10RevertCode: CALL(gas, target, 7 wei) then REVERT(0, 0).
func v10RevertCode(target types.Address) []byte {
	code := []byte{0x5f, 0x5f, 0x5f, 0x5f, 0x60, 0x07, 0x73}
	code = append(code, target.Bytes()...)
	return append(code, 0x5a, 0xf1, 0x50, 0x5f, 0x5f, 0xfd)
}

// v10CreateCode: CREATE(value 9, empty initcode), then CREATE2(value 11,
// empty initcode, salt 0), then STOP.
var v10CreateCode = []byte{0x5f, 0x5f, 0x60, 0x09, 0xf0, 0x50, 0x5f, 0x5f, 0x5f, 0x60, 0x0b, 0xf5, 0x50, 0x00}

// v10SelfdestructCode: SELFDESTRUCT(calldata[0:32]).
var v10SelfdestructCode = []byte{0x5f, 0x35, 0xff}

func v10Word(a types.Address) []byte {
	w := make([]byte, 32)
	copy(w[12:], a.Bytes())
	return w
}

func v10CallData(to types.Address, value uint64) []byte {
	data := v10Word(to)
	return append(data, uint256.NewInt(value).PaddedBytes(32)...)
}

func v10T(from, to types.Address, amount *uint256.Int) v10Transfer {
	return v10Transfer{From: from, To: to, Amount: amount.Dec()}
}

// TestProfile1VectorV10 generates and checks the V10 EIP-7708 vector.
func TestProfile1VectorV10(t *testing.T) {
	_, sender := v3Key(t)
	var (
		eoa1   = types.HexToAddress("0x00000000000000000000000000000000000000e1")
		eoa2   = types.HexToAddress("0x00000000000000000000000000000000000000e2")
		eoa3   = types.HexToAddress("0x00000000000000000000000000000000000000e3")
		caller = types.HexToAddress("0x000000000000000000000000000000000000c001")
		maker  = types.HexToAddress("0x000000000000000000000000000000000000c002")
		revert = types.HexToAddress("0x000000000000000000000000000000000000c003")
		sdFull = types.HexToAddress("0x000000000000000000000000000000000000c004")
		sdSelf = types.HexToAddress("0x000000000000000000000000000000000000c005")
		sdZero = types.HexToAddress("0x000000000000000000000000000000000000c006")
	)
	alloc := map[types.Address]conf.GenesisAccount{
		sender: {Balance: v3SenderBalanceWei},
		caller: {Balance: "0x3e8", Code: v10CallCode, Nonce: 1},
		maker:  {Balance: "0x3e8", Code: v10CreateCode, Nonce: 1},
		revert: {Balance: "0x3e8", Code: v10RevertCode(eoa2), Nonce: 1},
		sdFull: {Balance: "0x3e8", Code: v10SelfdestructCode, Nonce: 1},
		sdSelf: {Balance: "0x1f4", Code: v10SelfdestructCode, Nonce: 1},
		sdZero: {Balance: "0x0", Code: v10SelfdestructCode, Nonce: 1},
	}
	r, groot := newV3Runner(t, alloc)

	out := v10File{
		Vector:   "V10",
		Standard: "N42 mixed production standard profile 1; vector V10 (EIP-7708 ETH transfer logs, with EIP-8246 SELFDESTRUCT)",
		Rules: []string{
			"EIP-7708: a log identical to LOG3 is issued for any nonzero-value-transferring transaction to a different account (before any other log of the transaction), any nonzero-value-transferring CALL to a different account, any nonzero-value-transferring SELFDESTRUCT to a different account, and any nonzero-value-transferring CREATE or CREATE2 to the created account, each at the time the value transfer executes.",
			"Log: address 0xfffffffffffffffffffffffffffffffffffffffe; topics [keccak256(\"Transfer(address,address,uint256)\") = 0xddf252ad...b3ef, from (left-padded to 32 bytes), to (left-padded)]; data = amount in wei, 32-byte big-endian.",
			"Excluded: zero-value transfers, priority fees to the coinbase, the base fee burn, withdrawals (here: the A8 rewards). Logs follow the frame that made them: a reverted frame drops its transfer logs with its value transfer.",
			"EIP-8246: SELFDESTRUCT no longer burns. SELFDESTRUCT to self moves no value and emits no log; an account created in the same transaction is reduced at transaction end to a balance-only account (nonce 0, no code, no storage) instead of being deleted.",
		},
		Genesis:     "internal/testdata/profile1/standard_genesis.json",
		AllocAdded:  alloc,
		GenesisRoot: groot,
		Contracts: map[string]types.Address{
			"caller: CALL(gas, calldata[0:32], value calldata[32:64])":          caller,
			"maker: CREATE(value 9, empty initcode); CREATE2(value 11, salt 0)": maker,
			"revert: CALL(gas, 0x..e2, 7 wei); REVERT":                          revert,
			"sdFull: SELFDESTRUCT(calldata[0:32]), balance 1000":                sdFull,
			"sdSelf: SELFDESTRUCT(calldata[0:32]), balance 500":                 sdSelf,
			"sdZero: SELFDESTRUCT(calldata[0:32]), balance 0":                   sdZero,
		},
		Notes: []string{
			"Generated by gov5 TestProfile1VectorV10 (internal/profile1_v10_test.go) with the V3 runner: EIP-4788 and EIP-2935 at block start, the transactions (ApplyTransaction), EIP-7002 and EIP-7251 at block end, the A8 reward, A9 and D5; cases run in order on one chain.",
			"Transactions are signed by the V3 test sender (key = keccak256(\"n42-profile1-vectors-sender\")), dynamic fee, tip 1 gwei, fee cap 2 gwei, base fee 1 gwei.",
			"logs is gov5's receipt log list; expectedTransferLogs is what EIP-7708 requires (the test fails if they differ). receiptsRoot is the B7 root of the block's receipts; qmdbStateRoot the state root after the block.",
		},
	}

	type txc struct {
		desc string
		tx   *transaction.Transaction
		want []v10Transfer
	}
	block := func(name, desc string, txs ...txc) {
		t.Helper()
		list := make([]*transaction.Transaction, len(txs))
		for i, c := range txs {
			list[i] = c.tx
		}
		b := r.run(name, desc, types.Hash{}, list)
		c := v10Case{Case: name, Description: desc, Header: b.Header, StateRoot: b.StateRoot,
			ReceiptsRoot: ReceiptsRootFor(r.cfg, b.Header.Number, r.lastReceipts)}
		for i, rc := range r.lastReceipts {
			logs := []v2Log{}
			for _, l := range rc.Logs {
				logs = append(logs, v2Log{Address: l.Address, Topics: append([]types.Hash{}, l.Topics...), Data: append(hexutil.Bytes{}, l.Data...)})
			}
			want := txs[i].want
			if want == nil {
				want = []v10Transfer{}
			}
			if len(logs) != len(want) {
				t.Errorf("%s tx %d: %d logs, EIP-7708 requires %d: %+v", name, i, len(logs), len(want), logs)
			} else {
				for j, w := range want {
					l := logs[j]
					amount := new(uint256.Int).SetBytes(l.Data)
					if l.Address != vm2.TransferLogAddress || len(l.Topics) != 3 || len(l.Data) != 32 ||
						l.Topics[0] != crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)")) ||
						l.Topics[1] != types.BytesToHash(v10Word(w.From)) || l.Topics[2] != types.BytesToHash(v10Word(w.To)) ||
						amount.Dec() != w.Amount {
						t.Errorf("%s tx %d log %d: %+v, EIP-7708 requires %+v", name, i, j, l, w)
					}
				}
			}
			c.Txs = append(c.Txs, v10Tx{Description: txs[i].desc, Raw: b.Txs[i], Status: rc.Status,
				CumulativeGasUsed: rc.CumulativeGasUsed, Logs: logs, Expected: want})
		}
		out.Cases = append(out.Cases, c)
	}
	const gas = 10_000_000
	u := uint256.NewInt
	oneEther := u(1e18)

	block("1-plain-transfer", "1 ether from the sender to the new EOA 0x..e1: one Transfer log.",
		txc{"sender -> 0x..e1, 1 ether", r.sign(&eoa1, oneEther, gas, nil), []v10Transfer{v10T(sender, eoa1, oneEther)}})

	block("2-zero-value-transfer", "0 wei from the sender to 0x..e1: no log.",
		txc{"sender -> 0x..e1, 0 wei", r.sign(&eoa1, u(0), gas, nil), nil})

	block("3-self-transfer", "1 ether from the sender to itself: not a transfer to a different account, no log.",
		txc{"sender -> sender, 1 ether", r.sign(&sender, oneEther, gas, nil), nil})

	created := crypto.CreateAddress(sender, r.nonce)
	block("4-create-tx-endowment", "A creation transaction with value 2 wei and empty initcode: one log from the sender to the created address.",
		txc{"create, value 2 wei", r.sign(nil, u(2), gas, nil), []v10Transfer{v10T(sender, created, u(2))}})

	made1 := crypto.CreateAddress(maker, 1)
	made2 := crypto.CreateAddress2(maker, [32]byte{}, crypto.Keccak256(nil))
	block("5-create-opcodes-endowment", "A call to maker, which runs CREATE with 9 wei and CREATE2 (salt 0) with 11 wei, both with empty initcode: one log per creation, in execution order.",
		txc{"sender -> maker, 0 wei", r.sign(&maker, u(0), gas, nil), []v10Transfer{v10T(maker, made1, u(9)), v10T(maker, made2, u(11))}})

	block("6-call-value", "CALLs from the caller contract: with value to an EOA (log), with zero value (no log), with value inside a transaction that itself carries value (two logs, the transaction's first), and with value to itself (no log).",
		txc{"caller CALLs 0x..e3 with 5 wei", r.sign(&caller, u(0), gas, v10CallData(eoa3, 5)), []v10Transfer{v10T(caller, eoa3, u(5))}},
		txc{"caller CALLs 0x..e3 with 0 wei", r.sign(&caller, u(0), gas, v10CallData(eoa3, 0)), nil},
		txc{"sender -> caller with 4 wei; caller CALLs 0x..e3 with 5 wei", r.sign(&caller, u(4), gas, v10CallData(eoa3, 5)),
			[]v10Transfer{v10T(sender, caller, u(4)), v10T(caller, eoa3, u(5))}},
		txc{"caller CALLs itself with 5 wei (the inner frame CALLs 0x0 with 0 wei)", r.sign(&caller, u(0), gas, v10CallData(caller, 5)), nil})

	block("7-selfdestruct", "SELFDESTRUCT under EIP-8246: a pre-existing contract sweeping 1000 wei to 0x..e2 (log); a pre-existing contract to itself (no-op, no log); a pre-existing contract with zero balance to 0x..e2 (no log); a contract created in the transaction with 3 wei that self-destructs to 0x..e2 (endowment log then sweep log); and one created with 3 wei that self-destructs to itself (endowment log only, the account stays with its 3 wei).",
		txc{"sdFull SELFDESTRUCT -> 0x..e2", r.sign(&sdFull, u(0), gas, v10Word(eoa2)), []v10Transfer{v10T(sdFull, eoa2, u(1000))}},
		txc{"sdSelf SELFDESTRUCT -> itself", r.sign(&sdSelf, u(0), gas, v10Word(sdSelf)), nil},
		txc{"sdZero SELFDESTRUCT -> 0x..e2 (zero balance)", r.sign(&sdZero, u(0), gas, v10Word(eoa2)), nil},
		func() txc {
			a := crypto.CreateAddress(sender, r.nonce)
			init := append([]byte{0x73}, eoa2.Bytes()...)
			init = append(init, 0xff) // PUSH20 0x..e2 SELFDESTRUCT
			return txc{"create with 3 wei, initcode SELFDESTRUCT -> 0x..e2", r.sign(nil, u(3), gas, init),
				[]v10Transfer{v10T(sender, a, u(3)), v10T(a, eoa2, u(3))}}
		}(),
		func() txc {
			a := crypto.CreateAddress(sender, r.nonce)
			return txc{"create with 3 wei, initcode SELFDESTRUCT -> itself", r.sign(nil, u(3), gas, []byte{0x30, 0xff}),
				[]v10Transfer{v10T(sender, a, u(3))}}
		}())

	sdTo2 := crypto.CreateAddress(sender, r.nonce-2)
	sdToSelf := crypto.CreateAddress(sender, r.nonce-1)
	post := func(want ...v10PostState) {
		t.Helper()
		ibs := state.New(state.NewPlainStateReader(r.tx))
		c := &out.Cases[len(out.Cases)-1]
		for _, w := range want {
			have := v10PostState{Address: w.Address, Exists: ibs.Exist(w.Address)}
			if have.Exists {
				have.Balance, have.Nonce, have.HasCode = ibs.GetBalance(w.Address).Dec(), ibs.GetNonce(w.Address), len(ibs.GetCode(w.Address)) > 0
			}
			if have != w {
				t.Errorf("%s: post state %+v, want %+v", c.Case, have, w)
			}
			c.PostState = append(c.PostState, have)
		}
	}
	post(
		v10PostState{Address: sdFull, Exists: true, Balance: "0", Nonce: 1, HasCode: true},
		v10PostState{Address: sdSelf, Exists: true, Balance: "500", Nonce: 1, HasCode: true},
		v10PostState{Address: sdZero, Exists: true, Balance: "0", Nonce: 1, HasCode: true},
		v10PostState{Address: eoa2, Exists: true, Balance: "1003"},
		v10PostState{Address: sdTo2, Exists: false},
		v10PostState{Address: sdToSelf, Exists: true, Balance: "3"},
	)

	block("8-reverted-frame", "Value transfers inside reverted frames: revert CALLs 0x..e2 with 7 wei then REVERTs. Called directly with 1 wei the transaction fails (status 0, no logs, not even the transaction's own transfer log); called through the caller contract with 3 wei, the inner frame reverts and both its incoming 3-wei log and its 7-wei log are dropped (status 1, no logs).",
		txc{"sender -> revert with 1 wei", r.sign(&revert, u(1), gas, nil), nil},
		txc{"caller CALLs revert with 3 wei", r.sign(&caller, u(0), gas, v10CallData(revert, 3)), nil})
	post(
		v10PostState{Address: revert, Exists: true, Balance: "1000", Nonce: 1, HasCode: true},
		v10PostState{Address: eoa2, Exists: true, Balance: "1003"},
	)

	for _, c := range out.Cases {
		for i, tx := range c.Txs {
			want := uint64(1)
			if c.Case == "8-reverted-frame" && i == 0 {
				want = 0
			}
			if tx.Status != want {
				t.Errorf("%s tx %d: status %d, want %d", c.Case, i, tx.Status, want)
			}
		}
	}
	if t.Failed() {
		return
	}
	writeProfile1Vector(t, "V10", "eip7708_transfer_logs.json", out)
	mirrorProfile1File(t, "V10", "README.md")
}
