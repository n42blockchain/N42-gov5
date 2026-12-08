// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/params"
)

const nextBlockVectorPath = "testdata/cp1_next_block_vector.json"

const nextBlockEncodingNote = "gov5 Block.EncodeRLP (common/block/block.go, blockRLP): " +
	"rlp([header, [each tx's EIP-2718 bytes as an RLP string], verifiers, rewards]) with the optional fifth " +
	"(zkproof) slot absent. These are the bytes gov5 sends to n42-rs and n42-26 on bodies_by_range/2 " +
	"(internal/sync/v11/range.go EncodeBlockPayload) and the block chunk wire " +
	"(internal/sync/rpc_chunked_response.go encodeBlockChunkPayload), both rlp.EncodeToBytes(block)."

type nextBlockVectorTx struct {
	Type      uint8  `json:"type"`
	Protected bool   `json:"protected"`
	Hash      string `json:"hash"`
}

type nextBlockVectorReward struct {
	Address string `json:"address"`
	Amount  string `json:"amount"`
}

type nextBlockVector struct {
	Description     string                  `json:"description"`
	Encoding        string                  `json:"encoding"`
	ChainID         uint64                  `json:"chain_id"`
	Number          uint64                  `json:"number"`
	BlockHash       string                  `json:"block_hash"`
	TxRoot          string                  `json:"tx_root"`
	WithdrawalsRoot string                  `json:"withdrawals_root"`
	OmmersHash      string                  `json:"ommers_hash"`
	Txs             []nextBlockVectorTx     `json:"txs"`
	Rewards         []nextBlockVectorReward `json:"rewards"`
	FileSHA256      string                  `json:"file_sha256"`
	FileHex         string                  `json:"file_hex"`
}

// buildNextBlockVector builds the shared vector block: a protected (EIP-155)
// legacy transaction, an EIP-1559 transaction and two rewards. The key is
// derived from a fixed test string; it holds nothing.
func buildNextBlockVector(t *testing.T) (*block.Block, nextBlockVector) {
	t.Helper()
	const chainID = 1144
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte("cp1 next-block vector test key (holds nothing)")))
	if err != nil {
		t.Fatal(err)
	}
	signer := transaction.LatestSignerForChainID(big.NewInt(chainID))
	to := types.HexToAddress("0x00000000000000000000000000000000000000aa")
	legacy, err := transaction.SignTx(transaction.NewTx(&transaction.LegacyTx{
		Nonce: 0, GasPrice: uint256.NewInt(2_000_000_000), Gas: 21_000, To: &to, Value: uint256.NewInt(1),
	}), signer, key)
	if err != nil {
		t.Fatal(err)
	}
	cid := uint256.NewInt(chainID)
	dyn, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID: cid, Nonce: 1, GasTipCap: uint256.NewInt(1_000_000_000), GasFeeCap: uint256.NewInt(3_000_000_000),
		Gas: 50_000, To: &to, Value: uint256.NewInt(2), Data: []byte{0xde, 0xad, 0xbe, 0xef},
	}), signer, key)
	if err != nil {
		t.Fatal(err)
	}
	txs := []*transaction.Transaction{legacy, dyn}
	rewards := block.Rewards{
		{Address: types.HexToAddress("0x00000000000000000000000000000000000000c1"), Amount: uint256.NewInt(1_000_000_000_000_000_000)},
		{Address: types.HexToAddress("0x00000000000000000000000000000000000000c2"), Amount: uint256.NewInt(500_000_000_000_000_000)},
	}
	wh := hash.DeriveSha(rewards)
	zero, slot := uint64(0), uint64(7)
	rq := types.HexToHash("0xe3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855")
	h := &block.Header{
		ParentHash: types.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111"),
		Coinbase:   types.HexToAddress("0x00000000000000000000000000000000000000c1"),
		Root:       types.HexToHash("0x2222222222222222222222222222222222222222222222222222222222222222"),
		TxHash:     hash.DeriveShaErigon(transaction.EthTransactions(txs)),
		Difficulty: uint256.NewInt(0), Number: uint256.NewInt(7), GasLimit: 60_000_000, GasUsed: 0,
		Time: 1_800_000_000, Extra: []byte("N42H"), BaseFee: uint256.NewInt(1_000_000_000),
		WithdrawalsHash: &wh, BlobGasUsed: &zero, ExcessBlobGas: &zero,
		ParentBeaconRoot: new(types.Hash), RequestsHash: &rq, SlotNumber: &slot, MobileRegistryRoot: new(types.Hash),
	}
	blk := block.NewBlockFromStorage(h.Hash(), h, &block.Body{Txs: txs, Rewards: rewards})
	enc, err := rlp.EncodeToBytes(blk)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(enc)
	v := nextBlockVector{
		Description: "CP1 next-block.rlp shared vector: block P+1 as the bundle file carries it, " +
			"with a protected (EIP-155) legacy tx, an EIP-1559 tx and non-empty rewards (withdrawals root). " +
			"A reader decodes file_hex and checks (a)-(e) against the header inside it.",
		Encoding: nextBlockEncodingNote, ChainID: chainID, Number: 7, BlockHash: blk.Hash().Hex(),
		TxRoot: h.TxHash.Hex(), WithdrawalsRoot: wh.Hex(), OmmersHash: h.UncleHash.Hex(),
		FileSHA256: hex.EncodeToString(sum[:]), FileHex: "0x" + hex.EncodeToString(enc),
	}
	for _, tx := range txs {
		v.Txs = append(v.Txs, nextBlockVectorTx{Type: tx.Type(), Protected: tx.Protected(), Hash: tx.Hash().Hex()})
	}
	for _, r := range rewards {
		v.Rewards = append(v.Rewards, nextBlockVectorReward{Address: r.Address.Hex(), Amount: r.Amount.Dec()})
	}
	return blk, v
}

