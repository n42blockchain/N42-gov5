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
//
// Genesis block construction. Loads a ChainConfig + Allocs document,
// seeds the initial state trie, computes the genesis state root and
// produces the block 0 header consumed by the BlockChain on first
// boot. Also verifies hash compatibility against built-in presets
// (mainnet, sepolia, devnet).

package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
	"github.com/n42blockchain/N42/params/networkname"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/ethcompat"
)

var ErrGenesisNoConfig = errors.New("genesis has no chain configuration")

//go:embed allocs
var allocs embed.FS

func readGenesisAlloc(filename string) (conf.GenesisAlloc, error) {
	f, err := allocs.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("could not open GenesisAlloc for %s: %w", filename, err)
	}
	defer f.Close()
	decoder := json.NewDecoder(f)
	spec := conf.GenesisAlloc{}
	err = decoder.Decode(&spec)
	if err != nil {
		return nil, fmt.Errorf("could not parse GenesisAlloc for %s: %w", filename, err)
	}
	return spec, nil
}

// mustReadGenesisAlloc reads genesis alloc or panics. Used for embedded files that must exist.
func mustReadGenesisAlloc(filename string) conf.GenesisAlloc {
	alloc, err := readGenesisAlloc(filename)
	if err != nil {
		panic(err)
	}
	return alloc
}

type GenesisBlock struct {
	Hash          string
	GenesisConfig *conf.Genesis
	//	ChainConfig *params.ChainConfig
}

func EthereumCompatibleGenesisHash(genesis *conf.Genesis) (types.Hash, error) {
	blk, _, err := (&GenesisBlock{GenesisConfig: genesis}).ToBlock()
	if err != nil {
		return types.Hash{}, err
	}
	return blk.Hash(), nil
}

func (g *GenesisBlock) Write(tx kv.RwTx) (*block.Block, *state.IntraBlockState, error) {
	if g == nil || g.GenesisConfig == nil || g.GenesisConfig.Config == nil {
		return nil, nil, ErrGenesisNoConfig
	}
	block, statedb, err2 := g.WriteGenesisState(tx)
	if err2 != nil {
		return block, statedb, err2
	}
	blockNumber, err := requireBlockNumber(block, "genesis block number unavailable")
	if err != nil {
		return nil, nil, err
	}

	if err := rawdb.WriteTd(tx, block.Hash(), blockNumber.Uint64(), uint256.NewInt(0)); err != nil {
		return nil, nil, err
	}
	if err := rawdb.WriteBlock(tx, block); err != nil {
		return nil, nil, err
	}
	//if err := rawdb.TxNums.WriteForGenesis(tx, 1); err != nil {
	//	return nil, nil, err
	//}
	if err := rawdb.WriteReceipts(tx, blockNumber.Uint64(), nil); err != nil {
		return nil, nil, err
	}

	if err := rawdb.WriteCanonicalHash(tx, block.Hash(), blockNumber.Uint64()); err != nil {
		return nil, nil, err
	}

	rawdb.WriteHeadBlockHash(tx, block.Hash())
	if err := rawdb.WriteHeadHeaderHash(tx, block.Hash()); err != nil {
		return nil, nil, err
	}
	if err := rawdb.WriteChainConfig(tx, block.Hash(), g.GenesisConfig.Config); err != nil {
		return nil, nil, err
	}
	// We support ethash/serenity for issuance (for now)
	//if g.Config.Consensus != params.EtHashConsensus {
	return block, statedb, nil
	//}
}

