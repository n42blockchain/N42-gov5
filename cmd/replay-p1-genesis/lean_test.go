package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/replay"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func leanBlock(n uint64, rewards map[types.Address]uint64, use ...types.Address) *sourceBlock {
	b := &sourceBlock{number: n}
	for a, w := range rewards {
		b.rewards = append(b.rewards, &block.Reward{Address: a, Amount: uint256.NewInt(w)})
	}
	for i := range use {
		tx := transaction.NewTx(&transaction.LegacyTx{To: &use[i], GasPrice: uint256.NewInt(1), Value: uint256.NewInt(1)})
		tx.SetFrom(types.Address{0xff})
		b.txs = append(b.txs, tx)
	}
	return b
}

// A reward address is paid in the block after its first credit, before that
// block's transactions, with everything it ever gets. One that has a genesis
// balance too gets that at once and the rewards by the rule.
func TestPayerPlacesPayments(t *testing.T) {
	both, late := types.Address{1}, types.Address{2}
	atOnce := map[types.Address]*uint256.Int{both: uint256.NewInt(100)}
	p := newPayer(atOnce)
	require.NoError(t, p.block(leanBlock(1, nil, both), 5))
	require.NoError(t, p.block(leanBlock(2, map[types.Address]uint64{late: 7, both: 3}, late), 5))
	require.NoError(t, p.block(leanBlock(3, map[types.Address]uint64{late: 1}, late, both), 5))
	require.NoError(t, p.block(leanBlock(4, map[types.Address]uint64{both: 4}), 5))
	out, err := p.done(atOnce)
	require.NoError(t, err)
	require.Equal(t, []replay.P1Payment{{Block: 1, Address: both, Wei: "100"}, {Block: 3, Address: both, Wei: "7"}, {Block: 3, Address: late, Wei: "8"}}, out)
}

func TestPayerWithoutRoom(t *testing.T) {
	a, b := types.Address{1}, types.Address{2}
	atOnce := map[types.Address]*uint256.Int{a: uint256.NewInt(1), b: uint256.NewInt(2)}
	p := newPayer(atOnce)
	require.NoError(t, p.block(leanBlock(1, nil, a), 1)) // b waits, nobody names it
	require.NoError(t, p.block(leanBlock(2, nil), 0))
	_, err := p.done(atOnce)
	require.ErrorContains(t, err, "still to be paid")
	require.ErrorContains(t, p.block(leanBlock(3, nil, b), 0), "before the funder can pay it")
}

func TestLeanAlloc(t *testing.T) {
	acc, sys, faucet := types.Address{1}, types.Address{2}, types.Address{3}
	grant := conf.GenesisAccount{Balance: "3000"}
	source := conf.GenesisAlloc{acc: {Balance: "5"}, types.Address{9}: {Balance: "0"}}
	for bal, paid := range map[string]int{"0x0": 1, "": 1, "1000": 2} { // sum 0: no transfer
		std := conf.GenesisAlloc{sys: {Balance: "0", Code: []byte{1}}, faucet: {Balance: bal}}
		alloc, atOnce, err := leanAlloc(source, std, &faucet, grant)
		require.NoError(t, err)
		require.Len(t, atOnce, paid)
		require.Equal(t, conf.GenesisAlloc{sys: std[sys], hardForkGrant: grant}, alloc)
	}
	_, _, err := leanAlloc(source, conf.GenesisAlloc{acc: {Balance: "1"}}, &faucet, grant)
	require.ErrorContains(t, err, "not the dev faucet")
	for _, bal := range []string{"", "0", "0x0"} {
		_, _, err = leanAlloc(nil, conf.GenesisAlloc{sys: {Balance: bal, Storage: map[types.Hash]types.Hash{{1}: {2}}}}, &faucet, grant)
		require.ErrorContains(t, err, "empty account")
	}
}

