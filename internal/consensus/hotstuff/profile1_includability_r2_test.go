// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// The round-2 cross-client Profile-1 includability vectors (n42-rs
// crates/n42/engine-types/testdata/p1_includability_vectors.json at
// 8dc6fa2d4, schema n42-p1-includability-vectors-2, draft
// docs/P1_INCLUDABILITY_DRAFT.md at the same commit). Round 2 adds stage H:
// the header, its link to the parent and its binding to the body. So each
// vector is run as a whole block through gov5's real paths, in the order a
// follower meets them:
//
//  1. block_size: the block stream's length cap (encoder.DecodeWithMaxLengthLimit
//     with MaxBlockChunkSize = maxBlockBytes, as node/profile1_limits.go sets it);
//  2. the wire decode (block.Block.DecodeRLP, which decodes every transaction);
//  3. payload_header: gov5 keys the proposal's vote and the check's verdict by
//     the block hash, keccak(rlp(header)) (rpc_block_push.go p1Verdicts.put,
//     service.go OutputExecuteBlock); a body whose header hashes elsewhere never
//     answers the voted hash. Compared here as that lookup does;
//  4. committee_evidence: EMULATED, see p1R2CommitteeLink;
//  5. internal.(*BlockChain).CheckDeferredBlock, the vote check itself, on a
//     real BlockChain with this HotStuff engine: VoteGateHeaderCheck (every
//     import header rule plus the clock bound), the binding stage, the deferred
//     fields against the stored execution of the parent, deferredTxPlan and
//     checkSenderStates on the parent state.
//
// And the import path, for the soundness half: HotStuff.VerifyHeader,
// BlockValidator.ValidateBodyContent and StateProcessor.Process on the
// parent state (execution, Finalize's rewards and checkProfile1Rewards).
//
// Setup the vectors leave to each client, and how gov5's is built here:
//   - the seal (96 zero bytes, "not checked", fixedHashes): the engine's
//     validator set is one validator whose address is the vector's coinbase,
//     and the header's hash is pre-entered in the engine's verified-seal
//     cache, so verifyProfile1Seal returns at its cache hit. Every rule before
//     it (checkProfile1Header ends with the seal) and after it runs as is;
//   - the parent: its hash is a fixed label hash, not the hash of any header.
//     The parent header is stored under that hash with SetHash (and cached
//     with RememberSealedHeader); CheckDeferredBlock re-reads it from the
//     store, where its hash is recomputed, so the parent's execution result
//     and the applied marker are written under the recomputed hash;
//   - the chain: the standard genesis's config with the vectors' chain
//     section (blockIntervalMs 8000, the genesis timestamp of the grid).
//
// Round 3 (n42-rs fb9b7d70e, schema n42-p1-includability-vectors-3) runs
// through the same harness (TestP1IncludabilityVectorsR3) with the schema-3
// body: zkproof null when absent ("0x" is a present, empty fifth element),
// verifiers as raw RLP items, and a transaction template in place of the
// 22,858 transactions of one vector (expandTemplate).
//
// The newest round's file and sha256 are overridable for a later round:
//
//	N42_P1_INCL_VECTORS=/path/to/vectors.json N42_P1_INCL_VECTORS_SHA256=<hex>
//
// and N42_P1_INCL_RESULTS_MD=<path> writes the per-vector table as Markdown.

const p1R2StandardGenesis = "../../testdata/profile1/standard_genesis.json"

// p1InclRound is one round's pinned vector file.
type p1InclRound struct {
	name   string
	file   string
	sha256 string
	schema string
	count  int
	accept int
	known  map[string]string // see p1R2Known
	open   int               // open vectors (schema 4): reported, not asserted
	env    bool              // N42_P1_INCL_VECTORS* override this round
	// voteOnly, when set, pins the vectors gov5 refuses at the vote check
	// and imports: the rule is stricter than execution there.
	voteOnly []string
}

var (
	p1InclRound2 = p1InclRound{
		name: "r2", file: "../../testdata/profile1/p1_includability_vectors_r2.json",
		sha256: "fbadcfc407c1516eb1bbf81cdaf5ce2e989ad2148cd7d8c22f5c9fa398388a23",
		schema: "n42-p1-includability-vectors-2", count: 131, accept: 30, known: p1R2Known,
	}
	p1InclRound3 = p1InclRound{
		name: "r3", file: "../../testdata/profile1/p1_includability_vectors_r3.json",
		sha256: "d2e54aa6564db85e8fc3f8e2c0d8361f85072eb988945577c25425df09ce7eac",
		schema: "n42-p1-includability-vectors-3", count: 169, accept: 36, known: p1R3Known,
		voteOnly: p1InclVoteOnly3,
	}
	// p1InclRound4 is n42-rs eb88389d2: r3.1's vectors with an expected
	// import outcome each, and two open vectors (draft 9.7).
	p1InclRound4 = p1InclRound{
		name: "r4", file: "../../testdata/profile1/p1_includability_vectors_r4.json",
		sha256: "e8f60b12b54a06c5e65dbfb99de5b2ec95b4d6a31a9948c48a9f6ed4c9e972fa",
		schema: "n42-p1-includability-vectors-4", count: 171, accept: 36, open: 2, known: p1R3Known,
		voteOnly: p1InclVoteOnly3,
	}
	// p1InclRound5 is n42-rs a2c18b286: round 4 with the two balance-
	// saturation vectors ruled accept / accept (draft 2.2: a credit
	// saturates at 2^256 - 1), each carrying expectedPostStateRoot.
	p1InclRound5 = p1InclRound{
		name: "r5", file: "../../testdata/profile1/p1_includability_vectors_r5.json",
		sha256: "1579105f5eb766b2b1b048e33cbddaeb7be6e25570d10b793df165824440fdcc",
		schema: "n42-p1-includability-vectors-5", count: 171, accept: 38, known: p1R3Known, env: true,
		voteOnly: p1InclVoteOnly3,
	}
	// p1InclVoteOnly3 are the vectors gov5 refuses at the vote check and
	// imports (rounds 3.1 and 4).
	p1InclVoteOnly3 = []string{
		"refuse_balance_sum_overflow",
		"refuse_balance_two_transactions_one_wei_short", "refuse_block_gas_over_by_one",
		"refuse_delegated_sender", "refuse_delegated_sender_second",
		"refuse_fund_then_spend_partial", "refuse_legacy_without_chain_id",
		"refuse_self_sponsored_authorization_alone", "refuse_sender_then_authority",
		"refuse_sender_then_authority_next_nonce", "refuse_three_170m_transfers",
	}
)

type p1R2File struct {
	Schema string `json:"schema"`
	Chain  struct {
		ChainID          uint64 `json:"chainId"`
		BlockIntervalMs  uint64 `json:"blockIntervalMs"`
		DevBlockReward   string `json:"devBlockReward"`
		ExecutionGasCap  uint64 `json:"executionGasCap"`
		GasLimit         uint64 `json:"gasLimit"`
		GenesisTimestamp uint64 `json:"genesisTimestamp"`
		MaxBlockBytes    uint64 `json:"maxBlockBytes"`
		MaxInitcodeSize  int    `json:"maxInitcodeSize"`
	} `json:"chain"`
	CheckOrder []string `json:"checkOrder"`
	Keys       map[string]struct {
		Address types.Address `json:"address"`
		Secret  hexutil.Bytes `json:"secret"`
	} `json:"keys"`
	Vectors []p1R2Vector `json:"vectors"`
}

// schema3 reports a schema-3 (or later) body encoding.
func (f *p1R2File) schema3() bool { return f.Schema >= "n42-p1-includability-vectors-3" }