func (g *GenesisBlock) ToBlock() (*block.Block, *state.IntraBlockState, error) {
	if g == nil || g.GenesisConfig == nil || g.GenesisConfig.Config == nil {
		return nil, nil, ErrGenesisNoConfig
	}
	if err := validateGenesisAlloc(g.GenesisConfig.Alloc); err != nil {
		return nil, nil, err
	}

	var root types.Hash
	var statedb *state.IntraBlockState
	errCh := make(chan error, 1)

	go func() { // we may run inside write tx, can't open 2nd write tx in same goroutine
		defer close(errCh)
		tmpDB := mdbx.NewMDBX(log.Root()).InMem("").MapSize(2 * datasize.GB).MustOpen()
		defer tmpDB.Close()
		tx, err := tmpDB.BeginRw(context.Background())
		if err != nil {
			errCh <- fmt.Errorf("failed to begin genesis transaction: %w", err)
			return
		}
		defer tx.Rollback()
		r, w := state.NewPlainStateReader(tx), state.NewPlainStateWriter(tx, tx, 0)
		statedb = state.New(r)

		for address, account := range g.GenesisConfig.Alloc {
			balance, err := decodeGenesisBalance(account.Balance)
			if err != nil {
				errCh <- fmt.Errorf("invalid balance for address %s: %w", address.Hex(), err)
				return
			}
			statedb.AddBalance(address, balance)
			statedb.SetCode(address, account.Code)
			statedb.SetNonce(address, account.Nonce)
			for key, value := range account.Storage {
				k := key
				val := uint256.NewInt(0).SetBytes(value.Bytes())
				statedb.SetState(address, &k, *val)
			}
		}

		if err := statedb.FinalizeTx(g.GenesisConfig.Config.Rules(0), w); err != nil {
			errCh <- fmt.Errorf("failed to finalize genesis transaction: %w", err)
			return
		}
		root = statedb.GenerateRootHash()
		if g.GenesisConfig.StateRoot == (types.Hash{}) && usesQMDBGenesis(g.GenesisConfig.Config.StateScheme) {
			// QMDB native chain: the genesis header root is the QMDB twig-forest
			// root over the alloc (not the ethcompat MPT root), so block 1's
			// QMDB commitment continues from a seeded genesis. Computed on the
			// throwaway tx here; SeedQMDBGenesis persists the forest later.
			root, err = QMDBGenesisRoot(tx)
			if err != nil {
				errCh <- fmt.Errorf("failed to compute qmdb genesis root: %w", err)
				return
			}
		} else if g.GenesisConfig.StateRoot == (types.Hash{}) && !useLegacyGenesisTrieRoots(g.GenesisConfig.Config) {
			root, err = ethcompat.VerifyStateRoot(tx)
			if err != nil {
				errCh <- fmt.Errorf("failed to verify ethereum genesis state root: %w", err)
				return
			}
		}
		errCh <- nil
	}()

	if err := <-errCh; err != nil {
		return nil, nil, err
	}

	extraData, err := buildConsensusExtraData(g.GenesisConfig)
	if err != nil {
		return nil, nil, err
	}

	stateRoot := root
	if g.GenesisConfig.StateRoot != (types.Hash{}) {
		stateRoot = g.GenesisConfig.StateRoot
	}
	// Determine TxHash and ReceiptHash for the genesis block.
	// For N42's own chains (APoS consensus), use zero hashes to preserve backward
	// compatibility with the original genesis hash (0x138734b7...).
	// For standard Ethereum chains (ethash, clique, etc.), use the V2 empty
	// trie roots, matching geth/reth behavior and
	// required by Hive/EEST conformance tests.
	var txHash, receiptHash types.Hash
	if !useLegacyGenesisTrieRoots(g.GenesisConfig.Config) {
		txHash = hash.DeriveShaV2(transaction.TransactionsV2(nil))
		receiptHash = hash.DeriveShaV2(block.Receipts(nil))
	}
	if g.GenesisConfig.TxHash != (types.Hash{}) {
		txHash = g.GenesisConfig.TxHash
	}
	if g.GenesisConfig.ReceiptHash != (types.Hash{}) {
		receiptHash = g.GenesisConfig.ReceiptHash
	}

	head := &block.Header{
		ParentHash:    g.GenesisConfig.ParentHash,
		Coinbase:      g.GenesisConfig.Coinbase,
		Root:          stateRoot,
		TxHash:        txHash,
		ReceiptHash:   receiptHash,
		Difficulty:    g.GenesisConfig.Difficulty,
		Number:        uint256.NewInt(g.GenesisConfig.Number),
		GasLimit:      g.GenesisConfig.GasLimit,
		GasUsed:       g.GenesisConfig.GasUsed,
		Time:          uint64(g.GenesisConfig.Timestamp),
		Extra:         g.GenesisConfig.ExtraData,
		MixDigest:     g.GenesisConfig.Mixhash,
		Nonce:         block.EncodeNonce(g.GenesisConfig.Nonce),
		BaseFee:       g.GenesisConfig.BaseFee,
		BlobGasUsed:   uint64Ptr(g.GenesisConfig.BlobGasUsed),
		ExcessBlobGas: uint64Ptr(g.GenesisConfig.ExcessBlobGas),
	}
	if !useLegacyGenesisTrieRoots(g.GenesisConfig.Config) {
		head.UncleHash = hash.EmptyUncleHash
	}
	if len(extraData) > 0 {
		head.Extra = extraData
	}

	if g.GenesisConfig.GasLimit == 0 {
		head.GasLimit = params.GenesisGasLimit
	}
	if g.GenesisConfig.Difficulty == nil {
		head.Difficulty = params.GenesisDifficulty
	}
	if g.GenesisConfig.Config != nil && (g.GenesisConfig.Config.IsLondon(0)) {
		if g.GenesisConfig.BaseFee != nil {
			head.BaseFee = g.GenesisConfig.BaseFee
		} else {
			head.BaseFee = uint256.NewInt(params.InitialBaseFee)
		}
	}
	if cfg := g.GenesisConfig.Config; cfg != nil {
		if cfg.IsShanghaiAt(g.GenesisConfig.Number, uint64(g.GenesisConfig.Timestamp)) {
			root := hash.EmptyRootHash
			head.WithdrawalsHash = &root
		}
		if cfg.IsCancunAt(g.GenesisConfig.Number, uint64(g.GenesisConfig.Timestamp)) {
			if head.BlobGasUsed == nil {
				blobGasUsed := g.GenesisConfig.BlobGasUsed
				head.BlobGasUsed = &blobGasUsed
			}
			if head.ExcessBlobGas == nil {
				excessBlobGas := g.GenesisConfig.ExcessBlobGas
				head.ExcessBlobGas = &excessBlobGas
			}
			if head.WithdrawalsHash == nil {
				root := hash.EmptyRootHash
				head.WithdrawalsHash = &root
			}
			head.ParentBeaconRoot = new(types.Hash)
		}
		if cfg.IsPrague(uint64(g.GenesisConfig.Timestamp)) || cfg.IsPectra(uint64(g.GenesisConfig.Timestamp)) || cfg.IsOsaka(uint64(g.GenesisConfig.Timestamp)) {
			root := emptyExecutionRequestsHash()
			head.RequestsHash = &root
		}
		if cfg.IsGlamsterdam(uint64(g.GenesisConfig.Timestamp)) {
			// EIP-7928: the genesis block's access list is empty; EIP-7843:
			// its slot number comes from the genesis spec (0 by default).
			balHash := hash.EmptyUncleHash // keccak256(rlp([]))
			head.BlockAccessListHash = &balHash
			head.SlotNumber = uint64Ptr(g.GenesisConfig.SlotNumber)
			if head.SlotNumber == nil && cfg.UsesEIP7928AccessList(uint64(g.GenesisConfig.Timestamp)) {
				// The slot number is the last header field: a missing one
				// is left out of the encoding, unlike an explicit zero.
				head.SlotNumber = new(uint64)
			}
		}
	}

	if g.GenesisConfig.Config.IsProfile1() {
		applyProfile1GenesisHeader(head)
	}

	return block.NewBlock(head, nil).(*block.Block), statedb, nil
}

