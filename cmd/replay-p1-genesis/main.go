// Command replay-p1-genesis writes a profile-1 genesis for a replay of chain
// 94's blocks, on chain 94 or (--chain-id) on a throwaway chain.
//
// Without --validator-secrets-file it uses four published TEST validator
// keys (and writes them to --keys); without --pool-seed-file it keeps the
// chain-94 committee-pool seed, which is public. With the secret files the
// output genesis embeds the secret pool seed (committeePool.seedHex) and is
// itself secret: it is written mode 0600 and nothing secret is printed.
//
// --source sums every source block's body rewards (historic APoS rewards)
// per address into the genesis alloc as a pre-fund: profile 1 executes all
// history under one rule set, so the rewards cannot be credited per block.
//
// --funder-reserve (reserve mode) instead gives the prelude funder one fixed
// balance and keeps the rewards out of the alloc: they are written as a
// reward delta (--reward-delta-out, carrying --source-to) that the prelude
// pays, and later ranges are paid by replay-v2 --p1-extend, so the
// genesis does not change when the source head moves.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/replay"
	"github.com/n42blockchain/N42/params"
)

func main() {
	std := flag.String("std", "internal/testdata/profile1/standard_genesis.json", "standard profile-1 genesis")
	out := flag.String("out", "p1-genesis.json", "genesis out")
	keysOut := flag.String("keys", "p1-keys.json", "keys out")
	chainID := flag.Uint64("chain-id", params.MainnetQMDBStaggeredChainConfig.ChainID.Uint64(), "chain id of the genesis; any other than the default makes a throwaway chain, which needs its own key files")
	gasLimit := flag.Uint64("gaslimit", 30_000_000, "hotstuff.gasLimit")
	reward := flag.String("reward", "0", "devBlockReward (wei, decimal string)")
	seedFile := flag.String("pool-seed-file", "", "file holding the committee-pool seed (32-byte hex); the genesis becomes secret")
	secretsFile := flag.String("validator-secrets-file", "", "JSON list of the validators' BLS secret keys (0x-hex, 32 B)")
	source := flag.String("source", "", "source chain datadir (read-only): pre-fund the summed body rewards")
	sourceTo := flag.Uint64("source-to", 0, "last source block for the reward pre-fund")
	prefundOut := flag.String("prefund-out", "", "write the per-address pre-fund table (public data) here")
	var extraAlloc stringList
	flag.Var(&extraAlloc, "extra-alloc", "alloc delta of a replay-v2 --p1-repair-out pass (public data); its credits are added to the genesis alloc; repeatable, deltas add up")
	var preludeDelta stringList
	flag.Var(&preludeDelta, "prelude-delta", "alloc delta (public data) delivered by prelude transfers instead of genesis entries: the genesis gets one funder account holding the summed deltas plus a gas budget; repeatable; needs --prelude-funder-key")
	preludeKey := flag.String("prelude-funder-key", "", "secret secp256k1 key file (64 hex) of the prelude funder; only its address enters the genesis")
	preludeThreshold := flag.String("prelude-threshold", "0", "N (decimal, 1 N = 1e18 wei); 0 = off. Balance-only alloc accounts below it move out of the genesis to prelude transfers (zero balances are deleted); needs --prelude-funder-key and --prelude-moved-out")
	movedOut := flag.String("prelude-moved-out", "", "write the moved accounts as a delta file (public data) here; pass it to replay-v2 as one more --p1-prelude file")
	noTopups := flag.Bool("no-topups", false, "take the balances of the source chain's own genesis, without the top-ups an earlier replay under later rules needed; for a chain whose amsterdamTime lies after the history")
	funderReserve := flag.String("funder-reserve", "", "reserve mode: the prelude funder's genesis balance (wei, decimal), independent of --source-to; the source rewards stay out of the alloc and go to --reward-delta-out; needs --prelude-funder-key, --source, --source-to")
	rewardDeltaOut := flag.String("reward-delta-out", "", "reserve mode: write the summed source rewards as a delta file (public data, carries --source-to); pass it to replay-v2 as one more --p1-prelude file")
	fundingOut := flag.String("funding-out", "", "lean form: the genesis holds the system contracts, the grant account and the funder, and every other coin is a funder transfer listed in this file (public data; replay-v2 --p1-funding); needs --source, --source-to and --prelude-funder-key. The dev faucet's address and sum come from --std")
	newPreludeKey := flag.String("new-prelude-funder-key", "", "generate a prelude funder key into this file (mode 0600, refuses to overwrite), print its address and exit")
	blockIntervalMs := flag.Uint64("block-interval-ms", 8000, "hotstuff.blockIntervalMs, the slot interval (whole seconds, as replay-v2 requires)")
	baseTimeoutMs := flag.Uint64("base-timeout-ms", 0, "hotstuff.baseTimeoutMs; 0 keeps the standard genesis value")
	maxTimeoutMs := flag.Uint64("max-timeout-ms", 0, "hotstuff.maxTimeoutMs; 0 keeps the standard genesis value")
	flag.Parse()
	if *newPreludeKey != "" {
		addr, err := newFunderKey(*newPreludeKey)
		must(err)
		fmt.Println("prelude funder", addr.Hex())
		return
	}
	must(checkKeyFiles(*chainID, map[string]string{
		"pool-seed-file": *seedFile, "validator-secrets-file": *secretsFile, "prelude-funder-key": *preludeKey,
	}))
	must(checkOutFiles(*chainID, map[string]string{
		"out": *out, "keys": *keysOut, "prefund-out": *prefundOut, "prelude-moved-out": *movedOut, "reward-delta-out": *rewardDeltaOut, "funding-out": *fundingOut,
	}))
	threshold, err := parseThresholdWei(*preludeThreshold)
	must(err)
	if threshold.Sign() > 0 {
		if *preludeKey == "" || *movedOut == "" {
			must(errors.New("--prelude-threshold needs --prelude-funder-key and --prelude-moved-out"))
		}
	} else if *movedOut != "" {
		must(errors.New("--prelude-moved-out needs --prelude-threshold"))
	}
	reserve, err := parseReserveWei(*funderReserve)
	must(err)
	if reserve != nil {
		if *preludeKey == "" || *source == "" || *rewardDeltaOut == "" {
			must(errors.New("--funder-reserve needs --prelude-funder-key, --source, --source-to and --reward-delta-out"))
		}
	} else if *rewardDeltaOut != "" {
		must(errors.New("--reward-delta-out needs --funder-reserve"))
	}
	if len(preludeDelta) == 0 && threshold.Sign() == 0 && *preludeKey != "" && reserve == nil && *fundingOut == "" {
		must(errors.New("--prelude-delta and --prelude-funder-key go together"))
	}
	if len(preludeDelta) > 0 && *preludeKey == "" {
		must(errors.New("--prelude-delta and --prelude-funder-key go together"))
	}
	if *fundingOut != "" {
		if *source == "" || *preludeKey == "" {
			must(errors.New("--funding-out needs --source, --source-to and --prelude-funder-key"))
		}
		if reserve != nil || threshold.Sign() > 0 || len(preludeDelta)+len(extraAlloc) > 0 || *prefundOut != "" || *noTopups {
			must(errors.New("--funding-out is the whole funding: no other funding flag goes with it"))
		}
	}
	secret := *seedFile != "" || *secretsFile != ""

	raw, err := os.ReadFile(*std)
	must(err)
	sg := new(conf.Genesis)
	must(json.Unmarshal(raw, sg))
	src := internal.GenesisByChainName("mainnet_qmdb_staggered")

	var doc map[string]any
	must(json.Unmarshal(raw, &doc))
	cfgm := doc["config"].(map[string]any)
	cfgm["chainId"] = *chainID
	hsm := cfgm["hotstuff"].(map[string]any)
	var keys []string
	var sks []blsSecret
	if *secretsFile != "" {
		sks, err = readValidatorSecrets(*secretsFile)
		must(err)
	} else {
		for i := 0; i < 4; i++ {
			seed := sha256.Sum256([]byte(fmt.Sprintf("n42-replay-p1-test-validator-%d", i)))
			seed[0] = 0
			sk, err := bls.SecretKeyFromBytes(seed[:])
			must(err)
			sks = append(sks, sk)
			keys = append(keys, hexutil.Encode(sk.Marshal()))
		}
	}
	var vals []map[string]string
	for _, sk := range sks {
		pk := sk.PublicKey().Marshal()
		addr := types.BytesToAddress(crypto.Keccak256(pk)[12:])
		vals = append(vals, map[string]string{"address": addr.Hex(), "blsKey": hexutil.Encode(pk)})
	}
	hsm["validators"] = vals
	timing, err := applyTiming(hsm, *blockIntervalMs, *baseTimeoutMs, *maxTimeoutMs)
	must(err)
	if timing.base <= timing.interval {
		fmt.Fprintf(os.Stderr, "WARNING: baseTimeoutMs %d does not exceed blockIntervalMs %d: every view that waits for the next slot will time out first\n",
			timing.base, timing.interval)
	}
	hsm["gasLimit"] = *gasLimit
	hsm["devBlockReward"] = *reward
	pool := params.MainnetQMDBStaggeredChainConfig.HotStuff.CommitteePool
	seedHex := pool.SeedHex
	if *seedFile != "" {
		seedHex, err = readPoolSeed(*seedFile)
		must(err)
	}
	hsm["committeePool"] = map[string]any{"seedHex": seedHex, "poolSize": pool.PoolSize, "committeeSize": pool.CommitteeSize, "rampBlocks": pool.RampBlocks}
	doc["timestamp"] = fmt.Sprintf("0x%x", src.Timestamp)
	doc["gasLimit"] = fmt.Sprintf("0x%x", *gasLimit)
	alloc := conf.GenesisAlloc{}
	for a, acc := range src.Alloc {
		alloc[a] = acc
	}
	if *noTopups {
		n := dropTopups(alloc, internal.GenesisByChainName("mainnet").Alloc)
		fmt.Printf("source genesis balances: %d topped-up addresses set back\n", n)
	}
	for a, acc := range sg.Alloc {
		if _, ok := alloc[a]; !ok {
			alloc[a] = acc
		}
	}
	// The source block that first pays an address or holds a transaction
	// from or to it: --p1-prelude-inline pays it no later.
	var sourceFirst map[types.Address]uint64
	if *fundingOut != "" {
		enc, err := json.Marshal(doc)
		must(err)
		g := new(conf.Genesis)
		must(json.Unmarshal(enc, g))
		alloc, err = writeLean(*fundingOut, *source, *sourceTo, *preludeKey, internal.GenesisByChainName("mainnet").Alloc, src.Alloc[hardForkGrant], sg, g.Config)
		must(err)
	} else if *source != "" {
		prefund, entries, first, err := sourceRewards(*source, *sourceTo, alloc)
		sourceFirst = first
		must(err)
		total := new(big.Int)
		for a, amt := range prefund {
			if reserve != nil {
				// Reserve mode: paid in-chain by the prelude, not in the alloc.
				total.Add(total, amt)
				continue
			}
			acc := alloc[a]
			bal, ok := new(big.Int).SetString(strings.TrimSpace(acc.Balance), 0)
			if acc.Balance == "" {
				bal, ok = new(big.Int), true
			}
			if !ok {
				must(fmt.Errorf("alloc %s: balance %q", a.Hex(), acc.Balance))
			}
			acc.Balance = bal.Add(bal, amt).String()
			alloc[a] = acc
			total.Add(total, amt)
		}
		fmt.Printf("reward pre-fund: %d entries, %d addresses, %s wei\n", entries, len(prefund), total)
		if *prefundOut != "" {
			type row struct {
				Address string `json:"address"`
				Wei     string `json:"wei"`
			}
			rows := make([]row, 0, len(prefund))
			for a, amt := range prefund {
				rows = append(rows, row{a.Hex(), amt.String()})
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].Address < rows[j].Address })
			enc, _ := json.MarshalIndent(rows, "", "  ")
			must(os.WriteFile(*prefundOut, enc, 0o644))
		}
		if reserve != nil {
			d, err := rewardDelta(prefund, *sourceTo, sourceFirst)
			must(err)
			must(replay.WriteP1AllocDelta(*rewardDeltaOut, d))
			preludeDelta = append(preludeDelta, *rewardDeltaOut)
			fmt.Printf("reserve mode: rewards of source blocks 1..%d written to %s (not in the alloc)\n", *sourceTo, *rewardDeltaOut)
		}
	}
	for _, path := range extraAlloc {
		d, err := replay.ReadP1AllocDelta(path)
		must(err)
		must(addAllocDelta(alloc, d))
		fmt.Printf("extra alloc %s: %d addresses, %d precreated, %s wei\n", path, len(d.Entries), countPrecreates(d), d.Total().Dec())
	}
	if threshold.Sign() > 0 {
		moved, zeros, kept, err := splitBalanceOnly(alloc, threshold, sourceFirst)
		must(err)
		must(replay.WriteP1AllocDelta(*movedOut, moved))
		preludeDelta = append(preludeDelta, *movedOut)
		fmt.Printf("prelude threshold %s wei: %d balance-only accounts moved (%s wei), %d zero-balance accounts deleted, %d kept\n",
			threshold, len(moved.Entries), moved.Total().Dec(), zeros, kept)
	}
	if len(preludeDelta) > 0 || reserve != nil {
		funder, bal, n, err := preludeFunder(preludeDelta, *preludeKey, sg.BaseFee)
		must(err)
		if reserve != nil {
			if reserve.Cmp(bal) < 0 {
				must(fmt.Errorf("--funder-reserve %s wei is below the prelude's need of %s wei", reserve, bal))
			}
			fmt.Printf("reserve mode: the prelude needs %s wei of the reserve\n", bal)
			bal = reserve
		}
		must(addBalance(alloc, funder, bal))
		fmt.Printf("prelude funder %s: %d transfers, balance %s wei\n", funder.Hex(), n, bal)
	}
	am := map[string]map[string]any{}
	for a, acc := range alloc {
		e := map[string]any{"balance": acc.Balance}
		if len(acc.Code) > 0 {
			e["code"] = hexutil.Encode(acc.Code)
		}
		if len(acc.Storage) > 0 {
			e["storage"] = acc.Storage
		}
		if acc.Nonce != 0 {
			e["nonce"] = fmt.Sprintf("0x%x", acc.Nonce)
		}
		am[a.Hex()] = e
	}
	doc["alloc"] = am
	// AM39: the genesis extraData is the 32-byte configDigest of the config
	// exactly as written; a profile-1 node refuses any other genesis.
	rawCfg, err := json.Marshal(doc["config"])
	must(err)
	digest, _, err := params.Profile1ConfigDigestJSON(rawCfg)
	must(err)
	doc["extraData"] = hexutil.Encode(digest[:])
	enc, err := json.MarshalIndent(doc, "", "  ")
	must(err)
	back := new(conf.Genesis)
	must(json.Unmarshal(enc, back))
	must(back.Config.ValidateProfile1())
	must(back.CheckProfile1ConfigDigest())
	mode := os.FileMode(0o644)
	if secret {
		mode = 0o600
	}
	must(writeFileMode(*out, enc, mode))
	if len(keys) > 0 {
		kenc, _ := json.Marshal(keys)
		must(writeFileMode(*keysOut, kenc, 0o600))
	}
	fmt.Println("alloc", len(alloc), "chainId", back.Config.ChainID, "validators", len(back.Config.HotStuff.Validators), "time", back.Timestamp, "secret", secret)
	fmt.Println("blockIntervalMs", back.Config.HotStuff.BlockIntervalMs, "baseTimeoutMs", back.Config.HotStuff.BaseTimeoutMs,
		"maxTimeoutMs", back.Config.HotStuff.MaxTimeoutMs, "configDigest", hexutil.Encode(digest[:]))
	for _, v := range vals {
		fmt.Println("validator", v["address"], v["blsKey"])
	}
}