type p1R2Vector struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parent      struct {
		BaseFee       uint64     `json:"baseFeePerGas"`
		CommitteeLink types.Hash `json:"committeeLink"`
		Executed      struct {
			GasUsed      uint64        `json:"gasUsed"`
			LogsBloom    hexutil.Bytes `json:"logsBloom"`
			ReceiptsRoot types.Hash    `json:"receiptsRoot"`
			RequestsHash types.Hash    `json:"requestsHash"`
			StateRoot    types.Hash    `json:"stateRoot"`
		} `json:"executed"`
		GasLimit  uint64     `json:"gasLimit"`
		GasUsed   uint64     `json:"gasUsed"`
		Hash      types.Hash `json:"hash"`
		Number    uint64     `json:"number"`
		Timestamp uint64     `json:"timestamp"`
	} `json:"parent"`
	Header struct {
		RLP   hexutil.Bytes `json:"rlp"`
		Hash  types.Hash    `json:"hash"`
		Miner types.Address `json:"miner"`
	} `json:"header"`
	VotedBlockHash types.Hash `json:"votedBlockHash"`
	Body           struct {
		Transactions []hexutil.Bytes `json:"transactions"`
		Rewards      []struct {
			Address types.Address `json:"address"`
			Amount  string        `json:"amount"`
		} `json:"rewards"`
		Verifiers []hexutil.Bytes `json:"verifiers"`
		ZkProof   *hexutil.Bytes  `json:"zkproof"`
		Template  *p1R3Template   `json:"transactionTemplate"`
	} `json:"body"`
	MaxBlockBytes uint64                 `json:"maxBlockBytes"`
	BlockBytes    uint64                 `json:"blockBytes"`
	ParentState   map[string]p1R2Account `json:"parentState"`
	// ExpectedPostStateRoot is schema 5's QMDB root of the whole post-state
	// (a fresh forest of the allocation), on the saturation vectors.
	ExpectedPostStateRoot *types.Hash `json:"expectedPostStateRoot"`
	// Import is schema 4's expected import outcome (accept / refuse, or
	// open); it binds the outcome only, not the id.
	Import struct {
		Result string `json:"result"`
	} `json:"import"`
	Expected struct {
		Result       string          `json:"result"`
		Check        json.RawMessage `json:"check"`
		OrderedCheck string          `json:"orderedCheck"`
		Index        *int            `json:"index"`
	} `json:"expected"`
}

type p1R2Account struct {
	Balance string `json:"balance"`
	Code    string `json:"code"`
	Nonce   string `json:"nonce"`
}

// set is the vector's acceptable ids: `check` as one id or an array.
func (v *p1R2Vector) set(t *testing.T) []string {
	t.Helper()
	if len(v.Expected.Check) == 0 {
		return nil
	}
	var one string
	if err := json.Unmarshal(v.Expected.Check, &one); err == nil {
		return []string{one}
	}
	var many []string
	if err := json.Unmarshal(v.Expected.Check, &many); err != nil {
		t.Fatalf("%s: check %s: %v", v.Name, v.Expected.Check, err)
	}
	sort.Strings(many)
	return many
}

