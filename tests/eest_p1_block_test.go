package tests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
	"github.com/n42blockchain/N42/tests/eest"
)

// eestP1BlocksOutEnv names the file for the result lines; it turns the test on.
const eestP1BlocksOutEnv = "N42_EEST_P1_BLOCKS_OUT"

// Finalize pays nothing: the fixtures have no rewards.
func (eestP1Engine) Finalize(consensus.ChainHeaderReader, block.IHeader, *state.IntraBlockState, []*transaction.Transaction, []block.IHeader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
	return nil, nil, nil
}

type eestBlockFixture struct {
	Network string                        `json:"network"`
	Pre     map[types.Address]eestAccount `json:"pre"`
	Genesis struct {
		Number eest.Uint64 `json:"number"`
		Hash   types.Hash  `json:"hash"`
	} `json:"genesisBlockHeader"`
	Blocks []struct {
		ExpectException string `json:"expectException"`
		Header          struct {
			ParentHash types.Hash    `json:"parentHash"`
			Coinbase   types.Address `json:"coinbase"`
			Number     eest.Uint64   `json:"number"`
			GasLimit   eest.Uint64   `json:"gasLimit"`
			Timestamp  eest.Uint64   `json:"timestamp"`
			BaseFee    *eest.Big     `json:"baseFeePerGas"`
			Hash       types.Hash    `json:"hash"`
		} `json:"blockHeader"`
		Transactions []struct {
			Type eest.Uint64 `json:"type"`
		} `json:"transactions"`
		Withdrawals []json.RawMessage `json:"withdrawals"`
		Receipts    []struct {
			Status            bool        `json:"status"`
			CumulativeGasUsed eest.Uint64 `json:"cumulativeGasUsed"`
		} `json:"receipts"`
		RLP hexutil.Bytes `json:"rlp"`
	} `json:"blocks"`
}

// wanted reports whether the case belongs to the set: every block valid,
// without blob transactions and withdrawals, one with two or more transactions.
func (fx *eestBlockFixture) wanted() bool {
	several := false
	for i := range fx.Blocks {
		b := &fx.Blocks[i]
		if b.ExpectException != "" || len(b.Withdrawals) > 0 {
			return false
		}
		for _, tx := range b.Transactions {
			if tx.Type == transaction.BlobTxType {
				return false
			}
		}
		several = several || len(b.Transactions) > 1
	}
	return several
}

