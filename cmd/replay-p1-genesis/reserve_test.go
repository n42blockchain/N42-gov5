package main

import (
	"context"
	"encoding/json"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/replay"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func TestParseReserveWei(t *testing.T) {
	if r, err := parseReserveWei(""); r != nil || err != nil {
		t.Fatalf("empty: %v %v", r, err)
	}
	if r, err := parseReserveWei("1000000000000000000000000"); err != nil || r.String() != "1000000000000000000000000" {
		t.Fatalf("decimal: %v %v", r, err)
	}
	for _, bad := range []string{"0", "-1", "0x10", "1.5", "abc"} {
		if _, err := parseReserveWei(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestRewardDelta(t *testing.T) {
	d, err := rewardDelta(map[types.Address]*big.Int{{0x01}: big.NewInt(5), {0x02}: big.NewInt(7)}, 9, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.SourceTo != 9 || len(d.Entries) != 2 || d.Total().Uint64() != 12 {
		t.Fatalf("delta %+v", d)
	}
	if _, err := rewardDelta(map[types.Address]*big.Int{{0x01}: new(big.Int).Lsh(big.NewInt(1), 256)}, 1, nil); err == nil {
		t.Error("overflow: want an error")
	}
}

// reserveTestSource writes a source chain datadir whose blocks 1..3 carry
// body rewards: 0xa1 gets 1, 2, 3 wei-units, 0xa2 gets 10 in block 2.
func reserveTestSource(t *testing.T) string {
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

// TestFunderReserveMode builds a reserve-mode genesis: the rewards stay out
// of the alloc and go to the reward delta (with its source head), the
// funder holds exactly the reserve, and a reserve below the prelude's need
// is refused.
func TestFunderReserveMode(t *testing.T) {
	src := reserveTestSource(t)
	dir := t.TempDir()
	keyDir := filepath.Join(dir, liveSecretsDir) // chain 94 takes keys from there only
	if err := os.Mkdir(keyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(keyDir, "funder.key")
	funder, err := newFunderKey(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "g.json")
	rewards := filepath.Join(dir, "rewards.json")
	reserve := "1000000000000000000000000" // 1e6 N
	std := "../../internal/testdata/profile1/standard_genesis.json"
	args := []string{"--std", std, "--out", out, "--keys", filepath.Join(dir, "k.json"),
		"--source", src, "--source-to", "3", "--prelude-funder-key", keyPath, "--funder-reserve", reserve, "--reward-delta-out", rewards}
	if b, err := runGenesisTool(t, args...); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	d, err := replay.ReadP1AllocDelta(rewards)
	if err != nil {
		t.Fatal(err)
	}
	if d.SourceTo != 3 || len(d.Entries) != 2 {
		t.Fatalf("reward delta sourceTo %d entries %d", d.SourceTo, len(d.Entries))
	}
	if got := d.Entries[types.Address{0xa1}].Wei.Dec(); got != "6000000000000000000" {
		t.Errorf("0xa1 reward %s", got)
	}
	if got := d.Entries[types.Address{0xa2}].Wei.Dec(); got != "10000000000000000000" {
		t.Errorf("0xa2 reward %s", got)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Alloc map[string]struct {
			Balance string `json:"balance"`
		} `json:"alloc"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	for a, acc := range g.Alloc {
		la := strings.ToLower(a)
		if la == strings.ToLower(types.Address{0xa1}.Hex()) || la == strings.ToLower(types.Address{0xa2}.Hex()) {
			t.Errorf("reward address %s in the alloc", a)
		}
		if la == strings.ToLower(funder.Hex()) && acc.Balance != reserve {
			t.Errorf("funder balance %s, want the reserve %s", acc.Balance, reserve)
		}
	}
	if _, ok := g.Alloc[funder.Hex()]; !ok {
		t.Errorf("funder %s missing from the alloc", funder.Hex())
	}

	// A reserve below the prelude's need (rewards plus gas) is refused.
	small := append([]string{}, args...)
	small[len(small)-3] = "1000"
	small[len(small)-1] = filepath.Join(dir, "rewards2.json")
	if b, err := runGenesisTool(t, small...); err == nil || !strings.Contains(b, "below the prelude's need") {
		t.Fatalf("small reserve: err %v out %s", err, b)
	}
	// Reserve mode needs the reward delta output.
	if b, err := runGenesisTool(t, "--std", std, "--out", out, "--source", src, "--source-to", "3",
		"--prelude-funder-key", keyPath, "--funder-reserve", reserve); err == nil {
		t.Fatalf("missing --reward-delta-out: want an error, got %s", b)
	}
}
