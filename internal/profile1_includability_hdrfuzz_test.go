// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/n42blockchain/N42/lib/rlp"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/blspool"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/params"
)

// Header/body mutation fuzz of the P1 vote check against import.
//
// A malicious leader seals any header it likes, so every header mutation is
// re-sealed with the leader's BLS key (the V1 vector harness). The vote side
// is what CheckDeferredBlock runs: the engine's StaticHeaderCheck
// (header_profile.go:426-434, VerifyHeader plus the clock), then the
// transaction rules on the body as received, plus fzVoteBinding (nil at the
// pin; the final-rule experiment sets it). The import side is what
// insertChain runs on the same block: VerifyHeader (via VerifyHeaders,
// blockchain.go:2202), ValidateBodyContent (blockchain_insert.go:104 ->
// block_validator.go:109-163), execution (block start, transactions, block
// end) and the rewards check (state_processor.go:367). checkDeferredHeader
// runs the same function on both sides (deferred_includable.go:82,
// blockchain.go:2735-2759) and is left out of both, so the deferred fields
// (stateRoot, receiptsRoot, logsBloom, gasUsed, requestsHash value) are not
// mutated here.
//
// Property: vote passes => import succeeds. N42_ISOUND_HFUZZ_BLOCKS sets the
// number of blocks (default 200); N42_ISOUND_FUZZ_SEED the seed.

// fzVoteBinding is an extra vote-time block rule; nil at the pin.
var fzVoteBinding func(cfg *params.ChainConfig, blk block.IBlock) error

type hfzEnv struct {
	w       *fzWorld
	hs      *hotstuff.HotStuff
	chain   *v1Chain
	genesis *block.Header
	seal    func(h *block.Header) *block.Header
	reward  *uint256.Int
	faucet  types.Address
	leader  types.Address
	baseFee *uint256.Int
	// badVerifier: the next block carries a malformed body verifier key.
	badVerifier bool
	// slot5: the next block's body carries its fifth slot (decoded as
	// ZkProof): 1 present and empty (0x80 on the wire), 2 non-empty.
	slot5 int
}

func newHfzEnv(t *testing.T) *hfzEnv {
	t.Helper()
	g := new(conf.Genesis)
	if err := json.Unmarshal(v1GenesisJSON(t), g); err != nil {
		t.Fatal(err)
	}
	cfg := g.Config
	w := newFzWorldOn(t, g)
	genesis := w.r.parent
	sks := v1SecretKeys(t)
	vs := profile1TestValidators(t)
	hs := hotstuff.New(cfg.HotStuff, cfg)
	cp := cfg.HotStuff.CommitteePool
	seed, err := hexutil.Decode(cp.SeedHex)
	if err != nil || len(seed) != 32 {
		t.Fatalf("committee pool seed: %v", err)
	}
	pool, err := blspool.NewSimulatedPool(blspool.PoolConfig{
		Seed: [32]byte(seed), PoolSize: cp.PoolSize, CommitteeSize: cp.CommitteeSize, RampBlocks: cp.RampBlocks,
	})
	if err != nil {
		t.Fatal(err)
	}
	hs.SetCommitteeEvidence(pool, nil)
	const view = 1
	leaderIdx := view % len(sks)
	env := &hfzEnv{
		w: w, hs: hs, chain: &v1Chain{cfg: cfg, headers: []*block.Header{genesis}}, genesis: genesis,
		reward: cfg.HotStuff.DevBlockReward.Amount(), faucet: *cfg.HotStuff.DevFaucetAddress,
		leader: types.HexToAddress(vs[leaderIdx].Address),
	}
	env.seal = func(h *block.Header) *block.Header {
		if len(h.Extra) < 96 {
			return h
		}
		h.ResetHashCache()
		digest := hs.SealHash(h)
		copy(h.Extra[len(h.Extra)-96:], sks[leaderIdx].Sign(digest[:]).Marshal())
		h.ResetHashCache()
		return h
	}
	env.baseFee, _ = uint256.FromBig(misc.CalcBaseFee(cfg, genesis))
	return env
}

func (e *hfzEnv) rewards(coinbase types.Address) []*block.Reward {
	return []*block.Reward{{Address: coinbase, Amount: e.reward}, {Address: e.faucet, Amount: e.reward}}
}

