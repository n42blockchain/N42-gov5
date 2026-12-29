// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

// End-to-end tests of the reserve-mode extension of a profile-1 target
// (engine_v2_p1extend.go) on a small synthetic source chain: the first run
// pays the rewards of source 1..6 in the prelude; an extension to source 12
// is probed on a copy (repair credits), checked by a second probe with the
// credits (no new credit, same head), then appended to the target.

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

const (
	p1xGasLimit = 1_000_000 // two funder transfers per block
	p1xChainID  = 1144      // the standard profile-1 genesis

	p1xLateRewards = 20 // more than blocks 7..12 have room for
)

var p1xEther = uint256.NewInt(1e18)

func p1xEth(n uint64) *uint256.Int { return new(uint256.Int).Mul(p1xEther, uint256.NewInt(n)) }

// p1xKeys derives four test validator BLS keys from tag.
func p1xKeys(t *testing.T, tag string) []blscommon.SecretKey {
	t.Helper()
	var sks []blscommon.SecretKey
	for i := 0; i < 4; i++ {
		seed := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", tag, i)))
		seed[0] = 0
		sk, err := bls.SecretKeyFromBytes(seed[:])
		require.NoError(t, err)
		sks = append(sks, sk)
	}
	return sks
}

// p1xGenesis builds a reserve-mode profile-1 genesis the way
// replay-p1-genesis does, from the standard genesis: the validators of sks,
// a small committee pool, the funder holding reserve, plus alloc.
func p1xGenesis(t *testing.T, sks []blscommon.SecretKey, funder types.Address, reserve *uint256.Int, alloc map[types.Address]*uint256.Int, edit ...func(cfg map[string]any)) *conf.Genesis {
	t.Helper()
	raw, err := os.ReadFile("../testdata/profile1/standard_genesis.json")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	cfgm := doc["config"].(map[string]any)
	hsm := cfgm["hotstuff"].(map[string]any)
	var vals []map[string]string
	for _, sk := range sks {
		pk := sk.PublicKey().Marshal()
		vals = append(vals, map[string]string{"address": types.BytesToAddress(crypto.Keccak256(pk)[12:]).Hex(), "blsKey": hexutil.Encode(pk)})
	}
	hsm["validators"] = vals
	hsm["blockIntervalMs"] = 8000
	hsm["gasLimit"] = p1xGasLimit
	hsm["devBlockReward"] = "0"
	hsm["committeePool"] = map[string]any{"seedHex": hexutil.Encode(p1tSeed[:]), "poolSize": 64, "committeeSize": 8, "rampBlocks": 4}
	for _, f := range edit {
		f(cfgm)
	}
	doc["gasLimit"] = fmt.Sprintf("0x%x", p1xGasLimit)
	am := doc["alloc"].(map[string]any)
	am[funder.Hex()] = map[string]any{"balance": reserve.Dec()}
	for a, b := range alloc {
		am[a.Hex()] = map[string]any{"balance": b.Dec()}
	}
	rawCfg, err := json.Marshal(doc["config"])
	require.NoError(t, err)
	digest, _, err := params.Profile1ConfigDigestJSON(rawCfg)
	require.NoError(t, err)
	doc["extraData"] = hexutil.Encode(digest[:])
	enc, err := json.Marshal(doc)
	require.NoError(t, err)
	g := new(conf.Genesis)
	require.NoError(t, json.Unmarshal(enc, g))
	require.NoError(t, g.Config.ValidateProfile1())
	require.EqualValues(t, p1xChainID, g.Config.ChainID.Uint64())
	return g
}

// p1xSource is the synthetic source chain: blocks 1..12, one source
// second apart by 10 s from the genesis time.
type p1xSource struct {
	dir                  string
	a, b, r3             *ecdsa.PrivateKey
	r1, r2, fresh        types.Address
	addrA, addrB, addrR3 types.Address
	hashes               []types.Hash
}

// With full > 0 the chain goes on: full blocks whose transaction burns the
// whole block gas limit, two empty blocks, and one that pays p1xLateRewards
// rewards.
func p1xBuildSource(t *testing.T, genesisTime uint64, full int) *p1xSource {
	t.Helper()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	s := &p1xSource{dir: t.TempDir(), r1: types.Address{0xe1}, r2: types.Address{0xe2}, fresh: types.Address{0xf1}}
	var err error
	for _, k := range []**ecdsa.PrivateKey{&s.a, &s.b, &s.r3} {
		*k, err = crypto.GenerateKey()
		require.NoError(t, err)
	}
	s.addrA, s.addrB, s.addrR3 = crypto.PubkeyToAddress(s.a.PublicKey), crypto.PubkeyToAddress(s.b.PublicKey), crypto.PubkeyToAddress(s.r3.PublicKey)
	signer := transaction.LatestSignerForChainID(big.NewInt(p1xChainID))
	nonces := map[*ecdsa.PrivateKey]uint64{}
	send := func(k *ecdsa.PrivateKey, to types.Address, value *uint256.Int, gas uint64) *transaction.Transaction {
		// The source chain stores the sender with the transaction.
		from := crypto.PubkeyToAddress(k.PublicKey)
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.NewInt(p1xChainID), Nonce: nonces[k], GasTipCap: uint256.NewInt(1),
			GasFeeCap: uint256.NewInt(4e9), Gas: gas, To: &to, Value: value, From: &from,
		}), signer, k)
		require.NoError(t, err)
		nonces[k]++
		return tx
	}
	milli := uint256.NewInt(1e15)
	type spec struct {
		txs     []*transaction.Transaction
		rewards []*block.Reward
	}
	last := 12
	if full > 0 {
		last += full + 3
	}
	blocks := make([]spec, last+1)
	for n := 1; n <= 6; n++ {
		if n%2 == 1 {
			blocks[n].txs = []*transaction.Transaction{send(s.a, s.addrB, milli, 100_000)}
		} else {
			blocks[n].txs = []*transaction.Transaction{send(s.b, s.addrA, milli, 100_000)}
		}
	}
	blocks[2].rewards = []*block.Reward{{Address: s.r1, Amount: p1xEth(2)}}
	blocks[4].rewards = []*block.Reward{{Address: s.r2, Amount: p1xEth(3)}}
	// The extension range 7..12.
	blocks[7].txs = []*transaction.Transaction{send(s.a, s.addrB, milli, 100_000)}
	blocks[8].rewards = []*block.Reward{{Address: s.r1, Amount: p1xEth(1)}, {Address: s.addrR3, Amount: p1xEth(5)}}
	// A 21,000-gas transfer into a fresh account: needs a precreate credit.
	blocks[9].txs = []*transaction.Transaction{send(s.a, s.fresh, milli, 21_000)}
	// R3 spends its reward of block 8, paid by the extension block.
	blocks[10].txs = []*transaction.Transaction{send(s.r3, s.addrB, milli, 100_000)}
	blocks[11].txs = []*transaction.Transaction{send(s.b, s.addrA, milli, 100_000)}
	blocks[12].txs = []*transaction.Transaction{send(s.a, s.addrB, milli, 100_000)}
	for n := 13; n < 13+full; n++ {
		// A creation whose init code is INVALID uses its whole gas limit.
		from := s.addrA
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: uint256.NewInt(p1xChainID), Nonce: nonces[s.a], GasTipCap: uint256.NewInt(1),
			GasFeeCap: uint256.NewInt(100e9), Gas: p1xGasLimit, Value: new(uint256.Int), Data: []byte{0xfe}, From: &from,
		}), signer, s.a)
		require.NoError(t, err)
		nonces[s.a]++
		blocks[n].txs = []*transaction.Transaction{tx}
	}
	if full > 0 {
		for i := 0; i < p1xLateRewards; i++ {
			blocks[last].rewards = append(blocks[last].rewards, &block.Reward{Address: types.Address{0xe3, byte(i)}, Amount: p1xEth(1)})
		}
	}

	db, err := mdbx.NewMDBX(log2.New()).Path(s.dir + "/chaindata").Label(kv.ChainDB).
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(1 * datasize.GB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		parent := types.Hash{}
		for n := uint64(0); n <= uint64(last); n++ {
			h := &block.Header{ParentHash: parent, Number: uint256.NewInt(n), GasLimit: 30_000_000,
				Time: genesisTime + 10*n, Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(1)}
			b := block.NewBlockFromReceipt(h, blocks[n].txs, nil, nil, blocks[n].rewards).(*block.Block)
			if err := rawdb.WriteBlock(tx, b); err != nil {
				return err
			}
			if err := rawdb.WriteCanonicalHash(tx, b.Hash(), n); err != nil {
				return err
			}
			s.hashes = append(s.hashes, b.Hash())
			parent = b.Hash()
		}
		return nil
	}))
	return s
}