// TestEESTBlocksOnProfile1 imports the blocks of the EEST blockchain tests of
// Osaka and Amsterdam on a Profile 1 chain, once with Process and once with
// ProcessParallel, and compares status and gas of each receipt with the
// fixture. It writes one line a block: name, place, ok|refused, block gas,
// receipts root, QMDB root. What differs from the fixture goes to a second file.
func TestEESTBlocksOnProfile1(t *testing.T) {
	out := os.Getenv(eestP1BlocksOutEnv)
	if out == "" {
		t.Skipf("set %s and %s to run", eestP1BlocksOutEnv, eest.EnvDir)
	}
	cfgs := eestP1Configs(t)
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	root, files, err := eest.FixtureFiles(eest.Dir(), "blockchain_tests")
	if err != nil {
		t.Fatal(err)
	}
	var lines, differs []string
	cases, fast := 0, 0
	for _, rel := range files {
		if !strings.HasPrefix(rel, "for_osaka/") && !strings.HasPrefix(rel, "for_amsterdam/") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		var fixtures map[string]eestBlockFixture
		if err := json.Unmarshal(raw, &fixtures); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		for name, fx := range fixtures {
			if strings.Contains(name, "state_test") || !fx.wanted() {
				continue
			}
			cases++
			run := func(parallel bool) (got, diff []string, fast int) {
				if err := eest.Guard(func() (err error) {
					got, diff, fast, err = runEESTBlocksOnProfile1(cfgs[fx.Network], name, &fx, parallel)
					return err
				}); err != nil {
					t.Errorf("%s: %v", name, err)
				}
				return got, diff, fast
			}
			serial, diff, _ := run(false)
			again, _, n := run(true)
			if !slices.Equal(serial, again) {
				t.Errorf("%s: serial %v, parallel %v", name, serial, again)
			}
			lines, differs, fast = append(lines, serial...), append(differs, diff...), fast+n
		}
	}
	t.Logf("%d cases, %d blocks, %d of them on the parallel road, %d receipts differ", cases, len(lines), fast, len(differs))
	sort.Strings(lines)
	// The result for EEST v21.0.3: every line, so also a case that did not run.
	const want = "3da321bbcde872030e87bccaa277d7055edeba74a6b15eca66f7e03987ecc56b"
	if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(lines, "\n")+"\n"))); cases != 1364 || len(differs) != 0 || sum != want {
		t.Errorf("%d cases, %d receipts differ, sum %s, want %s", cases, len(differs), sum, want)
	}
	for file, content := range map[string][]string{out: lines, out + ".differs": differs} {
		if err := os.WriteFile(file, []byte(strings.Join(content, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// runEESTBlocksOnProfile1 returns the result lines, the receipts that differ
// from the fixture, and how many blocks ran on the parallel road.
func runEESTBlocksOnProfile1(cfg *params.ChainConfig, name string, fx *eestBlockFixture, parallel bool) (lines, differs []string, fast int, _ error) {
	// Each block is committed: the parallel road reads through transactions of its own.
	db := memdb.New("")
	defer db.Close()
	tx, err := db.BeginRw(context.Background())
	if err != nil {
		return nil, nil, 0, err
	}
	defer func() { tx.Rollback() }()
	commit := func() (err error) {
		if err = tx.Commit(); err == nil {
			tx, err = db.BeginRw(context.Background())
		}
		return err
	}
	tree, err := eestP1Genesis(tx, cfg, fx.Pre)
	if err != nil {
		return nil, nil, 0, err
	}
	if err := commit(); err != nil {
		return nil, nil, 0, err
	}
	processor := internal.NewStateProcessor(cfg, &internal.BlockChain{ChainDB: db}, eestP1Engine{})
	hashes := map[uint64]types.Hash{uint64(fx.Genesis.Number): fx.Genesis.Hash}
	noRewards := hash.DeriveSha(block.Rewards(nil))
	for i := range fx.Blocks {
		b := &fx.Blocks[i]
		txs, err := eestBlockTxs(b.RLP)
		if err != nil {
			return nil, nil, 0, err
		}
		number := uint64(b.Header.Number)
		baseFee, _ := uint256.FromBig(b.Header.BaseFee.ToInt())
		blk := block.NewBlock(&block.Header{
			ParentHash: b.Header.ParentHash, Coinbase: b.Header.Coinbase, Number: uint256.NewInt(number),
			GasLimit: uint64(b.Header.GasLimit), Time: uint64(b.Header.Timestamp), BaseFee: baseFee, Difficulty: new(uint256.Int),
			SlotNumber: &number, BlobGasUsed: new(uint64), ExcessBlobGas: new(uint64), ParentBeaconRoot: new(types.Hash), WithdrawalsHash: &noRewards,
		}, txs).(*block.Block)

		reader, writer := state.NewPlainStateReader(tx), state.NewPlainStateWriter(tx, tx, number)
		ibs := state.New(reader)
		tree.SetCold(tx)
		ibs.SetRootComputer(tree)
		ibs.ApplyUnchangedAccountRule(cfg, uint64(b.Header.Timestamp))
		process := processor.Process
		if parallel {
			process = processor.ProcessParallel
			if processor.ParallelApplicable(blk) {
				fast++
			}
		}
		receipts, _, _, gasUsed, err := process(blk, ibs, reader, writer, func(n uint64) types.Hash { return hashes[n] })
		id := fmt.Sprintf("%s %d ", name, i)
		if err != nil {
			return append(lines, id+"refused"), append(differs, id+err.Error()), fast, nil
		}
		lines = append(lines, fmt.Sprintf("%sok %d %s %s", id, gasUsed, internal.ReceiptsRootFor(cfg, number, receipts), ibs.IntermediateRoot()))
		if err := ibs.CommitBlock(cfg.RulesWithTimestamp(number, uint64(b.Header.Timestamp)), writer); err != nil {
			return nil, nil, 0, err
		}
		if _, err := tree.FlushTo(tx); err != nil {
			return nil, nil, 0, err
		}
		if err := commit(); err != nil {
			return nil, nil, 0, err
		}
		tree.CommitFlushed()
		hashes[number] = b.Header.Hash

		if b.Receipts != nil && len(b.Receipts) != len(receipts) {
			return nil, nil, 0, fmt.Errorf("block %d: %d receipts, want %d", i, len(receipts), len(b.Receipts))
		}
		for j, want := range b.Receipts {
			got := receipts[j]
			if (got.Status == block.ReceiptStatusSuccessful) != want.Status || got.CumulativeGasUsed != uint64(want.CumulativeGasUsed) {
				differs = append(differs, fmt.Sprintf("%s%d status %d gas %d, want %v %d", id, j, got.Status, got.CumulativeGasUsed, want.Status, want.CumulativeGasUsed))
			}
		}
	}
	return lines, differs, fast, nil
}

// eestBlockTxs decodes the transactions of an Ethereum block.
func eestBlockTxs(raw []byte) ([]*transaction.Transaction, error) {
	var b struct {
		Header rlp.RawValue
		Txs    []rlp.RawValue
		Rest   []rlp.RawValue `rlp:"tail"`
	}
	if err := rlp.DecodeBytes(raw, &b); err != nil {
		return nil, err
	}
	txs := make([]*transaction.Transaction, len(b.Txs))
	for i, enc := range b.Txs {
		if content, _, err := rlp.SplitString(enc); err == nil {
			enc = content // a typed transaction is wrapped in a string
		} else if !errors.Is(err, rlp.ErrExpectedString) {
			return nil, err
		}
		tx, err := transaction.DecodeEthereumTransaction(enc)
		if err != nil {
			return nil, err
		}
		txs[i] = tx
	}
	return txs, nil
}