type blsSecret = blscommon.SecretKey

// writeFileMode writes data with exactly mode (an existing file's mode is
// reset too).
func writeFileMode(path string, data []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, data, mode); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// readPoolSeed reads a 32-byte hex seed. Errors never quote the content.
func readPoolSeed(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("pool seed file: %w", err)
	}
	b, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(string(raw)), "0x"))
	if err != nil || len(b) != 32 {
		return "", errors.New("pool seed file: not 32 bytes of hex")
	}
	return hexutil.Encode(b), nil
}

// readValidatorSecrets reads a JSON list of hex BLS secret keys. Errors
// never quote the content.
func readValidatorSecrets(path string) ([]blsSecret, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("validator secrets file: %w", err)
	}
	var hexKeys []string
	if json.Unmarshal(raw, &hexKeys) != nil || len(hexKeys) == 0 {
		return nil, errors.New("validator secrets file: not a JSON list of hex keys")
	}
	out := make([]blsSecret, 0, len(hexKeys))
	for i, h := range hexKeys {
		b, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(h), "0x"))
		if err != nil || len(b) != 32 {
			return nil, fmt.Errorf("validator secrets file: key %d is not 32 bytes of hex", i)
		}
		sk, err := bls.SecretKeyFromBytes(b)
		if err != nil {
			return nil, fmt.Errorf("validator secrets file: key %d is not a valid BLS secret key", i)
		}
		out = append(out, sk)
	}
	return out, nil
}