// p1xEnv is the test chain: source, genesis, keys.
type p1xEnv struct {
	src     *p1xSource
	g       *conf.Genesis
	sks     []blscommon.SecretKey
	funder  *ecdsa.PrivateKey
	rewards *P1AllocDelta // rewards of source 1..6, SourceTo 6
}

func p1xNewEnv(t *testing.T, reserve *uint256.Int) *p1xEnv {
	t.Helper()
	return p1xNewEnvFull(t, reserve, 0)
}

// p1xNewEnvFull is p1xNewEnv with full blocks after the source's block 12.
func p1xNewEnvFull(t *testing.T, reserve *uint256.Int, full int) *p1xEnv {
	t.Helper()
	prevDeferred, prevEthRoot, prevBlake3 := block.DeferredExecutionTime, block.UseEthereumTxRoot, block.TxRootBlake3Time
	t.Cleanup(func() {
		block.DeferredExecutionTime, block.UseEthereumTxRoot, block.TxRootBlake3Time = prevDeferred, prevEthRoot, prevBlake3
	})
	funder, err := crypto.GenerateKey()
	require.NoError(t, err)
	sks := p1xKeys(t, "n42-replay-p1x-validator")
	// The genesis time of the standard genesis.
	src := p1xBuildSource(t, 0x6b062500, full)
	g := p1xGenesis(t, sks, crypto.PubkeyToAddress(funder.PublicKey), reserve,
		map[types.Address]*uint256.Int{src.addrA: p1xEth(100), src.addrB: p1xEth(100)})
	rw := NewP1AllocDelta()
	rw.SourceTo = 6
	rw.Entries[src.r1] = &P1DeltaEntry{Address: src.r1, Wei: *p1xEth(2)}
	rw.Entries[src.r2] = &P1DeltaEntry{Address: src.r2, Wei: *p1xEth(3)}
	return &p1xEnv{src: src, g: g, sks: sks, funder: funder, rewards: rw}
}

type p1xRun struct {
	dst        string
	from       uint64 // --from, 1 when zero
	g          *conf.Genesis
	to         uint64
	extend     bool
	credits    []*P1AllocDelta
	repairOut  string
	batch      int
	progress   func(current, total uint64, bps float64)
	ctx        context.Context
	txRules    bool   // --p1-source-tx-rules (the genesis config stands in for --chain)
	gapMax     uint64 // overrides the gap cap when non-zero
	probeOut   string // --p1-probe-out
	probe      *P1ProbeResult
	autoTopup  bool
	tailBundle string // --p1-tail-bundle
	witness    bool   // --block-witness

	sourceRewards bool // --p1-source-rewards
	inline        bool // --p1-prelude-inline
}

func (env *p1xEnv) run(t *testing.T, r p1xRun) (*Stats, error) {
	t.Helper()
	cfg := DefaultConfigV2()
	cfg.SourcePath = env.src.dir
	cfg.TargetPath = r.dst
	cfg.TreeType = "qmdb"
	cfg.SnapshotAtEnd = false
	cfg.VerifyPlainQMDB = true
	cfg.FromBlock, cfg.ToBlock = max(r.from, 1), r.to
	cfg.BatchSize = 100
	if r.batch > 0 {
		cfg.BatchSize = r.batch
	}
	cfg.Profile1Genesis = env.g
	if r.g != nil {
		cfg.Profile1Genesis = r.g
	}
	cfg.Profile1Keys = env.sks
	cfg.Profile1PreludeDeltas = []*P1AllocDelta{env.rewards}
	cfg.Profile1PreludeKey = env.funder
	cfg.Profile1Extend = r.extend
	cfg.Profile1ExtendCredits = r.credits
	cfg.Profile1RepairOut = r.repairOut
	cfg.Profile1ProbeOut = r.probeOut
	cfg.Profile1ExtendProbe = r.probe
	cfg.AutoTopup = r.autoTopup
	cfg.Profile1TailBundle = r.tailBundle
	cfg.WriteBlockWitness = r.witness
	cfg.Profile1SourceRewards = r.sourceRewards
	cfg.Profile1PreludeInline = r.inline
	cfg.StatsFile = filepath.Join(r.dst, "stats.json")
	cfg.LogFile = filepath.Join(r.dst, "replay.log")
	cfg.ProgressFn = r.progress
	if r.txRules {
		cfg.Profile1TxRules = env.g.Config
	}
	if r.gapMax > 0 {
		cfg.GapMaxBlocks = r.gapMax
	}
	e, err := NewEngineV2(cfg)
	if err != nil {
		return nil, err
	}
	defer e.Close()
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return e.Run(ctx)
}

// probe runs an extension probe to source block to with credits on a copy
// of base and returns its result and the credits it found.
func (env *p1xEnv) probe(t *testing.T, base string, to uint64, credits []*P1AllocDelta) (*P1ProbeResult, *P1AllocDelta) {
	t.Helper()
	dir := t.TempDir()
	out, rep := filepath.Join(dir, "probe.json"), filepath.Join(dir, "credits.json")
	_, err := env.run(t, p1xRun{dst: p1xCopy(t, base), to: to, extend: true, credits: credits, repairOut: rep, probeOut: out})
	require.NoError(t, err)
	r, err := ReadP1ProbeResult(out)
	require.NoError(t, err)
	d, err := ReadP1AllocDelta(rep)
	require.NoError(t, err)
	return r, d
}

// p1xHead is what a test reads back from a target.
type p1xHead struct {
	srcHeight, chainHead, fundedTo uint64
	hash, root                     types.Hash
	ext                            []byte
}

func p1xReadHead(t *testing.T, dir string) p1xHead {
	t.Helper()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log2.New()).Path(dir + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	var h p1xHead
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		u := func(key []byte) uint64 {
			v, _ := tx.GetOne(modules.QMDBMeta, key)
			if len(v) < 8 {
				return 0
			}
			return binary.BigEndian.Uint64(v)
		}
		h.srcHeight, h.chainHead, h.fundedTo = u([]byte("replay_src_height")), u([]byte("replay_chain_head")), u(p1FundedToKey)
		h.hash, _ = rawdb.ReadCanonicalHash(tx, h.chainHead)
		if exec, ok, _ := rawdb.ReadExecutedResult(tx, h.hash); ok {
			h.root = exec.Root
		}
		v, _ := tx.GetOne(modules.QMDBMeta, p1ExtKey)
		h.ext = append([]byte(nil), v...)
		return nil
	}))
	return h
}

// p1xAudit checks every block of a target as a follower does
// (replay-v2-p1-audit): profile-1 header rules, CommitQC, seal, committee
// evidence, header codecs.
func p1xAudit(t *testing.T, dir string, g *conf.Genesis) {
	t.Helper()
	db, err := mdbx.NewMDBX(log2.New()).Path(dir + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		genesis := rawdb.ReadHeaderByNumber(tx, 0)
		require.NotNil(t, genesis)
		audit, err := NewP1Auditor(g.Config, genesis)
		require.NoError(t, err)
		head := p1xU64(tx, []byte("replay_chain_head"))
		for n := uint64(1); n <= head; n++ {
			blk, err := rawdb.ReadBlockByNumber(tx, n)
			require.NoError(t, err)
			require.NotNil(t, blk, "block %d", n)
			ce, err := rawdb.ReadConsensusEvidence(tx, n)
			require.NoError(t, err)
			require.NoError(t, audit.CheckBlock(blk, ce), "block %d", n)
		}
		return nil
	}))
}