// p1R2Load reads the round's vector file and checks its sha256; for the
// newest round N42_P1_INCL_VECTORS and N42_P1_INCL_VECTORS_SHA256 override
// them.
func p1R2Load(t *testing.T, round p1InclRound) (*p1R2File, string, string) {
	t.Helper()
	path, want := round.file, round.sha256
	if p := os.Getenv("N42_P1_INCL_VECTORS"); p != "" && round.env {
		path = p
		want = os.Getenv("N42_P1_INCL_VECTORS_SHA256")
		if want == "" {
			t.Fatal("N42_P1_INCL_VECTORS is set: set N42_P1_INCL_VECTORS_SHA256 to the file's published sha256 too")
		}
	} else if s := os.Getenv("N42_P1_INCL_VECTORS_SHA256"); s != "" && round.env {
		want = s
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	got := hex.EncodeToString(sum[:])
	if got != strings.ToLower(want) {
		t.Fatalf("%s: sha256 %s, want %s", path, got, want)
	}
	var f p1R2File
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(f.Schema, "n42-p1-includability-vectors-") || f.Schema < "n42-p1-includability-vectors-2" {
		t.Fatalf("schema %q, want n42-p1-includability-vectors-2 or later", f.Schema)
	}
	if path == round.file {
		accept, open := 0, 0
		for i := range f.Vectors {
			switch f.Vectors[i].Expected.Result {
			case "accept":
				accept++
			case "open":
				open++
			}
		}
		if f.Schema != round.schema || len(f.Vectors) != round.count || accept != round.accept || open != round.open {
			t.Fatalf("%s file: %q, %d vectors, %d accept, %d open; want %q, %d, %d, %d", round.name, f.Schema, len(f.Vectors), accept, open, round.schema, round.count, round.accept, round.open)
		}
	}
	return &f, path, got
}

// p1R2Config is the standard genesis's chain config with the vectors' chain
// section: the slot grid (blockIntervalMs), the gas limit and block bound,
// and one validator, the vector's proposer, so the seal can be skipped.
func p1R2Config(t *testing.T, f *p1R2File, proposer types.Address) *params.ChainConfig {
	t.Helper()
	raw, err := os.ReadFile(p1R2StandardGenesis)
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Config *params.ChainConfig `json:"config"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	cfg := g.Config
	if !cfg.IsProfile1() || cfg.ChainID.Uint64() != f.Chain.ChainID {
		t.Fatalf("standard genesis: profile1=%v chain id %v, vectors want %d", cfg.IsProfile1(), cfg.ChainID, f.Chain.ChainID)
	}
	hs := *cfg.HotStuff
	if got := hs.DevBlockReward.Amount().Dec(); got != f.Chain.DevBlockReward {
		t.Fatalf("devBlockReward %s, vectors %s", got, f.Chain.DevBlockReward)
	}
	_, vcs, _ := p1TestKeys(t)
	vc := vcs[0]
	vc.Address = proposer.Hex()
	hs.Validators = []params.HotStuffValidatorConfig{vc}
	hs.LeaderTenure = 1
	hs.BlockIntervalMs = f.Chain.BlockIntervalMs
	hs.GasLimit = f.Chain.GasLimit
	hs.MaxBlockBytes = f.Chain.MaxBlockBytes
	cfg.HotStuff = &hs
	return cfg
}

// wire is the block's wire RLP built from the vector's own bytes:
// [header, txs, verifiers, rewards(, slot 5)], the header as given (rlp,
// possibly mutated), each transaction's EIP-2718 bytes, the rewards as
// [address, amount]. Schema 2: each verifier is a byte string and the fifth
// element is written only when non-empty ("0x" = absent). Schema 3: each
// verifier is a raw RLP item and the fifth element is written whenever it
// is not null ("0x" is a present, empty element, 0x80).
type p1R2WireReward struct {
	Address types.Address
	Amount  *uint256.Int
}

func (v *p1R2Vector) wire(t *testing.T, f *p1R2File) []byte {
	t.Helper()
	enc := func(x interface{}) rlp.RawValue {
		b, err := rlp.EncodeToBytes(x)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	txs := v.txs(t, f)
	verifiers := []rlp.RawValue{}
	for _, vr := range v.Body.Verifiers {
		if f.schema3() {
			verifiers = append(verifiers, rlp.RawValue(vr))
		} else {
			verifiers = append(verifiers, enc([]byte(vr)))
		}
	}
	rewards := []p1R2WireReward{}
	for _, r := range v.Body.Rewards {
		amt, err := uint256.FromHex(r.Amount)
		if err != nil {
			t.Fatalf("%s: reward amount %q: %v", v.Name, r.Amount, err)
		}
		rewards = append(rewards, p1R2WireReward{r.Address, amt})
	}
	elems := []rlp.RawValue{rlp.RawValue(v.Header.RLP), enc(txs), enc(verifiers), enc(rewards)}
	if zk := v.Body.ZkProof; zk != nil && (f.schema3() || len(*zk) > 0) {
		elems = append(elems, enc([]byte(*zk)))
	}
	return enc(elems)
}

// txs is the body's transactions: as given, or the template's expansion.
func (v *p1R2Vector) txs(t *testing.T, f *p1R2File) [][]byte {
	t.Helper()
	if v.Body.Template != nil {
		if v.Body.Transactions != nil {
			t.Fatalf("%s: both transactions and a template", v.Name)
		}
		return v.Body.Template.expand(t, f, v.Name)
	}
	out := make([][]byte, 0, len(v.Body.Transactions))
	for _, tx := range v.Body.Transactions {
		out = append(out, tx)
	}
	return out
}

// p1R3Template is a schema-3 templated body (draft section 16, "Templated
// bodies"): transaction i (i = 0 .. count-1) is the EIP-1559 transaction
// with these fields and nonce = nonceStart + i, signed with keys[from] by
// RFC 6979 ECDSA, low s; first and last are transactions 0 and count-1.
type p1R3Template struct {
	Type                 hexutil.Uint64 `json:"type"`
	ChainID              hexutil.Big    `json:"chainId"`
	To                   types.Address  `json:"to"`
	Value                hexutil.Big    `json:"value"`
	Gas                  hexutil.Uint64 `json:"gas"`
	MaxFeePerGas         hexutil.Big    `json:"maxFeePerGas"`
	MaxPriorityFeePerGas hexutil.Big    `json:"maxPriorityFeePerGas"`
	Input                hexutil.Bytes  `json:"input"`
	AccessList           []interface{}  `json:"accessList"`
	From                 string         `json:"from"`
	Count                int            `json:"count"`
	NonceStart           hexutil.Uint64 `json:"nonceStart"`
	First                hexutil.Bytes  `json:"first"`
	Last                 hexutil.Bytes  `json:"last"`
}

// expand signs the template's transactions with gov5's signer
// (transaction.SignTx, libsecp256k1's RFC 6979 nonces) and checks the first
// and last against the vector's bytes.
func (tp *p1R3Template) expand(t *testing.T, f *p1R2File, name string) [][]byte {
	t.Helper()
	if tp.Type != 2 || len(tp.AccessList) != 0 || tp.Count <= 0 {
		t.Fatalf("%s: template type %d, %d access-list entries, count %d: only EIP-1559 without an access list is implemented", name, tp.Type, len(tp.AccessList), tp.Count)
	}
	key, ok := f.Keys[tp.From]
	if !ok {
		t.Fatalf("%s: template key %q not in keys", name, tp.From)
	}
	prv, err := crypto.ToECDSA(key.Secret)
	if err != nil {
		t.Fatal(err)
	}
	if crypto.PubkeyToAddress(prv.PublicKey) != key.Address {
		t.Fatalf("%s: key %q does not derive its address", name, tp.From)
	}
	u := func(b hexutil.Big) *uint256.Int {
		x, overflow := uint256.FromBig((*big.Int)(&b))
		if overflow {
			t.Fatalf("%s: template field over 256 bits", name)
		}
		return x
	}
	signer := transaction.LatestSignerForChainID((*big.Int)(&tp.ChainID))
	out := make([][]byte, tp.Count)
	for i := range out {
		to := tp.To
		tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
			ChainID: u(tp.ChainID), Nonce: uint64(tp.NonceStart) + uint64(i),
			GasTipCap: u(tp.MaxPriorityFeePerGas), GasFeeCap: u(tp.MaxFeePerGas), Gas: uint64(tp.Gas),
			To: &to, Value: u(tp.Value), Data: tp.Input,
		}), signer, prv)
		if err != nil {
			t.Fatal(err)
		}
		if out[i], err = tx.EthEncoded(); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(out[0], tp.First) || !bytes.Equal(out[len(out)-1], tp.Last) {
		t.Fatalf("%s: template expansion differs from first/last:\n first %x\n want  %x\n last  %x\n want  %x", name, out[0], []byte(tp.First), out[len(out)-1], []byte(tp.Last))
	}
	return out
}

// p1R2Chunk carries raw block bytes through the stream encoder.
type p1R2Chunk struct{ data []byte }

func (c *p1R2Chunk) MarshalSSZTo(dst []byte) ([]byte, error) { return append(dst, c.data...), nil }
func (c *p1R2Chunk) MarshalSSZ() ([]byte, error)             { return c.data, nil }
func (c *p1R2Chunk) SizeSSZ() int                            { return len(c.data) }
func (c *p1R2Chunk) UnmarshalSSZ(b []byte) error {
	c.data = append([]byte(nil), b...)
	return nil
}

// p1R2Verdict is one path's answer for a vector.
type p1R2Verdict struct {
	Result string // "accept" or "refuse"
	ID     string // the draft's id gov5's refusal maps to
	Stage  string // where gov5 refused
	Err    error
}

func (v p1R2Verdict) String() string {
	if v.Result == "accept" {
		return "accept"
	}
	return "refuse/" + v.ID
}

func p1R2Refuse(stage, id string, err error) p1R2Verdict {
	return p1R2Verdict{Result: "refuse", ID: id, Stage: stage, Err: err}
}

// p1R2DecodeID maps a failed wire decode by the element it failed in: the
// RLP decoder names the field ((block.blockRLP).Header, .Verifiers ...); an
// error without one is a transaction's, from decodeBlockTxs.
func p1R2DecodeID(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "blockRLP).Header"):
		return "header_form"
	case strings.Contains(msg, "blockRLP).Verifiers"):
		return "body_verifiers"
	case strings.Contains(msg, "blockRLP).Rewards"):
		return "rewards_body"
	case strings.Contains(msg, "blockRLP).ZkProof"):
		return "body_zkproof"
	case strings.Contains(msg, "blockRLP)"):
		return "unmapped"
	}
	return "tx_decode"
}

// p1R2ID maps a refusal of CheckDeferredBlock onto the draft's ids. This is
// the r2 mapping; the per-transaction rows are r1's p1InclGov5ID
// (internal/profile1_includability_vectors_test.go), repeated here because
// that table lives in package internal.
//
// Stage H, by the gov5 error (consensus/hotstuff unless named):
//
//	ErrProfile1Extra, ErrProfile1QC (B1)                        -> header_form
//	ErrProfile1Difficulty/Nonce/MixHash/OmmersHash (B3)          -> header_form
//	ErrProfile1WithdrawalsRoot, ErrProfile1RequestsHash (B6/B8)  -> header_form
//	ErrProfile1BlobGas (B9), ErrProfile1Element22 (B12)          -> header_form
//	ErrProfile1GasLimit (A23)                                    -> header_form
//	"missing/unexpected MobileRegistryRoot" (B11, adapter.go)    -> header_form
//	"SlotNumber ..." (B10, verifySlotNumber)                     -> header_form
//	consensus.ErrUnknownAncestor (parentHash names no header;
//	  CheckDeferredBlock answers retry: gov5 withholds the vote) -> header_link
//	"parent %x has height" (number != parent + 1)                -> header_link
//	ErrProfile1TimeOffGrid, ErrProfile1TimeBeforeParent,
//	  ErrProfile1TimeFuture (B4)                                 -> header_link
//	ErrProfile1BaseFee (B14)                                     -> header_link
//	"ParentBeaconRoot ..." (committee link, adapter.go)          -> committee_evidence
//	"gasUsed %d exceeds gasLimit" (B13, adapter.go)              -> deferred_fields
//	internal reason "deferred_result" (checkDeferredHeader),
//	  internal.ErrDeferredRequestsHash                           -> deferred_fields
//	internal.ErrDeferredBinding ": tx_root:"                     -> tx_root
//	internal.ErrDeferredBinding ": rewards_root:"                -> rewards_root
//	internal.ErrDeferredBinding ": rewards_body:"                -> rewards_body
//	internal.ErrProfile1BodyVerifiers                            -> body_verifiers
//	internal.ErrProfile1BodyZkProof (fifth slot present)          -> body_zkproof
//	ErrProfile1Seal, ErrProfile1Proposer                         -> seal (out of scope: a harness bug)
func p1R2ID(err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, ErrProfile1Seal), errors.Is(err, ErrProfile1Proposer):
		return "seal"
	case errors.Is(err, ErrProfile1Extra), errors.Is(err, ErrProfile1QC),
		errors.Is(err, ErrProfile1Difficulty), errors.Is(err, ErrProfile1Nonce),
		errors.Is(err, ErrProfile1MixHash), errors.Is(err, ErrProfile1OmmersHash),
		errors.Is(err, ErrProfile1WithdrawalsRoot), errors.Is(err, ErrProfile1RequestsHash),
		errors.Is(err, ErrProfile1BlobGas), errors.Is(err, ErrProfile1Element22),
		errors.Is(err, ErrProfile1GasLimit),
		strings.Contains(msg, "MobileRegistryRoot"), strings.Contains(msg, "SlotNumber"):
		return "header_form"
	case errors.Is(err, consensus.ErrUnknownAncestor), strings.Contains(msg, " has height "),
		errors.Is(err, ErrProfile1TimeOffGrid), errors.Is(err, ErrProfile1TimeBeforeParent),
		errors.Is(err, ErrProfile1TimeFuture), errors.Is(err, ErrProfile1BaseFee):
		return "header_link"
	case strings.Contains(msg, "ParentBeaconRoot"):
		return "committee_evidence"
	case strings.Contains(msg, "gasUsed ") && strings.Contains(msg, "exceeds gasLimit"),
		strings.Contains(msg, "(deferred_result)"), errors.Is(err, internal.ErrDeferredRequestsHash):
		return "deferred_fields"
	case errors.Is(err, internal.ErrProfile1BodyVerifiers):
		return "body_verifiers"
	case errors.Is(err, internal.ErrProfile1BodyZkProof):
		return "body_zkproof"
	case errors.Is(err, internal.ErrDeferredBinding):
		for _, id := range []string{"tx_root", "rewards_root", "rewards_body", "body_verifiers", "body_zkproof"} {
			if strings.Contains(msg, "the block: "+id+":") {
				return id
			}
		}
		return "unmapped"
	}
	return p1R2TxID(err)
}

// p1R2TxID is r1's p1InclGov5ID for the per-transaction stages, plus
// internal.ErrProfile1FeeWidth (a fee field wider than 128 bits) -> tx_decode.
func p1R2TxID(err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, internal.ErrSetCodeTxCreate), strings.Contains(msg, " is nil"):
		return "tx_decode"
	case errors.Is(err, internal.ErrProfile1FeeWidth):
		return "tx_decode"
	case errors.Is(err, internal.ErrTxTypeNotSupported), strings.Contains(msg, "blob transactions are not includable"):
		return "tx_type"
	case errors.Is(err, transaction.ErrInvalidChainId), errors.Is(err, internal.ErrProfile1Unprotected):
		return "chain_id"
	case strings.Contains(msg, " sender: "):
		return "signature"
	case errors.Is(err, internal.ErrTipAboveFeeCap):
		return "priority_fee_above_fee_cap"
	case errors.Is(err, internal.ErrFeeCapTooLow):
		return "fee_cap_below_base_fee"
	case errors.Is(err, internal.ErrEmptyAuthList):
		return "empty_authorization_list"
	case errors.Is(err, internal.ErrMaxInitCodeSizeExceeded):
		return "initcode_size"
	case errors.Is(err, internal.ErrGasUintOverflow), strings.Contains(msg, "intrinsic gas"):
		return "intrinsic_gas"
	case errors.Is(err, internal.ErrProfile1ExecutionGasCap):
		return "execution_gas_cap"
	case errors.Is(err, internal.ErrProfile1FloorGas):
		return "floor_gas"
	case errors.Is(err, internal.ErrProfile1AuthorityIsSender):
		return "authority_is_sender"
	case strings.Contains(msg, "exceeds its gas limit at tx"):
		return "block_gas"
	case strings.Contains(msg, " has code"):
		return "sender_code"
	case strings.Contains(msg, "state expects"):
		return "nonce"
	case strings.Contains(msg, "nonce at its maximum"):
		return "nonce_max"
	case strings.Contains(msg, "cost overflows"), strings.Contains(msg, "exceeds balance"):
		return "balance"
	}
	return "unmapped"
}

// p1R2Node is one vector's follower: a chain database holding the genesis
// header, the parent header and its execution result, the applied marker
// on the parent and the parent's post-state; a BlockChain over it; and the
// HotStuff engine.
type p1R2Node struct {
	db  kv.RwDB
	bc  *internal.BlockChain
	hs  *HotStuff
	cfg *params.ChainConfig
}

func p1R2NewNode(t *testing.T, f *p1R2File, v *p1R2Vector) *p1R2Node {
	t.Helper()
	cfg := p1R2Config(t, f, v.Header.Miner)
	db := memdb.NewTestDB(t)
	tx := memdb.BeginRw(t, db)
	defer tx.Rollback()

	zero := uint64(0)
	empty := types.Hash{}
	genesis := &block.Header{
		Number: uint256.NewInt(0), Time: f.Chain.GenesisTimestamp, GasLimit: f.Chain.GasLimit,
		Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(params.InitialBaseFee),
		WithdrawalsHash: &empty, BlobGasUsed: &zero, ExcessBlobGas: &zero, ParentBeaconRoot: &empty,
		RequestsHash: &empty, SlotNumber: &zero, MobileRegistryRoot: &empty,
	}
	rawdb.WriteHeader(tx, genesis)
	if err := rawdb.WriteCanonicalHash(tx, genesis.Hash(), 0); err != nil {
		t.Fatal(err)
	}

	p := v.Parent
	slot := p.Number
	parent := &block.Header{
		ParentHash: genesis.Hash(), Number: uint256.NewInt(p.Number), Time: p.Timestamp,
		GasLimit: p.GasLimit, GasUsed: p.GasUsed, BaseFee: uint256.NewInt(p.BaseFee),
		Difficulty: uint256.NewInt(0), WithdrawalsHash: &empty, BlobGasUsed: &zero, ExcessBlobGas: &zero,
		ParentBeaconRoot: &empty, RequestsHash: &empty, SlotNumber: &slot, MobileRegistryRoot: &empty,
	}
	// The stored copy hashes to its own RLP; the vector's parent hash is a
	// label. Store the header under the label (SetHash) and the execution
	// result and the applied marker under the hash a re-read recomputes.
	stored := parent.Hash()
	parent.SetHash(p.Hash)
	rawdb.WriteHeader(tx, parent)
	if err := rawdb.WriteCanonicalHash(tx, p.Hash, p.Number); err != nil {
		t.Fatal(err)
	}
	if reread := rawdb.ReadHeader(tx, p.Hash, p.Number); reread == nil || reread.Hash() != stored {
		t.Fatalf("%s: stored parent does not re-read as written", v.Name)
	}
	var bloom block.Bloom
	if len(p.Executed.LogsBloom) != len(bloom) {
		t.Fatalf("%s: parent bloom %d bytes", v.Name, len(p.Executed.LogsBloom))
	}
	copy(bloom[:], p.Executed.LogsBloom)
	if err := rawdb.WriteExecutedResult(tx, stored, rawdb.ExecutedResult{
		Root: p.Executed.StateRoot, ReceiptHash: p.Executed.ReceiptsRoot, Bloom: bloom,
		GasUsed: p.Executed.GasUsed, RequestsHash: p.Executed.RequestsHash,
	}); err != nil {
		t.Fatal(err)
	}
	if err := rawdb.WriteQMDBApplied(tx, p.Number, stored); err != nil {
		t.Fatal(err)
	}

	ibs := state.New(state.NewPlainStateReader(tx))
	accounts := p1R2SystemContracts(t)
	for a, acc := range v.ParentState {
		accounts[strings.ToLower(a)] = acc
	}
	for a, acc := range accounts {
		addr := types.HexToAddress(a)
		bal, err := uint256.FromHex(acc.Balance)
		if err != nil {
			t.Fatalf("%s: balance %q: %v", v.Name, acc.Balance, err)
		}
		nonce, err := hexutil.DecodeUint64(acc.Nonce)
		if err != nil {
			t.Fatalf("%s: nonce %q: %v", v.Name, acc.Nonce, err)
		}
		code, err := hexutil.Decode(acc.Code)
		if err != nil {
			t.Fatalf("%s: code %q: %v", v.Name, acc.Code, err)
		}
		ibs.CreateAccount(addr, false)
		ibs.AddBalance(addr, bal)
		ibs.SetNonce(addr, nonce)
		if len(code) > 0 {
			ibs.SetCode(addr, code)
		}
	}
	if err := ibs.FinalizeTx(cfg.Rules(p.Number), state.NewPlainStateWriter(tx, tx, p.Number)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	hs := New(cfg.HotStuff, cfg)
	// The node's reward function is apos.DoReward (node.go
	// hotStuffRewardFunc), which pays nothing without an Apos reward config,
	// as on P1. This package cannot import apos (it imports this one), so
	// the stand-in is that no-op, and the config is checked to have no Apos.
	if cfg.Apos != nil || cfg.BeijingBlock != nil {
		t.Fatal("P1 config with an Apos reward config: apos.DoReward would pay")
	}
	hs.SetRewardFunc(func(*params.ChainConfig, *state.IntraBlockState, *block.Header, consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
		return nil, nil, nil
	})
	genesisBlock := block.NewBlockFromStorage(genesis.Hash(), genesis, &block.Body{})
	ibc, err := internal.NewBlockChain(context.Background(), genesisBlock, hs, db, nil, cfg)
	if err != nil {
		t.Fatal(err)
	}
	bc := ibc.(*internal.BlockChain)
	bc.RememberSealedHeader(parent)
	return &p1R2Node{db: db, bc: bc, hs: hs, cfg: cfg}
}

// p1R2SystemContracts is the standard genesis's allocation: the EIP-2935,
// EIP-4788, EIP-7002 and EIP-7251 system contracts, which execution calls at
// every block (an empty one fails the block), and the dev faucet account.
// The vectors' parentState leaves them out; they are added under it, as the
// reference does (rs p1_open_vectors.rs parent_alloc: the test genesis's
// accounts overlaid with parentState), so the open vectors' post-state roots
// are over the same allocation.
func p1R2SystemContracts(t *testing.T) map[string]p1R2Account {
	t.Helper()
	raw, err := os.ReadFile(p1R2StandardGenesis)
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Alloc map[string]p1R2Account `json:"alloc"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	out := map[string]p1R2Account{}
	withCode := 0
	for a, acc := range g.Alloc {
		if acc.Code != "" && acc.Code != "0x" {
			withCode++
		} else {
			acc.Code = "0x"
		}
		if acc.Nonce == "" {
			acc.Nonce = "0x0"
		}
		if acc.Balance == "" {
			acc.Balance = "0x0"
		}
		out[strings.ToLower(a)] = acc
	}
	if withCode != 4 || len(out) != 5 {
		t.Fatalf("standard genesis: %d accounts, %d with code; want the 4 system contracts and the faucet", len(out), withCode)
	}
	return out
}

// skipSeal enters hdr's hash in the engine's verified-seal cache as signed
// by its coinbase: verifyProfile1Seal returns at its cache hit, after the
// proposer check (the coinbase is the one validator, so the leader).
func (n *p1R2Node) skipSeal(hdr *block.Header) {
	n.hs.signatures.Add(hdr.Hash(), hdr.Coinbase)
}

// p1R2CommitteeLink is the committee_evidence check, EMULATED: gov5 checks
// ParentBeaconRoot == Blake3(parent's committee evidence), the evidence
// rebuilt by the BLS committee pool (adapter.go verifyHeaderWithBatch,
// parentBeaconRootFromHeader). The vectors' link is a label hash no evidence
// hashes to, so the pool cannot be stood up for them; the engine runs with
// no pool (the check is skipped) and the same comparison is made here
// against the vector's parent.committeeLink, with gov5's message.
func p1R2CommitteeLink(v *p1R2Vector, hdr *block.Header) error {
	if hdr.ParentBeaconRoot == nil || *hdr.ParentBeaconRoot != v.Parent.CommitteeLink {
		return fmt.Errorf("ParentBeaconRoot mismatch at block %s: committee-evidence link broken (emulated)", hdr.Number)
	}
	return nil
}

// p1R2Result is one vector's run: the vote check's verdict and the import's.
type p1R2Result struct {
	vote   p1R2Verdict
	imp    p1R2Verdict
	open   *p1R2Open
	impOK  *bool // schema 4: gov5's import outcome is the vector's import.result
	set    []string
	pass   bool
	reason string
}

func p1R2Run(t *testing.T, f *p1R2File, v *p1R2Vector) (vote, imp p1R2Verdict, open *p1R2Open) {
	t.Helper()
	wire := v.wire(t, f)
	if uint64(len(wire)) != v.BlockBytes {
		t.Errorf("%s: gov5's encoding of the block is %d bytes, the vector's blockBytes %d", v.Name, len(wire), v.BlockBytes)
	}
	// 1. The stream cap, as every block stream applies it.
	prevGossip, prevChunk := encoder.MaxGossipSize, encoder.MaxBlockChunkSize
	encoder.SetMaxBlockBytes(v.MaxBlockBytes)
	var stream bytes.Buffer
	if _, err := encoder.EncodeWithMaxLengthLimit(&stream, &p1R2Chunk{wire}, math.MaxUint64); err != nil {
		t.Fatal(err)
	}
	var chunk p1R2Chunk
	err := encoder.DecodeWithMaxLengthLimit(&stream, &chunk, encoder.MaxBlockChunkSize)
	encoder.MaxGossipSize, encoder.MaxBlockChunkSize = prevGossip, prevChunk
	if err != nil {
		r := p1R2Refuse("stream", "block_size", err)
		return r, r, nil
	}
	// 2. The wire decode.
	blk := new(block.Block)
	if err := rlp.DecodeBytes(chunk.data, blk); err != nil {
		r := p1R2Refuse("decode", p1R2DecodeID(err), err)
		return r, r, nil
	}
	hdr, _ := blk.Header().(*block.Header)
	// 3. The voted hash.
	if blk.Hash() != v.VotedBlockHash {
		r := p1R2Refuse("payload", "payload_header", fmt.Errorf("block hash %s, proposal names %s", blk.Hash().Hex(), v.VotedBlockHash.Hex()))
		return r, r, nil
	}
	n := p1R2NewNode(t, f, v)
	n.skipSeal(hdr)

	if v.Expected.Result == "open" || v.ExpectedPostStateRoot != nil {
		open = p1R2NewOpen(t, v, blk, hdr)
	}
	// The import path (no clock): header rules, body content, execution.
	imp = p1R2Import(t, n, v, blk, hdr, open)

	// 4. The committee link (emulated), then 5. the vote check.
	if err := p1R2CommitteeLink(v, hdr); err != nil {
		return p1R2Refuse("committee (emulated)", "committee_evidence", err), imp, open
	}
	checked, retry, err := n.bc.CheckDeferredBlock(blk)
	switch {
	case !checked:
		return p1R2Refuse("check", "unmapped", errors.New("CheckDeferredBlock did not check the block")), imp, open
	case err == nil && retry:
		return p1R2Refuse("check", "unmapped", errors.New("CheckDeferredBlock asked to retry without an error")), imp, open
	case err != nil:
		stage := "check"
		if retry {
			stage = "check (retry)"
		}
		return p1R2Refuse(stage, p1R2ID(err), err), imp, open
	}
	return p1R2Verdict{Result: "accept"}, imp, open
}

// p1R2Open is what gov5 does with an open vector (round 4, draft 9.7: a
// balance credit past 2^256 - 1): the credited account, its balance before
// and after the import, and QMDB roots, each a fresh forest of the whole
// state (QMDBGenesisRoot over the plain state, the definition of the
// reference's qmdb_genesis_root): the parent state, gov5's post-state, and
// the post-state with the credit saturated and wrapped instead.
type p1R2Open struct {
	Credited      types.Address
	Credit        *uint256.Int
	Before, After *uint256.Int
	ParentRoot    types.Hash
	Root          types.Hash
	SaturatedRoot types.Hash
	WrappedRoot   types.Hash
}

// p1R2NewOpen names the credited account: a transfer's recipient, or for an
// empty block the coinbase and its reward.
func p1R2NewOpen(t *testing.T, v *p1R2Vector, blk *block.Block, hdr *block.Header) *p1R2Open {
	t.Helper()
	o := &p1R2Open{}
	if txs := blk.Transactions(); len(txs) > 0 {
		if txs[0].To() == nil {
			t.Fatalf("%s: open vector's transaction is a create", v.Name)
		}
		o.Credited, o.Credit = *txs[0].To(), txs[0].Value().Clone()
	} else {
		o.Credited = hdr.Coinbase
		for _, r := range v.Body.Rewards {
			if r.Address == hdr.Coinbase {
				amount, err := uint256.FromHex(r.Amount)
				if err != nil {
					t.Fatalf("%s: reward %q: %v", v.Name, r.Amount, err)
				}
				o.Credit = amount
			}
		}
		if o.Credit == nil {
			t.Fatalf("%s: open vector has no coinbase reward", v.Name)
		}
	}
	o.Before = new(uint256.Int)
	for a, acc := range v.ParentState {
		if types.HexToAddress(a) == o.Credited {
			bal, err := uint256.FromHex(acc.Balance)
			if err != nil {
				t.Fatalf("%s: balance %q: %v", v.Name, acc.Balance, err)
			}
			o.Before = bal
		}
	}
	return o
}

// p1R2QMDBRoot is the QMDB root of the plain state in tx as a fresh forest.
func p1R2QMDBRoot(t *testing.T, tx kv.Tx) types.Hash {
	t.Helper()
	root, err := internal.QMDBGenesisRoot(tx)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// p1R2RootWithBalance writes balance to addr in tx's plain state and
// returns the resulting fresh-forest QMDB root.
func p1R2RootWithBalance(t *testing.T, cfg *params.ChainConfig, tx kv.RwTx, number uint64, addr types.Address, balance *uint256.Int) types.Hash {
	t.Helper()
	ibs := state.New(state.NewPlainStateReader(tx))
	ibs.SetBalance(addr, balance)
	if err := ibs.CommitBlock(cfg.Rules(number), state.NewPlainStateWriter(tx, tx, number)); err != nil {
		t.Fatal(err)
	}
	return p1R2QMDBRoot(t, tx)
}

// p1R2Import runs gov5's import of the block on the parent state, in the
// order the node's import runs it (at final-rule a3e8882a):
//
//  1. the header rules: HotStuff.VerifyHeaders from insertChain
//     (internal/blockchain.go:2212), i.e. VerifyHeader, plus the emulated
//     committee link (part of verifyHeaderWithBatch);
//  2. the body: BlockValidator.ValidateBody from the insert iterator
//     (internal/blockchain_insert.go:104);
//  3. the deferred fields: executeImportBlock (internal/blockchain.go:2745-2768)
//     reads the parent header from the store and runs checkDeferredHeader
//     (internal/deferred_execution.go:60-101) against the parent's stored
//     ExecutedResult; a mismatch fails the block with
//     consensus.ErrExecutionInvalid. checkDeferredHeader is unexported, so
//     p1R2DeferredFields repeats it over the exported ExecutedResultOfHeader;
//  4. StateProcessor.Process (internal/blockchain.go:2777, :2780): execution,
//     Finalize's rewards and checkProfile1Rewards.
//
// InsertChain itself is not driven: it needs the QMDB tree at the parent
// (ensureQMDBTreeAtParent) and ValidateState's post-state root, which the
// vectors do not carry.
//
// For an open vector (open non-nil) the post-state is committed to the
// plain state of the import's transaction (rolled back after) and its QMDB
// roots are filled in; a panic anywhere in the import is a refusal at stage
// "panic".
func p1R2Import(t *testing.T, n *p1R2Node, v *p1R2Vector, blk *block.Block, hdr *block.Header, open *p1R2Open) (verdict p1R2Verdict) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			verdict = p1R2Refuse("panic", "panic", fmt.Errorf("import panicked: %v", p))
		}
	}()
	if err := n.hs.VerifyHeader(n.bc, hdr, true); err != nil {
		return p1R2Refuse("import header", p1R2ID(err), err)
	}
	if err := p1R2CommitteeLink(v, hdr); err != nil {
		return p1R2Refuse("import committee (emulated)", "committee_evidence", err)
	}
	if err := internal.NewBlockValidator(n.cfg, n.bc, n.hs).ValidateBody(blk); err != nil {
		return p1R2Refuse("import body", p1R2ImportID(err), err)
	}
	tx := memdb.BeginRw(t, n.db)
	defer tx.Rollback()
	if err := p1R2DeferredFields(n.cfg, tx, hdr); err != nil {
		return p1R2Refuse("import deferred", "deferred_fields", fmt.Errorf("%w: %w", consensus.ErrExecutionInvalid, err))
	}
	if open != nil {
		open.ParentRoot = p1R2QMDBRoot(t, tx)
	}
	reader := state.NewPlainStateReader(tx)
	ibs := state.New(reader)
	proc := internal.NewStateProcessor(n.cfg, n.bc, n.hs)
	if _, _, _, _, err := proc.Process(blk, ibs, reader, state.NewNoopWriter(), func(uint64) types.Hash { return types.Hash{} }); err != nil {
		return p1R2Refuse("import execute", p1R2ImportID(err), err)
	}
	if open != nil {
		// The block's writes, as blockchain_write.go commits them
		// (CommitBlock after Process), into the plain state.
		number := hdr.Number.Uint64()
		if err := ibs.CommitBlock(n.cfg.Rules(number), state.NewPlainStateWriter(tx, tx, number)); err != nil {
			t.Fatal(err)
		}
		open.After = state.New(state.NewPlainStateReader(tx)).GetBalance(open.Credited).Clone()
		open.Root = p1R2QMDBRoot(t, tx)
		var wrapped uint256.Int
		wrapped.Add(open.Before, open.Credit)
		max := new(uint256.Int).SetAllOne()
		open.SaturatedRoot = p1R2RootWithBalance(t, n.cfg, tx, number, open.Credited, max)
		open.WrappedRoot = p1R2RootWithBalance(t, n.cfg, tx, number, open.Credited, &wrapped)
	}
	return p1R2Verdict{Result: "accept"}
}