// sourceRewards sums every source block's body rewards per address.
func sourceRewards(dir string, to uint64, alloc conf.GenesisAlloc) (map[types.Address]*big.Int, uint64, map[types.Address]uint64, error) {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log.New()).Path(dir + "/chaindata").Label(kv.ChainDB).
		MapSize(2 * datasize.TB).Readonly().Accede().Open(context.Background())
	if err != nil {
		return nil, 0, nil, err
	}
	defer db.Close()
	sums := map[types.Address]*big.Int{}
	first := map[types.Address]uint64{}
	seen := func(a *types.Address, n uint64) {
		if a == nil || first[*a] != 0 {
			return
		}
		if _, ok := alloc[*a]; ok || sums[*a] != nil {
			first[*a] = n
		}
	}
	var entries uint64
	err = db.View(context.Background(), func(tx kv.Tx) error {
		if to == 0 {
			return errors.New("--source-to is required")
		}
		for n := uint64(1); n <= to; n++ {
			blk, _ := rawdb.ReadBlockByNumber(tx, n)
			if blk == nil {
				return fmt.Errorf("source block %d missing", n)
			}
			bd, ok := blk.Body().(*block.Body)
			if !ok || bd == nil {
				continue
			}
			if _, err := bd.Unread(); err != nil {
				return fmt.Errorf("rewards of source block %d: %w", n, err)
			}
			for _, r := range bd.Rewards {
				if r.Amount == nil || r.Amount.IsZero() {
					continue
				}
				entries++
				s := sums[r.Address]
				if s == nil {
					s = new(big.Int)
					sums[r.Address] = s
				}
				s.Add(s, r.Amount.ToBig())
				seen(&r.Address, n)
			}
			for _, t := range blk.Transactions() {
				seen(t.From(), n)
				seen(t.To(), n)
			}
		}
		return nil
	})
	// An address no source transaction names has until the last block.
	for a := range alloc {
		if first[a] == 0 {
			first[a] = to
		}
	}
	return sums, entries, first, err
}