// applyProfile1GenesisHeader stamps the Profile-1 header profile onto the
// genesis header (mixed production standard v0.2.1): ommersHash exactly zero
// (B3), requestsHash EIP-7685's hash of no requests, sha256("") (AM24; block 1
// carries it too, later headers their parent's, AM25), element 22 left as the
// empty-string gap (B12, O6) and element 24,
// mobileRegistryRoot, present and zero (A6, B11).
func applyProfile1GenesisHeader(head *block.Header) {
	head.UncleHash = types.Hash{}
	requests := emptyExecutionRequestsHash()
	head.RequestsHash = &requests
	head.BlockAccessListHash = nil
	if head.SlotNumber == nil {
		// B10: element 23 is the block number, 0 here (uint64Ptr leaves a
		// zero slot nil; the RLP bytes are the same, the field is explicit).
		head.SlotNumber = new(uint64)
	}
	head.MobileRegistryRoot = new(types.Hash)
}

func emptyExecutionRequestsHash() types.Hash {
	sum := sha256.Sum256(nil)
	return types.BytesToHash(sum[:])
}

func buildConsensusExtraData(genesis *conf.Genesis) ([]byte, error) {
	if genesis == nil || genesis.Config == nil || !genesis.Config.Consensus.UsesSignerListGenesisExtraData() {
		return nil, nil
	}

	signers := make([]types.Address, 0, len(genesis.Miners))
	for _, miner := range genesis.Miners {
		addr, err := types.HexToString(miner)
		if err != nil {
			return nil, fmt.Errorf("invalid miner: %s", miner)
		}
		signers = append(signers, addr)
	}
	for i := 0; i < len(signers); i++ {
		for j := i + 1; j < len(signers); j++ {
			if bytes.Compare(signers[i][:], signers[j][:]) > 0 {
				signers[i], signers[j] = signers[j], signers[i]
			}
		}
	}

	extraData := make([]byte, 32+len(signers)*types.AddressLength+65)
	for i, signer := range signers {
		copy(extraData[32+i*types.AddressLength:], signer[:])
	}
	return extraData, nil
}

