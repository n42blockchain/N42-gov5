package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	elog "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

func TestPendingExpiry(t *testing.T) {
	now := time.Now()
	s := &server{queue: map[types.Hash]*pending{{1}: {at: now, candidate: []byte{1}}, {2}: {at: now.Add(-time.Minute), proof: []byte{2, 3}}}}
	if s.expire(now) != 1 || len(s.queue) != 1 || s.expire(now.Add(time.Minute)) != 0 || len(s.queue) != 0 {
		t.Fatal("expiry")
	}
}

func TestVerifierResponse(t *testing.T) {
	valid := fmt.Sprintf(`{"image":"%s","journal":"%s","v":1}`, trusted, strings.Repeat("ab", 32))
	got, err := parseVerifierResponse([]byte(valid + "\n"))
	if err != nil || got != types.HexToHash("0x"+strings.Repeat("ab", 32)) {
		t.Fatalf("journal %s: %v", got, err)
	}
	for _, bad := range []string{valid + " ", valid + "\n\n", strings.Replace(valid, trusted, strings.Repeat("0", 64), 1), strings.Replace(valid, "abab", "zzzz", 1), strings.Replace(valid, `"v":1`, `"v":1,"v":1`, 1)} {
		if _, err := parseVerifierResponse([]byte(bad)); err == nil {
			t.Fatal("accepted malformed verifier response")
		}
	}
}

func TestFailClosed(t *testing.T) {
	if _, err := os.Stat("/usr/bin/prlimit"); os.IsNotExist(err) {
		t.Skip("Linux prlimit required for subprocess tests")
	}
	path := filepath.Join(t.TempDir(), "helper")
	s := &server{verifier: path}
	for _, body := range []string{"", "exit 1", "echo ok", "echo '{\"v\":1}'", "kill -SEGV $$", "exec /bin/sleep 12"} {
		if body != "" {
			if e := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); e != nil {
				t.Fatal(e)
			}
		}
		if _, e := s.verify([]byte{1}); e == nil {
			t.Fatal("accepted", body)
		}
	}
}

type failDB struct{ kv.RwDB }
type failTx struct{ kv.RwTx }

var errInjected = errors.New("injected head write")

func (db failDB) BeginRw(ctx context.Context) (kv.RwTx, error) {
	tx, e := db.RwDB.BeginRw(ctx)
	return failTx{tx}, e
}

func (tx failTx) Put(table string, k, v []byte) error {
	if table == modules.HeadBlockKey {
		return errInjected
	}
	return tx.RwTx.Put(table, k, v)
}