func p1xU64(tx kv.Tx, key []byte) uint64 {
	v, _ := tx.GetOne(modules.QMDBMeta, key)
	if len(v) < 8 {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

// p1xCopy copies a closed target directory (stands in for cp --reflink).
func p1xCopy(t *testing.T, from string) string {
	t.Helper()
	to := t.TempDir()
	require.NoError(t, filepath.Walk(from, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		dst := filepath.Join(to, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.Create(dst)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	}))
	return to
}

func TestP1RangePathAndFundedTo(t *testing.T) {
	require.Equal(t, "/x/stats.7-12.json", P1RangePath("/x/stats.json", 7, 12))
	require.Equal(t, "stats.1-2", P1RangePath("stats", 1, 2))
	require.Equal(t, "", P1RangePath("", 1, 2))

	a, b := NewP1AllocDelta(), NewP1AllocDelta()
	f, err := P1PreludeFundedTo(a, b)
	require.NoError(t, err)
	require.Zero(t, f)
	b.SourceTo = 9
	f, err = P1PreludeFundedTo(a, b)
	require.NoError(t, err)
	require.EqualValues(t, 9, f)
	a.SourceTo = 8
	_, err = P1PreludeFundedTo(a, b)
	require.Error(t, err)

	tr := []P1PreludeTransfer{{To: types.Address{1}, Wei: *uint256.NewInt(5)}}
	fee := uint256.NewInt(14)
	in := []P1InlineBlock{{Source: 7, Transfers: 1}}
	d := P1ExtensionDigest(6, 12, 3, types.Address{9}, 100, fee, tr, in)
	require.Equal(t, d, P1ExtensionDigest(6, 12, 3, types.Address{9}, 100, fee, tr, in))
	require.NotEqual(t, d, P1ExtensionDigest(6, 12, 4, types.Address{9}, 100, fee, tr, in))
	require.NotEqual(t, d, P1ExtensionDigest(6, 13, 3, types.Address{9}, 100, fee, tr, in))
	require.NotEqual(t, d, P1ExtensionDigest(6, 12, 3, types.Address{9}, 100, fee, nil, in))
	require.NotEqual(t, d, P1ExtensionDigest(6, 12, 3, types.Address{9}, 100, fee, tr, nil))
	require.NotEqual(t, d, P1ExtensionDigest(6, 12, 3, types.Address{9}, 100, fee, tr, []P1InlineBlock{{Source: 8, Transfers: 1}}))
}

// TestP1ExtensionProbeAndAppend is the extension procedure end to end:
// the probe on a copy finds the credits, a second probe with them finds
// none and reaches the same head as the real append, and the append pays
// rewards and credits in extension blocks right after the old head.
func TestP1ExtensionProbeAndAppend(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	target := t.TempDir()

	// First run: the prelude pays the rewards of 1..6; the funded head is 6.
	_, err := env.run(t, p1xRun{dst: target, to: 6})
	require.NoError(t, err)
	h0 := p1xReadHead(t, target)
	require.EqualValues(t, 6, h0.srcHeight)
	require.EqualValues(t, 6, h0.fundedTo)
	require.Empty(t, h0.ext)

	// Past the funded head without --p1-extend: refused, nothing written.
	cp := p1xCopy(t, target)
	_, err = env.run(t, p1xRun{dst: cp, to: 12})
	require.ErrorContains(t, err, "needs --p1-extend")
	require.Equal(t, h0, p1xReadHead(t, cp))

	// Probe 1 on a copy: rewards only, the repair pass records the credits.
	probe1 := p1xCopy(t, target)
	credits1 := filepath.Join(t.TempDir(), "credits-7-12.json")
	probeOut1 := filepath.Join(t.TempDir(), "probe-7-12.json")
	// A probe needs --p1-probe-out.
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, target), to: 12, extend: true, repairOut: credits1})
	require.ErrorContains(t, err, "needs --p1-probe-out")
	st, err := env.run(t, p1xRun{dst: probe1, to: 12, extend: true, repairOut: credits1, probeOut: probeOut1})
	require.NoError(t, err)
	r1, err := ReadP1ProbeResult(probeOut1)
	require.NoError(t, err)
	require.Equal(t, 1, r1.NewCreditAddresses)
	require.Equal(t, "1", r1.NewCreditWei)
	require.Equal(t, P1CreditsDigest(), r1.CreditsDigest)
	c1, err := ReadP1AllocDelta(credits1)
	require.NoError(t, err)
	require.Len(t, c1.Entries, 1)
	require.True(t, c1.Entries[env.src.fresh].Precreate)
	require.EqualValues(t, 1, c1.Total().Uint64())
	require.EqualValues(t, 1, st.P1Diag.Get("repair_precreate"))
	require.Equal(t, h0, p1xReadHead(t, target), "the probe touched the target")

	// Probe 2 on a fresh copy with the credits: no new credit.
	probe2 := p1xCopy(t, target)
	credits2 := filepath.Join(t.TempDir(), "credits-7-12-b.json")
	probeOut2 := filepath.Join(t.TempDir(), "probe-7-12-b.json")
	_, err = env.run(t, p1xRun{dst: probe2, to: 12, extend: true, credits: []*P1AllocDelta{c1}, repairOut: credits2, probeOut: probeOut2})
	require.NoError(t, err)
	c2, err := ReadP1AllocDelta(credits2)
	require.NoError(t, err)
	require.Empty(t, c2.Entries)
	hp2 := p1xReadHead(t, probe2)
	r2, err := ReadP1ProbeResult(probeOut2)
	require.NoError(t, err)
	require.Zero(t, r2.NewCreditAddresses)
	require.Equal(t, hp2.hash, r2.HeadHash)
	require.Equal(t, hp2.chainHead, r2.HeadNumber)
	require.Equal(t, hp2.root, r2.StateRoot)
	require.Equal(t, h0.hash, r2.HeadHashBefore)
	require.Equal(t, P1CreditsDigest(c1), r2.CreditsDigest)
	// A probe copy is no target: a plain run on it is refused.
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, probe2), to: 12})
	require.ErrorContains(t, err, "probe copy")

	// The append is bound to a probe: none, one that found credits, or
	// one with another credit set is refused before anything is written.
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: []*P1AllocDelta{c1}})
	require.ErrorContains(t, err, "needs --p1-extend-probe")
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, probe: r1})
	require.ErrorContains(t, err, "the probe found 1 new credits")
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, probe: r2})
	require.ErrorContains(t, err, "another credit set")
	other := NewP1AllocDelta()
	other.AddPrecreate(env.src.fresh, 9)
	other.AddPrecreate(types.Address{0xf2}, 9)
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: []*P1AllocDelta{other}, probe: r2})
	require.ErrorContains(t, err, "another credit set")
	require.Equal(t, h0, p1xReadHead(t, target))

	// The real append.
	st, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: []*P1AllocDelta{c1}, probe: r2})
	require.NoError(t, err)
	h1 := p1xReadHead(t, target)
	require.EqualValues(t, 12, h1.srcHeight)
	require.EqualValues(t, 12, h1.fundedTo)
	require.Equal(t, hp2.hash, h1.hash, "probe with credits and real append differ")
	require.Equal(t, hp2.chainHead, h1.chainHead)
	require.Zero(t, st.P1Diag.Get("tx_status0"))
	require.Zero(t, st.P1Diag.Get("tx_dropped"))
	require.EqualValues(t, 5, st.P1Diag.Get("tx_ok"))
	// Every transfer fits a source block before its first use: no extra
	// block, and the funder transfers are not counted as source ones.
	require.Zero(t, st.P1Diag.Get("extension_blocks"))
	require.EqualValues(t, 3, st.P1Diag.Get("extension_txs"))
	require.EqualValues(t, 5, st.TxTotal.Load())
	require.EqualValues(t, 5, st.TxReplayed.Load())

	// Every block, the extension blocks included, passes the follower audit.
	p1xAudit(t, target, env.g)

	// The manifest and the cumulative list.
	raw, err := os.ReadFile(filepath.Join(target, "p1-extension-7-12.json"))
	require.NoError(t, err)
	var m P1ExtensionManifest
	require.NoError(t, json.Unmarshal(raw, &m))
	require.EqualValues(t, 6, m.From)
	require.EqualValues(t, 12, m.To)
	require.Equal(t, env.src.hashes[12], m.SourceHeadHash)
	require.Equal(t, h0.chainHead, m.ReplayHeadBefore)
	require.Empty(t, m.ExtensionBlocks)
	// Block 7 holds a 100,000-gas source transaction: one transfer fits
	// below the gas target. The empty block 8 takes two.
	require.Equal(t, []P1InlineBlock{{Source: 7, Transfers: 1}, {Source: 8, Transfers: 2}}, m.InlineBlocks)
	require.Equal(t, h1.chainHead, m.ReplayHeadAfter)
	// Tool identity, head hashes and state roots before and after.
	require.Equal(t, P1ExtensionManifestVersion, m.Version)
	require.Equal(t, params.VersionWithMeta, m.ToolVersion)
	require.NotEmpty(t, m.ToolCommit)
	require.Equal(t, h0.hash, m.HeadHashBefore)
	require.Equal(t, h0.root, m.StateRootBefore)
	require.Equal(t, h1.hash, m.HeadHashAfter)
	require.Equal(t, h1.root, m.StateRootAfter)
	// Bound to the probe; the post-append probe found nothing.
	require.Equal(t, P1ExtensionModeAppend, m.Mode)
	require.Equal(t, r2.CreditsDigest, m.CreditsDigest)
	require.Equal(t, r2.HeadHash, m.ExpectedHeadHash)
	require.Equal(t, r2.HeadNumber, m.ExpectedHeadNumber)
	require.Zero(t, m.PostAppendNewCredits)
	require.True(t, m.Complete)
	require.NotEqual(t, types.Hash{}, m.StateRootBefore)
	require.NotEqual(t, m.StateRootBefore, m.StateRootAfter)
	require.Equal(t, 3, m.Transfers)
	require.Equal(t, 1, m.CreditAddresses)
	require.Equal(t, 1, m.CreditPrecreates)
	require.Equal(t, "1", m.CreditWei)
	require.Equal(t, 2, m.RewardAddresses)
	require.Equal(t, p1xEth(6).Dec(), m.RewardWei)
	require.Equal(t, crypto.PubkeyToAddress(env.funder.PublicKey), m.Funder)
	require.EqualValues(t, 2, m.FunderNonce) // the prelude's two reward transfers
	before, err := uint256.FromDecimal(m.FunderBefore)
	require.NoError(t, err)
	after, err := uint256.FromDecimal(m.FunderAfter)
	require.NoError(t, err)
	spent := new(uint256.Int).Sub(before, after)
	require.True(t, spent.Gt(new(uint256.Int).AddUint64(p1xEth(6), 1)), "spent %s", spent.Dec())
	required, err := uint256.FromDecimal(m.FunderRequired)
	require.NoError(t, err)
	require.False(t, spent.Gt(required))
	var list []P1ExtensionManifest
	raw, err = os.ReadFile(filepath.Join(target, P1ExtensionsListFile))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &list))
	require.Len(t, list, 1)
	require.Equal(t, m, list[0])
	// The record in the target is the same extension.
	var rec P1ExtensionManifest
	require.NoError(t, json.Unmarshal(h1.ext, &rec))
	require.Equal(t, m.Digest, rec.Digest)
	// Per-range stats.
	_, err = os.Stat(filepath.Join(target, "stats.7-12.json"))
	require.NoError(t, err)

	// Nothing left to extend to the same head.
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, target), to: 12, extend: true, credits: []*P1AllocDelta{c1}})
	require.NoError(t, err) // a completed extension resumes as already complete
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, target), to: 11, extend: true})
	require.ErrorContains(t, err, "nothing to extend")
}