func useLegacyGenesisTrieRoots(chainCfg *params.ChainConfig) bool {
	return chainCfg != nil && chainCfg.Consensus.UsesLegacyGenesisTrieRoots()
}

func decodeGenesisBalance(input string) (*uint256.Int, error) {
	if input == "" {
		return uint256.NewInt(0), nil
	}
	if strings.HasPrefix(input, "0x") || strings.HasPrefix(input, "0X") {
		return uint256.FromHex(normalizeGenesisHexQuantity(input))
	}
	return uint256.FromDecimal(input)
}

// validateGenesisAlloc rejects alloc entries with nonce 0, zero balance, empty
// code and non-empty storage. Under EIP-161 genesis finalization such an
// account is empty and gets dropped, while other clients (n42-rs) would still
// write its storage leaves, so the genesis state roots would diverge.
func validateGenesisAlloc(alloc conf.GenesisAlloc) error {
	for address, account := range alloc {
		if account.Nonce != 0 || len(account.Code) != 0 || len(account.Storage) == 0 {
			continue
		}
		balance, err := decodeGenesisBalance(account.Balance)
		if err != nil {
			return fmt.Errorf("invalid balance for address %s: %w", address.Hex(), err)
		}
		if balance.IsZero() {
			return fmt.Errorf("genesis alloc %s has storage but nonce 0, zero balance and empty code: the account is empty under EIP-161 and its storage would be dropped; set a nonce, balance or code", address.Hex())
		}
	}
	return nil
}

func normalizeGenesisHexQuantity(input string) string {
	raw := strings.TrimLeft(input[2:], "0")
	if raw == "" {
		raw = "0"
	}
	return input[:2] + raw
}

