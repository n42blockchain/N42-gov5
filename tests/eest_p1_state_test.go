package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
	"github.com/n42blockchain/N42/tests/eest"
)

// eestP1OutEnv names the file for the result lines; it turns the test on.
const eestP1OutEnv = "N42_EEST_P1_OUT"

// eestP1Engine is what execution reads of the HotStuff engine.
type eestP1Engine struct{ consensus.Engine }

func (eestP1Engine) Type() params.ConsensusType { return params.HotStuffConsensus }
func (eestP1Engine) Author(h block.IHeader) (types.Address, error) {
	return h.(*block.Header).Coinbase, nil
}

// TestEESTStateOnProfile1 runs the EEST state tests of Osaka and Amsterdam
// through the transaction path of a Profile 1 block, on plain state and a QMDB
// tree, and compares every account with the fixture. It writes one line a case:
// name, index, ok|revert|refused, gas used, QMDB root. Profile 1 fixes the slot
// number and PREVRANDAO; a case that differs must match the fixture with the
// fixture's own slot or PREVRANDAO, and is listed with that rule in a second file.
func TestEESTStateOnProfile1(t *testing.T) {
	out := os.Getenv(eestP1OutEnv)
	if out == "" {
		t.Skipf("set %s and %s to run", eestP1OutEnv, eest.EnvDir)
	}
	cfgs := eestP1Configs(t)
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db := memdb.NewTestDB(t)

	var lines, differs []string
	rules := map[string]int{}
	eachEESTState(t, func(rel, network, name string, i int, fx *eestStateFixture) {
		post := &fx.Post[network][i]
		if !strings.HasPrefix(rel, "for_osaka/") && !strings.HasPrefix(rel, "for_amsterdam/") || post.TxBytes[0] == transaction.BlobTxType {
			return
		}
		run := func(slot, random bool) (line string, err error) {
			err = eest.Guard(func() (err error) {
				line, err = runEESTOnProfile1(db, cfgs[network], fx, post, slot, random)
				return err
			})
			return line, err
		}
		id := fmt.Sprintf("%s %d ", name, i)
		line, err := run(false, false)
		lines = append(lines, id+line)
		if err == nil {
			return
		}
		rule := "slot"
		if _, bySlot := run(true, false); bySlot != nil {
			if _, byRandom := run(false, true); byRandom != nil {
				t.Errorf("%s: %v", id, err)
				return
			}
			rule = "PREVRANDAO"
		}
		rules[rule]++
		differs = append(differs, id+rule)
	})
	// The counts of EEST v21.0.3, so that a part that did not run is noticed.
	if len(lines) != 30027 || rules["slot"] != 13 || rules["PREVRANDAO"] != 36 {
		t.Errorf("%d cases, differing by rule %v", len(lines), rules)
	}
	for file, content := range map[string][]string{out: lines, out + ".differs": differs} {
		sort.Strings(content)
		if err := os.WriteFile(file, []byte(strings.Join(content, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// eestP1Configs returns the Profile 1 chain before and after Amsterdam.
func eestP1Configs(t *testing.T) map[string]*params.ChainConfig {
	raw, err := os.ReadFile("../internal/testdata/profile1/standard_genesis.json")
	if err != nil {
		t.Fatal(err)
	}
	cfgs := map[string]*params.ChainConfig{}
	for _, network := range []string{"Osaka", "Amsterdam"} {
		var g conf.Genesis
		if err := json.Unmarshal(raw, &g); err != nil {
			t.Fatal(err)
		}
		g.Config.ChainID = big.NewInt(1) // the fixtures are signed for it
		if network == "Osaka" {
			g.Config.AmsterdamTime, g.Config.GlamsterdamTime = nil, nil
		}
		cfgs[network] = g.Config
	}
	return cfgs
}

// runEESTOnProfile1 returns the result line and how the case differs from the
// fixture. envSlot and envRandom take that value from the fixture's environment.
func runEESTOnProfile1(db kv.RwDB, cfg *params.ChainConfig, fx *eestStateFixture, post *eestStatePost, envSlot, envRandom bool) (string, error) {
	tx, err := db.BeginRw(context.Background())
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	number := uint64(fx.Env.Number)
	header := eestStateHeader(cfg, &fx.Env)
	header.ExcessBlobGas = new(uint64)
	if !envSlot {
		header.SlotNumber = &number
	}
	if !envRandom {
		header.MixDigest = types.Hash{}
	}

	tree, err := eestP1Genesis(tx, cfg, fx.Pre)
	if err != nil {
		return "", err
	}
	ibs := state.New(state.NewPlainStateReader(tx))
	ibs.SetRootComputer(tree)
	ibs.ApplyUnchangedAccountRule(cfg, header.Time)

	receipt := &block.Receipt{}
	result := "refused"
	txn, txErr := transaction.DecodeEthereumTransaction(post.TxBytes)
	if txErr == nil {
		var r *block.Receipt
		var used uint64
		snapshot := ibs.Snapshot()
		evm := vm.NewEVM(internal.NewEVMBlockContext(header, eestBlockHash, eestP1Engine{}, cfg, nil), evmtypes.TxContext{}, ibs, cfg, vm.Config{})
		ibs.Prepare(txn.Hash(), types.Hash{}, 0)
		r, _, txErr = internal.ApplyTransactionWithEVM(evm, cfg, eestP1Engine{}, new(common.GasPool).AddGas(header.GasLimit), ibs, state.NewNoopWriter(), header, txn, &used, vm.Config{})
		switch {
		case txErr != nil:
			ibs.RevertToSnapshot(snapshot)
		case r.Status == block.ReceiptStatusSuccessful:
			receipt, result = r, "ok"
		default:
			receipt, result = r, "revert"
		}
	}
	line := fmt.Sprintf("%s %d %s", result, receipt.GasUsed, ibs.IntermediateRoot().Hex())
	if err := ibs.CommitBlock(cfg.RulesWithTimestamp(number, header.Time), state.NewPlainStateWriter(tx, tx, number)); err != nil {
		return line, err
	}

	want := "refused"
	if post.ExpectException == "" {
		want = map[bool]string{true: "ok", false: "revert"}[post.Receipt.Status]
	}
	if result != want || receipt.GasUsed != uint64(post.Receipt.GasUsed) {
		return line, fmt.Errorf("%s (%v) with gas %d, want %s with gas %d", result, txErr, receipt.GasUsed, want, post.Receipt.GasUsed)
	}
	if txErr == nil && eestLogsHash(receipt.Logs) != post.Logs {
		return line, fmt.Errorf("logs hash %s, want %s", eestLogsHash(receipt.Logs), post.Logs)
	}
	return line, compareEESTPlainState(tx, post.State)
}

// eestP1Genesis writes pre and commits to it as a genesis is.
func eestP1Genesis(tx kv.RwTx, cfg *params.ChainConfig, pre map[types.Address]eestAccount) (*commitment.QMDBRootComputer, error) {
	genesis := state.New(state.NewPlainStateReader(tx))
	for addr, a := range pre {
		balance, _ := uint256.FromBig(a.Balance.ToInt())
		genesis.AddBalance(addr, balance)
		genesis.SetCode(addr, a.Code)
		genesis.SetNonce(addr, uint64(a.Nonce))
		for k, v := range eestSlots(a) {
			genesis.SetState(addr, &k, v)
		}
	}
	if err := genesis.FinalizeTx(cfg.Rules(0), state.NewPlainStateWriter(tx, tx, 0)); err != nil {
		return nil, err
	}
	if _, err := internal.SeedQMDBGenesis(tx); err != nil {
		return nil, err
	}

	tree := commitment.NewQMDBRootComputer()
	if err := tree.LoadFrom(tx); err != nil {
		return nil, err
	}
	tree.SetCold(tx)
	return tree, nil
}

// eestSlots returns the nonzero slots of a fixture account.
func eestSlots(a eestAccount) map[types.Hash]uint256.Int {
	slots := make(map[types.Hash]uint256.Int, len(a.Storage))
	for k, v := range a.Storage {
		key, _ := eest.ParseBig(k)
		val, _ := eest.ParseBig(v)
		if u, _ := uint256.FromBig(val); !u.IsZero() {
			slots[types.BigToHash(key)] = *u
		}
	}
	return slots
}

// compareEESTPlainState compares every stored account and slot with want.
func compareEESTPlainState(tx kv.Tx, want map[types.Address]eestAccount) error {
	got := map[string]string{}
	if err := tx.ForEach(modules.Account, nil, func(k, v []byte) error {
		var a account.StateAccount
		if err := a.DecodeForStorage(v); err != nil {
			return err
		}
		code, err := state.NewPlainStateReader(tx).ReadAccountCode(types.BytesToAddress(k), a.CodeHash)
		got[fmt.Sprintf("%x", k)] = fmt.Sprintf("%d %s %x", a.Nonce, a.Balance.Dec(), code)
		return err
	}); err != nil {
		return err
	}
	if err := tx.ForEach(modules.Storage, nil, func(k, v []byte) error {
		got[fmt.Sprintf("%x", k)] = new(uint256.Int).SetBytes(v).Hex()
		return nil
	}); err != nil {
		return err
	}
	wanted := map[string]string{}
	for addr, a := range want {
		wanted[fmt.Sprintf("%x", addr[:])] = fmt.Sprintf("%d %s %x", a.Nonce, a.Balance.ToInt(), []byte(a.Code))
		for k, v := range eestSlots(a) {
			wanted[fmt.Sprintf("%x%x", addr[:], k[:])] = v.Hex()
		}
	}
	if !maps.Equal(got, wanted) {
		return fmt.Errorf("state %v, want %v", got, wanted)
	}
	return nil
}