// The integration runner supplies fresh, real receipts, never an embedded key.
func TestRealImportFaults(t *testing.T) {
	path := os.Getenv("N42_TEST_INPUT")
	if path == "" {
		t.Skip("run scripts/zkdev.py")
	}
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	data, e := os.ReadFile(path)
	must(e)
	var input struct {
		Funded   types.Address
		Verifier string
		Samples  []struct {
			Block envelope
			Proof attachment
		}
	}
	must(json.Unmarshal(data, &input))
	ctx := context.Background()
	bc := testParisChain(t, input.Funded)
	db := bc.ChainDB
	bc.EnableStrictParis()
	s := &server{bc: bc, funded: input.Funded, role: "strict", verifier: input.Verifier, queue: make(map[types.Hash]*pending)}
	for i, x := range input.Samples {
		b, e := s.decode(encode(x.Block))
		must(e)
		if _, e = bc.InsertChain([]block.IBlock{b}); e == nil {
			t.Fatal("ordinary path open")
		}
		if i < 2 {
			must(s.importVerified(b, x.Proof, map[string]any{}))
			continue
		}
		parent := bc.CurrentBlock()
		id := b.Hash()
		n := x.Block.Number
		journal, e := s.verify(x.Proof.Receipt)
		must(e)

		// Digest logical table rows, including the history bitmaps and
		// log indexes that are not part of the Ethereum state root.
		tables := func() string {
			h := sha256.New()
			must(db.View(ctx, func(tx kv.Tx) error {
				for _, table := range []string{modules.Account, modules.Storage, modules.Code, modules.AccountChangeSet, modules.StorageChangeSet, modules.AccountsHistory, modules.StorageHistory, modules.MPTBranch, modules.MPTRoot, modules.LogTopicIndex, modules.LogAddressIndex, modules.TxLookup} {
					fmt.Fprintln(h, table)
					if e := tx.ForEach(table, nil, func(k, v []byte) error { fmt.Fprintf(h, "%x %x\n", k, v); return nil }); e != nil {
						return e
					}
				}
				return nil
			}))
			return fmt.Sprintf("%x", h.Sum(nil))
		}
		before := tables()
		pristine := func() {
			if tables() != before {
				t.Fatal("rollback changed table contents")
			}
			t.Helper()
			if bc.CurrentBlock().Hash() != parent.Hash() || bc.HasBlock(id, n) || bc.GetTd(id, b.Number64()) != nil {
				t.Fatal("published uncommitted head/cache")
			}
			must(db.View(ctx, func(tx kv.Tx) error {
				root, e := commitment.PlainRoot(tx)
				must(e)
				hist, _ := commitment.ReadHistoricalMPTRoot(tx, n)
				canon, _ := rawdb.ReadCanonicalHash(tx, n)
				lookup, e := rawdb.ReadTxLookupEntry(tx, b.Transactions()[0].Hash())
				must(e)
				if root != parent.StateRoot() || hist != (types.Hash{}) || canon != (types.Hash{}) || lookup != nil || rawdb.HasReceipts(tx, n) || rawdb.ReadHeadBlockHash(tx) != parent.Hash() {
					t.Fatal("uncommitted data visible")
				}
				return nil
			}))
		}
		for _, test := range []struct {
			name, want string
			edit       func(*block.Header)
		}{
			{"wrong parent", "parent", func(h *block.Header) { h.ParentHash[0] ^= 1 }},
			{"wrong root", "state root", func(h *block.Header) { h.Root[0] ^= 1 }},
			{"mobile registry", "native Paris", func(h *block.Header) { h.MobileRegistryRoot = new(types.Hash) }},
			{"block access list", "native Paris", func(h *block.Header) { h.BlockAccessListHash = new(types.Hash) }},
			{"slot", "native Paris", func(h *block.Header) { h.SlotNumber = new(uint64) }},
			{"extra", "native Paris", func(h *block.Header) { h.Extra = []byte{1} }},
			{"wrong body", "transaction root", func(h *block.Header) { h.TxHash[0] ^= 1 }},
			{"sibling", "journal mismatch", func(h *block.Header) { h.Time++ }},
		} {
			h := b.Header().(*block.Header)
			test.edit(h)
			h.ResetHashCache()
			mutated := block.NewBlock(h, b.Transactions()).(*block.Block)
			a := x.Proof
			a.Hash = mutated.Hash()
			e = s.importVerified(mutated, a, map[string]any{})
			if e == nil || !strings.Contains(e.Error(), test.want) {
				t.Fatalf("%s: %v", test.name, e)
			}
			t.Log(test.name, e)
			pristine()
		}
		alter := func(root types.Hash) {
			must(db.Update(ctx, func(tx kv.RwTx) error { return commitment.WriteHistoricalMPTRoot(tx, n-1, root) }))
		}
		alter(types.Hash{1})
		if e = s.importVerified(b, x.Proof, map[string]any{}); e == nil || !strings.Contains(e.Error(), "parent state") {
			t.Fatalf("incorrect parent root accepted: %v", e)
		}
		alter(parent.StateRoot())
		pristine()
		bc.ChainDB = failDB{db}
		e = s.importVerified(b, x.Proof, map[string]any{})
		if !errors.Is(e, errInjected) {
			t.Fatalf("failure not injected: %v", e)
		}
		bc.ChainDB = db
		pristine()
		// Force the TOCTOU interleaving: proof checked, another importer wins
		// the same height, then the first result attempts to stage its write.
		must(s.importVerified(b, x.Proof, map[string]any{}))
		if e = s.stage(parent, b, x.Proof, journal, map[string]any{}); e == nil || !strings.Contains(e.Error(), "head changed") {
			t.Fatalf("stale verification: %v", e)
		}
		if bc.CurrentBlock().Hash() != id {
			t.Fatal("wrong final head")
		}
		must(db.View(ctx, func(tx kv.Tx) error {
			ev := x.Proof.Results[0].Logs[0]
			addresses, e := rawdb.BlocksForAddress(tx, ev.Address, n, n)
			must(e)
			topics, e := rawdb.BlocksForTopic(tx, ev.Topics[0], n, n)
			must(e)
			if len(addresses) != 1 || addresses[0] != n || len(topics) != 1 || topics[0] != n {
				t.Fatal("missing log index", addresses, topics)
			}
			return nil
		}))
		t.Log("PASS rollback, retry, stale verified parent and log indexes")
	}
}