// TestP1ExtensionResumesAfterInterrupt interrupts an extension run after
// its first batch and resumes it: the head equals an uninterrupted append,
// and a resume with other credits is refused.
func TestP1ExtensionResumesAfterInterrupt(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	target := t.TempDir()
	_, err := env.run(t, p1xRun{dst: target, to: 6})
	require.NoError(t, err)
	credits := NewP1AllocDelta()
	credits.AddPrecreate(env.src.fresh, 9)
	pr, found := env.probe(t, target, 12, []*P1AllocDelta{credits})
	require.Empty(t, found.Entries)

	whole := p1xCopy(t, target)
	_, err = env.run(t, p1xRun{dst: whole, to: 12, extend: true, credits: []*P1AllocDelta{credits}, probe: pr})
	require.NoError(t, err)
	want := p1xReadHead(t, whole)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: []*P1AllocDelta{credits}, probe: pr, batch: 2, ctx: ctx,
		progress: func(uint64, uint64, float64) { cancel() }})
	require.ErrorIs(t, err, context.Canceled)
	mid := p1xReadHead(t, target)
	require.EqualValues(t, 8, mid.srcHeight)
	require.EqualValues(t, 12, mid.fundedTo)
	_, err = os.Stat(filepath.Join(target, "p1-extension-7-12.json"))
	require.True(t, os.IsNotExist(err), "manifest written before the range completed")

	// --auto-topup inside an appended extension: refused, with or
	// without --p1-extend.
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, target), to: 12, extend: true, credits: []*P1AllocDelta{credits}, autoTopup: true})
	require.ErrorContains(t, err, "--auto-topup")
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, target), to: 12, autoTopup: true})
	require.ErrorContains(t, err, "--auto-topup")
	// Other credits than the recorded extension: refused.
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, target), to: 12, extend: true})
	require.ErrorContains(t, err, "differ from the extension")
	// A resume as a probe of the appended extension: refused.
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, target), to: 12, extend: true, credits: []*P1AllocDelta{credits},
		repairOut: filepath.Join(t.TempDir(), "c.json"), probeOut: filepath.Join(t.TempDir(), "p.json")})
	require.Error(t, err)
	// A plain resume inside the funded head works too, but here: same flags.
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: []*P1AllocDelta{credits}, batch: 2})
	require.NoError(t, err)
	got := p1xReadHead(t, target)
	require.Equal(t, want.hash, got.hash)
	require.Equal(t, want.chainHead, got.chainHead)
	_, err = os.Stat(filepath.Join(target, "p1-extension-7-12.json"))
	require.NoError(t, err)
}

// TestP1ExtensionRefusals: a funder that cannot cover the transfers plus
// gas, and another genesis or validator set, stop the run before anything
// is written.
func TestP1ExtensionRefusals(t *testing.T) {
	// The reserve covers the prelude (5 N plus gas) but not the extension's
	// 6 N of rewards.
	env := p1xNewEnv(t, new(uint256.Int).Add(p1xEth(5), uint256.NewInt(1e16)))
	target := t.TempDir()
	_, err := env.run(t, p1xRun{dst: target, to: 6})
	require.NoError(t, err)
	h0 := p1xReadHead(t, target)

	dummy := &P1ProbeResult{}
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, probe: dummy})
	require.ErrorContains(t, err, "nothing written")
	require.Equal(t, h0, p1xReadHead(t, target))
	_, err = os.Stat(filepath.Join(target, "stats.7-12.json"))
	require.True(t, os.IsNotExist(err))

	// Another validator set: another genesis.
	other := p1xGenesis(t, p1xKeys(t, "n42-replay-p1x-other"), crypto.PubkeyToAddress(env.funder.PublicKey),
		p1xEth(1000), map[types.Address]*uint256.Int{env.src.addrA: p1xEth(100), env.src.addrB: p1xEth(100)})
	_, err = env.run(t, p1xRun{dst: target, g: other, to: 12, extend: true, probe: dummy})
	require.Error(t, err)
	require.Equal(t, h0, p1xReadHead(t, target))

	// The same validators with another alloc: refused by the genesis check.
	richer := p1xGenesis(t, env.sks, crypto.PubkeyToAddress(env.funder.PublicKey),
		p1xEth(1000), map[types.Address]*uint256.Int{env.src.addrA: p1xEth(100), env.src.addrB: p1xEth(100)})
	_, err = env.run(t, p1xRun{dst: target, g: richer, to: 12, extend: true, probe: dummy})
	require.ErrorContains(t, err, "is not the --p1-genesis")
	require.Equal(t, h0, p1xReadHead(t, target))

	// --p1-extend on a fresh target.
	_, err = env.run(t, p1xRun{dst: t.TempDir(), to: 12, extend: true})
	require.ErrorContains(t, err, "already holds replayed blocks")
	// A first run past the prelude's funded head.
	_, err = env.run(t, p1xRun{dst: t.TempDir(), to: 7})
	require.ErrorContains(t, err, "pays source rewards through block 6")
}

