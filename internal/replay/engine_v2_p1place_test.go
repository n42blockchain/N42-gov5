// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

// The small synthetic profile-1 chain the replay tests run on, and the tests
// of where the funder's transfers go (engine_v2_p1place.go).

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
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
	repairOut  string
	batch      int
	progress   func(current, total uint64, bps float64)
	ctx        context.Context
	gapMax     uint64 // overrides the gap cap when non-zero
	autoTopup  bool
	tailBundle string // --p1-tail-bundle
	witness    bool   // --block-witness

	sourceRewards bool       // --p1-source-rewards
	inline        bool       // --p1-prelude-inline
	funding       *P1Funding // --p1-funding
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
	if cfg.Profile1Funding = r.funding; r.funding != nil {
		cfg.Profile1PreludeDeltas = nil
	}
	cfg.Profile1RepairOut = r.repairOut
	cfg.AutoTopup = r.autoTopup
	cfg.Profile1TailBundle = r.tailBundle
	cfg.WriteBlockWitness = r.witness
	cfg.Profile1SourceRewards = r.sourceRewards
	cfg.Profile1PreludeInline = r.inline
	cfg.StatsFile = filepath.Join(r.dst, "stats.json")
	cfg.LogFile = filepath.Join(r.dst, "replay.log")
	cfg.ProgressFn = r.progress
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

// p1xHead is what a test reads back from a target.
type p1xHead struct {
	srcHeight, chainHead, fundedTo uint64
	hash, root                     types.Hash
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

func TestP1FundedToAndDigest(t *testing.T) {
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

// A funded target replays nothing past the block its funder pays rewards to,
// skips no source block, and keeps the rules it was built with.
func TestP1RangeAndRulesAreKept(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	_, err := env.run(t, p1xRun{dst: t.TempDir(), to: 7})
	require.ErrorContains(t, err, "goes past it")

	dst := t.TempDir()
	_, err = env.run(t, p1xRun{dst: dst, to: 4})
	require.NoError(t, err)
	_, err = env.run(t, p1xRun{dst: dst, to: 7})
	require.ErrorContains(t, err, "goes past it")
	_, err = env.run(t, p1xRun{dst: dst, from: 6, to: 6})
	require.ErrorContains(t, err, "skips source blocks")
	_, err = env.run(t, p1xRun{dst: dst, to: 6, gapMax: 7})
	require.ErrorContains(t, err, "rules differ")
	_, err = env.run(t, p1xRun{dst: dst, to: 6})
	require.NoError(t, err)
	require.EqualValues(t, 6, p1xReadHead(t, dst).srcHeight)
}