// header is the honest block-1 header for txs, before sealing.
func (e *hfzEnv) header(txs []*transaction.Transaction) *block.Header {
	g := e.genesis
	wh := hash.DeriveSha(block.Rewards(e.rewards(e.leader)))
	zero, slot, rq := uint64(0), uint64(1), hotstuff.Profile1RequestsHash
	extra := append([]byte("N42H"), 1, 0, 0, 0, 0, 0, 0, 0)
	extra = append(extra, make([]byte, 96)...)
	return &block.Header{
		ParentHash: g.Hash(), Coinbase: e.leader, Root: g.Root,
		TxHash: block.TxRootAt(txs, g.Time+v1SlotSecs), ReceiptHash: g.ReceiptHash, Bloom: g.Bloom,
		Difficulty: uint256.NewInt(0), Number: uint256.NewInt(1), GasLimit: e.w.r.cfg.HotStuff.GasLimit,
		Time: g.Time + v1SlotSecs, Extra: extra, BaseFee: new(uint256.Int).Set(e.baseFee),
		WithdrawalsHash: &wh, BlobGasUsed: &zero, ExcessBlobGas: &zero,
		ParentBeaconRoot: new(types.Hash), RequestsHash: &rq, SlotNumber: &slot,
		MobileRegistryRoot: new(types.Hash),
	}
}

// vote is the vote-time check of blk.
func (e *hfzEnv) vote(blk *block.Block) error {
	hdr := blk.Header().(*block.Header)
	if err := e.hs.StaticHeaderCheck(e.chain, hdr, time.Unix(int64(hdr.Time), 0)); err != nil {
		return fmt.Errorf("header: %w", err)
	}
	// The production header/body binding stage CheckDeferredBlock runs
	// before the transaction rules (deferred_binding.go).
	if _, err := checkDeferredBinding(e.w.r.cfg, hdr, blk); err != nil {
		return fmt.Errorf("binding: %w", err)
	}
	if fzVoteBinding != nil {
		if err := fzVoteBinding(e.w.r.cfg, blk); err != nil {
			return fmt.Errorf("binding: %w", err)
		}
	}
	return e.w.check(hdr, blk.Transactions())
}

// importBlock is the import of blk; it names the refusing step.
func (e *hfzEnv) importBlock(blk *block.Block) (string, error) {
	hdr := blk.Header().(*block.Header)
	if err := e.hs.VerifyHeader(e.chain, hdr, true); err != nil {
		return "VerifyHeader (adapter.go:423)", err
	}
	if err := NewBlockValidator(e.w.r.cfg, nil, nil).ValidateBodyContent(blk); err != nil {
		return "ValidateBody (block_validator.go:109-163)", err
	}
	if idx, err, _ := e.w.importStatuses(hdr, blk.Transactions()); err != nil {
		return fmt.Sprintf("execution (tx %d)", idx), err
	}
	var body []*block.Reward
	if b, ok := blk.Body().(*block.Body); ok {
		body = b.Rewards
	}
	if err := checkProfile1Rewards(e.w.r.cfg, hdr, e.rewards(hdr.Coinbase), body); err != nil {
		return "rewards (state_processor.go:367, profile1_rewards.go:27-42)", err
	}
	return "", nil
}