// hardForkGrant is the address the source chain gave a balance at block
// 7,601,200 without a transaction. A replay has no such rule: it stays in
// the alloc.
var hardForkGrant = types.HexToAddress("0x4f88c44eeb74fecf4ad37b95a6d81bcae0f3f091")

// dropTopups sets every balance-only account of alloc back to its balance in
// original, the source chain's own genesis, and deletes those original does
// not have. It returns how many it changed.
func dropTopups(alloc, original conf.GenesisAlloc) int {
	n := 0
	for a, acc := range alloc {
		if len(acc.Code) > 0 || a == hardForkGrant {
			continue
		}
		o, ok := original[a]
		if ok && o.Balance == acc.Balance {
			continue
		}
		n++
		if ok {
			alloc[a] = o
		} else {
			delete(alloc, a)
		}
	}
	return n
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// stringList is a repeatable string flag.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// addAllocDelta adds the credits of a repair-pass alloc delta to alloc,
// creating the accounts it does not hold yet.
func addAllocDelta(alloc conf.GenesisAlloc, d *replay.P1AllocDelta) error {
	for a, e := range d.Entries {
		if err := addBalance(alloc, a, e.Wei.ToBig()); err != nil {
			return err
		}
	}
	return nil
}

func countPrecreates(d *replay.P1AllocDelta) int {
	n := 0
	for _, e := range d.Entries {
		if e.Precreate {
			n++
		}
	}
	return n
}

// parseThresholdWei converts a decimal N value (1 N = 1e18 wei) to wei.
func parseThresholdWei(v string) (*big.Int, error) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(v))
	if !ok || r.Sign() < 0 {
		return nil, fmt.Errorf("--prelude-threshold %q: not a non-negative decimal", v)
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)))
	return new(big.Int).Div(r.Num(), r.Denom()), nil
}

