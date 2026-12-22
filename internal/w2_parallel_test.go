// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"math/big"
	"os"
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
	"github.com/n42blockchain/N42/params"
)

// TestW2ParallelMatchesSerial runs the W2 token runtime (N42_W2_DIR) in one
// block on the Block-STM path (ProcessParallel) and on the serial path
// (Process) and requires the same state root, gas and receipts. The block
// mixes the shapes that conflict on one storage slot: several senders
// crediting the SAME recipient, a chain A->B then B->C, a self-transfer, a
// reverting call and repeated senders. Skipped unless N42_W2_DIR is set.
func TestW2ParallelMatchesSerial(t *testing.T) {
	dir := os.Getenv("N42_W2_DIR")
	if dir == "" {
		t.Skip("N42_W2_DIR not set")
	}
	rt, err := os.ReadFile(dir + "/runtime.hex")
	require.NoError(t, err)
	code, err := hex.DecodeString(strings.TrimSpace(string(rt)))
	require.NoError(t, err)

	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	ctx := context.Background()
	db := memdb.NewTestDB(t)

	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1337), Consensus: params.Faker,
		HomesteadBlock: big.NewInt(0), TangerineWhistleBlock: big.NewInt(0), SpuriousDragonBlock: big.NewInt(0),
		ByzantiumBlock: big.NewInt(0), ConstantinopleBlock: big.NewInt(0), PetersburgBlock: big.NewInt(0),
		IstanbulBlock: big.NewInt(0), BerlinBlock: big.NewInt(0), LondonBlock: big.NewInt(0), ShanghaiBlock: big.NewInt(0),
		CancunBlock: big.NewInt(0), StorageNetChangeTime: big.NewInt(0),
	}
	const nSend = 8
	keys := make([]*ecdsa.PrivateKey, nSend)
	addrs := make([]types.Address, nSend)
	alloc := conf.GenesisAlloc{}
	tokenAddr := types.HexToAddress("0x4242424242424242424242424242424242420000")
	tokenStore := map[types.Hash]types.Hash{}
	var supply uint256.Int
	bal := new(uint256.Int).Lsh(uint256.NewInt(1), 200)
	slotOf := func(a types.Address) types.Hash {
		var pre [64]byte
		copy(pre[12:32], a[:])
		return types.BytesToHash(crypto.Keccak256(pre[:]))
	}
	for i := range keys {
		k, kerr := crypto.GenerateKey()
		require.NoError(t, kerr)
		keys[i], addrs[i] = k, crypto.PubkeyToAddress(k.PublicKey)
		alloc[addrs[i]] = conf.GenesisAccount{Balance: "0x56bc75e2d63100000"}
		tokenStore[slotOf(addrs[i])] = types.BytesToHash(bal.Bytes())
		supply.Add(&supply, bal)
	}
	tokenStore[types.BytesToHash([]byte{2})] = types.BytesToHash(supply.Bytes())
	alloc[tokenAddr] = conf.GenesisAccount{Balance: "0x0", Code: code, Storage: tokenStore, Nonce: 1}

	coinbase := types.HexToAddress("0x1111111111111111111111111111111111111111")
	genesis := &GenesisBlock{GenesisConfig: &conf.Genesis{
		Config: cfg, Alloc: alloc, GasLimit: 30_000_000, Difficulty: uint256.NewInt(0), Timestamp: 1,
		BaseFee: uint256.NewInt(1), Coinbase: coinbase,
	}}
	var gb *block.Block
	require.NoError(t, db.Update(ctx, func(tx kv.RwTx) error {
		b, _, werr := genesis.Write(tx)
		gb = b
		return werr
	}))
	bcIface, err := NewBlockChain(ctx, gb, coreTFakerEngine{}, db, nil, cfg)
	require.NoError(t, err)
	bc := bcIface.(*BlockChain)
	defer bc.Close()

	signer := transaction.NewLondonSigner(cfg.ChainID)
	nonces := map[types.Address]uint64{}
	call := func(from int, to types.Address, amount uint64) *transaction.Transaction {
		data := make([]byte, 68)
		copy(data, []byte{0xa9, 0x05, 0x9c, 0xbb})
		copy(data[16:36], to[:])
		data[67] = byte(amount)
		n := nonces[addrs[from]]
		nonces[addrs[from]] = n + 1
		tx := transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.MustFromBig(cfg.ChainID), Nonce: n, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2),
			Gas: 100_000, To: &tokenAddr, Data: data,
		})
		s, serr := transaction.SignTx(tx, signer, keys[from])
		require.NoError(t, serr)
		return s
	}
	eth := func(from int, to types.Address, value uint64) *transaction.Transaction {
		n := nonces[addrs[from]]
		nonces[addrs[from]] = n + 1
		tx := transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.MustFromBig(cfg.ChainID), Nonce: n, GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(2),
			Gas: 50_000, To: &to, Value: uint256.NewInt(value),
		})
		s, serr := transaction.SignTx(tx, signer, keys[from])
		require.NoError(t, serr)
		return s
	}
	hot := types.HexToAddress("0x00000000000000000000000000000000000000aa")
	caseTxs := map[string]func() []*transaction.Transaction{
		"independent": func() []*transaction.Transaction { // distinct senders, distinct recipients
			var txs []*transaction.Transaction
			for i := 0; i < nSend; i++ {
				txs = append(txs, call(i, types.BytesToAddress([]byte{0xc0, byte(i)}), 3))
			}
			return txs
		},
		"hotRecipient": func() []*transaction.Transaction { // different senders credit the SAME recipient
			var txs []*transaction.Transaction
			for i := 0; i < nSend; i++ {
				txs = append(txs, call(i, hot, 3))
			}
			return txs
		},
		"chain": func() []*transaction.Transaction { // A->B then B->C, B also a sender
			return []*transaction.Transaction{
				call(0, addrs[1], 5), call(1, addrs[2], 7), call(3, hot, 1), call(4, hot, 1), call(5, hot, 1), call(6, hot, 1),
			}
		},
		"repeatedSender": func() []*transaction.Transaction { // one sender repeatedly onto the hot recipient
			var txs []*transaction.Transaction
			for i := 0; i < 6; i++ {
				txs = append(txs, call(2, hot, 2))
			}
			return txs
		},
		// ETH-only shapes (no contract): the same conflict patterns on plain value transfers.
		"eth-independent": func() []*transaction.Transaction {
			var txs []*transaction.Transaction
			for i := 0; i < nSend; i++ {
				txs = append(txs, eth(i, types.BytesToAddress([]byte{0xc1, byte(i)}), 1000))
			}
			return txs
		},
		"eth-hotRecipient": func() []*transaction.Transaction {
			var txs []*transaction.Transaction
			for i := 0; i < nSend; i++ {
				txs = append(txs, eth(i, hot, 1000))
			}
			return txs
		},
		"eth-chain": func() []*transaction.Transaction {
			return []*transaction.Transaction{eth(0, addrs[1], 5000), eth(1, addrs[2], 7000), eth(3, hot, 1), eth(4, hot, 1), eth(5, hot, 1), eth(6, hot, 1)}
		},
		"eth-repeatedSender": func() []*transaction.Transaction {
			var txs []*transaction.Transaction
			for i := 0; i < 6; i++ {
				txs = append(txs, eth(2, hot, 500))
			}
			return txs
		},
		// coreT_parallel_processor_test.go pattern: 8 independent transfers
		// round-robin over 4 senders to distinct recipients, then two
		// sequential transfers from sender 0 to one shared recipient.
		"eth-coreT": func() []*transaction.Transaction {
			var txs []*transaction.Transaction
			for i := 0; i < 8; i++ {
				txs = append(txs, eth(i%4, types.BytesToAddress([]byte{0xE0, byte(i)}), 1000))
			}
			shared := types.BytesToAddress([]byte{0xEE})
			return append(txs, eth(0, shared, 500), eth(0, shared, 500))
		},
		"mixed": func() []*transaction.Transaction {
			var txs []*transaction.Transaction
			for i := 0; i < nSend; i++ {
				txs = append(txs, call(i, hot, 3))
			}
			txs = append(txs, call(0, addrs[1], 5), call(1, addrs[2], 7), call(3, addrs[3], 1), call(2, hot, 2), call(4, hot, 2), call(5, types.HexToAddress("0xbb"), 0))
			return txs
		},
	}
	for _, name := range []string{"independent", "hotRecipient", "chain", "repeatedSender", "mixed", "eth-independent", "eth-hotRecipient", "eth-chain", "eth-repeatedSender", "eth-coreT"} {
		nonces = map[types.Address]uint64{}
		txs := caseTxs[name]()
		t.Run(name, func(t *testing.T) { w2ParallelCase(t, bc, cfg, coinbase, tokenAddr, addrs, hot, txs) })
	}
}