// mutate applies one leader-side mutation and returns its name.
func (e *hfzEnv) mutate(rnd *rand.Rand, hdr *block.Header, txs []*transaction.Transaction, extraTx func() *transaction.Transaction, rewards *[]*block.Reward) (string, []*transaction.Transaction) {
	h32 := func() types.Hash { var x types.Hash; rnd.Read(x[:]); return x }
	switch rnd.Intn(30) {
	case 0:
		if len(txs) > 0 {
			i := rnd.Intn(len(txs))
			return "body: drop a tx under the header", append(append([]*transaction.Transaction{}, txs[:i]...), txs[i+1:]...)
		}
	case 1:
		return "body: add a tx under the header", append(append([]*transaction.Transaction{}, txs...), extraTx())
	case 2:
		if len(txs) > 0 {
			out := append([]*transaction.Transaction{}, txs...)
			out[rnd.Intn(len(out))] = extraTx()
			return "body: swap a tx under the header", out
		}
	case 3:
		if len(txs) > 1 {
			out := append([]*transaction.Transaction{}, txs...)
			i, j := rnd.Intn(len(out)), rnd.Intn(len(out))
			out[i], out[j] = out[j], out[i]
			return "body: reorder txs under the header", out
		}
	case 4:
		hdr.TxHash = h32()
		return "header: txHash", txs
	case 5:
		x := h32()
		hdr.WithdrawalsHash = &x
		return "header: withdrawalsRoot", txs
	case 6:
		r := append([]*block.Reward{}, *rewards...)
		r[0] = &block.Reward{Address: r[0].Address, Amount: new(uint256.Int).AddUint64(r[0].Amount, 1)}
		*rewards = r
		return "body: rewards", txs
	case 7:
		hdr.WithdrawalsHash = nil
		return "header: withdrawalsRoot absent", txs
	case 8:
		hdr.UncleHash = h32()
		return "header: ommersHash", txs
	case 9:
		v := uint64(1 + rnd.Intn(1<<20))
		if rnd.Intn(2) == 0 {
			hdr.BlobGasUsed = &v
		} else {
			hdr.ExcessBlobGas = &v
		}
		return "header: blob gas", txs
	case 10:
		hdr.BlobGasUsed = nil
		return "header: blob gas absent", txs
	case 11:
		hdr.Extra = append(hdr.Extra[:12:12], append(make([]byte, rnd.Intn(64)), make([]byte, 96)...)...)
		return "header: extraData tail", txs
	case 12:
		hdr.Extra[4] = byte(rnd.Intn(255) + 2)
		return "header: extraData view", txs
	case 13:
		d := []int64{-1, 1, -int64(hdr.GasLimit), 1 << 32}[rnd.Intn(4)]
		hdr.GasLimit = uint64(int64(hdr.GasLimit) + d)
		return "header: gasLimit", txs
	case 14:
		d := []int64{-int64(v1SlotSecs), -1, 1, 3600}[rnd.Intn(4)]
		hdr.Time = uint64(int64(hdr.Time) + d)
		return "header: timestamp", txs
	case 15:
		if rnd.Intn(2) == 0 {
			hdr.BaseFee.AddUint64(hdr.BaseFee, 1)
		} else {
			hdr.BaseFee.SubUint64(hdr.BaseFee, 1)
		}
		return "header: baseFee", txs
	case 16:
		rnd.Read(hdr.Coinbase[:])
		return "header: coinbase", txs
	case 17:
		hdr.Difficulty = uint256.NewInt(1)
		return "header: difficulty", txs
	case 18:
		hdr.MixDigest = h32()
		return "header: mixHash", txs
	case 19:
		hdr.Nonce = block.BlockNonce{1}
		return "header: nonce", txs
	case 20:
		s := uint64(rnd.Intn(5))
		hdr.SlotNumber = &s
		return "header: slotNumber", txs
	case 21:
		x := h32()
		hdr.MobileRegistryRoot = &x
		return "header: mobileRegistryRoot", txs
	case 22:
		x := h32()
		hdr.BlockAccessListHash = &x
		return "header: blockAccessListHash", txs
	case 23:
		if rnd.Intn(2) == 0 {
			hdr.ParentBeaconRoot = nil
		} else {
			x := h32()
			hdr.ParentBeaconRoot = &x
		}
		return "header: parentBeaconRoot", txs
	case 24:
		hdr.Number = uint256.NewInt(2)
		return "header: number", txs
	case 25:
		hdr.RequestsHash = nil
		return "header: requestsHash absent", txs
	case 26:
		if rnd.Intn(50) == 0 {
			// EIP-7934: ~8.5 MB of zero calldata in one transaction; the
			// leader commits to it in the tx root.
			out := append(append([]*transaction.Transaction{}, txs...), e.oversize(8_500_000))
			hdr.TxHash = block.TxRootAt(out, hdr.Time)
			return "body: oversize (EIP-7934)", out
		}
	case 27:
		e.badVerifier = true
		return "body: verifier key", txs
	case 28:
		if rnd.Intn(2) == 0 {
			e.slot5 = 1
			return "body: slot 5 present, empty (0x80)", txs
		}
		e.slot5 = 2
		return "body: slot 5 non-empty", txs
	}
	return "", txs
}

// oversize is a transaction from the richest account carrying n zero bytes
// of calldata, with gas at its intrinsic cost.
func (e *hfzEnv) oversize(n int) *transaction.Transaction {
	acc := e.w.accounts[11]
	data := make([]byte, n)
	to := types.Address{0x01, 0x02}
	ig, _ := IntrinsicGas(data, nil, nil, false, true, true, true, true, true, false, false)
	chainID, _ := uint256.FromBig(e.w.r.cfg.ChainID)
	tx, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{ChainID: chainID, Nonce: acc.nonce,
		GasTipCap: uint256.NewInt(v3FeeCap), GasFeeCap: uint256.NewInt(v3FeeCap), Gas: ig, To: &to, Value: new(uint256.Int), Data: data}), e.w.r.signer, acc.key)
	if err != nil {
		panic(err)
	}
	return tx
}

// hfzClass names an import error without its hashes.
func hfzClass(err error) string {
	if errors.Is(err, ErrProfile1Rewards) {
		return ErrProfile1Rewards.Error()
	}
	c := fzClass(0, err)
	if i := strings.Index(c, ":"); i > 0 {
		c = c[:i]
	}
	return c
}