// p1R2DeferredFields is executeImportBlock's deferred-execution header check
// (internal/blockchain.go:2745-2768) on a stored parent: the parent header
// re-read from the store, its ExecutedResult (ExecutedResultOfHeader), and
// checkDeferredHeaderAgainst's comparisons (internal/deferred_execution.go:
// 70-101): state root, receipts root, bloom, gas used, and on Profile 1 the
// requests hash (RequestsHashDeferred).
func p1R2DeferredFields(cfg *params.ChainConfig, tx kv.Tx, hdr *block.Header) error {
	if !cfg.IsDeferredExecution(hdr.Time) {
		return nil
	}
	parent := rawdb.ReadHeader(tx, hdr.ParentHash, hdr.Number.Uint64()-1)
	if parent == nil {
		return fmt.Errorf("%w: parent header %x not stored", internal.ErrDeferredResultUnknown, hdr.ParentHash[:8])
	}
	want, err := internal.ExecutedResultOfHeader(cfg, tx, parent)
	if err != nil {
		return err
	}
	switch {
	case hdr.Root != want.Root:
		return fmt.Errorf("deferred execution: header %d carries parent state root %x, this node executed %x", hdr.Number.Uint64(), hdr.Root[:8], want.Root[:8])
	case hdr.ReceiptHash != want.ReceiptHash:
		return fmt.Errorf("deferred execution: header %d carries parent receipts root %x, this node executed %x", hdr.Number.Uint64(), hdr.ReceiptHash[:8], want.ReceiptHash[:8])
	case hdr.Bloom != want.Bloom:
		return fmt.Errorf("deferred execution: header %d carries a parent bloom that differs from this node's", hdr.Number.Uint64())
	case hdr.GasUsed != want.GasUsed:
		return fmt.Errorf("deferred execution: header %d carries parent gas used %d, this node executed %d", hdr.Number.Uint64(), hdr.GasUsed, want.GasUsed)
	case internal.RequestsHashDeferred(cfg, hdr.Time) && (hdr.RequestsHash == nil || *hdr.RequestsHash != want.RequestsHash):
		return fmt.Errorf("%w: header %d", internal.ErrDeferredRequestsHash, hdr.Number.Uint64())
	}
	return nil
}

