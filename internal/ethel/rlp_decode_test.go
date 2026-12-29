package ethel

import (
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/golang/snappy"
	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb/freezer"
)

func TestDecodeHeaderFieldsRejectsUint256Overflow(t *testing.T) {
	header := &block.Header{
		Difficulty: uint256.NewInt(1),
		Number:     uint256.NewInt(1),
		GasLimit:   30_000_000,
		BaseFee:    uint256.NewInt(1),
	}
	raw, err := rlp.EncodeToBytes(header)
	if err != nil {
		t.Fatal(err)
	}
	var fields []rlp.RawValue
	if err := rlp.DecodeBytes(raw, &fields); err != nil {
		t.Fatal(err)
	}
	overflow, err := rlp.EncodeToBytes(new(big.Int).Lsh(big.NewInt(1), 256))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		index int
	}{
		{name: "difficulty", index: 7},
		{name: "number", index: 8},
		{name: "baseFee", index: 15},
	} {
		t.Run(tc.name, func(t *testing.T) {
			malformed := append([]rlp.RawValue(nil), fields...)
			malformed[tc.index] = overflow
			if _, err := decodeHeaderFields(malformed); err == nil || !strings.Contains(err.Error(), "exceeds 256 bits") {
				t.Fatalf("decodeHeaderFields() error = %v, want uint256 overflow", err)
			}
		})
	}
}

func TestDecodeHeaderFieldsRejectsUnsupportedFields(t *testing.T) {
	header := &block.Header{Difficulty: uint256.NewInt(1), Number: uint256.NewInt(1)}
	raw, err := rlp.EncodeToBytes(header)
	if err != nil {
		t.Fatal(err)
	}
	var fields []rlp.RawValue
	if err := rlp.DecodeBytes(raw, &fields); err != nil {
		t.Fatal(err)
	}
	zero, err := rlp.EncodeToBytes(uint64(0))
	if err != nil {
		t.Fatal(err)
	}
	for len(fields) <= 23 {
		fields = append(fields, zero)
	}
	if _, err := decodeHeaderFields(fields); err == nil || !strings.Contains(err.Error(), "maximum supported is 23") {
		t.Fatalf("decodeHeaderFields() error = %v, want unsupported-field rejection", err)
	}
}

func TestDecodeHeaderFieldsPreservesBlockAccessListHash(t *testing.T) {
	balHash := types.HexToHash("0x1234")
	header := &block.Header{
		Difficulty:          uint256.NewInt(1),
		Number:              uint256.NewInt(1),
		BaseFee:             uint256.NewInt(1),
		WithdrawalsHash:     new(types.Hash),
		BlobGasUsed:         new(uint64),
		ExcessBlobGas:       new(uint64),
		ParentBeaconRoot:    new(types.Hash),
		RequestsHash:        new(types.Hash),
		BlockAccessListHash: &balHash,
	}
	raw, err := rlp.EncodeToBytes(header)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeUncleHeader(raw)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.BlockAccessListHash == nil || *decoded.BlockAccessListHash != balHash {
		t.Fatalf("blockAccessListHash = %v, want %s", decoded.BlockAccessListHash, balHash)
	}
}

