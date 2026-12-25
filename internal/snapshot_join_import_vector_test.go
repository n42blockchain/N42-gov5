// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

const importVectorEncoding = "next-block.rlp and block_p2_rlp: gov5 Block.EncodeRLP (common/block/block.go, blockRLP), " +
	"rlp([header, [each tx's EIP-2718 bytes as an RLP string], verifiers, rewards]) with the optional fifth (zkproof) " +
	"slot absent: the bytes gov5 sends to n42-rs and n42-26 on bodies_by_range/2 (internal/sync/v11/range.go " +
	"EncodeBlockPayload). Headers: canonical header RLP. bundle_files_hex: each CP1 bundle file's bytes."

// v2 is frozen: the pin exporter's bundle, whose bundle.json has no
// empty_counts_complete and no counters. v3 is the same chain with them.
const (
	nextBlockImportVectorPath   = "snapshotjoin/testdata/cp1_next_block_vector_v2.json"
	nextBlockImportVectorV3Path = "snapshotjoin/testdata/cp1_next_block_vector_v3.json"
)

// importVectorPivot is P: blocks 1..P build state, P+1 is the vector block,
// P+2 carries P+1's commit QC and its executed result (deferred depth 1).
const importVectorPivot = 4

type ivExecuted struct {
	StateRoot    string `json:"state_root"`
	ReceiptsRoot string `json:"receipts_root"`
	LogsBloom    string `json:"logs_bloom"`
	GasUsed      uint64 `json:"gas_used"`
	RequestsHash string `json:"requests_hash"`
}

type ivTx struct {
	Type      uint8  `json:"type"`
	Protected bool   `json:"protected"`
	Hash      string `json:"hash"`
	Sender    string `json:"sender"`
}

type ivExtra struct {
	Layout string `json:"layout"`
	Magic  string `json:"magic"`
	View   uint64 `json:"view"`
	QCView uint64 `json:"parent_commit_qc_view"`
	QCHash string `json:"parent_commit_qc_block_hash"`
}

type importVector struct {
	Description   string            `json:"description"`
	Encoding      string            `json:"encoding"`
	ChainID       uint64            `json:"chain_id"`
	Genesis       json.RawMessage   `json:"genesis"`
	ConfigDigest  string            `json:"config_digest"`
	GenesisHash   string            `json:"genesis_hash"`
	Pivot         uint64            `json:"pivot_number"`
	HeaderP       string            `json:"header_p_rlp"`
	HeaderPHash   string            `json:"header_p_hash"`
	HeaderP1      string            `json:"header_p1_rlp"`
	ParentPost    string            `json:"parent_post_state_root"`
	NextBlockFile string            `json:"next_block_file_hex"`
	NextBlockSHA  string            `json:"next_block_file_sha256"`
	BlockHash     string            `json:"block_hash"`
	TxRoot        string            `json:"tx_root"`
	RewardsRoot   string            `json:"rewards_root"`
	Extra         ivExtra           `json:"header_p1_extra"`
	Txs           []ivTx            `json:"txs"`
	Expected      ivExecuted        `json:"expected_p1_execution"`
	BlockP2       string            `json:"block_p2_rlp"`
	HeaderP2Hash  string            `json:"header_p2_hash"`
	PreState      string            `json:"pre_state_note"`
	BundleFiles   map[string]string `json:"bundle_files_hex"`
	Notes         []string          `json:"notes"`
}

func (p *p1Builder) signLegacy(to *types.Address, value uint64, data []byte) *transaction.Transaction {
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.LegacyTx{
		Nonce: p.nonce, GasPrice: uint256.NewInt(v3FeeCap), Gas: 1_000_000, To: to, Value: uint256.NewInt(value), Data: data,
	}), p.signer, p.key)
	if err != nil {
		p.t.Fatal(err)
	}
	p.nonce++
	return tx
}