// p1R2ImportID names an import refusal by the draft's ids. The executor's
// errors (ApplyTransaction, via Process) map to the condition they report,
// which is the executor's view at the failing transaction and need not be
// in the vector's set (an authority's bumped nonce reports nonce):
//
//	transaction.ErrInvalidSig                    -> signature
//	internal.ErrNonceTooLow, ErrNonceTooHigh     -> nonce
//	internal.ErrNonceMax                         -> nonce_max
//	internal.ErrInsufficientFunds                -> balance
//	internal.ErrSenderNoEOA                      -> sender_code
//	internal.ErrFloorDataGas "intrinsic cost"    -> execution_gas_cap
//	internal.ErrFloorDataGas (other)             -> floor_gas
//	internal.ErrGasLimitTooHigh (EIP-8037 cap)   -> block_gas
//
// Anything else is "import".
func p1R2ImportID(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "transaction root hash mismatch"):
		return "tx_root"
	case errors.Is(err, internal.ErrProfile1Rewards):
		return "rewards_root"
	case errors.Is(err, transaction.ErrInvalidSig):
		return "signature"
	case errors.Is(err, internal.ErrNonceTooLow), errors.Is(err, internal.ErrNonceTooHigh):
		return "nonce"
	case errors.Is(err, internal.ErrNonceMax):
		return "nonce_max"
	case errors.Is(err, internal.ErrInsufficientFunds):
		return "balance"
	case errors.Is(err, internal.ErrSenderNoEOA):
		return "sender_code"
	case errors.Is(err, internal.ErrFloorDataGas) && strings.Contains(msg, "intrinsic cost"):
		return "execution_gas_cap"
	case errors.Is(err, internal.ErrFloorDataGas):
		return "floor_gas"
	case errors.Is(err, internal.ErrGasLimitTooHigh):
		return "block_gas"
	}
	if id := p1R2ID(err); id != "unmapped" {
		return id
	}
	return "import"
}