// splitBalanceOnly removes the balance-only accounts (no code, no storage,
// no nonce) below threshold from alloc: zero balances are deleted, the
// others are returned as a delta (balance as wei, first block 0). Accounts
// with code, storage or a nonce and balance-only accounts at or above the
// threshold stay. It returns the delta, the number of deleted zero-balance
// accounts and the number of balance-only accounts kept.
func splitBalanceOnly(alloc conf.GenesisAlloc, threshold *big.Int, first map[types.Address]uint64) (*replay.P1AllocDelta, int, int, error) {
	moved := replay.NewP1AllocDelta()
	zeros, kept := 0, 0
	for a, acc := range alloc {
		if len(acc.Code) > 0 || len(acc.Storage) > 0 || acc.Nonce != 0 {
			continue
		}
		bal := new(big.Int)
		if strings.TrimSpace(acc.Balance) != "" {
			var ok bool
			if bal, ok = new(big.Int).SetString(strings.TrimSpace(acc.Balance), 0); !ok {
				return nil, 0, 0, fmt.Errorf("alloc %s: balance %q", a.Hex(), acc.Balance)
			}
		}
		switch {
		case bal.Sign() == 0:
			delete(alloc, a)
			zeros++
		case bal.Cmp(threshold) < 0:
			w, overflow := uint256.FromBig(bal)
			if overflow {
				return nil, 0, 0, fmt.Errorf("alloc %s: balance overflows 256 bits", a.Hex())
			}
			moved.Entries[a] = &replay.P1DeltaEntry{Address: a, Wei: *w, SourceBlock: first[a]}
			delete(alloc, a)
		default:
			kept++
		}
	}
	return moved, zeros, kept, nil
}

