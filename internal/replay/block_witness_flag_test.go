// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sort"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

func TestDefaultConfigV2WitnessOff(t *testing.T) {
	require.False(t, DefaultConfigV2().WriteBlockWitness)
}

func countBlockWitness(t *testing.T, tx kv.Tx) int {
	t.Helper()
	c, err := tx.Cursor(modules.BlockWitness)
	require.NoError(t, err)
	defer c.Close()
	n := 0
	for k, _, err := c.First(); k != nil; k, _, err = c.Next() {
		require.NoError(t, err)
		n++
	}
	return n
}

func runV2Witness(t *testing.T, witness bool, blocks uint64) int {
	t.Helper()
	src := rpTBuildSourceChain(t, int(blocks))
	cfg := DefaultConfigV2()
	cfg.SourcePath = src.Dir
	cfg.TargetPath = t.TempDir()
	cfg.ChainConfig = src.Config
	cfg.ChainName = "rpT_does_not_exist"
	cfg.FillGaps = false
	cfg.SnapshotAtEnd = false
	cfg.AutoTopup = true
	cfg.FromBlock = 1
	cfg.WriteBlockWitness = witness
	e, err := NewEngineV2(cfg)
	require.NoError(t, err)
	defer e.Close()
	_, err = e.Run(context.Background())
	require.NoError(t, err)
	n := 0
	require.NoError(t, e.dstDB.View(context.Background(), func(tx kv.Tx) error {
		n = countBlockWitness(t, tx)
		return nil
	}))
	return n
}

// Witness off (the default): the BlockWitness table stays empty; on: one row
// per replayed block.
func TestEngineV2_BlockWitnessFlag(t *testing.T) {
	require.Equal(t, 0, runV2Witness(t, false, 3))
	require.Equal(t, 3, runV2Witness(t, true, 3))
}

func TestP1Replay_BlockWitnessFlag(t *testing.T) {
	for _, on := range []bool{false, true} {
		env := p1xNewEnv(t, p1xEth(1000))
		dst := t.TempDir()
		_, err := env.run(t, p1xRun{dst: dst, to: 6, witness: on})
		require.NoError(t, err)
		db, err := mdbx.NewMDBX(log2.New()).Path(dst + "/chaindata").
			WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
			MapSize(2 * datasize.TB).Open(context.Background())
		require.NoError(t, err)
		n := 0
		require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
			n = countBlockWitness(t, tx)
			return nil
		}))
		db.Close()
		if on {
			// one row per block the writer produced, prelude blocks included
			require.GreaterOrEqual(t, n, 6)
		} else {
			require.Equal(t, 0, n)
		}
	}
}

type witTable struct {
	rows int
	sum  [32]byte
}

// dumpChaindataTables hashes every chaindata table as (len k, k, len v, v)
// so two target directories can be compared byte for byte.
func dumpChaindataTables(t *testing.T, chaindata string) map[string]witTable {
	t.Helper()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log2.New()).Path(chaindata).
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	names := make([]string, 0, len(kv.ChaindataTablesCfg))
	for n := range kv.ChaindataTablesCfg {
		names = append(names, n)
	}
	sort.Strings(names)
	out := map[string]witTable{}
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		for _, name := range names {
			c, err := tx.Cursor(name)
			if err != nil {
				continue
			}
			h := sha256.New()
			n := 0
			var lb [4]byte
			for k, v, err := c.First(); k != nil; k, v, err = c.Next() {
				if err != nil {
					c.Close()
					return err
				}
				if name == modules.QMDBMeta && bytes.Equal(k, blockWitnessFlagKey) {
					// the one key the flag is allowed to change besides
					// BlockWitness; asserted separately (readWitnessFlag)
					continue
				}
				binary.BigEndian.PutUint32(lb[:], uint32(len(k)))
				h.Write(lb[:])
				h.Write(k)
				binary.BigEndian.PutUint32(lb[:], uint32(len(v)))
				h.Write(lb[:])
				h.Write(v)
				n++
			}
			c.Close()
			var s [32]byte
			copy(s[:], h.Sum(nil))
			out[name] = witTable{rows: n, sum: s}
		}
		return nil
	}))
	return out
}

