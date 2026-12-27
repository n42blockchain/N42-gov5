package internal

import (
	"bytes"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params"
)

func TestDecodeGenesisBalance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "decimal", input: "1000000000000000000", want: "1000000000000000000"},
		{name: "hex", input: "0x1234", want: "4660"},
		{name: "hex with leading zero", input: "0x00", want: "0"},
		{name: "empty", input: "", want: "0"},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := decodeGenesisBalance(tc.input)
			if err != nil {
				t.Fatalf("decodeGenesisBalance(%q) failed: %v", tc.input, err)
			}
			if got.Dec() != tc.want {
				t.Fatalf("decodeGenesisBalance(%q) = %s, want %s", tc.input, got.Dec(), tc.want)
			}
		})
	}
}

func TestGenesisBlockToBlockRejectsMissingConfig(t *testing.T) {
	t.Parallel()

	genesis := &GenesisBlock{
		GenesisConfig: &conf.Genesis{},
	}

	_, _, err := genesis.ToBlock()
	if !errors.Is(err, ErrGenesisNoConfig) {
		t.Fatalf("ToBlock() error = %v, want %v", err, ErrGenesisNoConfig)
	}
}

func TestGenesisBlockToBlockUsesEthereumEmptyRoots(t *testing.T) {
	t.Parallel()

	genesis := &GenesisBlock{
		GenesisConfig: &conf.Genesis{
			Config: &params.ChainConfig{},
			Alloc:  conf.GenesisAlloc{},
		},
	}

	blk, _, err := genesis.ToBlock()
	if err != nil {
		t.Fatalf("ToBlock() error = %v", err)
	}

	header, ok := blk.Header().(*block.Header)
	if !ok || header == nil {
		t.Fatalf("Header() type = %T, want *block.Header", blk.Header())
	}
	if header.TxHash != hash.EmptyRootHash {
		t.Fatalf("TxHash = %s, want EmptyRootHash %s", header.TxHash, hash.EmptyRootHash)
	}
	if header.ReceiptHash != hash.EmptyRootHash {
		t.Fatalf("ReceiptHash = %s, want EmptyRootHash %s", header.ReceiptHash, hash.EmptyRootHash)
	}
	if header.Number == nil || header.Number.Cmp(uint256.NewInt(0)) != 0 {
		t.Fatalf("Number = %v, want genesis number 0", header.Number)
	}
}

// An Amsterdam genesis header carries the empty block access list hash and
// the slot number of the genesis spec.
func TestGenesisBlockToBlockAmsterdamSlotNumber(t *testing.T) {
	t.Parallel()

	genesis := &GenesisBlock{
		GenesisConfig: &conf.Genesis{
			Config:     &params.ChainConfig{CancunBlock: big.NewInt(0), PragueTime: big.NewInt(0), OsakaTime: big.NewInt(0), GlamsterdamTime: big.NewInt(0)},
			Alloc:      conf.GenesisAlloc{},
			SlotNumber: 999,
		},
	}
	blk, _, err := genesis.ToBlock()
	if err != nil {
		t.Fatalf("ToBlock() error = %v", err)
	}
	header := blk.Header().(*block.Header)
	if header.SlotNumber == nil || *header.SlotNumber != 999 {
		t.Fatalf("SlotNumber = %v, want 999", header.SlotNumber)
	}
	if header.BlockAccessListHash == nil || *header.BlockAccessListHash != hash.EmptyUncleHash {
		t.Fatalf("BlockAccessListHash = %v, want the empty list hash", header.BlockAccessListHash)
	}
}

func TestGenesisBlockToBlockUsesExplicitHeaderFields(t *testing.T) {
	t.Parallel()

	genesis := &GenesisBlock{
		GenesisConfig: &conf.Genesis{
			Config:        &params.ChainConfig{CancunBlock: big.NewInt(0)},
			Alloc:         conf.GenesisAlloc{},
			StateRoot:     types.HexToHash("0x95a6b74fbcb35dd5bd4dc03e03236164da625fc661cadfe58674b7cd27e664e1"),
			TxHash:        hash.EmptyRootHash,
			ReceiptHash:   hash.EmptyRootHash,
			BlobGasUsed:   0,
			ExcessBlobGas: transaction.BlobTxTargetBlobGasPerBlock,
		},
	}

	blk, _, err := genesis.ToBlock()
	if err != nil {
		t.Fatalf("ToBlock() error = %v", err)
	}

	header := blk.Header().(*block.Header)
	if header.Root != genesis.GenesisConfig.StateRoot {
		t.Fatalf("Root = %s, want %s", header.Root, genesis.GenesisConfig.StateRoot)
	}
	if header.TxHash != genesis.GenesisConfig.TxHash {
		t.Fatalf("TxHash = %s, want %s", header.TxHash, genesis.GenesisConfig.TxHash)
	}
	if header.ReceiptHash != genesis.GenesisConfig.ReceiptHash {
		t.Fatalf("ReceiptHash = %s, want %s", header.ReceiptHash, genesis.GenesisConfig.ReceiptHash)
	}
	if header.BlobGasUsed == nil || *header.BlobGasUsed != genesis.GenesisConfig.BlobGasUsed {
		t.Fatalf("BlobGasUsed = %v, want %d", header.BlobGasUsed, genesis.GenesisConfig.BlobGasUsed)
	}
	if header.ExcessBlobGas == nil || *header.ExcessBlobGas != genesis.GenesisConfig.ExcessBlobGas {
		t.Fatalf("ExcessBlobGas = %v, want %d", header.ExcessBlobGas, genesis.GenesisConfig.ExcessBlobGas)
	}
}