// The tool end to end: the alloc is the system contracts, the grant and the
// funder with what it needs; the funding file is what the replay reads.
func TestLeanGenesis(t *testing.T) {
	src, dir := leanTestSource(t), t.TempDir()
	p := func(n string) string { return filepath.Join(dir, n) }
	require.NoError(t, os.Mkdir(p(liveSecretsDir), 0o700)) // chain 94 takes keys from there only
	key := filepath.Join(p(liveSecretsDir), "funder.key")
	_, err := newFunderKey(key)
	require.NoError(t, err)
	lateAmsterdam(t, p("std.json"))
	args := []string{"--std", p("std.json"), "--source", src, "--source-to", "3", "--gaslimit", "60000000", // room for the 2,294 accounts in three blocks
		"--prelude-funder-key", key, "--out", p("g.json"), "--keys", p("k.json"), "--funding-out", p("f.json")}
	out, err := runGenesisTool(t, args...)
	require.NoError(t, err, out)
	f, err := replay.ReadP1Funding(p("f.json"))
	require.NoError(t, err)
	need, err := f.Need()
	require.NoError(t, err)
	raw, err := os.ReadFile(p("g.json"))
	require.NoError(t, err)
	g := new(conf.Genesis)
	require.NoError(t, json.Unmarshal(raw, g))
	require.Len(t, g.Alloc, 6)
	n := 0
	for _, a := range g.Alloc {
		if a.Balance == need.Dec() {
			n++
		}
	}
	require.Equal(t, 1, n)
	at := map[types.Address]replay.P1Payment{}
	for _, x := range f.Payments {
		at[x.Address] = x
	}
	require.Equal(t, replay.P1Payment{Block: 2, Address: types.Address{0xa1}, Wei: "6000000000000000000"}, at[types.Address{0xa1}])
	require.Equal(t, replay.P1Payment{Block: 3, Address: types.Address{0xa2}, Wei: "10000000000000000000"}, at[types.Address{0xa2}])
}

// lateAmsterdam writes the standard genesis with an amsterdamTime after the test source.
func lateAmsterdam(t *testing.T, path string) string {
	t.Helper()
	std, err := os.ReadFile("../../internal/testdata/profile1/standard_genesis.json")
	require.NoError(t, err)
	late := strings.Replace(string(std), `"amsterdamTime": 0`, `"amsterdamTime": 4000000000`, 1)
	require.NotEqual(t, string(std), late)
	require.NoError(t, os.WriteFile(path, []byte(late), 0o644))
	return path
}

func TestMain(m *testing.M) {
	if os.Getenv("REPLAY_P1_GENESIS_AS_MAIN") == "1" {
		os.Args = append([]string{"replay-p1-genesis"}, os.Args[1:]...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// leanTestSource writes a source chain datadir whose blocks 1..3 carry
// body rewards: 0xa1 gets 1, 2, 3 wei-units, 0xa2 gets 10 in block 2.
func leanTestSource(t *testing.T) string {
	t.Helper()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	dir := t.TempDir()
	db, err := mdbx.NewMDBX(log.New()).Path(dir + "/chaindata").Label(kv.ChainDB).
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(1 * datasize.GB).Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	unit := uint256.NewInt(1e18)
	err = db.Update(context.Background(), func(tx kv.RwTx) error {
		parent := types.Hash{}
		for n := uint64(0); n <= 3; n++ {
			h := &block.Header{ParentHash: parent, Number: uint256.NewInt(n), GasLimit: 30_000_000, Time: 100 + n,
				Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(1)}
			var rewards []*block.Reward
			if n > 0 {
				rewards = append(rewards, &block.Reward{Address: types.Address{0xa1}, Amount: new(uint256.Int).Mul(unit, uint256.NewInt(n))})
			}
			if n == 2 {
				rewards = append(rewards, &block.Reward{Address: types.Address{0xa2}, Amount: new(uint256.Int).Mul(unit, uint256.NewInt(10))})
			}
			b := block.NewBlockFromReceipt(h, nil, nil, nil, rewards).(*block.Block)
			if err := rawdb.WriteBlock(tx, b); err != nil {
				return err
			}
			if err := rawdb.WriteCanonicalHash(tx, b.Hash(), n); err != nil {
				return err
			}
			parent = b.Hash()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func runGenesisTool(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "REPLAY_P1_GENESIS_AS_MAIN=1")
	b, err := cmd.CombinedOutput()
	return string(b), err
}