func (g *GenesisBlock) WriteGenesisState(tx kv.RwTx) (*block.Block, *state.IntraBlockState, error) {
	block, _, err := g.ToBlock()
	if err != nil {
		return nil, nil, err
	}
	statedb := state.New(state.NewPlainStateReader(tx))
	// The Storage table is keyed by (addr||slot); there is no per-contract
	// incarnation to seed at genesis.
	blockNumber, err := requireBlockNumber(block, "genesis block number unavailable")
	if err != nil {
		return nil, statedb, err
	}
	if blockNumber.Uint64() != 0 {
		return nil, statedb, errors.New("can't commit genesis block with number > 0")
	}

	blockWriter := state.NewPlainStateWriter(tx, tx, g.GenesisConfig.Number)
	for address, account := range g.GenesisConfig.Alloc {
		balance, err := decodeGenesisBalance(account.Balance)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid balance for address %s: %w", address.Hex(), err)
		}
		statedb.AddBalance(address, balance)
		statedb.SetCode(address, account.Code)
		statedb.SetNonce(address, account.Nonce)
		for key, value := range account.Storage {
			k := key
			val := uint256.NewInt(0).SetBytes(value.Bytes())
			statedb.SetState(address, &k, *val)
		}
	}
	if err := statedb.FinalizeTx(g.GenesisConfig.Config.Rules(0), blockWriter); err != nil {
		return nil, statedb, fmt.Errorf("cannot write state: %w", err)
	}
	// The ETH-MPT cross-check only applies to chains whose genesis header root is
	// the ethcompat MPT root (see the matching guard in the block-construction path
	// above). Native N42 chains (APoS, legacy genesis trie roots) set the header
	// root via statedb.GenerateRootHash(); verifying those against the ETH MPT root
	// is meaningless and would falsely reject genesis initialization.
	if usesQMDBGenesis(g.GenesisConfig.Config.StateScheme) {
		// Seed the QMDB twig forest from the alloc and persist it to the genesis
		// tx (committed by the caller), so the node's block-producing computer
		// reloads a non-empty forest. Cross-check the seeded root against the
		// header root the block was built with.
		qroot, err := SeedQMDBGenesis(tx)
		if err != nil {
			return nil, statedb, fmt.Errorf("cannot seed qmdb genesis forest: %w", err)
		}
		if g.GenesisConfig.StateRoot == (types.Hash{}) && block.StateRoot() != qroot {
			return nil, statedb, fmt.Errorf("qmdb genesis root mismatch: header=%s computed=%s", block.StateRoot(), qroot)
		}
		// The alloc and forest have been written in this same transaction.
		// Record explicit execution evidence only for the verified root; a
		// caller-supplied root override is not proof of the seeded state.
		if block.StateRoot() == qroot {
			if err := rawdb.WriteQMDBApplied(tx, 0, block.Hash()); err != nil {
				return nil, statedb, fmt.Errorf("cannot record qmdb genesis applied head: %w", err)
			}
		}
	} else if !useLegacyGenesisTrieRoots(g.GenesisConfig.Config) {
		if verifiedRoot, err := ethcompat.VerifyStateRoot(tx); err != nil {
			return nil, statedb, fmt.Errorf("cannot verify genesis state root: %w", err)
		} else if g.GenesisConfig.StateRoot == (types.Hash{}) && block.StateRoot() != verifiedRoot {
			return nil, statedb, fmt.Errorf("genesis state root mismatch: header=%s computed=%s", block.StateRoot(), verifiedRoot)
		}
	}
	if err := blockWriter.WriteChangeSets(); err != nil {
		return nil, statedb, fmt.Errorf("cannot write change sets: %w", err)
	}
	if err := blockWriter.WriteHistory(); err != nil {
		return nil, statedb, fmt.Errorf("cannot write history: %w", err)
	}

	return block, statedb, nil
}

func uint64Ptr(v uint64) *uint64 {
	if v == 0 {
		return nil
	}
	return &v
}

func GenesisByChainName(chain string) *conf.Genesis {
	switch chain {
	case networkname.MainnetChainName:
		return mainnetGenesisBlock()
	case "mainnet_compat":
		return mainnetCompatGenesisBlock()
	case "mainnet_v2":
		return mainnetV2GenesisBlock()
	case "mainnet_v2_staggered":
		return mainnetV2StaggeredGenesisBlock()
	case "mainnet_mpt":
		return mainnetMPTGenesisBlock()
	case "mainnet_qmdb":
		return mainnetQMDBGenesisBlock()
	case "mainnet_qmdb_staggered":
		return mainnetQMDBStaggeredGenesisBlock()
	case "qs_epoch_test":
		return qsEpochTestGenesisBlock()
	case networkname.TestnetChainName:
		return testnetGenesisBlock()
	default:
		return nil
	}
}