func TestP1IncludabilityHeaderBodyFuzz(t *testing.T) {
	saved := block.UseEthereumTxRoot
	block.UseEthereumTxRoot = true // every P1 chain (A12)
	defer func() { block.UseEthereumTxRoot = saved }()
	blocks := fzEnvInt("N42_ISOUND_HFUZZ_BLOCKS", 200)
	seed := fzEnvInt("N42_ISOUND_FUZZ_SEED", 20261201)
	e := newHfzEnv(t)
	e.w.baseFee = e.baseFee.Uint64()
	// The honest block passes both sides.
	honest := block.NewBlock(e.seal(e.header(nil)), nil).(*block.Block)
	honest.Body().(*block.Body).Rewards = e.rewards(e.leader)
	if err := e.vote(honest); err != nil {
		t.Fatalf("honest empty block refused at the vote: %v", err)
	}
	if step, err := e.importBlock(honest); err != nil {
		t.Fatalf("honest empty block refused at %s: %v", step, err)
	}

	rnd := rand.New(rand.NewSource(seed))
	type found struct {
		count   int
		example string
	}
	classes := map[string]*found{}
	mutations := map[string][2]int{} // name -> {passed vote, violations}
	var passed, refused, slot5Seen, slot5Disagree int
	start := time.Now()
	for b := int64(0); b < blocks; b++ {
		desc := map[*transaction.Transaction]string{}
		txs := e.w.genBlock(rnd, e.genesis.GasLimit, desc)
		if rnd.Intn(3) == 0 {
			txs = nil // empty blocks isolate the header rules
		}
		hdr := e.header(txs)
		rewards := e.rewards(e.leader)
		extra := func() *transaction.Transaction {
			more := e.w.genBlock(rnd, e.genesis.GasLimit, desc)
			return more[len(more)-1]
		}
		name, body := "", txs
		for k := 0; k < 1+rnd.Intn(2) && name == ""; k++ {
			name, body = e.mutate(rnd, hdr, txs, extra, &rewards)
		}
		if name == "" {
			name = "none"
		}
		if rnd.Intn(20) != 0 {
			e.seal(hdr) // the leader re-seals; 1 in 20 is left unsealed
		} else {
			name += " (unsealed)"
		}
		blk := block.NewBlock(hdr, body).(*block.Block)
		blk.Body().(*block.Body).Rewards = rewards
		if e.badVerifier {
			e.badVerifier = false
			var pk types.PublicKey
			rnd.Read(pk[:])
			blk.Body().(*block.Body).Verifiers = []*block.Verify{{Address: e.leader, PublicKey: pk}}
		}
		if e.slot5 != 0 {
			zk := []byte{}
			if e.slot5 == 2 {
				zk = []byte{0x01, 0x02}
			}
			e.slot5 = 0
			blk.Body().(*block.Body).ZkProof = zk
			// Through the wire form, as a peer's block arrives.
			var buf bytes.Buffer
			if err := blk.EncodeRLP(&buf); err != nil {
				t.Fatal(err)
			}
			dec := new(block.Block)
			if err := rlp.DecodeBytes(buf.Bytes(), dec); err != nil {
				t.Fatal(err)
			}
			if dec.Body().ZKProof() == nil {
				t.Fatal("the wire round trip dropped a present fifth slot")
			}
			blk = dec
			// Both sides must refuse it, whatever else the block carries.
			verr := e.vote(blk)
			_, ierr := e.importBlock(blk)
			slot5Seen++
			// Another mutation in the same block may be refused first; the
			// slot-5 rule itself must fire regardless.
			if verr == nil || ierr == nil || !errors.Is(checkProfile1BodyZkProof(e.w.r.cfg, blk), ErrProfile1BodyZkProof) {
				slot5Disagree++
				t.Errorf("slot 5 (%s): vote %v, import %v; want both refused", name, verr, ierr)
			}
		}
		m := mutations[name]
		if err := e.vote(blk); err != nil {
			refused++
			mutations[name] = m
			continue
		}
		passed++
		m[0]++
		step, err := e.importBlock(blk)
		if err != nil {
			m[1]++
			key := name + " -> " + step + ": " + hfzClass(err)
			if f := classes[key]; f != nil {
				f.count++
			} else {
				classes[key] = &found{count: 1, example: fmt.Sprintf("%d txs; import error: %v", len(body), err)}
			}
		}
		mutations[name] = m
	}
	t.Logf("seed %d: %d blocks in %s, %d passed the vote, %d refused; check panics %d", seed, blocks, time.Since(start).Round(time.Millisecond), passed, refused, fzCheckPanics.Load())
	t.Logf("slot 5: %d blocks carried it, %d not refused at both vote and import", slot5Seen, slot5Disagree)
	names := make([]string, 0, len(mutations))
	for n := range mutations {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Logf("mutation %-40q passed vote %6d, violations %6d", n, mutations[n][0], mutations[n][1])
	}
	keys := make([]string, 0, len(classes))
	for k := range classes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.Errorf("VIOLATION %s: %d blocks; e.g. %s", k, classes[k].count, classes[k].example)
	}
	if n := fzCheckPanics.Load(); n > 0 {
		t.Errorf("the vote check panicked %d times", n)
	}
}