// p1R2Known: vectors where gov5's outcome or id is known to differ, with
// gov5's verdict. Each entry is a finding, not a patch; a change to gov5
// that moves any of them fails the test until the table follows.
var p1R2Known = map[string]string{}

// p1R3Known is p1R2Known for round 3.
var p1R3Known = map[string]string{}

func p1R2Contains(set []string, id string) bool {
	for _, s := range set {
		if s == id {
			return true
		}
	}
	return false
}

// TestP1IncludabilityVectorsR2 runs every round-2 vector through gov5's
// vote check and import (see the file comment), compares the outcome and
// checks that a refusal's id is in the vector's set. It also asserts the
// soundness half: a block the vote check passes imports.
func TestP1IncludabilityVectorsR2(t *testing.T) { p1InclRunRound(t, p1InclRound2) }

// TestP1IncludabilityVectorsR3 is the same over the round-3.1 vectors.
func TestP1IncludabilityVectorsR3(t *testing.T) { p1InclRunRound(t, p1InclRound3) }

// TestP1IncludabilityVectorsR4 is the same over the round-4 vectors (n42-rs
// eb88389d2), and also compares gov5's import outcome with each vector's
// import.result (outcome only, no id) and reports the two open vectors;
// N42_P1_INCL_VECTORS* point it at a later round's file.
func TestP1IncludabilityVectorsR4(t *testing.T) { p1InclRunRound(t, p1InclRound4) }