// importVectorChain runs the fixture's profile-1 chain (real hotstuff
// headers, executed by a real BlockChain) to P+3 and writes the bundle of P,
// with next-block.rlp, into a directory. Every step is synchronous, so the
// bytes are deterministic. It returns the chain, the bundle directory and
// block P+2.
func importVectorChain(t *testing.T, omitCounts bool) (*p1Fixture, string, *block.Block, types.Address) {
	t.Helper()
	f, sender := newP1SourceChainFrom(t, p1VectorGenesisJSON(t))
	f.pivot = importVectorPivot
	ctx := context.Background()
	contract := crypto.CreateAddress(sender, 0)
	fresh := func(i byte) *types.Address { a := types.Address{0xcd, i}; return &a }
	txs := [][]*transaction.Transaction{
		{f.b.sign(nil, 0, v3StoreInitcode)},
		{f.b.sign(&contract, 0, storeCall(5, 9)), f.b.sign(fresh(1), 7, nil)},
		{},
		{f.b.sign(fresh(2), 3, nil)},
		// P+1: a protected legacy tx clearing a slot and an EIP-1559 tx
		// writing one, plus a transfer to a new account.
		{f.b.signLegacy(&contract, 0, storeCall(5, 0)), f.b.sign(&contract, 0, storeCall(6, 4)), f.b.sign(fresh(3), 11, nil)},
		// P+2: carries the commit QC of P+1 and P+1's executed result.
		{},
		// P+3: makes P+2 canonical (committed), so its QC can anchor.
		{},
	}
	parent := f.genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	stage := t.TempDir()
	for i := range txs {
		blk := f.b.child(parent, carried, txs[i])
		f.blocks = append(f.blocks, blk)
		parent = blk.Header().(*block.Header)
		carried = f.src.insert(t, blk)
		f.results = append(f.results, carried)
		if i > 0 {
			if err := f.src.bc.CommitToCanonical(f.blocks[i-1].Hash()); err != nil {
				t.Fatalf("commit block %d: %v", i, err)
			}
		}
		if uint64(i+1) == f.pivot {
			// The state half of the bundle, read while P is the applied head.
			if _, err := snapshotjoin.StageState(ctx, f.src.db, stage, snapshotjoin.ExportOptions{Format: snapshotjoin.ManifestFormat1, ChainID: f.cfg.ChainID.Uint64()}); err != nil {
				t.Fatalf("stage the state at P: %v", err)
			}
		}
	}
	dir := filepath.Join(t.TempDir(), "bundle")
	if _, err := snapshotjoin.FinishBundle(ctx, f.src.db, stage, dir, snapshotjoin.ExportOptions{Format: snapshotjoin.ManifestFormat1, OmitEmptyCounts: omitCounts}); err != nil {
		t.Fatalf("finish the bundle: %v", err)
	}
	return f, dir, f.blocks[f.pivot+1], sender
}