// parseReserveWei parses --funder-reserve (decimal wei); nil when empty.
func parseReserveWei(v string) (*big.Int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	r, ok := new(big.Int).SetString(v, 10)
	if !ok || r.Sign() <= 0 {
		return nil, fmt.Errorf("--funder-reserve %q: not a positive decimal wei amount", v)
	}
	return r, nil
}

// rewardDelta turns the summed source rewards into a reward delta carrying
// its source head.
func rewardDelta(prefund map[types.Address]*big.Int, sourceTo uint64, first map[types.Address]uint64) (*replay.P1AllocDelta, error) {
	d := replay.NewP1AllocDelta()
	d.SourceTo = sourceTo
	for a, amt := range prefund {
		w, overflow := uint256.FromBig(amt)
		if overflow {
			return nil, fmt.Errorf("reward of %s overflows 256 bits", a.Hex())
		}
		d.Entries[a] = &replay.P1DeltaEntry{Address: a, Wei: *w, SourceBlock: first[a]}
	}
	return d, nil
}

// newFunderKey writes a fresh secp256k1 key to path (mode 0600, never over
// an existing file) and returns its address. The key is never printed.
func newFunderKey(path string) (types.Address, error) {
	key, err := crypto.GenerateKey()
	if err != nil {
		return types.Address{}, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return types.Address{}, err
	}
	if _, err := f.WriteString(hex.EncodeToString(crypto.FromECDSA(key))); err != nil {
		f.Close()
		os.Remove(path)
		return types.Address{}, err
	}
	if err := f.Close(); err != nil {
		return types.Address{}, err
	}
	return crypto.PubkeyToAddress(key.PublicKey), nil
}