// TestP1ExtensionCompletesAfterCrash stops an extension after its last
// batch committed but before it was marked complete: a rerun with the same
// command, or without --p1-extend, completes the record and writes the
// manifest; a complete record whose files are missing gets them back, and
// a file that differs from the record fails the run.
func TestP1ExtensionCompletesAfterCrash(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	base := t.TempDir()
	_, err := env.run(t, p1xRun{dst: base, to: 6})
	require.NoError(t, err)
	credits := NewP1AllocDelta()
	credits.AddPrecreate(env.src.fresh, 9)
	pr12, _ := env.probe(t, base, 12, []*P1AllocDelta{credits})
	pr10, _ := env.probe(t, base, 10, []*P1AllocDelta{credits})
	manifest := func(dir string) string { return filepath.Join(dir, "p1-extension-7-12.json") }
	readRec := func(dir string) P1ExtensionManifest {
		var m P1ExtensionManifest
		require.NoError(t, json.Unmarshal(p1xReadHead(t, dir).ext, &m))
		return m
	}

	crash := func(dir string) {
		p1ExtendBeforeComplete = func() error { return fmt.Errorf("crash before the manifest") }
		defer func() { p1ExtendBeforeComplete = nil }()
		_, err := env.run(t, p1xRun{dst: dir, to: 12, extend: true, credits: []*P1AllocDelta{credits}, probe: pr12})
		require.ErrorContains(t, err, "crash before the manifest")
		require.EqualValues(t, 12, p1xReadHead(t, dir).srcHeight)
		require.False(t, readRec(dir).Complete)
		_, err = os.Stat(manifest(dir))
		require.True(t, os.IsNotExist(err))
	}

	// Rerun with the same command: completes, writes the manifest.
	same := p1xCopy(t, base)
	crash(same)
	_, err = env.run(t, p1xRun{dst: same, to: 12, extend: true, credits: []*P1AllocDelta{credits}})
	require.NoError(t, err)
	rec := readRec(same)
	require.True(t, rec.Complete)
	require.Equal(t, p1xReadHead(t, same).hash, rec.HeadHashAfter)
	raw, err := os.ReadFile(manifest(same))
	require.NoError(t, err)
	var m P1ExtensionManifest
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, rec, m)

	// Rerun without --p1-extend: completes as well.
	plain := p1xCopy(t, base)
	crash(plain)
	_, err = env.run(t, p1xRun{dst: plain, to: 12})
	require.NoError(t, err)
	require.True(t, readRec(plain).Complete)
	_, err = os.Stat(filepath.Join(plain, P1ExtensionsListFile))
	require.NoError(t, err)

	// A complete record whose files are gone: a rerun writes them again.
	require.NoError(t, os.Remove(manifest(plain)))
	require.NoError(t, os.Remove(filepath.Join(plain, P1ExtensionsListFile)))
	_, err = env.run(t, p1xRun{dst: plain, to: 12})
	require.NoError(t, err)
	raw, err = os.ReadFile(manifest(plain))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, readRec(plain), m)

	// A manifest file that differs from the record: refused.
	m.Transfers++
	enc, err := json.Marshal(&m)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifest(plain), enc, 0o644))
	_, err = env.run(t, p1xRun{dst: plain, to: 12})
	require.ErrorContains(t, err, "differs from the extension recorded")

	// A new extension on a target whose previous one (7..10) was not
	// marked complete completes it first.
	next := p1xCopy(t, base)
	p1ExtendBeforeComplete = func() error { return fmt.Errorf("crash before the manifest") }
	_, err = env.run(t, p1xRun{dst: next, to: 10, extend: true, credits: []*P1AllocDelta{credits}, probe: pr10})
	p1ExtendBeforeComplete = nil
	require.ErrorContains(t, err, "crash before the manifest")
	require.False(t, readRec(next).Complete)
	prNext, _ := env.probe(t, next, 12, nil)
	_, err = env.run(t, p1xRun{dst: next, to: 12, extend: true, probe: prNext})
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(next, "p1-extension-7-10.json"))
	require.NoError(t, err)
	var list []P1ExtensionManifest
	raw, err = os.ReadFile(filepath.Join(next, P1ExtensionsListFile))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &list))
	require.Len(t, list, 2)
	require.True(t, list[0].Complete)
	require.True(t, list[1].Complete)
	require.EqualValues(t, 10, list[1].From)
	require.Equal(t, list[0].HeadHashAfter, list[1].HeadHashBefore)
}

// p1xEditRecord rewrites the extension record of a closed target.
func p1xEditRecord(t *testing.T, dir string, edit func(m *P1ExtensionManifest)) {
	t.Helper()
	db, err := mdbx.NewMDBX(log2.New()).Path(dir + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.Update(context.Background(), func(tx kv.RwTx) error {
		m, err := p1ReadExtRecord(tx)
		require.NoError(t, err)
		require.NotNil(t, m)
		edit(m)
		enc, err := json.Marshal(m)
		require.NoError(t, err)
		return tx.Put(modules.QMDBMeta, p1ExtKey, enc)
	}))
}

// TestP1ExtensionRulesAndRecordChecks: the rules (source tx rules, chain
// config, gap settings) recorded by the first run and by each extension,
// the previous extension's head hash and source hashes are checked on a
// new extension and on a resume; a mismatch is refused.
func TestP1ExtensionRulesAndRecordChecks(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	base := t.TempDir()
	_, err := env.run(t, p1xRun{dst: base, to: 6})
	require.NoError(t, err)
	credits := NewP1AllocDelta()
	credits.AddPrecreate(env.src.fresh, 9)
	cr := []*P1AllocDelta{credits}
	pr10, _ := env.probe(t, base, 10, cr)
	pr12, _ := env.probe(t, base, 12, cr)

	// Other rules than the first run's on a new extension: refused.
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, base), to: 10, extend: true, credits: cr, txRules: true})
	require.ErrorContains(t, err, "rules differ")
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, base), to: 10, extend: true, credits: cr, gapMax: 7})
	require.ErrorContains(t, err, "rules differ")
	// And on a plain resume inside the funded head.
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, base), to: 6, txRules: true})
	require.ErrorContains(t, err, "rules differ")

	// An extension 7..10 records its rules, genesis and source hashes.
	ext := p1xCopy(t, base)
	_, err = env.run(t, p1xRun{dst: ext, to: 10, extend: true, credits: cr, probe: pr10})
	require.NoError(t, err)
	var rec P1ExtensionManifest
	require.NoError(t, json.Unmarshal(p1xReadHead(t, ext).ext, &rec))
	require.Equal(t, env.src.hashes[6], rec.SourceFromHash)
	require.Equal(t, env.src.hashes[10], rec.SourceHeadHash)
	require.NotEqual(t, types.Hash{}, rec.GenesisHash)
	require.NotEqual(t, types.Hash{}, rec.Rules.ChainConfigDigest)
	require.False(t, rec.Rules.SourceTxRules)

	// The next extension checks the previous record.
	bad := p1xCopy(t, ext)
	p1xEditRecord(t, bad, func(m *P1ExtensionManifest) { m.HeadHashAfter[0] ^= 1 })
	_, err = env.run(t, p1xRun{dst: bad, to: 12, extend: true})
	require.ErrorContains(t, err, "is not the recorded head after the extension")
	bad = p1xCopy(t, ext)
	p1xEditRecord(t, bad, func(m *P1ExtensionManifest) { m.SourceHeadHash[0] ^= 1 })
	_, err = env.run(t, p1xRun{dst: bad, to: 12, extend: true})
	require.ErrorContains(t, err, "another source chain")
	bad = p1xCopy(t, ext)
	p1xEditRecord(t, bad, func(m *P1ExtensionManifest) { m.Rules.GapMaxBlocks++ })
	_, err = env.run(t, p1xRun{dst: bad, to: 12, extend: true})
	require.ErrorContains(t, err, "rules differ")
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, ext), to: 12, extend: true, txRules: true})
	require.ErrorContains(t, err, "rules differ")
	// Unchanged, the next extension goes through.
	prExt, _ := env.probe(t, ext, 12, nil)
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, ext), to: 12, extend: true, probe: prExt})
	require.NoError(t, err)

	// A resumed extension checks its record too.
	mid := p1xCopy(t, base)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = env.run(t, p1xRun{dst: mid, to: 12, extend: true, credits: cr, probe: pr12, batch: 2, ctx: ctx,
		progress: func(uint64, uint64, float64) { cancel() }})
	require.ErrorIs(t, err, context.Canceled)
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, mid), to: 12, extend: true, credits: cr, batch: 2, txRules: true})
	require.ErrorContains(t, err, "rules differ")
	_, err = env.run(t, p1xRun{dst: p1xCopy(t, mid), to: 12, batch: 2, txRules: true})
	require.ErrorContains(t, err, "rules differ")
	bad = p1xCopy(t, mid)
	p1xEditRecord(t, bad, func(m *P1ExtensionManifest) { m.SourceFromHash[0] ^= 1 })
	_, err = env.run(t, p1xRun{dst: bad, to: 12, extend: true, credits: cr, batch: 2})
	require.ErrorContains(t, err, "another source chain")
	bad = p1xCopy(t, mid)
	p1xEditRecord(t, bad, func(m *P1ExtensionManifest) { m.HeadHashBefore[0] ^= 1 })
	_, err = env.run(t, p1xRun{dst: bad, to: 12, batch: 2})
	require.ErrorContains(t, err, "the record has")
	_, err = env.run(t, p1xRun{dst: mid, to: 12, extend: true, credits: cr, batch: 2})
	require.NoError(t, err)
}