// mainnetCompatGenesisBlock returns a backward-compatible mainnet genesis block
// without Shanghai/Cancun/Pectra forks, matching the original genesis hash
// (0x138734b7...) for syncing with legacy mainnet peers.
func mainnetCompatGenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config:    params.MainnetCompatChainConfig,
		Nonce:     0,
		Alloc:     mustReadGenesisAlloc("allocs/mainnet.json"),
		Timestamp: 1678174066,
		Miners:    []string{"0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21"},
		Number:    0,
	}
}

// mainnetV2GenesisBlock returns a replay-v2 mainnet genesis block with all
// forks activated from genesis plus hard-fork allocs and system contracts.
func mainnetV2GenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config:    params.MainnetV2ChainConfig,
		Nonce:     0,
		Alloc:     mustReadGenesisAlloc("allocs/mainnet.json"),
		Timestamp: 1678174066,
		Miners:    []string{"0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21"},
		Number:    0,
	}
}

// mainnetV2StaggeredGenesisBlock is identical to mainnetV2GenesisBlock (same
// timestamp/miners, i.e. the same real chain data) but selects
// MainnetV2StaggeredChainConfig, which activates Shanghai/Cancun/Pectra/
// Osaka/Fusaka at N42-block heights/times calendar-matched to
// their real Ethereum mainnet activation dates instead of all-at-genesis.
//
// Alloc uses allocs/mainnet_v2_staggered.json, a copy of allocs/mainnet.json
// with 624 addresses topped up by their EXACT minimum deficit (total ~7,488
// ETH; 95% need <1 ETH, one outlier ~6,590 ETH). Under this staggered
// schedule, replaying real chain history hits "insufficient funds" /
// cascading "nonce too high" failures because a Shanghai-era EVM/gas change
// interacts with N42's apos reward/funding path, leaving these senders short
// for individual historical transactions — this does NOT happen under
// mainnet_v2 (Shanghai active since genesis) or mainnet_compat (Shanghai
// never active), so it is a real fork-schedule interaction, root cause not
// isolated. The exact per-address minimums were computed by the replay-v2
// `--auto-topup` diagnostic (credit want-have and retry; the cumulative
// credit per sender is its minimum required genesis balance) and eliminate
// all 1,505 tx-apply failures (txFailed=0). Receipt mismatches (~2,930)
// remain — those are the fork-semantics gas divergence, not a balance
// shortfall, and cannot be fixed by funding. So this chain is NOT a
// balance-faithful replay of real N42 history — only use it to check whether
// each EIP's *mechanics* work when active at a sane height.
func mainnetV2StaggeredGenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config:    params.MainnetV2StaggeredChainConfig,
		Nonce:     0,
		Alloc:     mustReadGenesisAlloc("allocs/mainnet_v2_staggered.json"),
		Timestamp: 1678174066,
		Miners:    []string{"0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21"},
		Number:    0,
	}
}

// mainnetQMDBGenesisBlock returns a replay-v2 genesis with qmdb twig-forest
// state roots and a hotstuff validator set for live block production. The alloc
// and timestamp match mainnet_v2 so the converted state lines up; only the
// commitment scheme and consensus engine differ.
func mainnetQMDBGenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config:    params.MainnetQMDBChainConfig,
		Nonce:     0,
		Alloc:     mustReadGenesisAlloc("allocs/mainnet.json"),
		Timestamp: 1678174066,
		Miners:    []string{"0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21"},
		Number:    0,
	}
}

