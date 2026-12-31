// Command replay-p1-genesis writes a profile-1 genesis for a replay of chain
// 94's blocks, on chain 94 or (--chain-id) on a throwaway chain.
//
// Without --validator-secrets-file it uses four published TEST validator
// keys (and writes them to --keys); without --pool-seed-file it keeps the
// chain-94 committee-pool seed, which is public. With the secret files the
// output genesis embeds the secret pool seed (committeePool.seedHex) and is
// itself secret: it is written mode 0600 and nothing secret is printed.
//
// The genesis holds the system contracts, the grant account and one funder.
// Every other coin of the source (genesis balances, block rewards, tips) is a
// transfer from the funder, listed in --funding-out with its block (lean.go).
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/internal"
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
	source := flag.String("source", "", "source chain datadir (read-only)")
	sourceTo := flag.Uint64("source-to", 0, "last source block to replay; the rewards are paid through it")
	gasFrom := flag.String("gas-from", "", "datadir of a chain replayed from this source (read-only), for the gas used in blocks the source holds no receipts of")
	payoutFile := flag.String("payout-file", "", "JSON list of the validators' payout addresses (0x-hex), in the order of the secrets; without it an address is the hash of the BLS key, whose balance nobody can spend")
	preludeKey := flag.String("prelude-funder-key", "", "secret secp256k1 key file (64 hex) of the funder; only its address enters the genesis")
	fundingOut := flag.String("funding-out", "", "write the funder's transfers here (public data; replay-v2 --p1-funding). The dev faucet's address and sum come from --std")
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
		"out": *out, "keys": *keysOut, "funding-out": *fundingOut,
	}))
	if *source == "" || *preludeKey == "" || *fundingOut == "" {
		must(errors.New("--source, --source-to, --prelude-funder-key and --funding-out are required"))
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
	if *payoutFile != "" {
		must(setPayouts(vals, *payoutFile))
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
	enc, err := json.Marshal(doc)
	must(err)
	g := new(conf.Genesis)
	must(json.Unmarshal(enc, g))
	alloc, err := writeLean(*fundingOut, *source, *gasFrom, *sourceTo, *preludeKey, internal.GenesisByChainName("mainnet").Alloc, src.Alloc[hardForkGrant], sg, g.Config)
	must(err)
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
	enc, err = json.MarshalIndent(doc, "", "  ")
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

// setPayouts replaces the validators' addresses with those of the file.
func setPayouts(vals []map[string]string, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("payout file: %w", err)
	}
	var list []types.Address
	if err := json.Unmarshal(raw, &list); err != nil {
		return fmt.Errorf("payout file: %w", err)
	}
	if len(list) != len(vals) {
		return fmt.Errorf("payout file: %d addresses for %d validators", len(list), len(vals))
	}
	refused := map[types.Address]string{{}: "is the zero address"}
	for _, v := range vals {
		refused[types.HexToAddress(v["address"])] = "is the hash of a BLS key: nobody can spend from it"
	}
	for i, a := range list {
		if why := refused[a]; why != "" {
			return fmt.Errorf("payout file: address %d, %s, %s", i, a.Hex(), why)
		}
		refused[a] = "is listed twice"
		vals[i]["address"] = a.Hex()
	}
	return nil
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

// hardForkGrant is the address the source chain gave a balance at block
// 7,601,200 without a transaction. A replay has no such rule: it stays in
// the alloc.
var hardForkGrant = types.HexToAddress("0x4f88c44eeb74fecf4ad37b95a6d81bcae0f3f091")

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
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