func TestDecodeGethBodyRejectsUnsupportedFields(t *testing.T) {
	raw, err := rlp.EncodeToBytes([]interface{}{
		[]rlp.RawValue{}, []rlp.RawValue{}, []rlp.RawValue{}, []rlp.RawValue{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeGethBody(snappy.Encode(nil, raw)); err == nil || !strings.Contains(err.Error(), "want 2 or 3") {
		t.Fatalf("DecodeGethBody() error = %v, want unsupported-field rejection", err)
	}
}

func TestDecodeWithdrawalRejectsExtraFields(t *testing.T) {
	raw, err := rlp.EncodeToBytes([]interface{}{
		uint64(0), uint64(0), types.Address{}, uint64(0), uint64(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeGethWithdrawal(raw); err == nil || !strings.Contains(err.Error(), "want 4") {
		t.Fatalf("decodeGethWithdrawal() error = %v, want extra-field rejection", err)
	}
}

const gethAncientPath = `d:\geth\geth\chaindata\ancient\chain`

func skipIfNoGeth(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(gethAncientPath); err != nil {
		t.Skipf("Geth ancient data not available at %s", gethAncientPath)
	}
}

func TestDecodeGethGenesisHeader(t *testing.T) {
	skipIfNoGeth(t)

	tbl, err := freezer.NewFreezerTable(gethAncientPath, "headers", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	data, err := tbl.Retrieve(0)
	if err != nil {
		t.Fatal(err)
	}

	h, err := DecodeGethHeader(data)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("Genesis: number=%s difficulty=%s gasLimit=%d",
		h.Number, h.Difficulty, h.GasLimit)

	if h.Number.Uint64() != 0 {
		t.Fatalf("expected number 0, got %s", h.Number)
	}
	if h.GasLimit != 5000 {
		t.Fatalf("expected gasLimit 5000, got %d", h.GasLimit)
	}

	// Verify hash matches known Ethereum mainnet genesis hash.
	hash := h.Hash()
	expected := "d4e56740f876aef8c010b86a40d5f56745a118d0906a34e69aec8c0db1cb8fa3"
	if hash.Hex()[2:] != expected {
		t.Fatalf("genesis hash mismatch:\n  got:  %s\n  want: %s", hash.Hex(), expected)
	}
	t.Logf("Genesis hash: %s ✓", hash.Hex())
}

func TestDecodeGethHeader1M(t *testing.T) {
	skipIfNoGeth(t)

	tbl, err := freezer.NewFreezerTable(gethAncientPath, "headers", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	data, err := tbl.Retrieve(1_000_000)
	if err != nil {
		t.Fatal(err)
	}

	h, err := DecodeGethHeader(data)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("Block 1M: number=%s gasUsed=%d time=%d",
		h.Number, h.GasUsed, h.Time)

	if h.Number.Uint64() != 1_000_000 {
		t.Fatalf("expected number 1000000, got %s", h.Number)
	}
}

func TestDecodeGethPostLondonHeader(t *testing.T) {
	skipIfNoGeth(t)

	tbl, err := freezer.NewFreezerTable(gethAncientPath, "headers", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	// Block 12965000 = London fork activation.
	data, err := tbl.Retrieve(12_965_000)
	if err != nil {
		t.Fatal(err)
	}

	h, err := DecodeGethHeader(data)
	if err != nil {
		t.Fatal(err)
	}

	if h.BaseFee == nil {
		t.Fatal("expected baseFee to be set post-London")
	}
	t.Logf("London block: number=%s baseFee=%s", h.Number, h.BaseFee)
}

func TestDecodeGethPostMergeHeader(t *testing.T) {
	skipIfNoGeth(t)

	tbl, err := freezer.NewFreezerTable(gethAncientPath, "headers", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	// Block 15537394 = The Merge (first PoS block).
	data, err := tbl.Retrieve(15_537_394)
	if err != nil {
		t.Fatal(err)
	}

	h, err := DecodeGethHeader(data)
	if err != nil {
		t.Fatal(err)
	}

	if h.Difficulty.Uint64() != 0 {
		t.Fatalf("expected difficulty 0 post-merge, got %s", h.Difficulty)
	}
	t.Logf("Merge block: number=%s difficulty=%s nonce=%x",
		h.Number, h.Difficulty, h.Nonce)
}

func TestDecodeGethPostShanghaiHeader(t *testing.T) {
	skipIfNoGeth(t)

	tbl, err := freezer.NewFreezerTable(gethAncientPath, "headers", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	// Block 17034870 = Shanghai activation (first withdrawal block).
	data, err := tbl.Retrieve(17_034_870)
	if err != nil {
		t.Fatal(err)
	}

	h, err := DecodeGethHeader(data)
	if err != nil {
		t.Fatal(err)
	}

	if h.WithdrawalsHash == nil {
		t.Fatal("expected withdrawalsHash to be set post-Shanghai")
	}
	t.Logf("Shanghai block: number=%s withdrawalsHash=%s",
		h.Number, h.WithdrawalsHash.Hex())
}

func TestDecodeGethPostCancunHeader(t *testing.T) {
	skipIfNoGeth(t)

	tbl, err := freezer.NewFreezerTable(gethAncientPath, "headers", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	// Block 19426587 = Cancun activation.
	const cancunBlock = 19_426_587
	data, err := tbl.Retrieve(cancunBlock)
	if err != nil {
		t.Skipf("Cancun block %d not present in local freezer: %v", cancunBlock, err)
	}

	h, err := DecodeGethHeader(data)
	if err != nil {
		t.Fatal(err)
	}

	if h.BlobGasUsed == nil {
		t.Fatal("expected blobGasUsed to be set post-Cancun")
	}
	if h.ParentBeaconRoot == nil {
		t.Fatal("expected parentBeaconRoot to be set post-Cancun")
	}
	t.Logf("Cancun block: number=%s blobGasUsed=%d excessBlobGas=%d",
		h.Number, *h.BlobGasUsed, *h.ExcessBlobGas)
}

func TestDecodeGethGenesisBody(t *testing.T) {
	skipIfNoGeth(t)

	tbl, err := freezer.NewFreezerTable(gethAncientPath, "bodies", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	data, err := tbl.Retrieve(0)
	if err != nil {
		t.Fatal(err)
	}

	body, err := DecodeGethBody(data)
	if err != nil {
		t.Fatal(err)
	}

	if len(body.Transactions) != 0 {
		t.Fatalf("genesis should have 0 txs, got %d", len(body.Transactions))
	}
	t.Log("Genesis body: 0 txs ✓")
}

func TestDecodeGethBody46147(t *testing.T) {
	skipIfNoGeth(t)

	tbl, err := freezer.NewFreezerTable(gethAncientPath, "bodies", "c")
	if err != nil {
		t.Fatal(err)
	}
	defer tbl.Close()

	// Block 46147 = first Ethereum transaction ever.
	data, err := tbl.Retrieve(46147)
	if err != nil {
		t.Fatal(err)
	}

	body, err := DecodeGethBody(data)
	if err != nil {
		t.Fatal(err)
	}

	if len(body.Transactions) != 1 {
		t.Fatalf("expected 1 tx, got %d", len(body.Transactions))
	}
	t.Logf("Block 46147: 1 tx, nonce=%d, gasLimit=%d, uncles=%d",
		body.Transactions[0].Nonce(), body.Transactions[0].Gas(), len(body.Uncles))
}

func TestDecodeRawBlock(t *testing.T) {
	header := &block.Header{
		Difficulty: uint256.NewInt(1),
		Number:     uint256.NewInt(1),
		GasLimit:   30_000_000,
		Time:       1,
	}
	raw, err := rlp.EncodeToBytes([]interface{}{header, []rlp.RawValue{}, []rlp.RawValue{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := DecodeRawBlock(raw); err == nil {
		t.Fatal("a header without the hash of its uncles was accepted")
	}
	header.UncleHash = hash.EmptyUncleHash
	raw, err = rlp.EncodeToBytes([]interface{}{header, []rlp.RawValue{}, []rlp.RawValue{}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, withdrawals, err := DecodeRawBlock(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(withdrawals) != 0 {
		t.Fatalf("withdrawals = %d, want 0", len(withdrawals))
	}
	if got, want := decoded.Hash(), header.Hash(); got != want {
		t.Fatalf("block hash = %s, want %s", got, want)
	}
}

func TestDecodeRawBlockRejectsBlobNetworkWrapper(t *testing.T) {
	header := &block.Header{
		Difficulty: uint256.NewInt(0),
		UncleHash:  hash.EmptyUncleHash,
		Number:     uint256.NewInt(1),
		GasLimit:   30_000_000,
		Time:       1,
	}
	to := types.HexToAddress("0x1111111111111111111111111111111111111111")
	tx := transaction.NewTx(&transaction.BlobTx{
		ChainID:    uint256.NewInt(1),
		GasTipCap:  uint256.NewInt(1),
		GasFeeCap:  uint256.NewInt(2),
		Gas:        21_000,
		To:         to,
		Value:      new(uint256.Int),
		BlobFeeCap: uint256.NewInt(1),
		BlobHashes: []types.Hash{types.HexToHash("0x0100000000000000000000000000000000000000000000000000000000000001")},
		V:          new(uint256.Int),
		R:          uint256.NewInt(1),
		S:          uint256.NewInt(1),
		Sidecar: &transaction.BlobTxSidecar{
			Blobs:       []transaction.Blob{{1}},
			Commitments: []transaction.Commitment{{2}},
			Proofs:      []transaction.Proof{{3}},
		},
	})
	pooled, err := transaction.EncodeEthereumPooledTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	wrapper, err := rlp.EncodeToBytes(pooled)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := rlp.EncodeToBytes([]interface{}{
		header,
		[]rlp.RawValue{wrapper},
		[]rlp.RawValue{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := DecodeRawBlock(raw); err == nil || !strings.Contains(err.Error(), "blob sidecar in block body") {
		t.Fatalf("DecodeRawBlock() error = %v, want blob sidecar rejection", err)
	}
}

// An Amsterdam freezer header carries slotNumber (EIP-7843) at position 22;
// dropping it changes the block hash.
func TestDecodeGethHeaderKeepsAmsterdamSlotNumber(t *testing.T) {
	wh, pbr, rh, bal := types.Hash{7}, types.Hash{8}, types.Hash{9}, types.Hash{10}
	blobUsed, excess, slot := uint64(131072), uint64(393216), uint64(13_456_789)
	want := &block.Header{
		Difficulty:          uint256.NewInt(0),
		Number:              uint256.NewInt(24_000_000),
		GasLimit:            60_000_000,
		Time:                1_800_000_000,
		BaseFee:             uint256.NewInt(7),
		WithdrawalsHash:     &wh,
		BlobGasUsed:         &blobUsed,
		ExcessBlobGas:       &excess,
		ParentBeaconRoot:    &pbr,
		RequestsHash:        &rh,
		BlockAccessListHash: &bal,
		SlotNumber:          &slot,
	}
	raw, err := rlp.EncodeToBytes(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeGethHeader(snappy.Encode(nil, raw))
	if err != nil {
		t.Fatal(err)
	}
	if got.SlotNumber == nil || *got.SlotNumber != slot {
		t.Fatalf("SlotNumber = %v, want %d", got.SlotNumber, slot)
	}
	if got.Hash() != want.Hash() {
		t.Fatalf("hash %s, want %s", got.Hash().Hex(), want.Hash().Hex())
	}
}