func testParisChain(t *testing.T, funded types.Address) *internal.BlockChain {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	commitment.EnableParisHistory()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	ctx, cancel := context.WithCancel(context.Background())
	db, e := mdbx.NewMDBX(elog.Root()).Label(kv.ChainDB).Path(t.TempDir()).Exclusive().Open(ctx)
	must(e)
	t.Cleanup(func() { cancel(); db.Close() })
	spec := node.ParisDevGenesis(funded)
	var genesis *block.Block
	must(db.Update(ctx, func(tx kv.RwTx) error {
		genesis, e = node.WriteGenesisBlock(tx, spec)
		if e != nil {
			return e
		}
		return commitment.NewMPTRootComputer().SaveCheckpoint(tx, 0, genesis.StateRoot())
	}))
	engine := apos.NewParisDevFaker()
	chain, e := internal.NewBlockChain(ctx, genesis, engine, db, nil, spec.Config)
	must(e)
	bc := chain.(*internal.BlockChain)
	bc.SetMPTRootComputer(commitment.NewPersistentMPTRootComputer())
	return bc
}

// This exercises the post-verification write stage with a locally computed
// journal. Only TestRealImportFaults uses receipts from the external prover.
func TestParisStaging(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	funded := crypto.PubkeyToAddress(key.PublicKey)
	a := &server{bc: testParisChain(t, funded), key: key, engine: apos.NewParisDevFaker(), funded: funded}
	b := &server{bc: testParisChain(t, funded), funded: funded}
	b.bc.EnableStrictParis()
	var previous types.Hash
	for i, calls := range [][]call{{{To: "0x0000000000000000000000000000000000001234", Value: 1}}, nil, nil} {
		delivery, err := a.mine(encode(calls))
		if err != nil {
			t.Fatal(err)
		}
		var x struct {
			Block envelope
			Proof attachment
		}
		if err = json.Unmarshal(encode(delivery), &x); err != nil {
			t.Fatal(err)
		}
		candidate, err := b.decode(encode(x.Block))
		if err != nil {
			t.Fatal(err)
		}
		parent := b.bc.CurrentBlock()
		rs, err := unpack(candidate, x.Proof.Results)
		if err != nil {
			t.Fatal(err)
		}
		journal, err := api.ParisCandidateHash(parent, candidate, a.bc, a.bc.Config(), candidate.StateRoot(), rs)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = b.bc.InsertChain([]block.IBlock{candidate}); err == nil {
			t.Fatal("ordinary import allowed")
		}
		if i == 2 && parent.StateRoot() != candidate.StateRoot() {
			t.Fatal("empty block changed state")
		}
		if err = b.stage(parent, candidate, x.Proof, previous, map[string]any{}); err == nil || !strings.Contains(err.Error(), "journal mismatch") {
			t.Fatalf("wrong journal: %v", err)
		}
		if b.bc.CurrentBlock().Hash() != parent.Hash() {
			t.Fatal("published rejected block")
		}
		h := candidate.Header().(*block.Header)
		h.SlotNumber = new(uint64)
		h.ResetHashCache()
		bad := block.NewBlock(h, candidate.Transactions()).(*block.Block)
		if err = b.stage(parent, bad, x.Proof, journal, map[string]any{}); err == nil || !strings.Contains(err.Error(), "native Paris") {
			t.Fatalf("accepted slot number: %v", err)
		}
		if err = b.stage(parent, candidate, x.Proof, journal, map[string]any{}); err != nil {
			t.Fatal(err)
		}
		if b.bc.CurrentBlock().Hash() != a.bc.CurrentBlock().Hash() {
			t.Fatal("different committed heads")
		}
		previous = journal
	}
}

func TestParisProofRejectsInconsistentCheckpoint(t *testing.T) {
	funded := types.HexToAddress("0x000000000000000000000000000000000000abcd")
	bc := testParisChain(t, funded)
	err := bc.DB().Update(context.Background(), func(tx kv.RwTx) error {
		ref := jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber)
		pp := bc.StateProofProvider()
		if _, err := pp.AccountProof(tx, funded, ref); err != nil {
			return err
		}
		if err := commitment.WriteHistoricalMPTRoot(tx, 0, types.Hash{42}); err != nil {
			return err
		}
		if _, err := pp.AccountProof(tx, funded, ref); err == nil {
			return errors.New("served proof for inconsistent checkpoint")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
