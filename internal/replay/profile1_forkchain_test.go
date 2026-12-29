// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/rlp"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// Two signed chains over the fork times of AM51, made by the replay itself
// from a small synthetic source, with keys derived from public strings:
//
//	fork_chain_t.json   S = 0, amsterdamTime inside the chain: for every client
//	fork_chain_s.json   S and amsterdamTime inside the chain: a client that does
//	                    not run blocks before S accepts the genesis and refuses
//	                    block 1
//
// N42_PROFILE1_VECTORS_UPDATE=1 rewrites them.

const (
	fcChainID = 1373
	fcDir     = "../testdata/profile1/chains"
	fcStep    = 8
	fcLast    = 12
	fcFull    = 30_000_000
)

type fcQC struct {
	View      uint64        `json:"view"`
	BlockHash types.Hash    `json:"blockHash"`
	Signature hexutil.Bytes `json:"signature"`
	Signers   []bool        `json:"signers"`
}

type fcBlock struct {
	Number       uint64        `json:"number"`
	Time         uint64        `json:"timestamp"`
	Rules        string        `json:"rules"`
	Hash         types.Hash    `json:"hash"`
	Root         types.Hash    `json:"stateRootAfter"`
	ReceiptsRoot types.Hash    `json:"receiptsRoot"`
	GasUsed      uint64        `json:"gasUsed"`
	Txs          []fcTx        `json:"transactions"`
	RLP          hexutil.Bytes `json:"rlp"`
}

type fcTx struct {
	Name   string `json:"name"`
	Status uint64 `json:"status"`
	Gas    uint64 `json:"gasUsed"`
	Logs   int    `json:"logs"`
}

type fcFile struct {
	Description string          `json:"description"`
	Genesis     json.RawMessage `json:"genesis"`
	GenesisHash types.Hash      `json:"genesisHash"`
	Blocks      []fcBlock       `json:"blocks"`
	HeadQC      fcQC            `json:"headCommitQC"` // of the last block; every other block's is in its child's extraData
}

func fcKey(t *testing.T, name string) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.ToECDSA(crypto.Keccak256([]byte("n42-fork-chain-" + name)))
	require.NoError(t, err)
	return k
}

var (
	fcStore   = types.HexToAddress("0x000000000000000000000000000000000000c201")
	fcSlotnum = types.HexToAddress("0x000000000000000000000000000000000000c202")
	fcBurner  = types.HexToAddress("0x000000000000000000000000000000000000c204")
	fcKnown   = types.HexToAddress("0x00000000000000000000000000000000000000f1")
)

// fcGenesis is the standard genesis with seven validators of public test
// keys, the contracts and the given fork times (config fields).
func fcGenesis(t *testing.T, sks []blscommon.SecretKey, sender types.Address, times map[string]uint64) (*conf.Genesis, []byte) {
	t.Helper()
	raw, err := os.ReadFile("../testdata/profile1/standard_genesis.json")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	cfg := doc["config"].(map[string]any)
	cfg["chainId"] = fcChainID
	for k, v := range times {
		cfg[k] = v
	}
	hs := cfg["hotstuff"].(map[string]any)
	var vals []map[string]string
	for _, sk := range sks {
		pk := sk.PublicKey().Marshal()
		vals = append(vals, map[string]string{"address": types.BytesToAddress(crypto.Keccak256(pk)[12:]).Hex(), "blsKey": hexutil.Encode(pk)})
	}
	seed := crypto.Keccak256([]byte("n42-fork-chain-pool"))
	hs["validators"], hs["blockIntervalMs"], hs["gasLimit"] = vals, 8000, fcFull
	hs["committeePool"] = map[string]any{"seedHex": hexutil.Encode(seed), "poolSize": 64, "committeeSize": 8, "rampBlocks": 4}
	doc["gasLimit"] = hexutil.EncodeUint64(fcFull)
	alloc := doc["alloc"].(map[string]any)
	alloc[sender.Hex()] = map[string]any{"balance": "0x3635c9adc5dea00000"}
	alloc[fcKnown.Hex()] = map[string]any{"balance": "0x1"}
	code := func(c []byte) map[string]any {
		return map[string]any{"balance": "0x0", "nonce": "0x1", "code": hexutil.Encode(c)}
	}
	alloc[fcStore.Hex()] = code([]byte{0x60, 0x20, 0x35, 0x60, 0x00, 0x35, 0x55, 0x00})                    // SSTORE(calldata[0:32], calldata[32:64])
	alloc[fcSlotnum.Hex()] = code([]byte{0x4b, 0x43, 0x55, 0x00})                                          // SSTORE(NUMBER, SLOTNUM)
	alloc[fcBurner.Hex()] = code([]byte{0x5b, 0x5a, 0x62, 0x01, 0x00, 0x00, 0x10, 0x60, 0x00, 0x57, 0x00}) // loops while more than 65,536 gas is left
	rawCfg, err := json.Marshal(cfg)
	require.NoError(t, err)
	digest, _, err := params.Profile1ConfigDigestJSON(rawCfg)
	require.NoError(t, err)
	doc["extraData"] = hexutil.Encode(digest[:])
	enc, err := json.Marshal(doc)
	require.NoError(t, err)
	g := new(conf.Genesis)
	require.NoError(t, json.Unmarshal(enc, g))
	require.NoError(t, g.Config.ValidateProfile1())
	return g, enc
}