// TestP1IncludabilityVectorsR5 is the same over the round-5 vectors (n42-rs
// a2c18b286), where the two balance-saturation vectors are accept / accept
// and their post-state roots are asserted against expectedPostStateRoot;
// N42_P1_INCL_VECTORS* point it at a later round's file.
func TestP1IncludabilityVectorsR5(t *testing.T) { p1InclRunRound(t, p1InclRound5) }

func p1InclRunRound(t *testing.T, round p1InclRound) {
	f, path, sum := p1R2Load(t, round)
	defaults := path == round.file
	p1R2Known := round.known
	// NewBlockChain sets the process-wide block encoding switches; put them back.
	prevTxRoot, prevBlake3, prevDeferred := block.UseEthereumTxRoot, block.TxRootBlake3Time, block.DeferredExecutionTime
	t.Cleanup(func() {
		block.UseEthereumTxRoot, block.TxRootBlake3Time, block.DeferredExecutionTime = prevTxRoot, prevBlake3, prevDeferred
	})

	results := make([]p1R2Result, len(f.Vectors))
	seen := map[string]bool{}
	var pass, slot5, fail, opens, impMatch, impBound, rootMatch, rootBound int
	for i := range f.Vectors {
		v := &f.Vectors[i]
		seen[v.Name] = true
		set := v.set(t)
		vote, imp, open := p1R2Run(t, f, v)
		r := p1R2Result{vote: vote, imp: imp, set: set, open: open}
		if v.Expected.Result == "open" {
			// Reported, not asserted (draft 9.7).
			if v.Import.Result != "open" || open == nil {
				t.Errorf("%s: open vector with import %q", v.Name, v.Import.Result)
			}
			opens++
			results[i] = r
			continue
		}
		if (v.Expected.Result == "accept") != (len(set) == 0) {
			t.Errorf("%s: result %s with check %v", v.Name, v.Expected.Result, set)
		}
		if v.Import.Result != "" {
			ok := imp.Result == v.Import.Result
			r.impOK = &ok
			impBound++
			if ok {
				impMatch++
			} else {
				t.Errorf("%s: import want %s, gov5 %s at %s: %v", v.Name, v.Import.Result, imp, imp.Stage, imp.Err)
			}
		}
		r.pass = vote.Result == v.Expected.Result && (vote.Result == "accept" || p1R2Contains(set, vote.ID))
		switch {
		case vote.ID == "unmapped" || vote.ID == "seal":
			r.reason = "gov5 refusal not mapped"
		case vote.Result != v.Expected.Result:
			r.reason = "outcome"
		case !r.pass:
			r.reason = "id not in the set"
		}
		// Schema 5: the post-state root, computed as the round-4 open report.
		if want := v.ExpectedPostStateRoot; want != nil {
			rootBound++
			switch {
			case open == nil || open.Root == (types.Hash{}):
				t.Errorf("%s: expectedPostStateRoot %s, gov5 computed no post-state root (import %s)", v.Name, want.Hex(), imp)
				r.pass, r.reason = false, "post-state root"
			case open.Root != *want:
				t.Errorf("%s: post-state root %s, want %s", v.Name, open.Root.Hex(), want.Hex())
				r.pass, r.reason = false, "post-state root"
			default:
				rootMatch++
			}
		}
		if vote.Result == "accept" && imp.Result != "accept" {
			t.Errorf("%s: passes gov5's vote check, fails gov5's import (%s): %v", v.Name, imp.Stage, imp.Err)
		}
		if v.Expected.Result == "accept" && imp.Result != "accept" {
			t.Errorf("%s: an accept vector fails gov5's import (%s): %v", v.Name, imp.Stage, imp.Err)
		}
		known, isKnown := p1R2Known[v.Name]
		switch {
		case r.pass && isKnown && defaults:
			t.Errorf("%s: now matches (%s in %v); listed as known %q", v.Name, vote, set, known)
		case !r.pass && (!isKnown || known != vote.String()):
			t.Errorf("%s: want %s %v, gov5 %s at %s: %v", v.Name, v.Expected.Result, set, vote, vote.Stage, vote.Err)
		}
		switch {
		case r.pass:
			pass++
		case p1R2Contains(set, "body_zkproof"):
			slot5++
		default:
			fail++
		}
		results[i] = r
	}
	if defaults {
		for name := range p1R2Known {
			if !seen[name] {
				t.Errorf("known discrepancy %s names no vector", name)
			}
		}
	}
	// The vectors gov5 refuses at the vote check and imports.
	var voteOnly []string
	for i := range f.Vectors {
		if results[i].vote.Result == "refuse" && results[i].imp.Result == "accept" {
			voteOnly = append(voteOnly, f.Vectors[i].Name)
		}
	}
	sort.Strings(voteOnly)
	t.Logf("refused at the vote check, accepted at import: %d %v", len(voteOnly), voteOnly)
	if defaults && round.voteOnly != nil {
		want := append([]string(nil), round.voteOnly...)
		sort.Strings(want)
		if strings.Join(want, ",") != strings.Join(voteOnly, ",") {
			t.Errorf("vote-only vectors %v, pinned %v", voteOnly, want)
		}
	}

	t.Logf("vectors %s (%s, sha256 %s): %d vectors, %d pass, %d slot-5, %d other failures, %d open",
		path, f.Schema, sum, len(f.Vectors), pass, slot5, fail, opens)
	if impBound > 0 {
		t.Logf("import outcome matches import.result: %d of %d", impMatch, impBound)
	}
	if rootBound > 0 {
		t.Logf("post-state root matches expectedPostStateRoot: %d of %d", rootMatch, rootBound)
	}
	for i := range f.Vectors {
		if o := results[i].open; o != nil {
			t.Logf("post-state %s: vote %s, import %s; %s balance %s -> %v; parent root %s (vector parent.executed.stateRoot %s); post-state root %s; saturated %s; wrapped %s",
				f.Vectors[i].Name, results[i].vote, results[i].imp, o.Credited.Hex(), o.Before.Hex(), o.After,
				o.ParentRoot.Hex(), f.Vectors[i].Parent.Executed.StateRoot.Hex(), o.Root.Hex(), o.SaturatedRoot.Hex(), o.WrappedRoot.Hex())
		}
	}
	for i := range f.Vectors {
		v, r := &f.Vectors[i], results[i]
		status := "PASS"
		switch {
		case v.Expected.Result == "open":
			status = "OPEN (reported)"
		case !r.pass:
			status = "FAIL (" + r.reason + ")"
		case r.impOK != nil && !*r.impOK:
			status = "FAIL (import outcome)"
		}
		t.Logf("%-52s want %-7s %-40s gov5 %-34s import %-24s %s", v.Name, v.Expected.Result, strings.Join(r.set, ","), r.vote.String()+" @"+r.vote.Stage, r.imp.String(), status)
		if !r.pass && r.vote.Err != nil {
			t.Logf("    gov5: %v", r.vote.Err)
		}
	}
	if out := os.Getenv("N42_P1_INCL_RESULTS_MD"); out != "" {
		p1R2WriteMarkdown(t, out, strings.ToUpper(round.name), f, path, sum, results, pass, slot5, fail, impMatch, impBound)
	}
	if out := os.Getenv("N42_P1_INCL_RESULTS_JSON"); out != "" {
		p1R2WriteJSON(t, out, f, path, sum, results)
	}
}