func buildImportVector(t *testing.T, v3 bool) (*p1Fixture, importVector) {
	t.Helper()
	f, dir, p2, sender := importVectorChain(t, !v3)
	readFile := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	enc := func(v any) string {
		data, err := rlp.EncodeToBytes(v)
		if err != nil {
			t.Fatal(err)
		}
		return "0x" + hex.EncodeToString(data)
	}
	next := f.blocks[f.pivot]
	nh := next.Header().(*block.Header)
	ph := f.blocks[f.pivot-1].Header().(*block.Header)
	file := readFile(snapshotjoin.FileNextBlock)
	if want, _ := rlp.EncodeToBytes(next); !bytes.Equal(file, want) {
		t.Fatal("next-block.rlp is not the encoding of the executed block P+1")
	}
	sum := sha256.Sum256(file)
	res := f.results[f.pivot]
	p2h := p2.Header().(*block.Header)
	if p2h.Root != res.Root || p2h.ReceiptHash != res.ReceiptHash || p2h.Bloom != res.Bloom || p2h.GasUsed != res.GasUsed {
		t.Fatal("header(P+2) does not carry P+1's executed result")
	}
	view, err := hotstuff.ExtractViewFromExtra(nh.Extra)
	if err != nil {
		t.Fatal(err)
	}
	qc, err := hotstuff.ExtractHeaderQC(nh.Extra)
	if err != nil || qc == nil {
		t.Fatalf("header P+1 carries no parent QC: %v", err)
	}
	v := importVector{
		Description: "CP1 next-block.rlp vector " + map[bool]string{false: "v2", true: "v3"}[v3] + " (import vector; v1 is cp1_next_block_vector.json, whose header is synthetic): block P+1 of a profile-1 chain that gov5 built and executed " +
			"(the snapshot-join test chain: V1 8-second genesis, 4 test validators, real H2-v4 headers), with the " +
			"complete CP1 bundle of P that carries it. An importer installs the bundle, checks next-block.rlp " +
			"(a)-(e), executes P+1 on the imported state and must reach expected_p1_execution, which header(P+2) " +
			"carries (deferred depth 1); block_p2_rlp then passes the deferred check.",
		Encoding:      importVectorEncoding,
		ChainID:       f.cfg.ChainID.Uint64(),
		Genesis:       json.RawMessage(f.genesisJSON),
		ConfigDigest:  "0x" + hex.EncodeToString(nh0Extra(f)),
		GenesisHash:   f.genesis.Hash().Hex(),
		Pivot:         f.pivot,
		HeaderP:       enc(ph),
		HeaderPHash:   ph.Hash().Hex(),
		HeaderP1:      enc(nh),
		ParentPost:    nh.Root.Hex(),
		NextBlockFile: "0x" + hex.EncodeToString(file),
		NextBlockSHA:  hex.EncodeToString(sum[:]),
		BlockHash:     next.Hash().Hex(),
		TxRoot:        nh.TxHash.Hex(),
		RewardsRoot:   nh.WithdrawalsHash.Hex(),
		Extra: ivExtra{
			Layout: "\"N42H\" (4) || view (8, little-endian) || SSZ commit QC of the parent (absent on block 1) || BLS seal (96) of the seal hash",
			Magic:  string(nh.Extra[:4]), View: uint64(view), QCView: uint64(qc.View), QCHash: qc.BlockHash.Hex(),
		},
		Expected: ivExecuted{
			StateRoot: res.Root.Hex(), ReceiptsRoot: res.ReceiptHash.Hex(), LogsBloom: "0x" + hex.EncodeToString(res.Bloom[:]),
			GasUsed: res.GasUsed, RequestsHash: res.RequestsHash.Hex(),
		},
		BlockP2:      enc(p2),
		HeaderP2Hash: p2.Hash().Hex(),
		PreState: "The pre-state of P+1 is the bundle's state at P: state.jsonl (reth init-state JSONL, every " +
			"account with balance, nonce, code and storage) and qmdb.bin (the portable QMDB snapshot). The QMDB " +
			"root is history-dependent (positional twig layout), so the post-state root of P+1 is reproducible " +
			"only from qmdb.bin, not from the account list alone; the JSONL gives the values the EVM reads.",
		BundleFiles: map[string]string{},
		Notes: []string{
			"Test keys only: the tx sender key is keccak256(\"n42-profile1-vectors-sender\"); the validator BLS " +
				"keys are sha256(\"n42-profile1-test-validator-<i>\") with the first byte zeroed.",
			"genesis is the complete genesis the chain ran on: V1's 8-second genesis (internal/testdata/profile1/vectors/V1/genesis_8s.json) " +
				"plus the test sender's allocation, with extraData set to the AM39 configDigest of its config (config_digest); " +
				"genesis_hash is the hash of its block 0.",
			"P+1's txs: [0] protected legacy call clearing slot 5, [1] EIP-1559 call writing slot 6, [2] EIP-1559 transfer to a new account.",
		},
	}
	if v3 {
		v.Description += " v3 is v2's chain with the empty-account counters: its bundle.json carries empty_counts_complete and the three counters (all zero on this chain, which has no empty account row and no retained empty leaf); v2's bundle.json has none of the four keys and stays frozen."
	}
	for _, tx := range next.Transactions() {
		v.Txs = append(v.Txs, ivTx{Type: tx.Type(), Protected: tx.Protected(), Hash: tx.Hash().Hex(), Sender: sender.Hex()})
	}
	names := []string{snapshotjoin.FileState, snapshotjoin.FileHeader, snapshotjoin.FileQMDB, snapshotjoin.FileNextHeader,
		snapshotjoin.FileAnchor, snapshotjoin.FileBlock, snapshotjoin.FileNextBlock, snapshotjoin.FileManifest}
	sort.Strings(names)
	for _, name := range names {
		v.BundleFiles[name] = "0x" + hex.EncodeToString(readFile(name))
	}
	return f, v
}

func TestNextBlockImportVector(t *testing.T) {
	runImportVector(t, nextBlockImportVectorPath, false)
}