// fcTxs are the transactions of source block n at time at: the rows of
// vector V12 that a block of that time may hold.
func fcTxs(sign func(name string, to *types.Address, value, gas uint64, data []byte), n uint64, london, amsterdam bool) {
	word := func(a, b uint64) []byte {
		x, y := uint256.NewInt(a).Bytes32(), uint256.NewInt(b).Bytes32()
		return append(x[:], y[:]...)
	}
	create := []byte{0x60, 0x01, 0x60, 0x01, 0x55, 0x60, 0x01, 0x60, 0x0f, 0x60, 0x00, 0x39, 0x60, 0x01, 0x60, 0x00, 0xf3, 0x00, 0x00} // slot 1 = 1, returns one byte of itself
	sign("1 wei to a new account, 21,000 gas", &types.Address{0xf0, byte(n), 1}, 1, 21_000, nil)
	sign("1 wei to a new account, 300,000 gas", &types.Address{0xf0, byte(n), 2}, 1, 300_000, nil)
	sign("1 wei to a known account", &fcKnown, 1, 21_000, nil)
	sign("a new slot with 45,000 gas", &fcStore, 0, 45_000, word(1000+n, 7))
	sign("a new slot with 300,000 gas", &fcStore, 0, 300_000, word(2000+n, 7))
	sign("a slot written with the value it has", &fcStore, 0, 100_000, word(2000+n, 7))
	sign("creation with 200,000 gas", nil, 0, 200_000, create)
	sign("creation with 1,000,000 gas", nil, 0, 1_000_000, create)
	sign("SLOTNUM", &fcSlotnum, 0, 300_000, nil)
	sign("init code of 49,152 bytes", nil, 0, 5_000_000, make([]byte, 49_152))
	if london || amsterdam {
		sign("init code of 49,153 bytes", nil, 0, 5_000_000, make([]byte, 49_153))
		sign("gas limit 2^24 + 1", &fcKnown, 0, 1<<24+1, nil)
	}
	if !amsterdam {
		sign("2,000 zero bytes at Osaka's floor", &fcKnown, 0, 41_000, make([]byte, 2000))
	}
}