// TestP1ExtensionAppendMustMatchProbe: an append is complete only at the
// probe's head hash and when the post-append probe found nothing; else the
// record stays incomplete, no manifest is written and every rerun fails.
func TestP1ExtensionAppendMustMatchProbe(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	base := t.TempDir()
	_, err := env.run(t, p1xRun{dst: base, to: 6})
	require.NoError(t, err)
	credits := NewP1AllocDelta()
	credits.AddPrecreate(env.src.fresh, 9)
	cr := []*P1AllocDelta{credits}
	incomplete := func(dir string) {
		var m P1ExtensionManifest
		require.NoError(t, json.Unmarshal(p1xReadHead(t, dir).ext, &m))
		require.False(t, m.Complete)
		_, err := os.Stat(filepath.Join(dir, "p1-extension-7-12.json"))
		require.True(t, os.IsNotExist(err))
	}

	// A probe result whose head is not the head the append reaches.
	pr, _ := env.probe(t, base, 12, cr)
	wrongHead := *pr
	wrongHead.HeadHash[0] ^= 1
	dst := p1xCopy(t, base)
	_, err = env.run(t, p1xRun{dst: dst, to: 12, extend: true, credits: cr, probe: &wrongHead})
	require.ErrorContains(t, err, "the probe expected")
	incomplete(dst)
	_, err = env.run(t, p1xRun{dst: dst, to: 12, extend: true, credits: cr})
	require.ErrorContains(t, err, "the probe expected")
	_, err = env.run(t, p1xRun{dst: dst, to: 12})
	require.ErrorContains(t, err, "the probe expected")
	incomplete(dst)

	// A forged probe result that hides its credits: the append without
	// them leaves a transfer a repair pass would credit, and the
	// post-append probe finds it.
	pr0, found := env.probe(t, base, 12, nil)
	require.Len(t, found.Entries, 1)
	forged := *pr0
	forged.NewCreditAddresses, forged.NewCreditWei = 0, "0"
	dst = p1xCopy(t, base)
	_, err = env.run(t, p1xRun{dst: dst, to: 12, extend: true, probe: &forged})
	require.ErrorContains(t, err, "the post-append probe found 1 transactions")
	incomplete(dst)
	_, err = env.run(t, p1xRun{dst: dst, to: 12})
	require.ErrorContains(t, err, "post-append probe")
	// A new extension on it is refused too (the source ends at 12; the
	// previous extension cannot complete).
	_, err = env.run(t, p1xRun{dst: dst, to: 12, extend: true})
	require.Error(t, err)

	// A probe from another head (made before an earlier extension) does
	// not bind an append on the moved target.
	moved := p1xCopy(t, base)
	pr10, _ := env.probe(t, base, 10, cr)
	_, err = env.run(t, p1xRun{dst: moved, to: 10, extend: true, credits: cr, probe: pr10})
	require.NoError(t, err)
	stale, _ := env.probe(t, base, 12, cr)
	stale.From, stale.SourceFromHash = 10, env.src.hashes[10]
	_, err = env.run(t, p1xRun{dst: moved, to: 12, extend: true, probe: stale})
	require.ErrorContains(t, err, "is not this target's head")
}

func TestCheckP1ExtendFlags(t *testing.T) {
	ok := []ConfigV2{
		{},
		{Profile1Extend: true},
		{Profile1Extend: true, Profile1RepairOut: "c.json", Profile1ProbeOut: "p.json"},
		{Profile1Extend: true, Profile1ExtendProbe: &P1ProbeResult{}},
	}
	for i, c := range ok {
		require.NoError(t, CheckP1ExtendFlags(&c), "case %d", i)
	}
	bad := []ConfigV2{
		{Profile1ProbeOut: "p.json"},
		{Profile1Extend: true, Profile1ProbeOut: "p.json"},
		{Profile1Extend: true, Profile1RepairOut: "c.json", Profile1ProbeOut: "c.json"},
		{Profile1ExtendProbe: &P1ProbeResult{}},
		{Profile1Extend: true, Profile1RepairOut: "c.json", Profile1ExtendProbe: &P1ProbeResult{}},
		{Profile1Extend: true, AutoTopup: true, Profile1ExtendProbe: &P1ProbeResult{}},
		{Profile1Extend: true, AutoTopup: true, Profile1RepairOut: "c.json", Profile1ProbeOut: "p.json"},
	}
	for i, c := range bad {
		require.Error(t, CheckP1ExtendFlags(&c), "case %d", i)
	}
	a, b := NewP1AllocDelta(), NewP1AllocDelta()
	a.AddPrecreate(types.Address{1}, 3)
	b.AddPrecreate(types.Address{1}, 4)
	require.Equal(t, P1CreditsDigest(a), P1CreditsDigest(NewP1AllocDelta(), a))
	require.NotEqual(t, P1CreditsDigest(a), P1CreditsDigest(a, b)) // 2 wei
	require.NotEqual(t, P1CreditsDigest(), P1CreditsDigest(a))
}

// TestP1ExtensionNextWritesPreviousManifest: a crash after the record of
// 7..10 is marked complete but before its manifest files are written,
// then the next extension: it writes the previous files before it
// overwrites the record, and a previous file that differs from the record
// stops it before any write.
func TestP1ExtensionNextWritesPreviousManifest(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	base := t.TempDir()
	_, err := env.run(t, p1xRun{dst: base, to: 6})
	require.NoError(t, err)
	credits := NewP1AllocDelta()
	credits.AddPrecreate(env.src.fresh, 9)
	cr := []*P1AllocDelta{credits}
	pr10, _ := env.probe(t, base, 10, cr)
	crashed := p1xCopy(t, base)
	p1ExtendBeforeManifest = func() error { return fmt.Errorf("crash before the files") }
	_, err = env.run(t, p1xRun{dst: crashed, to: 10, extend: true, credits: cr, probe: pr10})
	p1ExtendBeforeManifest = nil
	require.ErrorContains(t, err, "crash before the files")
	var rec10 P1ExtensionManifest
	require.NoError(t, json.Unmarshal(p1xReadHead(t, crashed).ext, &rec10))
	require.True(t, rec10.Complete)
	prev := func(dir string) string { return filepath.Join(dir, "p1-extension-7-10.json") }
	_, err = os.Stat(prev(crashed))
	require.True(t, os.IsNotExist(err))
	pr12, _ := env.probe(t, crashed, 12, nil)

	// A tampered previous file: the next extension fails before any write.
	bad := p1xCopy(t, crashed)
	tampered := rec10
	tampered.Transfers++
	enc, err := json.Marshal(&tampered)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(prev(bad), enc, 0o644))
	before := p1xReadHead(t, bad)
	_, err = env.run(t, p1xRun{dst: bad, to: 12, extend: true, probe: pr12})
	require.ErrorContains(t, err, "differs from the extension recorded")
	require.Equal(t, before, p1xReadHead(t, bad))

	// Untouched: the next extension writes the previous files first.
	_, err = env.run(t, p1xRun{dst: crashed, to: 12, extend: true, probe: pr12})
	require.NoError(t, err)
	raw, err := os.ReadFile(prev(crashed))
	require.NoError(t, err)
	var m P1ExtensionManifest
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, rec10, m)
	var list []P1ExtensionManifest
	raw, err = os.ReadFile(filepath.Join(crashed, P1ExtensionsListFile))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &list))
	require.Len(t, list, 2)
	require.Equal(t, rec10, list[0])
	require.EqualValues(t, 10, list[1].From)
}

