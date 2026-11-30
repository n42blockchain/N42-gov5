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

// Vector V10b of the mixed production standard (Profile 1): the EIP-7708 edge
// cases V10 left out (precompile, system address and coinbase recipients,
// reverted frames with several transfers, SELFDESTRUCT to self of contracts
// created in the same transaction). Same chain, runner and format as V10;
// every transaction additionally records gasUsed, and every case records the
// post balances of the accounts involved.
//
// N42_PROFILE1_VECTORS_UPDATE=1 rewrites testdata/profile1/vectors/V10b;
// N42_PROFILE1_VECTORS_MIRROR=<dir> also writes the files to <dir>/V10b.

type v10bTx struct {
	Description       string        `json:"description"`
	Raw               hexutil.Bytes `json:"raw"`
	Status            uint64        `json:"status"`
	GasUsed           uint64        `json:"gasUsed"`
	CumulativeGasUsed uint64        `json:"cumulativeGasUsed"`
	Logs              []v2Log       `json:"logs"`
	Expected          []v10Transfer `json:"expectedTransferLogs"`
}

type v10bCase struct {
	Case         string          `json:"case"`
	Description  string          `json:"description"`
	Expect       []string        `json:"expect"`
	Header       v3Header        `json:"header"`
	Txs          []v10bTx        `json:"transactions"`
	ReceiptsRoot types.Hash      `json:"receiptsRoot"`
	StateRoot    types.Hash      `json:"qmdbStateRoot"`
	PostState    []v10bPostState `json:"postState"`
}

// v10bPostState is an account after the block with every field explicit: for
// an existing account nonce, code (hex; "0x" = empty) and codeHash are always
// present (codeHash of empty code = keccak256("")).
type v10bPostState struct {
	Address  types.Address  `json:"address"`
	Exists   bool           `json:"exists"`
	Balance  string         `json:"balanceWei,omitempty"`
	Nonce    *uint64        `json:"nonce,omitempty"`
	Code     *hexutil.Bytes `json:"code,omitempty"`
	CodeHash *types.Hash    `json:"codeHash,omitempty"`
}

type v10bFile struct {
	Vector      string                                `json:"vector"`
	Standard    string                                `json:"standard"`
	Rules       []string                              `json:"rules"`
	Genesis     string                                `json:"genesis"`
	AllocAdded  map[types.Address]conf.GenesisAccount `json:"allocAdditions"`
	Contracts   map[string]types.Address              `json:"contracts"`
	GenesisRoot types.Hash                            `json:"genesisQmdbStateRoot"`
	Cases       []v10bCase                            `json:"cases"`
	Notes       []string                              `json:"notes"`
}

// v10bCall is the bytecode of CALL(gas, to, value, no args, no return); POP.
func v10bCall(to types.Address, value byte) []byte {
	c := []byte{0x5f, 0x5f, 0x5f, 0x5f, 0x60, value, 0x73}
	c = append(c, to.Bytes()...)
	return append(c, 0x5a, 0xf1, 0x50)
}

func v10bCode(parts ...[]byte) []byte {
	var c []byte
	for _, p := range parts {
		c = append(c, p...)
	}
	return c
}