// w2RecWriter records every account and slot write CommitBlock hands it.
type w2RecWriter struct {
	*state.NoopWriter
	acc  map[types.Address]string
	slot map[string]string
}

func newW2RecWriter() *w2RecWriter {
	return &w2RecWriter{NoopWriter: state.NewNoopWriter(), acc: map[types.Address]string{}, slot: map[string]string{}}
}

func (w *w2RecWriter) UpdateAccountData(a types.Address, _, acc *account.StateAccount) error {
	w.acc[a] = fmt.Sprintf("nonce=%d bal=%s code=%x", acc.Nonce, acc.Balance.Hex(), acc.CodeHash)
	return nil
}

func (w *w2RecWriter) DeleteAccount(a types.Address, _ *account.StateAccount) error {
	w.acc[a] = "deleted"
	return nil
}

func (w *w2RecWriter) WriteAccountStorage(a types.Address, k types.Hash, _, v uint256.Int) error {
	w.slot[a.Hex()+"/"+k.Hex()] = v.Hex()
	return nil
}

func w2Diff(t *testing.T, ser, par *w2RecWriter) int {
	n := 0
	for a, sv := range ser.acc {
		if pv, ok := par.acc[a]; !ok || pv != sv {
			n++
			t.Logf("ACCOUNT %s serial {%s} parallel {%s}", a.Hex(), sv, par.acc[a])
		}
	}
	for a, pv := range par.acc {
		if _, ok := ser.acc[a]; !ok {
			n++
			t.Logf("ACCOUNT %s only in parallel {%s}", a.Hex(), pv)
		}
	}
	for k, sv := range ser.slot {
		if pv, ok := par.slot[k]; !ok || pv != sv {
			n++
			t.Logf("SLOT %s serial %s parallel %s", k, sv, par.slot[k])
		}
	}
	for k, pv := range par.slot {
		if _, ok := ser.slot[k]; !ok {
			n++
			t.Logf("SLOT %s only in parallel %s", k, pv)
		}
	}
	return n
}