// The shared vector regenerates byte for byte, decodes, and passes the
// reader's checks. N42_UPDATE_VECTORS=1 rewrites it.
func TestNextBlockVector(t *testing.T) {
	_, v := buildNextBlockVector(t)
	want, err := json.MarshalIndent(&v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("N42_UPDATE_VECTORS") == "1" {
		if err := os.MkdirAll(filepath.Dir(nextBlockVectorPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nextBlockVectorPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(nextBlockVectorPath)
	if err != nil {
		t.Fatalf("read the vector (N42_UPDATE_VECTORS=1 writes it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s does not regenerate byte for byte", nextBlockVectorPath)
	}

	var stored nextBlockVector
	if err := json.Unmarshal(got, &stored); err != nil {
		t.Fatal(err)
	}
	if len(stored.Txs) != 2 || stored.Txs[0].Type != transaction.LegacyTxType || !stored.Txs[0].Protected ||
		stored.Txs[1].Type != transaction.DynamicFeeTxType || len(stored.Rewards) == 0 {
		t.Fatalf("vector shape: %+v %+v", stored.Txs, stored.Rewards)
	}
	data, err := hex.DecodeString(stored.FileHex[2:])
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != stored.FileSHA256 {
		t.Fatal("file_sha256 does not match file_hex")
	}
	dec := new(block.Block)
	if err := rlp.DecodeBytes(data, dec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if re, _ := rlp.EncodeToBytes(dec); !bytes.Equal(re, data) {
		t.Fatal("the decoded block does not re-encode to the file bytes")
	}
	hdr := dec.Header().(*block.Header)
	if dec.Hash().Hex() != stored.BlockHash || hdr.TxHash.Hex() != stored.TxRoot || hdr.WithdrawalsHash.Hex() != stored.WithdrawalsRoot {
		t.Fatalf("decoded hash %s txRoot %s withdrawalsRoot %s", dec.Hash().Hex(), hdr.TxHash.Hex(), hdr.WithdrawalsHash.Hex())
	}
	cfg := &params.ChainConfig{N42Profile: params.N42Profile1, ChainID: big.NewInt(int64(stored.ChainID))}
	if _, err := snapshotjoin.DecodeNextBlock(cfg, data, hdr); err != nil {
		t.Fatalf("the vector fails the reader's checks: %v", err)
	}
	// Bound to its header: a different header refuses it.
	other := block.CopyHeader(hdr)
	other.GasLimit++
	other.ResetHashCache()
	if _, err := snapshotjoin.DecodeNextBlock(cfg, data, other); err == nil {
		t.Fatal("the vector passed against another header")
	}
}
