// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package miner

import (
	"context"
	"math/big"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// environmentCode logs what every opcode from 0x30 to 0x4b gives, with the
// answers of the beacon root and parent hash contracts, and stores its hash.
func environmentCode() (code []byte, words int) {
	op := func(b ...byte) { code = append(code, b...) }
	keep := func() { // the top of the stack becomes the next word
		op(0x61, byte(words*32>>8), byte(words*32), 0x52)
		words++
	}
	for o := byte(0x30); o <= 0x4b; o++ {
		switch o {
		case 0x37, 0x39, 0x3e: // copies: 32 bytes of the source, or none
			size := byte(32)
			if o == 0x3e {
				size = 0
			}
			op(0x60, size, 0x5f, 0x61, 0x20, 0x00, o, 0x61, 0x20, 0x00, 0x51)
		case 0x3c:
			op(0x60, 32, 0x5f, 0x61, 0x20, 0x00, 0x30, o, 0x61, 0x20, 0x00, 0x51)
		case 0x31, 0x3b, 0x3f: // of the coinbase, then of the contract itself
			op(0x41, o)
			keep()
			op(0x30, o)
		case 0x35:
			op(0x5f, o)
		case 0x40: // the block itself, the parent, and the ends of the 256
			for _, back := range []uint16{0, 1, 2, 256} {
				op(0x61, byte(back>>8), byte(back), 0x43, 0x03, o)
				keep()
			}
			op(0x61, 0x01, 0x01, 0x43, 0x03, o)
		case 0x49:
			op(0x5f, o)
		default:
			op(o)
		}
		keep()
	}
	for _, c := range []struct {
		to  types.Address
		arg []byte
	}{{params.BeaconRootsAddress, []byte{0x42}}, {vm2.HistoryStorageAddress, []byte{0x60, 1, 0x43, 0x03}}} {
		op(c.arg...)
		op(0x61, 0x20, 0x00, 0x52, 0x60, 32, 0x61, 0x20, 0x20, 0x60, 32, 0x61, 0x20, 0x00, 0x73)
		op(c.to[:]...)
		op(0x5a, 0xfa)
		keep()
		op(0x61, 0x20, 0x20, 0x51)
		keep()
	}
	size := []byte{0x61, byte(words * 32 >> 8), byte(words * 32)}
	op(size...)
	op(0x5f, 0xa0, 0x60, 1)
	op(size...)
	op(0x5f, 0x20, 0x55, 0x00)
	return code, words
}

// environmentChain is a chain on the HotStuff engine with every fork active,
// unless change says otherwise, and code at probe.
func environmentChain(t *testing.T, probe types.Address, code []byte, change ...func(*params.ChainConfig)) *mnTChainFixture {
	t.Helper()
	engineCfg := new(params.ChainConfig)
	engine := hotstuff.New(nil, engineCfg)
	engine.Authorize(mnTFixtureCoinbase, nil)
	engine.SetRewardFunc(func(*params.ChainConfig, *state.IntraBlockState, *block.Header, consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
		return nil, nil, nil
	})
	return mnTNewChainFixtureWithEngine(t, engine, func(cfg *params.ChainConfig, alloc conf.GenesisAlloc) {
		zero := big.NewInt(0)
		cfg.Consensus, cfg.StateScheme = params.HotStuffConsensus, string(params.StateCommitmentPresetQMDB)
		cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime, cfg.OsakaTime, cfg.GlamsterdamTime = zero, zero, zero, zero, zero
		for _, d := range internal.PragueSystemContractDeployments() {
			alloc[d.Address] = d.Account
		}
		alloc[params.BeaconRootsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: params.BeaconRootsCode}
		alloc[vm2.BuilderDepositRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
		alloc[vm2.BuilderExitRequestsAddress] = conf.GenesisAccount{Balance: "0x0", Nonce: 1, Code: []byte{0x00}}
		alloc[probe] = conf.GenesisAccount{Balance: "0x7", Nonce: 1, Code: code}
		for _, c := range change {
			c(cfg)
		}
		*engineCfg = *cfg
	})
}

// A leader's block with a contract that reads its whole environment is the same
// block to a follower that runs it from its bytes.
func TestFollowerSeesTheEnvironmentOfTheLeader(t *testing.T) {
	probe := types.HexToAddress("0xe0e0")
	code, words := environmentCode()
	f := environmentChain(t, probe, code)
	for round := range 3 { // the later ones have hashes of real ancestors
		sign := func(nonce uint64, d func(nonce uint64) transaction.TxData) *transaction.Transaction {
			tx, err := transaction.SignNewTx(f.SenderKeys[0], transaction.LatestSignerForChainID(f.Config.ChainID), d(nonce))
			if err != nil {
				t.Fatal(err)
			}
			tx.SetFrom(f.Senders[0])
			return tx
		}
		id, fee, gas, data := uint256.MustFromBig(f.Config.ChainID), uint256.NewInt(1e12), uint64(3_000_000), []byte{1, 2, 3}
		first := uint64(round * 3)
		txs := []*transaction.Transaction{
			sign(first, func(n uint64) transaction.TxData {
				return &transaction.LegacyTx{Nonce: n, GasPrice: fee, Gas: gas, To: &probe, Value: uint256.NewInt(5), Data: data}
			}),
			sign(first+1, func(n uint64) transaction.TxData {
				return &transaction.AccessListTx{ChainID: id, Nonce: n, GasPrice: fee, Gas: gas, To: &probe, Value: new(uint256.Int), Data: data}
			}),
			sign(first+2, func(n uint64) transaction.TxData {
				return &transaction.DynamicFeeTx{ChainID: id, Nonce: n, GasTipCap: uint256.NewInt(3e9), GasFeeCap: fee, Gas: gas, To: &probe, Value: new(uint256.Int), Data: data}
			}),
		}
		led, blk, receipts := leadAndFollow(t, f, txs)
		for i, r := range receipts {
			l := led.receipts[i]
			if r.Status != block.ReceiptStatusSuccessful || len(r.Logs) == 0 || len(r.Logs[len(r.Logs)-1].Data) != words*32 {
				t.Fatalf("transaction %d did not log its environment: status %d, %d logs", i, r.Status, len(r.Logs))
			}
			if l.GasUsed != r.GasUsed || l.CumulativeGasUsed != r.CumulativeGasUsed || len(l.Logs) != len(r.Logs) {
				t.Errorf("transaction %d: gas %d/%d, sum %d/%d, logs %d/%d (leader/follower)", i, l.GasUsed, r.GasUsed, l.CumulativeGasUsed, r.CumulativeGasUsed, len(l.Logs), len(r.Logs))
				continue
			}
			for k := range r.Logs {
				a, b := l.Logs[k], r.Logs[k]
				if a.Address != b.Address || !reflect.DeepEqual(a.Topics, b.Topics) || len(a.Data) != len(b.Data) {
					t.Errorf("transaction %d log %d: %v/%v", i, k, a, b)
					continue
				}
				for at := 0; at < len(a.Data); at += 32 {
					if x, y := a.Data[at:at+32], b.Data[at:at+32]; !reflect.DeepEqual(x, y) {
						t.Errorf("transaction %d log %d word %d: the leader has %x, the follower %x", i, k, at/32, x, y)
					}
				}
			}
		}
		if got := hash.DeriveSha(receipts); got != blk.Header().(*block.Header).ReceiptHash {
			t.Errorf("receipts root: the leader has %x, the follower %x", blk.Header().(*block.Header).ReceiptHash, got)
		}
		if t.Failed() {
			return
		}
		importLed(t, f, blk)
	}
}

// The smallest case: a creation that stores the slot number and logs nothing, so
// that only the state shows it.
func TestFollowerStoresTheSlotOfTheLeader(t *testing.T) {
	f := environmentChain(t, types.HexToAddress("0xe0e0"), nil)
	for n := uint64(0); n < 7; n++ {
		tx, err := transaction.SignNewTx(f.SenderKeys[0], transaction.LatestSignerForChainID(f.Config.ChainID), &transaction.DynamicFeeTx{
			ChainID: uint256.MustFromBig(f.Config.ChainID), Nonce: n, GasTipCap: uint256.NewInt(1e9), GasFeeCap: uint256.NewInt(1e12),
			Gas: 1_000_000, Value: new(uint256.Int), Data: []byte{0x4b, 0x5f, 0x55}, // SLOTNUM PUSH0 SSTORE
		})
		if err != nil {
			t.Fatal(err)
		}
		tx.SetFrom(f.Senders[0])
		_, blk, _ := leadAndFollow(t, f, []*transaction.Transaction{tx})
		importLed(t, f, blk)
		if err := f.DB.View(context.Background(), func(db kv.Tx) error {
			var got uint256.Int
			state.New(state.NewPlainStateReader(db)).GetState(crypto.CreateAddress(f.Senders[0], n), new(types.Hash), &got)
			if got.Uint64() != blk.Number64().Uint64() || got.Uint64() != n+1 {
				t.Errorf("block %v stored slot %v, want %d", blk.Number64(), &got, n+1)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// The leader runs its block with the address that the header names, also if the miner
// has been given another one.
func TestFollowerCreditsTheAddressOfTheLeader(t *testing.T) {
	probe := types.HexToAddress("0xe0e0")
	f := environmentChain(t, probe, []byte{0x41, 0x5f, 0x55}) // COINBASE PUSH0 SSTORE
	f.Coinbase = types.HexToAddress("0xdd")
	tx, err := transaction.SignNewTx(f.SenderKeys[0], transaction.LatestSignerForChainID(f.Config.ChainID), &transaction.DynamicFeeTx{
		ChainID: uint256.MustFromBig(f.Config.ChainID), GasTipCap: uint256.NewInt(1e9), GasFeeCap: uint256.NewInt(1e12), Gas: 1_000_000, To: &probe, Value: new(uint256.Int),
	})
	if err != nil {
		t.Fatal(err)
	}
	tx.SetFrom(f.Senders[0])
	_, blk, _ := leadAndFollow(t, f, []*transaction.Transaction{tx})
	importLed(t, f, blk)
	if err := f.DB.View(context.Background(), func(db kv.Tx) error {
		var got uint256.Int
		state.New(state.NewPlainStateReader(db)).GetState(probe, new(types.Hash), &got)
		if named := blk.Header().(*block.Header).Coinbase; types.Address(got.Bytes20()) != named {
			t.Errorf("the contract saw %s, the header names %s", got.Hex(), named)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// leadAndFollow builds a block of txs as the leader and runs it from its bytes on
// the state below it, as a follower does.
func leadAndFollow(t *testing.T, f *mnTChainFixture, txs []*transaction.Transaction) (led *task, blk *block.Block, receipts block.Receipts) {
	t.Helper()
	return leadAndFollowPool(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], txs...)}, len(txs))
}

// leadAndFollowPool is leadAndFollow with the leader's pool given; the block must
// have want transactions.
func leadAndFollowPool(t *testing.T, f *mnTChainFixture, pool common.ITxsPool, want int, set ...func(*worker)) (led *task, blk *block.Block, receipts block.Receipts) {
	t.Helper()
	w := mnTBareWorker(t, f, pool)
	w.coinbase, w.resubmitAdjustCh = f.Coinbase, make(chan *intervalAdjust, 10)
	for _, s := range set {
		s(w)
	}
	atomic.StoreInt32(&w.running, 1)
	if err := w.commitWorkGuarded(&newWorkReq{base: w.committedBase(), timestamp: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	select {
	case led = <-w.taskCh:
	default:
		t.Fatal("no block was built")
	}
	if len(led.receipts) != want {
		t.Fatalf("%d transactions in the block, want %d", len(led.receipts), want)
	}

	raw, err := rlp.EncodeToBytes(led.block)
	if err != nil {
		t.Fatal(err)
	}
	blk = new(block.Block)
	if err := rlp.DecodeBytes(raw, blk); err != nil {
		t.Fatal(err)
	}
	header := blk.Header().(*block.Header)
	tx, err := f.DB.BeginRo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	reader := state.NewPlainStateReader(tx)
	ibs := state.New(reader)
	getHeader := func(h types.Hash, n uint64) *block.Header {
		got, _ := f.Chain.GetHeader(h, uint256.NewInt(n)).(*block.Header)
		return got
	}
	receipts, _, _, _, err = internal.NewStateProcessor(f.Config, f.Chain, f.Engine).Process(blk, ibs, reader, state.NewNoopWriter(), internal.GetHashFn(header, getHeader))
	tx.Rollback()
	if err != nil {
		t.Fatal(err)
	}
	return led, blk, receipts
}

// importLed imports the block, which checks the state root of the header, and makes
// it the head.
func importLed(t *testing.T, f *mnTChainFixture, blk *block.Block) {
	t.Helper()
	// The import runs the block once more and checks the state root of the header.
	if _, err := f.Chain.InsertChain([]block.IBlock{blk}); err != nil {
		t.Fatal(err)
	}
	if err := f.Chain.CommitToCanonical(blk.Hash()); err != nil {
		t.Fatal(err)
	}
	if head := f.Chain.CurrentBlock(); head.Hash() != blk.Hash() {
		t.Fatalf("the head is block %v", head.Number64())
	}
}