func fcBuild(t *testing.T, name, desc string, times map[string]uint64) {
	t.Helper()
	prevDeferred, prevEthRoot, prevBlake3 := block.DeferredExecutionTime, block.UseEthereumTxRoot, block.TxRootBlake3Time
	t.Cleanup(func() {
		block.DeferredExecutionTime, block.UseEthereumTxRoot, block.TxRootBlake3Time = prevDeferred, prevEthRoot, prevBlake3
	})
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	var sks []blscommon.SecretKey
	for i := 0; i < 7; i++ {
		seed := sha256.Sum256([]byte(fmt.Sprintf("n42-fork-chain-validator-%d", i)))
		seed[0] = 0
		sk, err := bls.SecretKeyFromBytes(seed[:])
		require.NoError(t, err)
		sks = append(sks, sk)
	}
	key, funder := fcKey(t, "sender"), fcKey(t, "funder")
	from := crypto.PubkeyToAddress(key.PublicKey)
	g, genesisJSON := fcGenesis(t, sks, from, times)

	// The source: the transactions of every block, nothing else of it counts.
	signer := transaction.LatestSignerForChainID(big.NewInt(fcChainID))
	names, nonce := make([][]string, fcLast+1), uint64(0)
	src := t.TempDir()
	db, err := mdbx.NewMDBX(log2.New()).Path(src + "/chaindata").Label(kv.ChainDB).
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(1 * datasize.GB).Open(context.Background())
	require.NoError(t, err)
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		parent := types.Hash{}
		for n := uint64(0); n <= fcLast; n++ {
			at := uint64(g.Timestamp) + fcStep*n
			var txs []*transaction.Transaction
			if n > 1 && n < fcLast { // the first and the last are empty
				fcTxs(func(what string, to *types.Address, value, gas uint64, data []byte) {
					signed, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
						ChainID: uint256.NewInt(fcChainID), Nonce: nonce, GasTipCap: uint256.NewInt(1e9), GasFeeCap: uint256.NewInt(100e9),
						Gas: gas, To: to, Value: uint256.NewInt(value), Data: data, From: &from,
					}), signer, key)
					require.NoError(t, err)
					nonce++
					names[n], txs = append(names[n], what), append(txs, signed)
				}, n, at < times["osakaTime"], at >= times["amsterdamTime"])
			}
			h := &block.Header{ParentHash: parent, Number: uint256.NewInt(n), GasLimit: fcFull, Time: at, Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(1)}
			b := block.NewBlockFromReceipt(h, txs, nil, nil, nil).(*block.Block)
			if err := rawdb.WriteBlock(tx, b); err != nil {
				return err
			}
			if err := rawdb.WriteCanonicalHash(tx, b.Hash(), n); err != nil {
				return err
			}
			parent = b.Hash()
		}
		return nil
	}))
	db.Close()

	env := &p1xEnv{src: &p1xSource{dir: src}, g: g, sks: sks, funder: funder, funding: &P1Funding{Version: P1FundingVersion, SourceTo: fcLast, GasPerTx: params.TxGas, MaxFee: "2000000000"}}
	target := t.TempDir()
	st, err := env.run(t, p1xRun{dst: target, to: fcLast})
	require.NoError(t, err)
	require.Zero(t, st.TxSkipped.Load())
	p1xAudit(t, target, g)

	out := fcFile{Description: desc, Genesis: genesisJSON}
	db, err = mdbx.NewMDBX(log2.New()).Path(target + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		out.GenesisHash = rawdb.ReadHeaderByNumber(tx, 0).Hash()
		require.EqualValues(t, fcLast, p1xU64(tx, []byte("replay_chain_head")))
		for n := uint64(1); n <= fcLast; n++ {
			b, err := rawdb.ReadBlockByNumber(tx, n)
			require.NoError(t, err)
			require.Len(t, b.Transactions(), len(names[n]), "block %d: no transaction may be dropped", n)
			exec, ok, err := rawdb.ReadExecutedResult(tx, b.Hash())
			require.NoError(t, err)
			require.True(t, ok)
			enc, err := rlp.EncodeToBytes(b)
			require.NoError(t, err)
			row := fcBlock{Number: n, Time: b.Time(), Rules: "Osaka", Hash: b.Hash(), Root: exec.Root, ReceiptsRoot: exec.ReceiptHash, GasUsed: exec.GasUsed, Txs: []fcTx{}, RLP: enc}
			if b.Time() < times["osakaTime"] {
				row.Rules = "London"
			} else if b.Time() >= times["amsterdamTime"] {
				row.Rules = "Amsterdam"
			}
			prev := uint64(0)
			for i, rc := range rawdb.ReadRawReceipts(tx, n) {
				row.Txs = append(row.Txs, fcTx{Name: names[n][i], Status: rc.Status, Gas: rc.CumulativeGasUsed - prev, Logs: len(rc.Logs)})
				prev = rc.CumulativeGasUsed
			}
			require.Len(t, row.Txs, len(names[n]))
			out.Blocks = append(out.Blocks, row)
		}
		cs, err := hotstuff.LoadConsensusState(tx)
		require.NoError(t, err)
		qc := cs.LastCommittedQC
		require.Equal(t, out.Blocks[fcLast-1].Hash, qc.BlockHash)
		out.HeadQC = fcQC{View: uint64(qc.View), BlockHash: qc.BlockHash, Signature: qc.AggregateSignature, Signers: qc.Signers}
		return nil
	}))

	enc, err := json.MarshalIndent(out, "", " ")
	require.NoError(t, err)
	enc = append(enc, '\n')
	path := filepath.Join(fcDir, name)
	if os.Getenv("N42_PROFILE1_VECTORS_UPDATE") == "1" {
		require.NoError(t, os.WriteFile(path, enc, 0o644))
	}
	have, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, bytes.Equal(have, enc), "%s differs from what the replay makes (N42_PROFILE1_VECTORS_UPDATE=1 rewrites it)", path)
}

func TestProfile1ForkChains(t *testing.T) {
	const genesisTime = 0x6b062500 // of the standard genesis
	at := func(n uint64) uint64 { return genesisTime + fcStep*n }
	t.Run("t", func(t *testing.T) {
		fcBuild(t, "fork_chain_t.json", "S = 0; blocks 1 to 6 are before amsterdamTime, 7 to 12 from it on", map[string]uint64{"amsterdamTime": at(7)})
	})
	t.Run("s", func(t *testing.T) {
		fcBuild(t, "fork_chain_s.json", "shanghaiTime to osakaTime from block 4 on, amsterdamTime from block 8 on; a client that does not run blocks before S accepts this genesis and refuses block 1",
			map[string]uint64{"shanghaiTime": at(4), "cancunTime": at(4), "pragueTime": at(4), "osakaTime": at(4), "amsterdamTime": at(8)})
	})
}