func TestBuildConsensusExtraDataSortsSigners(t *testing.T) {
	t.Parallel()

	genesis := &conf.Genesis{
		Config: &params.ChainConfig{Consensus: params.CliqueConsensus},
		Miners: []string{
			"0x0000000000000000000000000000000000000002",
			"0x0000000000000000000000000000000000000001",
		},
	}

	extraData, err := buildConsensusExtraData(genesis)
	if err != nil {
		t.Fatalf("buildConsensusExtraData() error = %v", err)
	}
	if len(extraData) != 32+2*types.AddressLength+65 {
		t.Fatalf("extra data len = %d, want %d", len(extraData), 32+2*types.AddressLength+65)
	}

	first := types.HexToAddress("0x0000000000000000000000000000000000000001")
	second := types.HexToAddress("0x0000000000000000000000000000000000000002")
	if !bytes.Equal(extraData[32:32+types.AddressLength], first[:]) {
		t.Fatalf("first signer bytes = %x, want %x", extraData[32:32+types.AddressLength], first[:])
	}
	if !bytes.Equal(extraData[32+types.AddressLength:32+2*types.AddressLength], second[:]) {
		t.Fatalf("second signer bytes = %x, want %x", extraData[32+types.AddressLength:32+2*types.AddressLength], second[:])
	}
}

func TestGenesisBlockToBlockUsesLegacyZeroRootsForAPOS(t *testing.T) {
	t.Parallel()

	genesis := &GenesisBlock{
		GenesisConfig: &conf.Genesis{
			Config: &params.ChainConfig{Consensus: params.AposConsensu},
			Alloc:  conf.GenesisAlloc{},
		},
	}

	blk, _, err := genesis.ToBlock()
	if err != nil {
		t.Fatalf("ToBlock() error = %v", err)
	}

	header, ok := blk.Header().(*block.Header)
	if !ok || header == nil {
		t.Fatalf("Header() type = %T, want *block.Header", blk.Header())
	}
	if header.TxHash != (types.Hash{}) {
		t.Fatalf("TxHash = %s, want zero hash", header.TxHash)
	}
	if header.ReceiptHash != (types.Hash{}) {
		t.Fatalf("ReceiptHash = %s, want zero hash", header.ReceiptHash)
	}
}

func TestValidateGenesisAllocStorageOnly(t *testing.T) {
	t.Parallel()

	addr := types.Address{0xaa}
	storage := map[types.Hash]types.Hash{{1}: {2}}
	tests := []struct {
		name    string
		account conf.GenesisAccount
		wantErr bool
	}{
		{name: "storage only", account: conf.GenesisAccount{Storage: storage}, wantErr: true},
		{name: "storage only zero hex balance", account: conf.GenesisAccount{Balance: "0x0", Storage: storage}, wantErr: true},
		{name: "storage with nonce", account: conf.GenesisAccount{Nonce: 1, Storage: storage}},
		{name: "storage with balance", account: conf.GenesisAccount{Balance: "1", Storage: storage}},
		{name: "storage with code", account: conf.GenesisAccount{Code: []byte{0x60}, Storage: storage}},
		{name: "empty account no storage", account: conf.GenesisAccount{}},
	}
	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateGenesisAlloc(conf.GenesisAlloc{addr: tc.account})
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), addr.Hex()) {
				t.Fatalf("error %q does not name the address", err)
			}
		})
	}
}

// An Ethereum genesis at slot 0 keeps the slot number as an explicit zero, so
// that the stored hash is the network's. An N42 chain's genesis is unchanged.
func TestGenesisBlockAmsterdamSlotZero(t *testing.T) {
	t.Parallel()

	at0 := big.NewInt(0)
	build := func(cfg *params.ChainConfig) *block.Header {
		blk, _, err := (&GenesisBlock{GenesisConfig: &conf.Genesis{Config: cfg, Alloc: conf.GenesisAlloc{}}}).ToBlock()
		if err != nil {
			t.Fatalf("ToBlock() error = %v", err)
		}
		return blk.Header().(*block.Header)
	}
	header := build(&params.ChainConfig{CancunBlock: at0, PragueTime: at0, OsakaTime: at0, GlamsterdamTime: at0})
	if header.SlotNumber == nil || *header.SlotNumber != 0 {
		t.Fatalf("SlotNumber = %v, want an explicit 0", header.SlotNumber)
	}
	without := block.CopyHeader(header)
	without.SlotNumber = nil
	without.ResetHashCache()
	if header.Hash() == without.Hash() {
		t.Fatal("the slot number does not enter the genesis hash")
	}
	native := build(&params.ChainConfig{CancunBlock: at0, PragueTime: at0, OsakaTime: at0, GlamsterdamTime: at0, Consensus: params.HotStuffConsensus})
	if native.SlotNumber != nil {
		t.Fatalf("N42 native genesis SlotNumber = %d, want none", *native.SlotNumber)
	}
}