func TestProfile1VectorV10b(t *testing.T) {
	_, sender := v3Key(t)
	var (
		eoa1    = types.HexToAddress("0x00000000000000000000000000000000000000e1")
		eoa5    = types.HexToAddress("0x00000000000000000000000000000000000000e5")
		eoa6    = types.HexToAddress("0x00000000000000000000000000000000000000e6")
		caller  = types.HexToAddress("0x000000000000000000000000000000000000c001")
		sdSelf  = types.HexToAddress("0x000000000000000000000000000000000000c005")
		nested  = types.HexToAddress("0x000000000000000000000000000000000000c010")
		inner   = types.HexToAddress("0x000000000000000000000000000000000000c011")
		topRev  = types.HexToAddress("0x000000000000000000000000000000000000c012")
		facCode = types.HexToAddress("0x000000000000000000000000000000000000c013")
		facInit = types.HexToAddress("0x000000000000000000000000000000000000c014")
		pre1    = types.HexToAddress("0x0000000000000000000000000000000000000001")
		pre5    = types.HexToAddress("0x0000000000000000000000000000000000000005")
		sysAddr = vm2.TransferLogAddress
	)
	// Factory A: CREATE(value 5) a child whose deployed code is ADDRESS
	// SELFDESTRUCT, then CALL the child (value 0): SELFDESTRUCT to self in the
	// transaction that created it, from deployed code.
	// initcode: PUSH2 0x30ff PUSH0 MSTORE PUSH1 2 PUSH1 30 RETURN
	facACode := []byte{0x69, 0x61, 0x30, 0xff, 0x5f, 0x52, 0x60, 0x02, 0x60, 0x1e, 0xf3, 0x5f, 0x52,
		0x60, 0x0a, 0x60, 0x16, 0x60, 0x05, 0xf0,
		0x5f, 0x5f, 0x5f, 0x5f, 0x5f, 0x85, 0x5a, 0xf1, 0x00}
	// Factory B: CREATE(value 5) a child whose initcode is ADDRESS SELFDESTRUCT:
	// SELFDESTRUCT to self from initcode.
	facBCode := []byte{0x61, 0x30, 0xff, 0x5f, 0x52, 0x60, 0x02, 0x60, 0x1e, 0x60, 0x05, 0xf0, 0x00}
	alloc := map[types.Address]conf.GenesisAccount{
		sender:  {Balance: v3SenderBalanceWei},
		caller:  {Balance: "0x3e8", Code: v10CallCode, Nonce: 1},
		sdSelf:  {Balance: "0x1f4", Code: v10SelfdestructCode, Nonce: 1},
		inner:   {Balance: "0x3e8", Code: v10RevertCode(eoa6), Nonce: 1},
		nested:  {Balance: "0x3e8", Code: v10bCode(v10bCall(eoa5, 2), v10bCall(inner, 3), v10bCall(eoa5, 4), []byte{0x00}), Nonce: 1},
		topRev:  {Balance: "0x3e8", Code: v10bCode(v10bCall(eoa5, 2), v10bCall(eoa6, 3), []byte{0x5f, 0x5f, 0xfd}), Nonce: 1},
		facCode: {Balance: "0x3e8", Code: facACode, Nonce: 1},
		facInit: {Balance: "0x3e8", Code: facBCode, Nonce: 1},
	}
	r, groot := newV3Runner(t, alloc)
	coinbase := r.coinbase

	out := v10bFile{
		Vector:   "V10b",
		Standard: "N42 mixed production standard profile 1; vector V10b (EIP-7708 edge cases: precompile, system address and coinbase recipients, reverted frames, SELFDESTRUCT to self)",
		Rules: []string{
			"EIP-7708 (Last Call): a LOG3 Transfer log from 0xff..fe is issued for any nonzero-value transfer by a transaction, CALL, SELFDESTRUCT or CREATE/CREATE2 to a different account, when the transfer executes. The EIP text has no exception for the recipient: precompiles, the system address and the coinbase are ordinary recipients (its Test Cases list names 'transfers to special-purpose addresses' as covered, with no special rule).",
			"Excluded by the EIP: zero-value transfers, transfers to self, priority fees to the coinbase, the base fee burn, withdrawals. A reverted frame drops its logs with its state.",
			"EIP-8246: SELFDESTRUCT to self moves nothing (no log, balance unchanged); an account created in the same transaction and marked for selfdestruction is, at transaction finalization, reset to nonce 0, no code, no storage, balance kept (deleted only if the balance is 0).",
		},
		Genesis:     "internal/testdata/profile1/standard_genesis.json",
		AllocAdded:  alloc,
		GenesisRoot: groot,
		Contracts: map[string]types.Address{
			"caller: CALL(gas, calldata[0:32], value calldata[32:64])":                       caller,
			"sdSelf: SELFDESTRUCT(calldata[0:32]), balance 500":                              sdSelf,
			"nested: CALL e5 2 wei; CALL inner 3 wei; CALL e5 4 wei; STOP":                   nested,
			"inner: CALL e6 7 wei; REVERT":                                                   inner,
			"topRev: CALL e5 2 wei; CALL e6 3 wei; REVERT":                                   topRev,
			"facCode: CREATE(5 wei, child runtime = ADDRESS SELFDESTRUCT); CALL child 0 wei": facCode,
			"facInit: CREATE(5 wei, child initcode = ADDRESS SELFDESTRUCT)":                  facInit,
		},
		Notes: []string{
			"Generated by gov5 TestProfile1VectorV10b (internal/profile1_v10b_test.go) with the V3 runner, exactly as V10; cases run in order on one chain. The coinbase is the header coinbase (the first HotStuff validator).",
			"expect lists what the EIPs require; the test asserts expectedTransferLogs (address, topics, data, order), status and postState. gasUsed and the receipts/state roots are recorded from gov5, not derived from the EIP.",
			"Transactions: V3 test sender, dynamic fee, tip 1 gwei, fee cap 2 gwei, base fee 1 gwei, so every transaction pays a priority fee to the coinbase; no case shows a fee log.",
		},
	}

	type txc struct {
		desc   string
		tx     *transaction.Transaction
		want   []v10Transfer
		status uint64
	}
	type pc struct {
		addr    types.Address
		balance string // "" = record only
		exists  bool
		nonce   uint64
		code    bool
	}
	block := func(name, desc string, expect []string, post []pc, txs ...txc) {
		t.Helper()
		list := make([]*transaction.Transaction, len(txs))
		for i, c := range txs {
			list[i] = c.tx
		}
		b := r.run(name, desc, types.Hash{}, list)
		c := v10bCase{Case: name, Description: desc, Expect: expect, Header: b.Header, StateRoot: b.StateRoot,
			ReceiptsRoot: ReceiptsRootFor(r.cfg, b.Header.Number, r.lastReceipts)}
		var prev uint64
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
			if rc.Status != txs[i].status {
				t.Errorf("%s tx %d: status %d, want %d", name, i, rc.Status, txs[i].status)
			}
			c.Txs = append(c.Txs, v10bTx{Description: txs[i].desc, Raw: b.Txs[i], Status: rc.Status,
				GasUsed: rc.CumulativeGasUsed - prev, CumulativeGasUsed: rc.CumulativeGasUsed, Logs: logs, Expected: want})
			prev = rc.CumulativeGasUsed
		}
		ibs := state.New(state.NewPlainStateReader(r.tx))
		for _, w := range post {
			have := v10bPostState{Address: w.addr, Exists: ibs.Exist(w.addr)}
			if have.Exists {
				nonce, code, hash := ibs.GetNonce(w.addr), hexutil.Bytes(append([]byte{}, ibs.GetCode(w.addr)...)), ibs.GetCodeHash(w.addr)
				have.Balance, have.Nonce, have.Code, have.CodeHash = ibs.GetBalance(w.addr).Dec(), &nonce, &code, &hash
			}
			if w.balance != "" || !w.exists {
				bad := have.Exists != w.exists
				if have.Exists && !bad {
					bad = have.Balance != w.balance || *have.Nonce != w.nonce || (len(*have.Code) > 0) != w.code ||
						(!w.code && *have.CodeHash != crypto.Keccak256Hash(nil))
				}
				if bad {
					t.Errorf("%s: post state %+v, want %+v", name, have, w)
				}
			}
			c.PostState = append(c.PostState, have)
		}
		out.Cases = append(out.Cases, c)
	}
	const gas = 10_000_000
	u := uint256.NewInt
	T := v10T

	block("1-precompile-recipients",
		"Nonzero value sent to precompiles 0x01 (ecrecover) and 0x05 (modexp), empty input: through the caller contract (CALL) and directly (transaction).",
		[]string{
			"EIP-7708 has no precompile exception: each nonzero-value transfer to a different account, precompile or not, emits one Transfer log.",
			"tx 0: 1 log caller -> 0x01 (3 wei). tx 1: 1 log caller -> 0x05 (4 wei). tx 2: 1 log sender -> 0x01 (5 wei).",
			"status 1 for all; 0x01 ends with 8 wei, 0x05 with 4 wei.",
		},
		[]pc{{pre1, "8", true, 0, false}, {pre5, "4", true, 0, false}},
		txc{"caller CALLs 0x01 with 3 wei", r.sign(&caller, u(0), gas, v10CallData(pre1, 3)), []v10Transfer{T(caller, pre1, u(3))}, 1},
		txc{"caller CALLs 0x05 with 4 wei", r.sign(&caller, u(0), gas, v10CallData(pre5, 4)), []v10Transfer{T(caller, pre5, u(4))}, 1},
		txc{"sender -> 0x01 with 5 wei", r.sign(&pre1, u(5), gas, nil), []v10Transfer{T(sender, pre1, u(5))}, 1})

	block("2-system-address-recipient",
		"Nonzero value sent to the system address 0xff..fe, the address that emits the EIP-7708 logs: through the caller contract and directly.",
		[]string{
			"The system address is a different account from the sender: each nonzero-value transfer to it emits a Transfer log whose topics[2] is 0xff..fe (the log's own emitter address).",
			"tx 0: 1 log caller -> 0xff..fe (6 wei). tx 1: 1 log sender -> 0xff..fe (7 wei). status 1; 0xff..fe ends with 13 wei.",
		},
		[]pc{{sysAddr, "13", true, 0, false}},
		txc{"caller CALLs 0xff..fe with 6 wei", r.sign(&caller, u(0), gas, v10CallData(sysAddr, 6)), []v10Transfer{T(caller, sysAddr, u(6))}, 1},
		txc{"sender -> 0xff..fe with 7 wei", r.sign(&sysAddr, u(7), gas, nil), []v10Transfer{T(sender, sysAddr, u(7))}, 1})

	block("3-coinbase-recipient-and-fees",
		"Value sent to the block coinbase (CALL and transaction), and a zero-value transaction whose only coinbase payment is the priority fee.",
		[]string{
			"A value transfer to the coinbase is an ordinary transfer: tx 0 logs caller -> coinbase (5 wei), tx 1 logs sender -> coinbase (9 wei).",
			"tx 2 moves no value: the 1 gwei priority fee it pays the coinbase is not a transfer and emits no log (EIP-7708 Rationale: fee payments are not logged), likewise the base fee burn. Expected logs: none.",
			"The coinbase balance is recorded in postState (it also holds the A8 reward and all fees; not asserted).",
		},
		[]pc{{coinbase, "", true, 0, false}},
		txc{"caller CALLs the coinbase with 5 wei", r.sign(&caller, u(0), gas, v10CallData(coinbase, 5)), []v10Transfer{T(caller, coinbase, u(5))}, 1},
		txc{"sender -> coinbase with 9 wei", r.sign(&coinbase, u(9), gas, nil), []v10Transfer{T(sender, coinbase, u(9))}, 1},
		txc{"sender -> 0x..e1 with 0 wei (priority fee only)", r.sign(&eoa1, u(0), gas, nil), nil, 1})

	block("4-reverted-frames",
		"Transfers inside frames that revert. nested: CALL e5 2 wei, CALL inner 3 wei (inner CALLs e6 7 wei then REVERTs, the caller ignores the failure), CALL e5 4 wei. topRev: CALL e5 2 wei, CALL e6 3 wei, then REVERT at the top level.",
		[]string{
			"tx 0 (1 wei to nested): status 1. Logs, in order: sender -> nested 1; nested -> e5 2; nested -> e5 4. The inner frame's 3-wei incoming log and its 7-wei log are rolled back with the frame.",
			"tx 1 (1 wei to topRev): the transaction reverts, status 0, and every log is dropped, including the transaction's own sender -> topRev 1 and both CALL logs. Expected logs: none.",
			"postState: e5 6 wei, e6 0 wei (absent), nested 995 (1000 + 1 - 2 - 4), inner 1000, topRev 1000.",
		},
		[]pc{{eoa5, "6", true, 0, false}, {eoa6, "", false, 0, false}, {nested, "995", true, 1, true}, {inner, "1000", true, 1, true}, {topRev, "1000", true, 1, true}},
		txc{"sender -> nested with 1 wei", r.sign(&nested, u(1), gas, nil), []v10Transfer{T(sender, nested, u(1)), T(nested, eoa5, u(2)), T(nested, eoa5, u(4))}, 1},
		txc{"sender -> topRev with 1 wei", r.sign(&topRev, u(1), gas, nil), nil, 0})

	childA := crypto.CreateAddress(facCode, 1)
	childB := crypto.CreateAddress(facInit, 1)
	block("5-selfdestruct-to-self",
		"SELFDESTRUCT to self: a pre-existing contract (500 wei); a contract created in the same transaction with 5 wei whose deployed code selfdestructs to itself when called; one whose initcode selfdestructs to itself.",
		[]string{
			"tx 0: pre-existing sdSelf to itself: EIP-6780/8246 no-op, no log, status 1; sdSelf keeps code and 500 wei.",
			"tx 1: facCode CREATEs a child with 5 wei (R4 log facCode -> child 5), then CALLs it with 0 wei; the child SELFDESTRUCTs to itself: EIP-8246 moves nothing, no further log. At finalization the child is reset: it stays with balance 5, nonce 0, no code.",
			"tx 2: facInit CREATEs a child with 5 wei whose initcode SELFDESTRUCTs to itself: one log facInit -> child 5; the child ends with balance 5, nonce 0, no code (EIP-8246 'balance is unchanged', nonce reset).",
		},
		[]pc{{sdSelf, "500", true, 1, true}, {childA, "5", true, 0, false}, {childB, "5", true, 0, false},
			{facCode, "995", true, 2, true}, {facInit, "995", true, 2, true}},
		txc{"sdSelf SELFDESTRUCT -> itself", r.sign(&sdSelf, u(0), gas, v10Word(sdSelf)), nil, 1},
		txc{"facCode: CREATE child (5 wei), CALL child (runtime SELFDESTRUCT to self)", r.sign(&facCode, u(0), gas, nil), []v10Transfer{T(facCode, childA, u(5))}, 1},
		txc{"facInit: CREATE child (5 wei), initcode SELFDESTRUCT to self", r.sign(&facInit, u(0), gas, nil), []v10Transfer{T(facInit, childB, u(5))}, 1})

	if t.Failed() {
		return
	}
	writeProfile1Vector(t, "V10b", "eip7708_edge_cases.json", out)
	mirrorProfile1File(t, "V10b", "README.md")
}
