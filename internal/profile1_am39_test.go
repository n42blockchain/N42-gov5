// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package internal

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params"
)

// AM39 test data: the gate-6 matrix geneses (pre-AM39, empty extraData) with
// the digests printed by n42-rs scripts/p1-config-digest.py, the mxa1 genesis
// with extraData = its digest, and refused variants of it.
const am39Dir = "testdata/profile1/am39"

type am39Expected struct {
	EncodingBytes int    `json:"encodingBytes"`
	ConfigDigest  string `json:"configDigest"`
}

func am39ReadJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// am39RawConfig returns the "config" object of a genesis file as a generic
// JSON tree (numbers kept as written).
func am39RawConfig(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var g map[string]any
	if err := dec.Decode(&g); err != nil {
		t.Fatal(err)
	}
	return g["config"].(map[string]any)
}

func am39Digest(t *testing.T, cfg map[string]any) (types.Hash, []byte, error) {
	t.Helper()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return params.Profile1ConfigDigestJSON(raw)
}

// TestAM39DigestMatchesReference: gov5's configDigest of every matrix genesis
// equals the reference script's, from the raw file, from the parsed config
// and from the stored (JSON round-tripped) config.
func TestAM39DigestMatchesReference(t *testing.T) {
	var expected map[string]am39Expected
	am39ReadJSON(t, filepath.Join(am39Dir, "expected_digests.json"), &expected)
	if len(expected) != 7 {
		t.Fatalf("%d expected digests, want the 7 matrix geneses", len(expected))
	}
	names := make([]string, 0, len(expected))
	for name := range expected {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		want := expected[name]
		g, err := loadProfile1Genesis(t, filepath.Join(am39Dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, enc, err := g.Profile1ConfigDigest()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		t.Logf("%s: encoding %d bytes, configDigest %s", name, len(enc), got.Hex())
		if got.Hex() != want.ConfigDigest || len(enc) != want.EncodingBytes {
			t.Errorf("%s: digest %s (%d bytes), reference %s (%d bytes)", name, got.Hex(), len(enc), want.ConfigDigest, want.EncodingBytes)
		}
		parsed, enc2, err := g.Config.Profile1ConfigDigest()
		if err != nil || parsed != got || !bytes.Equal(enc, enc2) {
			t.Errorf("%s: parsed-config digest %s (%v), raw %s", name, parsed.Hex(), err, got.Hex())
		}
		stored, err := json.Marshal(g.Config)
		if err != nil {
			t.Fatal(err)
		}
		var cfg params.ChainConfig
		if err := json.Unmarshal(stored, &cfg); err != nil {
			t.Fatal(err)
		}
		if d, _, err := params.NormalizeConsensus(&cfg).Profile1ConfigDigest(); err != nil || d != got {
			t.Errorf("%s: stored-config digest %s (%v), raw %s", name, d.Hex(), err, got.Hex())
		}
	}
}

// TestAM39StandardGenesisDigest: the raw and parsed digests of the §5
// standard genesis agree (it is regenerated with this extraData later).
func TestAM39StandardGenesisDigest(t *testing.T) {
	g, err := loadProfile1Genesis(t, filepath.Join(profile1Dir, profile1StandardFile))
	if err != nil {
		t.Fatal(err)
	}
	raw, enc, err := g.Profile1ConfigDigest()
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, err := g.Config.Profile1ConfigDigest()
	if err != nil || parsed != raw {
		t.Fatalf("parsed digest %s (%v), raw %s", parsed.Hex(), err, raw.Hex())
	}
	t.Logf("standard genesis: encoding %d bytes, configDigest %s", len(enc), raw.Hex())
}

// TestAM39NotationNormalised: a JSON number, a decimal string and a hex string
// of the same integer encode the same; another integer does not; a malformed
// integer refuses.
func TestAM39NotationNormalised(t *testing.T) {
	path := filepath.Join(am39Dir, "genesis-mxa1.json")
	base, _, err := am39Digest(t, am39RawConfig(t, path))
	if err != nil {
		t.Fatal(err)
	}
	hs := func(c map[string]any) map[string]any { return c["hotstuff"].(map[string]any) }
	same := map[string]func(map[string]any){
		"chainId decimal string":  func(c map[string]any) { c["chainId"] = "1144" },
		"chainId hex string":      func(c map[string]any) { c["chainId"] = "0x478" },
		"n42Profile string":       func(c map[string]any) { c["n42Profile"] = "0x1" },
		"fork hex zero":           func(c map[string]any) { c["osakaTime"] = "0x0" },
		"fork decimal zero":       func(c map[string]any) { c["londonBlock"] = "0" },
		"epochLength hex":         func(c map[string]any) { hs(c)["epochLength"] = "0x2a30" },
		"hex digits upper case":   func(c map[string]any) { hs(c)["epochLength"] = "0x2A30" },
		"ttd hex zero":            func(c map[string]any) { c["terminalTotalDifficulty"] = "0x0" },
		"gasLimit decimal string": func(c map[string]any) { hs(c)["gasLimit"] = "480000000" },
		"devBlockReward hex":      func(c map[string]any) { hs(c)["devBlockReward"] = "0xde0b6b3a7640000" },
		"poolSize string":         func(c map[string]any) { hs(c)["committeePool"].(map[string]any)["poolSize"] = "0x30d40" },
		"blob target hex": func(c map[string]any) {
			c["blobSchedule"].(map[string]any)["cancun"].(map[string]any)["target"] = "0x3"
		},
		"address mixed case":       func(c map[string]any) { hs(c)["devFaucetAddress"] = "0x42E9819036F61BF665D5F727E8C03121F12F586E" },
		"address without 0x":       func(c map[string]any) { hs(c)["devFaucetAddress"] = "42e9819036f61bF665D5f727E8C03121f12f586e" },
		"object key order (no-op)": func(c map[string]any) {},
	}
	for name, mutate := range same {
		c := am39RawConfig(t, path)
		mutate(c)
		got, _, err := am39Digest(t, c)
		if err != nil || got != base {
			t.Errorf("%s: digest %s (%v), want %s", name, got.Hex(), err, base.Hex())
		}
	}
	differ := map[string]func(map[string]any){
		"number at 2^53-1": func(c map[string]any) {
			hs(c)["committeePool"].(map[string]any)["rampBlocks"] = json.Number("9007199254740991")
		},
		"chainId":         func(c map[string]any) { c["chainId"] = "0x479" },
		"epochLength":     func(c map[string]any) { hs(c)["epochLength"] = 10801 },
		"validator order": func(c map[string]any) { v := hs(c)["validators"].([]any); v[0], v[1] = v[1], v[0] },
		"ttd passed":      func(c map[string]any) { c["terminalTotalDifficultyPassed"] = false },
		"stateScheme":     func(c map[string]any) { c["stateScheme"] = "jmt" },
		"devBlockReward":  func(c map[string]any) { hs(c)["devBlockReward"] = "2000000000000000000" },
		"committeePool seed": func(c map[string]any) {
			hs(c)["committeePool"].(map[string]any)["seedHex"] = "0x" + strings.Repeat("02", 32)
		},
		"blob baseFeeFraction": func(c map[string]any) {
			c["blobSchedule"].(map[string]any)["osaka"].(map[string]any)["baseFeeUpdateFraction"] = 1
		},
	}
	for name, mutate := range differ {
		c := am39RawConfig(t, path)
		mutate(c)
		got, _, err := am39Digest(t, c)
		if err != nil || got == base {
			t.Errorf("%s: digest %s (%v), want a different digest", name, got.Hex(), err)
		}
	}
	refused := map[string]func(map[string]any){
		"leading zero decimal": func(c map[string]any) { c["chainId"] = "01144" },
		"double zero":          func(c map[string]any) { c["chainId"] = "00" },
		"hex leading zero":     func(c map[string]any) { c["terminalTotalDifficulty"] = "0x00" },
		"upper hex prefix":     func(c map[string]any) { c["chainId"] = "0X478" },
		"plus sign":            func(c map[string]any) { c["chainId"] = "+1144" },
		"whitespace":           func(c map[string]any) { c["chainId"] = " 1144" },
		"number 2^53": func(c map[string]any) {
			hs(c)["committeePool"].(map[string]any)["rampBlocks"] = json.Number("9007199254740992")
		},
		"reward number literal":      func(c map[string]any) { hs(c)["devBlockReward"] = json.Number("1000000000000000000") },
		"case-variant key":           func(c map[string]any) { hs(c)["EpochLength"] = hs(c)["epochLength"]; delete(hs(c), "epochLength") },
		"case-variant key alongside": func(c map[string]any) { c["ChainId"] = 1144 },
		"negative":                   func(c map[string]any) { c["chainId"] = json.Number("-1") },
		"fraction":                   func(c map[string]any) { hs(c)["epochLength"] = json.Number("10800.0") },
		"exponent":                   func(c map[string]any) { hs(c)["epochLength"] = json.Number("1e4") },
		"u64 overflow":               func(c map[string]any) { hs(c)["gasLimit"] = "0x10000000000000000" },
		"u8 overflow":                func(c map[string]any) { c["n42Profile"] = 256 },
		"empty hex":                  func(c map[string]any) { c["chainId"] = "0x" },
		"bool as string":             func(c map[string]any) { c["terminalTotalDifficultyPassed"] = "true" },
		"short address":              func(c map[string]any) { hs(c)["devFaucetAddress"] = "0x42e9" },
		"short blsKey":               func(c map[string]any) { hs(c)["validators"].([]any)[0].(map[string]any)["blsKey"] = "0xafd0" },
		"short seed":                 func(c map[string]any) { hs(c)["committeePool"].(map[string]any)["seedHex"] = "0x01" },
		"non-ASCII consensus":        func(c map[string]any) { c["consensus"] = "hotstüff" },
		"extra blob key": func(c map[string]any) {
			c["blobSchedule"].(map[string]any)["bpo1"] = map[string]any{"target": 1, "max": 2, "baseFeeUpdateFraction": 3}
		},
	}
	for name, mutate := range refused {
		c := am39RawConfig(t, path)
		mutate(c)
		if got, _, err := am39Digest(t, c); err == nil {
			t.Errorf("%s: accepted with digest %s, want a refusal", name, got.Hex())
		}
	}
}

// TestAM39MissingFieldRefused: omitting (or nulling) any field of the AM39
// table refuses the config before a digest is computed, naming the field.
func TestAM39MissingFieldRefused(t *testing.T) {
	path := filepath.Join(am39Dir, "genesis-mxa1.json")
	type field struct {
		name   string
		remove func(c map[string]any)
	}
	var fields []field
	top := []string{
		"chainId", "n42Profile", "homesteadBlock", "eip150Block", "eip155Block", "eip158Block",
		"byzantiumBlock", "constantinopleBlock", "petersburgBlock", "istanbulBlock", "berlinBlock",
		"londonBlock", "mergeNetsplitBlock", "terminalTotalDifficulty", "terminalTotalDifficultyPassed",
		"shanghaiTime", "cancunTime", "pragueTime", "osakaTime", "amsterdamTime", "blobSchedule",
		"consensus", "stateScheme", "hotstuff",
	}
	for _, k := range top {
		k := k
		fields = append(fields, field{k, func(c map[string]any) { delete(c, k) }})
	}
	for _, k := range []string{"validators", "leaderTenure", "baseTimeoutMs", "maxTimeoutMs", "blockIntervalMs",
		"epochLength", "deferredExecutionDepth", "gasLimit", "maxBlockBytes", "committeePool",
		"devBlockReward", "devFaucetAddress"} {
		k := k
		fields = append(fields, field{"hotstuff." + k, func(c map[string]any) { delete(c["hotstuff"].(map[string]any), k) }})
	}
	for _, k := range []string{"seedHex", "poolSize", "committeeSize", "rampBlocks"} {
		k := k
		fields = append(fields, field{"hotstuff.committeePool." + k, func(c map[string]any) {
			delete(c["hotstuff"].(map[string]any)["committeePool"].(map[string]any), k)
		}})
	}
	for _, fork := range []string{"cancun", "prague", "osaka"} {
		fork := fork
		fields = append(fields, field{"blobSchedule." + fork, func(c map[string]any) { delete(c["blobSchedule"].(map[string]any), fork) }})
		for _, k := range []string{"target", "max", "baseFeeUpdateFraction"} {
			k := k
			fields = append(fields, field{"blobSchedule." + fork + "." + k, func(c map[string]any) {
				delete(c["blobSchedule"].(map[string]any)[fork].(map[string]any), k)
			}})
		}
	}
	for _, k := range []string{"address", "blsKey"} {
		k := k
		fields = append(fields, field{"hotstuff.validators[2]." + k, func(c map[string]any) {
			delete(c["hotstuff"].(map[string]any)["validators"].([]any)[2].(map[string]any), k)
		}})
	}
	for _, f := range fields {
		c := am39RawConfig(t, path)
		f.remove(c)
		_, _, err := am39Digest(t, c)
		want := "refused: missing " + f.name
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("without %s: error %v, want %q", f.name, err, want)
		}
	}
	// An explicit null is not a value either.
	c := am39RawConfig(t, path)
	c["osakaTime"] = nil
	if _, _, err := am39Digest(t, c); err == nil || !strings.Contains(err.Error(), "refused: missing osakaTime") {
		t.Errorf("null osakaTime: error %v", err)
	}
	// The parsed config refuses an unset fork time the same way.
	g, err := loadProfile1Genesis(t, path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := *g.Config
	cfg.OsakaTime = nil
	if _, _, err := cfg.Profile1ConfigDigest(); err == nil || !strings.Contains(err.Error(), "refused: missing osakaTime") {
		t.Errorf("parsed config without osakaTime: error %v", err)
	}
}

// am39InitGenesis reads a genesis as init does: parse (P4 first), then the
// AM39 extraData check.
func am39InitGenesis(t *testing.T, path string) (*conf.Genesis, error) {
	t.Helper()
	g, err := loadProfile1Genesis(t, path)
	if err != nil {
		return nil, err
	}
	return g, g.CheckProfile1ConfigDigest()
}

// TestAM39RefusedGeneses: every refused variant of the mxa1 genesis is
// refused with the expected reason; the pre-AM39 matrix geneses (empty
// extraData) are refused at init too.
func TestAM39RefusedGeneses(t *testing.T) {
	dir := filepath.Join(am39Dir, "refused")
	var expected map[string]string
	am39ReadJSON(t, filepath.Join(dir, "expected_errors.json"), &expected)
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files)-1 != len(expected) {
		t.Fatalf("%d refused geneses, %d expectations", len(files)-1, len(expected))
	}
	for name, want := range expected {
		_, err := am39InitGenesis(t, filepath.Join(dir, name))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", name, err, want)
		}
	}
	pre, err := filepath.Glob(filepath.Join(am39Dir, "genesis-mx*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range pre {
		if strings.HasSuffix(f, "-am39.json") {
			continue
		}
		if _, err := am39InitGenesis(t, f); err == nil || !strings.Contains(err.Error(), "got 0 bytes") {
			t.Errorf("%s (empty extraData): error %v, want an AM39 refusal", filepath.Base(f), err)
		}
	}
}

// TestAM39CorrectGenesisInits: mxa1 with extraData = its digest passes, its
// header carries the digest and its hash moves from the pre-AM39 hash by
// exactly that extraData. A legacy chain is not checked.
func TestAM39CorrectGenesisInits(t *testing.T) {
	g, err := am39InitGenesis(t, filepath.Join(am39Dir, "genesis-mxa1-am39.json"))
	if err != nil {
		t.Fatalf("AM39 genesis refused: %v", err)
	}
	digest, _, err := g.Profile1ConfigDigest()
	if err != nil {
		t.Fatal(err)
	}
	blk, _, err := (&GenesisBlock{GenesisConfig: g}).ToBlock()
	if err != nil {
		t.Fatal(err)
	}
	// Cross-client pin: n42-rs (feat/am39-config-digest 964a3edf6) computes the same hash.
	if got, want := blk.Hash().Hex(), "0xc9fbc5b65a59f60c2f814fd6c2fda63bdef50db70149a9658f2da863bbe3ab01"; got != want {
		t.Fatalf("mxa1-am39 genesis hash %s, want %s (n42-rs)", got, want)
	}
	head := blk.Header().(*block.Header)
	if !bytes.Equal(head.Extra, digest[:]) {
		t.Fatalf("genesis header extra %x, want configDigest %s", head.Extra, digest.Hex())
	}

	pre, err := loadProfile1Genesis(t, filepath.Join(am39Dir, "genesis-mxa1.json"))
	if err != nil {
		t.Fatal(err)
	}
	preBlk, _, err := (&GenesisBlock{GenesisConfig: pre}).ToBlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("mxa1 genesis hash: pre-AM39 %s, AM39 %s", preBlk.Hash().Hex(), blk.Hash().Hex())
	if preBlk.Hash() == blk.Hash() {
		t.Fatal("genesis hash did not change with the configDigest")
	}
	moved := block.CopyHeader(preBlk.Header().(*block.Header))
	moved.Extra = digest[:]
	if moved.Hash() != blk.Hash() {
		t.Fatalf("pre-AM39 header with extraData = digest hashes to %s, want %s", moved.Hash().Hex(), blk.Hash().Hex())
	}

	legacy, err := loadProfile1Genesis(t, filepath.Join("testdata", "glamsterdam_native", "n42_devnet_mobileanchor.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.CheckProfile1ConfigDigest(); err != nil {
		t.Fatalf("legacy genesis checked against AM39: %v", err)
	}
}
