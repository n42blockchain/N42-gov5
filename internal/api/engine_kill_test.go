//go:build unix

package api

import (
	"context"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	logv3 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// openStoredChain opens, or makes, the chain of newContractChain in dir.
func openStoredChain(t *testing.T, dir string, seed int64, wrap func(kv.RwDB) kv.RwDB) *trieChain {
	c := newContractChain(t, seed)
	db, err := mdbx.NewMDBX(logv3.New()).Path(dir).Label(kv.ChainDB).Open(context.Background())
	require.NoError(t, err)
	t.Cleanup(db.Close)
	alloc := conf.GenesisAlloc{c.factory: {Balance: "0x0", Nonce: 1, Code: slotFactory}}
	for _, k := range c.keys {
		alloc[crypto.PubkeyToAddress(k.PublicKey)] = conf.GenesisAccount{Balance: "0x3635c9adc5dea00000"}
	}
	for i := 0; i < 300; i++ {
		alloc[types.BytesToAddress(crypto.Keccak256([]byte{byte(i), byte(i >> 8)})[12:])] = conf.GenesisAccount{Balance: "0x1"}
	}
	var blk *block.Block
	g := &internalcore.GenesisBlock{GenesisConfig: &conf.Genesis{Config: c.cfg, Alloc: alloc, GasLimit: 30_000_000, Difficulty: uint256.NewInt(0), Timestamp: 1, BaseFee: uint256.NewInt(7)}}
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		stored, err := rawdb.ReadCanonicalHash(tx, 0)
		if err != nil {
			return err
		}
		if stored != (types.Hash{}) {
			blk, err = rawdb.ReadBlockByHash(tx, stored)
			return err
		}
		blk, _, err = g.Write(tx)
		return err
	}))
	if wrap != nil {
		db = wrap(db)
	}
	c.api.db, c.db = db, db
	c.api.bc = &canonicalCheckChainStub{header: blk.Header().(*block.Header), blk: blk, config: c.cfg, db: db}
	c.engine = NewEngineAPIV1(NewBlockChainAPI(c.api))
	c.adapter = NewEngineStateAdapter(db, nil, c.cfg, &apiTestEngine{})
	c.engine.SetStateAdapter(c.adapter)
	tc := &trieChain{contractChain: c, nonces: map[types.Hash][]uint64{}}
	head := c.adapter.CurrentHeadHash()
	var ns []uint64
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		r := state.NewPlainStateReader(tx)
		for _, k := range c.keys {
			a, err := r.ReadAccountData(crypto.PubkeyToAddress(k.PublicKey))
			if err != nil {
				return err
			}
			ns = append(ns, a.Nonce)
		}
		return nil
	}))
	tc.nonces[head] = ns
	if h := c.adapter.HeaderByHash(head); h.Time > c.time {
		c.time = h.Time
	}
	return tc
}

// killDB kills the process at its at-th write transaction, right before the
// commit or right after it.
type killDB struct {
	kv.RwDB
	at    int
	after bool
}

type killTx struct {
	kv.RwTx
	db *killDB
}

func (d *killDB) BeginRw(ctx context.Context) (kv.RwTx, error) {
	tx, err := d.RwDB.BeginRw(ctx)
	return &killTx{RwTx: tx, db: d}, err
}

func (tx *killTx) Commit() error {
	tx.db.at--
	kill := func() {
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		select {}
	}
	if tx.db.at == 0 && !tx.db.after {
		kill()
	}
	err := tx.RwTx.Commit()
	if tx.db.at == 0 {
		kill()
	}
	return err
}

// The child of TestKillKeepsHeadStateAndTables: blocks and reorgs until the kill.
func TestKillChild(t *testing.T) {
	dir := os.Getenv("N42_TEST_KILL_DIR")
	if dir == "" {
		t.Skip("started by TestKillKeepsHeadStateAndTables")
	}
	at, err := strconv.Atoi(os.Getenv("N42_TEST_KILL_AT"))
	require.NoError(t, err)
	c := openStoredChain(t, dir, int64(at), func(db kv.RwDB) kv.RwDB {
		return &killDB{RwDB: db, at: at/2 + 1, after: at%2 == 1}
	})
	head := c.adapter.CurrentHeadHash()
	for {
		next, other := c.block(t, head).BlockHash, c.block(t, head).BlockHash
		c.adopt(t, other)
		c.adopt(t, next)
		head = next
	}
}

// A kill before or after any commit leaves a head whose state the database
// holds, and trie tables that equal a rebuild if they are marked complete.
func TestKillKeepsHeadStateAndTables(t *testing.T) {
	modules.N42Init()
	dir, tmp := t.TempDir(), t.TempDir() // a killed child cannot remove its own files
	for at := 0; at < 24; at++ {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestKillChild$")
		cmd.Env = append(os.Environ(), "N42_TEST_KILL_DIR="+dir, "N42_TEST_KILL_AT="+strconv.Itoa(at), "TMPDIR="+tmp, "GOTMPDIR="+tmp)
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		require.Equal(t, "signal: killed", err.Error(), "%s", out)
		t.Run(strconv.Itoa(at), func(t *testing.T) {
			_, diff := openStoredChain(t, dir, 1, nil).check(t)
			require.Empty(t, diff)
		})
	}
}