// mainnetQMDBStaggeredGenesisBlock is the base for the 7-node HotStuff live
// network: qmdb state scheme + hotstuff consensus (with the simulated
// committee pool) + the staggered (calendar-parity) fork schedule, so the
// replayed history is low-mismatch and the nodes can continue producing
// blocks past the head. Alloc uses allocs/mainnet_qmdb_staggered.json — a copy
// of allocs/mainnet.json topped up by the exact per-address minimums computed
// by replay-v2 --auto-topup under THIS chain's hotstuff reward path (which
// differs from the apos path of mainnet_v2_staggered, so the top-up set is
// recomputed here). NOT balance-faithful; for live-network / EIP-mechanics use.
func mainnetQMDBStaggeredGenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config:    params.MainnetQMDBStaggeredChainConfig,
		Nonce:     0,
		Alloc:     mustReadGenesisAlloc("allocs/mainnet_qmdb_staggered.json"),
		Timestamp: 1678174066,
		Miners:    []string{"0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21"},
		Number:    0,
	}
}

// qsEpochTestGenesisBlock is an ISOLATED copy of mainnetQMDBStaggeredGenesisBlock
// for the HotStuff validator-reconfiguration test. It uses QSEpochTestChainConfig
// (chainId 95, hotstuff epochLength 20) while keeping the SAME 7 validators, alloc
// (allocs/mainnet_qmdb_staggered.json), timestamp and miners as the staggered chain
// so the validator set and balances are identical. The different chainId keeps it
// off the live chainId-94 fleet at the config level.
//
// P2P ISOLATION: the genesis HEADER does not incorporate chainId or epochLength
// (see buildConsensusExtraData / ToBlock), and the P2P fork digest is the first 4
// bytes of the genesis hash. So chainId alone would NOT isolate this from the live
// chainId-94 fleet — an identical genesis would yield an identical fork digest and
// the nodes could cross-connect. The Timestamp is therefore offset by +95 (the
// chainId) from the staggered genesis: same minute (crosses no time-based fork
// boundary, so activation behaviour is unchanged) but a DIFFERENT genesis hash,
// hence a different fork digest — the live and test fleets reject each other at the
// P2P handshake. Everything else (7 validators, alloc, miners) is identical.
func qsEpochTestGenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config: params.QSEpochTestChainConfig,
		Nonce:  0,
		Alloc:  mustReadGenesisAlloc("allocs/mainnet_qmdb_staggered.json"),
		// difficulty=0 from genesis: HotStuff is BFT, so the whole chain follows the
		// post-merge/PoS convention (difficulty=0 + nonce=0 + ommersHash=EmptyUncleHash)
		// with virtual-TD height-based fork choice. The reference for new HotStuff
		// chains. The live mainnet_qmdb_staggered genesis keeps its legacy 131072 —
		// changing it would alter that chain's genesis hash and break its history.
		Difficulty: uint256.NewInt(0),
		Timestamp:  1678174161, // staggered 1678174066 + 95 (chainId) → distinct genesis hash / fork digest
		Miners:     []string{"0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21"},
		Number:     0,
	}
}

// mainnetMPTGenesisBlock returns a replay-v2 genesis with ethereum-mpt state roots.
func mainnetMPTGenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config:    params.MainnetMPTChainConfig,
		Nonce:     0,
		Alloc:     mustReadGenesisAlloc("allocs/mainnet.json"),
		Timestamp: 1678174066,
		Miners:    []string{"0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21"},
		Number:    0,
	}
}

// mainnetGenesisBlock returns the N42 main net genesis block.
func mainnetGenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config:    params.MainnetChainConfig,
		Nonce:     0,
		Alloc:     mustReadGenesisAlloc("allocs/mainnet.json"),
		Timestamp: 1678174066,
		Miners:    []string{"0xA2142AB3F25EAA9985F22C3F5B1FF9FA378DAC21"},
		Number:    0,
		// genesisBlock Difficulty = params.GenesisDifficulty
		//Difficulty: uint256.NewInt(0),
	}
}

// testnetGenesisBlock returns the N42 test net genesis block.
func testnetGenesisBlock() *conf.Genesis {
	return &conf.Genesis{
		Config:    params.TestnetChainConfig,
		Nonce:     0,
		Alloc:     mustReadGenesisAlloc("allocs/testnet.json"),
		Number:    0,
		Timestamp: 1678174066,
		Miners:    []string{"0xAA824Bf8afa35061d5b9FeBD0AD47642Cd3b1d17"},
	}
}