// p1xTimes reads the target's block times by height, and the heights of
// the blocks holding each transaction.
func p1xTimes(t *testing.T, dir string) (times []uint64, txs [][]types.Hash) {
	t.Helper()
	db, err := mdbx.NewMDBX(log2.New()).Path(dir + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		for n := uint64(0); n <= p1xU64(tx, []byte("replay_chain_head")); n++ {
			b, err := rawdb.ReadBlockByNumber(tx, n)
			require.NoError(t, err)
			times = append(times, b.Time())
			var hs []types.Hash
			for _, x := range b.Transactions() {
				hs = append(hs, x.Hash())
			}
			txs = append(txs, hs)
		}
		return nil
	}))
	return times, txs
}

// TestP1ExtensionAddsNoSlot: the credits of an extension do not move the
// target's clock. One source block becomes one target block, and the head
// is at the first free slot at or after its source time.
func TestP1ExtensionAddsNoSlot(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	target := t.TempDir()
	_, err := env.run(t, p1xRun{dst: target, to: 6})
	require.NoError(t, err)
	h0 := p1xReadHead(t, target)
	_, found := env.probe(t, target, 12, nil)
	require.EqualValues(t, 9, found.Entries[env.src.fresh].SourceBlock)
	cr := []*P1AllocDelta{found}
	pr, again := env.probe(t, target, 12, cr)
	require.Empty(t, again.Entries)
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: cr, probe: pr})
	require.NoError(t, err)
	p1xAudit(t, target, env.g)

	h1 := p1xReadHead(t, target)
	require.Equal(t, h0.chainHead+6, h1.chainHead)
	times, txs := p1xTimes(t, target)
	srcTime := uint64(0x6b062500) + 10*12
	require.GreaterOrEqual(t, times[h1.chainHead], srcTime)
	require.Less(t, times[h1.chainHead], srcTime+8, "the head runs ahead of its source time")
	// Transfers come first, the source transaction after them.
	require.Len(t, txs[h0.chainHead+1], 2)
	require.Len(t, txs[h0.chainHead+2], 2)
	require.Len(t, txs[h0.chainHead+3], 1)
}

// TestP1ExtensionSpillsBeforeRange: credits that do not fit the source
// blocks up to their first use are paid in extension blocks before the
// range, as few as needed, and the append still completes.
func TestP1ExtensionSpillsBeforeRange(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	target := t.TempDir()
	_, err := env.run(t, p1xRun{dst: target, to: 6})
	require.NoError(t, err)
	h0 := p1xReadHead(t, target)
	// Five credits without a source block: due at block 7, which takes one.
	d := NewP1AllocDelta()
	d.AddPrecreate(env.src.fresh, 9)
	for i := byte(1); i <= 4; i++ {
		d.AddPrecreate(types.Address{0xf0, i}, 9)
	}
	cr := []*P1AllocDelta{d}
	pr, again := env.probe(t, target, 12, cr)
	require.Empty(t, again.Entries)
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: cr, probe: pr})
	require.NoError(t, err)
	p1xAudit(t, target, env.g)
	var m P1ExtensionManifest
	require.NoError(t, json.Unmarshal(p1xReadHead(t, target).ext, &m))
	require.Equal(t, []uint64{h0.chainHead + 1, h0.chainHead + 2}, m.ExtensionBlocks)
	require.Equal(t, []P1InlineBlock{{Source: 7, Transfers: 1}, {Source: 8, Transfers: 2}}, m.InlineBlocks)
	require.Equal(t, 7, m.Transfers)
}

// TestP1ExtensionResumeWithPendingTransfers: an append interrupted before
// its transfers are all paid needs the extension command to go on; it then
// reaches the head of an uninterrupted append.
func TestP1ExtensionResumeWithPendingTransfers(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	target := t.TempDir()
	_, err := env.run(t, p1xRun{dst: target, to: 6})
	require.NoError(t, err)
	_, found := env.probe(t, target, 12, nil)
	cr := []*P1AllocDelta{found}
	pr, _ := env.probe(t, target, 12, cr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: cr, probe: pr, batch: 1, ctx: ctx,
		progress: func(uint64, uint64, float64) { cancel() }})
	require.ErrorIs(t, err, context.Canceled)
	mid := p1xReadHead(t, target)
	require.EqualValues(t, 7, mid.srcHeight)
	_, err = env.run(t, p1xRun{dst: target, to: 12})
	require.ErrorContains(t, err, "resume with the --p1-extend command")
	require.Equal(t, mid, p1xReadHead(t, target))
	_, err = env.run(t, p1xRun{dst: target, to: 12, extend: true, credits: cr, batch: 1})
	require.NoError(t, err)
	require.Equal(t, pr.HeadHash, p1xReadHead(t, target).hash)
	p1xAudit(t, target, env.g)
}