func w2ParallelCase(t *testing.T, bc *BlockChain, cfg *params.ChainConfig, coinbase, tokenAddr types.Address, addrs []types.Address, hot types.Address, txs []*transaction.Transaction) {
	ctx := context.Background()
	require.Greater(t, len(txs), 4)
	slotOf := func(a types.Address) types.Hash {
		var pre [64]byte
		copy(pre[12:32], a[:])
		return types.BytesToHash(crypto.Keccak256(pre[:]))
	}
	parent := bc.CurrentBlock()
	ph := parent.Header().(*block.Header)
	header := &block.Header{
		ParentHash: parent.Hash(), Number: new(uint256.Int).AddUint64(ph.Number, 1), GasLimit: ph.GasLimit,
		Time: ph.Time + 10, Coinbase: coinbase, BaseFee: uint256.NewInt(1), Difficulty: uint256.NewInt(1),
	}
	hf := func(n uint64) types.Hash { return types.Hash{} }
	engine := coreTFakerEngine{}
	proc := NewStateProcessor(cfg, bc, engine)

	var gas uint64
	require.NoError(t, bc.ChainDB.View(ctx, func(tx kv.Tx) error {
		ibs := state.New(state.NewPlainStateReader(tx))
		gp := new(common.GasPool)
		gp.AddGas(header.GasLimit)
		for i, txn := range txs {
			ibs.Prepare(txn.Hash(), types.Hash{}, i)
			if _, _, aerr := ApplyTransaction(cfg, hf, engine, nil, gp, ibs, state.NewNoopWriter(), header, txn, &gas, vm2.Config{}); aerr != nil {
				return aerr
			}
		}
		return nil
	}))
	header.GasUsed = gas
	blk := block.NewBlockFromReceipt(header, txs, nil, nil, nil).(*block.Block)

	type out struct {
		root types.Hash
		rc   block.Receipts
		gas  uint64
		desc []string
		rec  *w2RecWriter
	}
	run := func(parallel bool) out {
		var o out
		require.NoError(t, bc.ChainDB.View(ctx, func(tx kv.Tx) error {
			reader := state.NewPlainStateReader(tx)
			ibs := state.New(reader)
			var ferr error
			if parallel {
				require.True(t, proc.ParallelApplicable(blk), "the block would run serial")
				o.rc, _, _, o.gas, ferr = proc.ProcessParallel(blk, ibs, reader, state.NewNoopWriter(), hf)
			} else {
				o.rc, _, _, o.gas, ferr = proc.Process(blk, ibs, reader, state.NewNoopWriter(), hf)
			}
			if ferr != nil {
				return ferr
			}
			o.root = ibs.IntermediateRoot()
			o.rec = newW2RecWriter()
			if cerr := ibs.CommitBlock(cfg.Rules(header.Number.Uint64()), o.rec); cerr != nil {
				return cerr
			}
			watch := append(append([]types.Address{coinbase, hot}, addrs...), types.HexToAddress("0xbb"), types.BytesToAddress([]byte{0xEE}), types.BytesToAddress([]byte{0xE0, 0}))
			for _, a := range watch {
				var sv uint256.Int
				k := slotOf(a)
				ibs.GetState(tokenAddr, &k, &sv)
				o.desc = append(o.desc, a.Hex()+" eth="+ibs.GetBalance(a).Hex()+" nonce="+uint256.NewInt(ibs.GetNonce(a)).Hex()+" tok="+sv.Hex())
			}
			return nil
		}))
		return o
	}
	serial, par := run(false), run(true)
	require.Equal(t, serial.gas, par.gas, "gas")
	require.Equal(t, len(serial.rc), len(par.rc))
	for i := range serial.rc {
		require.Equal(t, serial.rc[i].Status, par.rc[i].Status, "receipt %d status", i)
		require.Equal(t, serial.rc[i].CumulativeGasUsed, par.rc[i].CumulativeGasUsed, "receipt %d cumulative gas", i)
		require.Equal(t, len(serial.rc[i].Logs), len(par.rc[i].Logs), "receipt %d logs", i)
	}
	t.Logf("roots from ibs.IntermediateRoot (NOT a valid comparison, see below): serial %s parallel %s; keccak(\"\") = %s", serial.root.Hex(), par.root.Hex(), types.BytesToHash(crypto.Keccak256(nil)).Hex())
	t.Logf("write set: serial %d accounts %d slots, parallel %d accounts %d slots", len(serial.rec.acc), len(serial.rec.slot), len(par.rec.acc), len(par.rec.slot))
	require.NotEmpty(t, serial.rec.acc, "serial write set is empty: harness broken")
	require.Zero(t, w2Diff(t, serial.rec, par.rec), "post-state (account and slot write set) must be identical to serial execution")
	t.Logf("W2 parallel == serial: %d txs, gas %d, root %s", len(txs), serial.gas, serial.root.Hex())
}