// p1R2JSONVerdict is one path's verdict in the JSON summary.
type p1R2JSONVerdict struct {
	Result string `json:"result"`
	Check  string `json:"check,omitempty"`
	Stage  string `json:"stage,omitempty"`
	Error  string `json:"error,omitempty"`
}

func p1R2JSONOf(v p1R2Verdict) p1R2JSONVerdict {
	out := p1R2JSONVerdict{Result: v.Result}
	if v.Result != "accept" {
		out.Check, out.Stage = v.ID, v.Stage
		if v.Err != nil {
			out.Error = v.Err.Error()
		}
	}
	return out
}

// p1R2OpenJSON is an open vector's report in the JSON summary.
type p1R2OpenJSON struct {
	Credited      types.Address `json:"credited"`
	Credit        string        `json:"credit"`
	Before        string        `json:"balanceBefore"`
	After         string        `json:"balanceAfter,omitempty"`
	ParentRoot    types.Hash    `json:"parentStateRoot"`
	Root          types.Hash    `json:"postStateRoot,omitempty"`
	SaturatedRoot types.Hash    `json:"saturatedRoot,omitempty"`
	WrappedRoot   types.Hash    `json:"wrappedRoot,omitempty"`
}

func p1R2OpenJSONOf(o *p1R2Open) *p1R2OpenJSON {
	if o == nil {
		return nil
	}
	out := &p1R2OpenJSON{Credited: o.Credited, Credit: o.Credit.Hex(), Before: o.Before.Hex(), ParentRoot: o.ParentRoot}
	if o.After != nil {
		out.After, out.Root, out.SaturatedRoot, out.WrappedRoot = o.After.Hex(), o.Root, o.SaturatedRoot, o.WrappedRoot
	}
	return out
}

// p1R2ResultsSchema is the JSON summary's schema: 2 adds the import
// comparison and the open reports of a schema-4 vector file.
func p1R2ResultsSchema(f *p1R2File) string {
	if f.Schema >= "n42-p1-includability-vectors-4" {
		return "gov5-p1-includability-results-2"
	}
	return "gov5-p1-includability-results-1"
}

// p1R2WriteJSON writes the machine-readable per-vector summary: the
// expected outcome and set, and gov5's vote and import verdicts.
func p1R2WriteJSON(t *testing.T, out string, f *p1R2File, path, sum string, results []p1R2Result) {
	t.Helper()
	type entry struct {
		Name     string          `json:"name"`
		Expected p1R2JSONVerdict `json:"expected"`
		Set      []string        `json:"expectedSet"`
		Vote     p1R2JSONVerdict `json:"gov5Vote"`
		Import   p1R2JSONVerdict `json:"gov5Import"`
		Pass     bool            `json:"pass"`
		// Schema 4: the vector's import.result and whether gov5's matches.
		ExpectedImport string        `json:"expectedImport,omitempty"`
		ImportMatch    *bool         `json:"importMatch,omitempty"`
		Open           *p1R2OpenJSON `json:"open,omitempty"`
	}
	doc := struct {
		Schema  string  `json:"schema"`
		Vectors string  `json:"vectorsFile"`
		SHA256  string  `json:"vectorsSha256"`
		VSchema string  `json:"vectorsSchema"`
		Count   int     `json:"count"`
		Entries []entry `json:"vectors"`
	}{Schema: p1R2ResultsSchema(f), Vectors: filepath.Base(path), SHA256: sum, VSchema: f.Schema, Count: len(f.Vectors)}
	for i := range f.Vectors {
		v, r := &f.Vectors[i], results[i]
		set := r.set
		if set == nil {
			set = []string{}
		}
		doc.Entries = append(doc.Entries, entry{
			Name: v.Name, Expected: p1R2JSONVerdict{Result: v.Expected.Result}, Set: set,
			Vote: p1R2JSONOf(r.vote), Import: p1R2JSONOf(r.imp), Pass: r.pass,
			ExpectedImport: v.Import.Result, ImportMatch: r.impOK, Open: p1R2OpenJSONOf(r.open),
		})
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// p1R2WriteMarkdown writes the per-vector table.
func p1R2WriteMarkdown(t *testing.T, out, round string, f *p1R2File, path, sum string, results []p1R2Result, pass, slot5, fail, impMatch, impBound int) {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- generated by TestP1IncludabilityVectors%s (internal/consensus/hotstuff/profile1_includability_r2_test.go) -->\n\n", round)
	fmt.Fprintf(&b, "Vectors: `%s` (`%s`, sha256 `%s`), %d vectors: **%d PASS**, %d slot-5 (expected), %d other FAIL.\n\n",
		filepath.Base(path), f.Schema, sum, len(f.Vectors), pass, slot5, fail)
	if impBound > 0 {
		fmt.Fprintf(&b, "Import outcome (`import.result`, accept / refuse, no id) matches gov5's import: **%d of %d**.\n\n", impMatch, impBound)
	}
	fmt.Fprintf(&b, "| # | Vector | Expected | Expected set | gov5 vote | gov5 stage | Expected import | gov5 import | Result |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|---|---|---|---|\n")
	for i := range f.Vectors {
		v, r := &f.Vectors[i], results[i]
		status := "PASS"
		switch {
		case v.Expected.Result == "open":
			status = "OPEN (reported)"
		case !r.pass:
			status = "FAIL (" + r.reason + ")"
			if p1R2Contains(r.set, "body_zkproof") {
				status = "FAIL, slot 5 (expected)"
			}
		case r.impOK != nil && !*r.impOK:
			status = "FAIL (import outcome)"
		}
		expImp := v.Import.Result
		if expImp == "" {
			expImp = "-"
		}
		set := "-"
		if len(r.set) > 0 {
			set = "`" + strings.Join(r.set, "`, `") + "`"
		}
		stage := r.vote.Stage
		if stage == "" {
			stage = "-"
		}
		fmt.Fprintf(&b, "| %d | `%s` | %s | %s | %s | %s | %s | %s | %s |\n", i+1, v.Name, v.Expected.Result, set, r.vote, stage, expImp, r.imp, status)
	}
	if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