// TestP1ExtensionResumesVersion2: an extension that an older tool began, with
// every transfer in extension blocks, resumes with the extension command and
// without it, and reaches the head its probe expects.
func TestP1ExtensionResumesVersion2(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	base := t.TempDir()
	_, err := env.run(t, p1xRun{dst: base, to: 6})
	require.NoError(t, err)
	p1ExtendVersion2 = true
	defer func() { p1ExtendVersion2 = false }()
	_, found := env.probe(t, base, 12, nil)
	cr := []*P1AllocDelta{found}
	pr, _ := env.probe(t, base, 12, cr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = env.run(t, p1xRun{dst: base, to: 12, extend: true, credits: cr, probe: pr, batch: 1, ctx: ctx,
		progress: func(uint64, uint64, float64) { cancel() }})
	require.ErrorIs(t, err, context.Canceled)
	p1ExtendVersion2 = false
	var m P1ExtensionManifest
	require.NoError(t, json.Unmarshal(p1xReadHead(t, base).ext, &m))
	require.Equal(t, 2, m.Version)
	require.Empty(t, m.InlineBlocks)
	require.NotEmpty(t, m.ExtensionBlocks)
	for _, r := range []p1xRun{{to: 12, extend: true, credits: cr}, {to: 12}} {
		r.dst = p1xCopy(t, base)
		_, err = env.run(t, r)
		require.NoError(t, err)
		h := p1xReadHead(t, r.dst)
		require.Equal(t, pr.HeadHash, h.hash)
		var done P1ExtensionManifest
		require.NoError(t, json.Unmarshal(h.ext, &done))
		require.True(t, done.Complete)
		require.Equal(t, 2, done.Version)
		p1xAudit(t, r.dst, env.g)
	}
	// A format this tool doesn't know is refused.
	p1xEditRecord(t, base, func(m *P1ExtensionManifest) { m.Version = P1ExtensionManifestVersion + 1 })
	_, err = env.run(t, p1xRun{dst: base, to: 12})
	require.ErrorContains(t, err, "this tool reads 2 to 3")
}

// TestP1ExtensionKeepsTransfersBelowFeeCap: a run of full source blocks takes
// the base fee above the transfers' fee cap. The empty blocks after it have
// room but take no transfer, and the extension completes.
func TestP1ExtensionKeepsTransfersBelowFeeCap(t *testing.T) {
	const full = 14
	env := p1xNewEnvFull(t, p1xEth(1000), full)
	to := uint64(12 + full + 3)
	target := t.TempDir()
	_, err := env.run(t, p1xRun{dst: target, to: 6})
	require.NoError(t, err)
	before := p1xReadHead(t, target)
	_, found := env.probe(t, target, to, nil)
	cr := []*P1AllocDelta{found}
	pr, _ := env.probe(t, target, to, cr)
	_, err = env.run(t, p1xRun{dst: target, to: to, extend: true, credits: cr, probe: pr})
	require.NoError(t, err)
	h := p1xReadHead(t, target)
	require.Equal(t, pr.HeadHash, h.hash)
	var m P1ExtensionManifest
	require.NoError(t, json.Unmarshal(h.ext, &m))
	require.True(t, m.Complete)
	require.NotEmpty(t, m.InlineBlocks)
	require.NotEmpty(t, m.ExtensionBlocks)
	for _, b := range m.InlineBlocks {
		require.Less(t, b.Source, uint64(13), "a transfer in or after the full blocks")
	}
	// The fee cap was really passed by an empty block at the end.
	maxFee, err := uint256.FromDecimal(m.MaxFee)
	require.NoError(t, err)
	db, err := mdbx.NewMDBX(log2.New()).Path(target + "/chaindata").
		WithTableCfg(func(_ kv.TableCfg) kv.TableCfg { return kv.ChaindataTablesCfg }).
		MapSize(2 * datasize.TB).Open(context.Background())
	require.NoError(t, err)
	above := 0
	require.NoError(t, db.View(context.Background(), func(tx kv.Tx) error {
		for n := h.chainHead - 2; n <= h.chainHead; n++ {
			hdr := rawdb.ReadHeaderByNumber(tx, n)
			require.NotNil(t, hdr)
			if hdr.BaseFee.Gt(maxFee) {
				above++
			}
		}
		return nil
	}))
	db.Close()
	require.Positive(t, above, "the source range doesn't raise the base fee enough for this test")
	require.Greater(t, h.chainHead, before.chainHead)
	p1xAudit(t, target, env.g)
}

// TestP1ExtensionPaysEveryTransfer: a run that would skip source blocks is
// refused, and an extension whose transfers are not all paid isn't complete.
func TestP1ExtensionPaysEveryTransfer(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	target := t.TempDir()
	_, err := env.run(t, p1xRun{dst: target, to: 6})
	require.NoError(t, err)
	_, found := env.probe(t, target, 12, nil)
	cr := []*P1AllocDelta{found}
	pr, _ := env.probe(t, target, 12, cr)
	before := p1xReadHead(t, target)
	_, err = env.run(t, p1xRun{dst: target, from: 9, to: 12, extend: true, credits: cr, probe: pr})
	require.ErrorContains(t, err, "skips source blocks")
	require.Equal(t, before, p1xReadHead(t, target))

	stop := errors.New("stop before the record is complete")
	p1ExtendBeforeComplete = func() error { return stop }
	defer func() { p1ExtendBeforeComplete = nil }()
	_, err = env.run(t, p1xRun{dst: target, from: 7, to: 12, extend: true, credits: cr, probe: pr})
	require.ErrorIs(t, err, stop)
	p1ExtendBeforeComplete = nil
	p1xEditRecord(t, target, func(m *P1ExtensionManifest) { m.Transfers++ })
	_, err = env.run(t, p1xRun{dst: target, to: 12})
	require.ErrorContains(t, err, "transfers are unpaid")
	p1xEditRecord(t, target, func(m *P1ExtensionManifest) { m.Transfers-- })
	_, err = env.run(t, p1xRun{dst: target, to: 12})
	require.NoError(t, err)
	p1xAudit(t, target, env.g)
}

// TestP1FeeBound: the bound is never below the base fee of a source block,
// whatever the blocks before it and the gap blocks between used, and a block
// whose base fee might exceed the fee cap takes no transfer.
func TestP1FeeBound(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	cfg := env.g.Config
	next := func(fee *uint256.Int, used uint64) *uint256.Int {
		f, _ := uint256.FromBig(misc.CalcBaseFee(cfg, &block.Header{Number: uint256.NewInt(1), GasLimit: p1xGasLimit, GasUsed: used, BaseFee: fee}))
		return f
	}
	rnd := rand.New(rand.NewSource(1))
	for run := 0; run < 500; run++ {
		start := uint256.NewInt(uint64(1 + rnd.Intn(2_000_000)))
		b, err := newP1FeeBound(cfg, start)
		require.NoError(t, err)
		// fee is the base fee of the block to come; carried is the gas of
		// its parent, which only the block after it sees.
		fee, carried := start, uint64(rnd.Intn(p1xGasLimit+1))
		for i := 0; i < 60; i++ {
			for g := rnd.Intn(3); g > 0; g-- {
				fee, carried = next(fee, carried), 0
			}
			require.False(t, fee.Gt(b.max()), "run %d block %d: base fee %s above the bound %s", run, i, fee, b.max())
			limit := uint64(rnd.Intn(p1xGasLimit + 1))
			if rnd.Intn(2) == 0 {
				limit = p1xGasLimit
			}
			require.NoError(t, b.add(limit))
			used := limit
			if rnd.Intn(3) == 0 {
				used = uint64(rnd.Int63n(int64(limit) + 1))
			}
			fee, carried = next(fee, carried), used
		}
	}

	start := uint256.NewInt(1_000_000_000)
	maxFee := P1PreludeMaxFee(start)
	full := []*transaction.Transaction{transaction.NewTx(&transaction.LegacyTx{Gas: p1xGasLimit})}
	b, err := newP1FeeBound(cfg, start)
	require.NoError(t, err)
	n, err := b.room(nil, maxFee)
	require.NoError(t, err)
	require.Equal(t, P1PreludeTxsPerBlock(p1xGasLimit, P1PreludeGasPerTx()), n)
	for i := 0; i < 8; i++ {
		n, err = b.room(full, maxFee)
		require.NoError(t, err)
		require.Zero(t, n)
	}
	// Empty blocks: no room at first, and room again once the fee is down.
	n, err = b.room(nil, maxFee)
	require.NoError(t, err)
	require.Zero(t, n)
	blocks := 0
	for ; n == 0 && blocks < 20; blocks++ {
		n, err = b.room(nil, maxFee)
		require.NoError(t, err)
	}
	require.Positive(t, n)
	require.Less(t, blocks, 20)

	// A very long run of full blocks saturates the bound: no error, and no
	// room.
	for i := 0; i < 2000; i++ {
		require.NoError(t, b.add(p1xGasLimit), "block %d", i)
	}
	n, err = b.room(nil, maxFee)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestP1PlaceTransfers(t *testing.T) {
	caps := map[uint64]int{11: 0, 12: 2, 13: 1, 14: 73}
	reads := 0
	capOf := func(n uint64) (int, error) { reads++; return caps[n], nil }
	place := func(due ...uint64) (int, []P1InlineBlock) {
		reads = 0
		lead, in, err := p1PlaceTransfers(due, 10, 14, capOf)
		require.NoError(t, err)
		return lead, in
	}
	lead, in := place()
	require.Zero(t, lead)
	require.Empty(t, in)
	// Everything fits, as early as possible; later blocks are not read.
	lead, in = place(12, 13, 14)
	require.Zero(t, lead)
	require.Equal(t, []P1InlineBlock{{12, 2}, {13, 1}}, in)
	require.Equal(t, 3, reads)
	// Block 11 has no room: what is due there spills.
	lead, in = place(11, 12, 12, 14)
	require.Equal(t, 1, lead)
	require.Equal(t, []P1InlineBlock{{12, 2}, {13, 1}}, in)
	// Four due by 12 with room for two: two spill, the rest is on time.
	lead, in = place(12, 12, 12, 12, 13)
	require.Equal(t, 2, lead)
	require.Equal(t, []P1InlineBlock{{12, 2}, {13, 1}}, in)
}