// preludeFunder returns the prelude funder's address and genesis balance
// (summed deltas plus the gas budget of replay.P1PreludeFunderBalance) and
// the number of transfers. Errors never quote key material.
func preludeFunder(deltaPaths []string, keyPath string, genesisBaseFee *uint256.Int) (types.Address, *big.Int, int, error) {
	key, err := crypto.LoadECDSA(keyPath)
	if err != nil {
		return types.Address{}, nil, 0, fmt.Errorf("--prelude-funder-key %s: not a 64-hex secp256k1 key", keyPath)
	}
	deltas := make([]*replay.P1AllocDelta, 0, len(deltaPaths))
	for _, p := range deltaPaths {
		d, err := replay.ReadP1AllocDelta(p)
		if err != nil {
			return types.Address{}, nil, 0, err
		}
		deltas = append(deltas, d)
	}
	funder := crypto.PubkeyToAddress(key.PublicKey)
	transfers := replay.P1PreludeTransfers(deltas...)
	for _, t := range transfers {
		if t.To == funder {
			return types.Address{}, nil, 0, fmt.Errorf("prelude funder %s is a delta address", funder.Hex())
		}
	}
	bal := replay.P1PreludeFunderBalance(transfers, replay.P1PreludeGasPerTx(), replay.P1PreludeMaxFee(genesisBaseFee))
	return funder, bal.ToBig(), len(transfers), nil
}

// addBalance credits amount to a in alloc, creating the account.
func addBalance(alloc conf.GenesisAlloc, a types.Address, amount *big.Int) error {
	acc := alloc[a]
	bal := new(big.Int)
	if strings.TrimSpace(acc.Balance) != "" {
		var ok bool
		if bal, ok = new(big.Int).SetString(strings.TrimSpace(acc.Balance), 0); !ok {
			return fmt.Errorf("alloc %s: balance %q", a.Hex(), acc.Balance)
		}
	}
	acc.Balance = bal.Add(bal, amount).String()
	alloc[a] = acc
	return nil
}

// hotstuffTiming is the slot interval and view timeouts a genesis carries.
type hotstuffTiming struct{ interval, base, max uint64 }

// applyTiming sets hotstuff.blockIntervalMs and, when non-zero, the view
// timeouts in the genesis hotstuff map, and returns the resulting values.
// The interval must be a whole number of seconds (replay-v2's sealer stamps
// whole-second slots) and the timeouts must satisfy 1 <= base <= max.
func applyTiming(hsm map[string]any, intervalMs, baseMs, maxMs uint64) (hotstuffTiming, error) {
	if intervalMs == 0 || intervalMs%1000 != 0 {
		return hotstuffTiming{}, fmt.Errorf("--block-interval-ms %d must be a positive whole number of seconds", intervalMs)
	}
	hsm["blockIntervalMs"] = intervalMs
	if baseMs != 0 {
		hsm["baseTimeoutMs"] = baseMs
	}
	if maxMs != 0 {
		hsm["maxTimeoutMs"] = maxMs
	}
	t := hotstuffTiming{interval: intervalMs, base: jsonUint(hsm["baseTimeoutMs"]), max: jsonUint(hsm["maxTimeoutMs"])}
	if t.base == 0 {
		return t, errors.New("hotstuff.baseTimeoutMs is missing or zero")
	}
	if t.max < t.base {
		return t, fmt.Errorf("hotstuff.maxTimeoutMs %d is below baseTimeoutMs %d", t.max, t.base)
	}
	return t, nil
}

// jsonUint reads a non-negative integer that came from JSON (float64) or
// was set here (uint64); anything else reads as 0.
func jsonUint(v any) uint64 {
	switch x := v.(type) {
	case uint64:
		return x
	case float64:
		if x >= 0 && x == float64(uint64(x)) {
			return uint64(x)
		}
	case json.Number:
		if n, err := x.Int64(); err == nil && n >= 0 {
			return uint64(n)
		}
	}
	return 0
}