// The v3 vector regenerates byte for byte, and its bundle imports.
func TestNextBlockImportVectorV3(t *testing.T) {
	runImportVector(t, nextBlockImportVectorV3Path, true)
}

func runImportVector(t *testing.T, vectorPath string, v3 bool) {
	f, v := buildImportVector(t, v3)
	want, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want = append(want, '\n')
	if os.Getenv("N42_UPDATE_VECTORS") == "1" {
		if err := os.WriteFile(vectorPath, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(vectorPath)
	if err != nil {
		t.Fatalf("read the vector (N42_UPDATE_VECTORS=1 writes it): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s does not regenerate byte for byte", vectorPath)
	}

	// From here on only the stored vector is used.
	var sv importVector
	if err := json.Unmarshal(got, &sv); err != nil {
		t.Fatal(err)
	}
	// v2 is the pin exporter's shape (none of the four keys), v3 carries them.
	var manifestKeys map[string]any
	if mraw, err := hex.DecodeString(sv.BundleFiles[snapshotjoin.FileManifest][2:]); err != nil {
		t.Fatal(err)
	} else if err := json.Unmarshal(mraw, &manifestKeys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"empty_counts_complete", "empty_accounts", "empty_accounts_with_storage", "retained_empty"} {
		if _, has := manifestKeys[key]; has != v3 {
			t.Fatalf("bundle.json key %s present = %v, want %v", key, has, v3)
		}
	}
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s[2:])
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	// The genesis: AM39 (extraData is the configDigest of the embedded
	// config, the check node.checkProfile1GenesisDigest makes at start), and
	// genesis_hash is the hash of that genesis.
	var graw map[string]json.RawMessage
	if err := json.Unmarshal(sv.Genesis, &graw); err != nil {
		t.Fatal(err)
	}
	digest, _, err := params.Profile1ConfigDigestJSON(graw["config"])
	if err != nil {
		t.Fatalf("the vector genesis config has no AM39 digest: %v", err)
	}
	vg := new(conf.Genesis)
	if err := json.Unmarshal(sv.Genesis, vg); err != nil {
		t.Fatal(err)
	}
	cfgDigest, _, err := vg.Config.Profile1ConfigDigest()
	if err != nil || cfgDigest != digest || digest.Hex() != sv.ConfigDigest {
		t.Fatalf("config digest %s / %s (%v), vector %s", digest.Hex(), cfgDigest.Hex(), err, sv.ConfigDigest)
	}
	gdb := memdb.NewTestDB(t)
	var vgBlock *block.Block
	if err := gdb.Update(context.Background(), func(tx kv.RwTx) error {
		var err error
		vgBlock, _, err = (&GenesisBlock{GenesisConfig: vg}).Write(tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := params.CheckProfile1ExtraData(vgBlock.Header().(*block.Header).Extra, cfgDigest); err != nil {
		t.Fatalf("AM39: %v", err)
	}
	if vgBlock.Hash().Hex() != sv.GenesisHash || sv.GenesisHash != f.genesis.Hash().Hex() {
		t.Fatalf("vector genesis_hash %s, the embedded genesis hashes to %s, the test chain's is %s", sv.GenesisHash, vgBlock.Hash().Hex(), f.genesis.Hash().Hex())
	}
	// The import below writes the embedded genesis, not the regenerated one.
	f.genesisJSON = []byte(sv.Genesis)
	if len(sv.Txs) < 2 || sv.Txs[0].Type != transaction.LegacyTxType || !sv.Txs[0].Protected || sv.Txs[1].Type != transaction.DynamicFeeTxType {
		t.Fatalf("vector txs %+v", sv.Txs)
	}
	file := unhex(sv.NextBlockFile)
	if s := sha256.Sum256(file); hex.EncodeToString(s[:]) != sv.NextBlockSHA {
		t.Fatal("next_block_file_sha256 does not match")
	}
	nh := new(block.Header)
	if err := rlp.DecodeBytes(unhex(sv.HeaderP1), nh); err != nil {
		t.Fatal(err)
	}
	blk, err := snapshotjoin.DecodeNextBlock(f.cfg, file, nh)
	if err != nil {
		t.Fatalf("the vector block fails (a)-(e): %v", err)
	}
	if blk.Hash().Hex() != sv.BlockHash || nh.TxHash.Hex() != sv.TxRoot || nh.WithdrawalsHash.Hex() != sv.RewardsRoot ||
		hash.DeriveSha(block.Rewards(blk.Body().(*block.Body).Rewards)).Hex() != sv.RewardsRoot || len(blk.Body().(*block.Body).Rewards) == 0 {
		t.Fatal("vector hash/roots do not match the block")
	}

	// The real path: install the bundle from the vector bytes, start the
	// chain, execute P+1 through the start insert (hotstuff header checks,
	// extra included, then execution on the imported state).
	dir := filepath.Join(t.TempDir(), "bundle")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range sv.BundleFiles {
		if err := os.WriteFile(filepath.Join(dir, name), unhex(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	res, err := f.importInto(t, db, dir, nil)
	if err != nil {
		t.Fatalf("import the vector bundle: %v", err)
	}
	if !res.NextBlockStored || res.Pivot != sv.Pivot || res.Root.Hex() != sv.ParentPost {
		t.Fatalf("import result %+v", res)
	}
	node := startP1Node(t, db, f.genesis, f.cfg, f.b.hs)
	// The full profile-1 header check (checkProfile1Header: the B1 extra
	// layout via decodeProfile1Extra, the B3 constants, the fields, gas,
	// time, the parent QC and the seal); hotstuff's own test runs the
	// extra decoder and the constants on the vector directly.
	if err := f.b.hs.VerifyHeader(node.bc, nh, true); err != nil {
		t.Fatalf("header P+1 fails hotstuff verification: %v", err)
	}
	done, err := snapshotjoin.InsertStoredNextBlock(context.Background(), node.bc, db, nil)
	if err != nil || !done {
		t.Fatalf("execute P+1: done %v err %v", done, err)
	}
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		r, ok, err := rawdb.ReadExecutedResult(tx, blk.Hash())
		if err != nil || !ok {
			t.Fatalf("no executed result for P+1: %v", err)
		}
		got := ivExecuted{StateRoot: r.Root.Hex(), ReceiptsRoot: r.ReceiptHash.Hex(), LogsBloom: "0x" + hex.EncodeToString(r.Bloom[:]),
			GasUsed: r.GasUsed, RequestsHash: r.RequestsHash.Hex()}
		if got != sv.Expected {
			t.Fatalf("P+1 executed to %+v, the vector expects %+v", got, sv.Expected)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// P+2 carries that result; its import runs the deferred check.
	p2 := new(block.Block)
	if err := rlp.DecodeBytes(unhex(sv.BlockP2), p2); err != nil {
		t.Fatal(err)
	}
	if p2.Hash().Hex() != sv.HeaderP2Hash {
		t.Fatal("block_p2_rlp hash mismatch")
	}
	if err := node.bc.CommitToCanonical(blk.ParentHash()); err != nil {
		t.Fatal(err)
	}
	node.insert(t, p2)
}

// p1VectorGenesisJSON is V1's 8-second genesis plus the v3 test sender, with
// extraData set to the AM39 configDigest of its config, so the genesis is
// one a profile-1 node accepts (checkProfile1GenesisDigest). Raw JSON
// values are kept as they are; only alloc and extraData change.
func p1VectorGenesisJSON(t *testing.T) []byte {
	t.Helper()
	var g map[string]json.RawMessage
	if err := json.Unmarshal(v1GenesisJSON(t), &g); err != nil {
		t.Fatal(err)
	}
	var alloc map[string]json.RawMessage
	if err := json.Unmarshal(g["alloc"], &alloc); err != nil {
		t.Fatal(err)
	}
	_, sender := v3Key(t)
	alloc[sender.Hex()] = json.RawMessage(`{"balance":"` + v3SenderBalanceWei + `"}`)
	var err error
	if g["alloc"], err = json.Marshal(alloc); err != nil {
		t.Fatal(err)
	}
	digest, _, err := params.Profile1ConfigDigestJSON(g["config"])
	if err != nil {
		t.Fatalf("AM39 digest of the V1 config: %v", err)
	}
	g["extraData"] = json.RawMessage(`"` + digest.Hex() + `"`)
	out, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(out, '\n')
}

// nh0Extra is the extraData of the chain's genesis (the configDigest).
func nh0Extra(f *p1Fixture) []byte {
	return f.genesis.Header().(*block.Header).Extra
}