// requireTablesEqualExceptWitness asserts every table other than BlockWitness
// is identical, and that the witness table is the only one the flag changes.
func requireTablesEqualExceptWitness(t *testing.T, off, on map[string]witTable, wantWitnessRows int) {
	t.Helper()
	nonEmpty := 0
	for name, a := range off {
		if a.rows > 0 {
			nonEmpty++
		}
		if name == modules.BlockWitness {
			continue
		}
		require.Equal(t, a, on[name], "table %s differs between witness off and on", name)
	}
	for name := range on {
		_, ok := off[name]
		require.True(t, ok, "table %s only present with witness on", name)
	}
	require.Greater(t, nonEmpty, 5, "comparison must cover real data")
	require.Equal(t, 0, off[modules.BlockWitness].rows)
	require.Equal(t, wantWitnessRows, on[modules.BlockWitness].rows)
}

// One source chain, replayed with the flag off and on: every chaindata table
// except BlockWitness is byte-identical.
func TestEngineV2_BlockWitnessFlagLeavesOtherTablesIdentical(t *testing.T) {
	src := rpTBuildSourceChain(t, 3)
	run := func(witness bool) string {
		cfg := DefaultConfigV2()
		cfg.SourcePath = src.Dir
		cfg.TargetPath = t.TempDir()
		cfg.ChainConfig = src.Config
		cfg.ChainName = "rpT_does_not_exist"
		cfg.FillGaps = false
		cfg.SnapshotAtEnd = false
		cfg.AutoTopup = true
		cfg.FromBlock = 1
		cfg.WriteBlockWitness = witness
		e, err := NewEngineV2(cfg)
		require.NoError(t, err)
		_, err = e.Run(context.Background())
		require.NoError(t, err)
		e.Close()
		return cfg.TargetPath
	}
	off, on := run(false), run(true)
	require.Equal(t, []byte{0}, readWitnessFlag(t, off+"/chaindata"))
	require.Equal(t, []byte{1}, readWitnessFlag(t, on+"/chaindata"))
	requireTablesEqualExceptWitness(t,
		dumpChaindataTables(t, off+"/chaindata"), dumpChaindataTables(t, on+"/chaindata"), 3)
}

// Profile 1: same environment, flag off vs on; other tables, head hash and
// state root must match.
func TestP1Replay_BlockWitnessFlagLeavesOtherTablesIdentical(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	off, on := t.TempDir(), t.TempDir()
	_, err := env.run(t, p1xRun{dst: off, to: 6})
	require.NoError(t, err)
	_, err = env.run(t, p1xRun{dst: on, to: 6, witness: true})
	require.NoError(t, err)
	hOff, hOn := p1xReadHead(t, off), p1xReadHead(t, on)
	require.Equal(t, hOff, hOn)
	require.NotEqual(t, types.Hash{}, hOff.hash)
	require.NotEqual(t, types.Hash{}, hOff.root)
	tOn := dumpChaindataTables(t, on+"/chaindata")
	requireTablesEqualExceptWitness(t, dumpChaindataTables(t, off+"/chaindata"), tOn, tOn[modules.BlockWitness].rows)
	require.Greater(t, tOn[modules.BlockWitness].rows, 0)
}

func readWitnessFlag(t *testing.T, chaindata string) []byte {
	t.Helper()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log2.New()).Path(chaindata).
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	var v []byte
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		b, err := tx.GetOne(modules.QMDBMeta, blockWitnessFlagKey)
		v = append([]byte(nil), b...)
		return err
	}))
	return v
}

// The recorded flag: stored on first run, no warning when the value is the
// same, one warning when it is the opposite, none for a target without the key.
func TestApplyBlockWitnessFlag(t *testing.T) {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log2.New()).Path(t.TempDir() + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(1 * datasize.GB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	lg := log2.New()
	apply := func(witness bool) bool {
		warned := false
		require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
			var err error
			warned, err = applyBlockWitnessFlag(tx, lg, witness)
			return err
		}))
		return warned
	}
	get := func() []byte {
		var v []byte
		require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
			b, err := tx.GetOne(modules.QMDBMeta, blockWitnessFlagKey)
			v = append([]byte(nil), b...)
			return err
		}))
		return v
	}
	require.Empty(t, get())
	require.False(t, apply(true), "fresh target: no warning")
	require.Equal(t, []byte{1}, get())
	require.False(t, apply(true), "same value: no warning")
	require.True(t, apply(false), "opposite value: one warning")
	require.Equal(t, []byte{0}, get())
	require.False(t, apply(false), "second resume with the same value: no warning")

	// pre-change target: key absent -> no warning, key gets written
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		return tx.Delete(modules.QMDBMeta, blockWitnessFlagKey)
	}))
	require.Empty(t, get())
	require.False(t, apply(true), "no key: unknown, no warning")
	require.Equal(t, []byte{1}, get())
}
