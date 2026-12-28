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
//
// Profile-1 configDigest (standard amendment AM39, version 1): the consensus
// configuration is bound into the genesis hash through genesis extraData =
// keccak256("N42P1CFG" || version || fields). The reference encoding is
// n42-rs scripts/p1-config-digest.py.

package params

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"

	"github.com/holiman/uint256"
	"golang.org/x/crypto/sha3"

	"github.com/n42blockchain/N42/common/types"
)

// Profile1ConfigDigestVersion is the configDigest encoding version of a config
// without pqTxBlock (AM39). With the key the version is one higher and the
// height follows as the last 8 bytes (standard PQ-1, amendment 1).
const Profile1ConfigDigestVersion = 1

// Profile1ConfigDigestMagic prefixes the configDigest pre-image.
const Profile1ConfigDigestMagic = "N42P1CFG"

// The AM39 field table, in encoding order.
var (
	profile1DigestForkBlocks = []string{
		"homesteadBlock", "eip150Block", "eip155Block", "eip158Block", "byzantiumBlock",
		"constantinopleBlock", "petersburgBlock", "istanbulBlock", "berlinBlock", "londonBlock",
		"mergeNetsplitBlock",
	}
	profile1DigestForkTimes = []string{"shanghaiTime", "cancunTime", "pragueTime", "osakaTime", "amsterdamTime"}
	profile1DigestBlobForks = []string{"cancun", "prague", "osaka"}
	profile1DigestBlobKeys  = []string{"target", "max", "baseFeeUpdateFraction"}
	profile1DigestConfig    = append(append(append([]string{"chainId", "n42Profile"}, profile1DigestForkBlocks...),
		"terminalTotalDifficulty", "terminalTotalDifficultyPassed"), append(append([]string(nil), profile1DigestForkTimes...),
		"blobSchedule", "consensus", "stateScheme", "hotstuff")...)
	profile1DigestHotStuffUints = []string{
		"leaderTenure", "baseTimeoutMs", "maxTimeoutMs", "blockIntervalMs",
		"epochLength", "deferredExecutionDepth", "gasLimit", "maxBlockBytes",
	}
	profile1DigestHotStuff = append(append([]string{"validators"}, profile1DigestHotStuffUints...),
		"committeePool", "devBlockReward", "devFaucetAddress")
	profile1DigestPoolUints = []string{"poolSize", "committeeSize", "rampBlocks"}
	profile1DigestPool      = append([]string{"seedHex"}, profile1DigestPoolUints...)
)

// profile1DigestValidator is one hotstuff.validators entry as encoded.
type profile1DigestValidator struct {
	address [20]byte
	blsKey  [48]byte
}

// profile1DigestFields holds the values of the AM39 field table.
type profile1DigestFields struct {
	chainID       uint64
	profile       uint8
	forkBlocks    [11]uint64
	ttd           *uint256.Int
	ttdPassed     bool
	forkTimes     [5]uint64
	blobs         [3][3]uint64
	consensus     string
	stateScheme   string
	validators    []profile1DigestValidator
	hotstuff      [8]uint64
	seed          [32]byte
	pool          [3]uint64
	reward        *uint256.Int
	faucetAddress [20]byte
	pqTxBlock     *uint64
}

// encode returns the configDigest pre-image.
func (f *profile1DigestFields) encode() []byte {
	var b bytes.Buffer
	u64 := func(v uint64) {
		var w [8]byte
		for i := 7; i >= 0; i-- {
			w[i] = byte(v)
			v >>= 8
		}
		b.Write(w[:])
	}
	u256 := func(v *uint256.Int) {
		w := v.Bytes32()
		b.Write(w[:])
	}
	text := func(s string) {
		b.WriteByte(byte(len(s)))
		b.WriteString(s)
	}
	b.WriteString(Profile1ConfigDigestMagic)
	if f.pqTxBlock == nil {
		b.WriteByte(Profile1ConfigDigestVersion)
	} else {
		b.WriteByte(Profile1ConfigDigestVersion + 1)
	}
	u64(f.chainID)
	b.WriteByte(f.profile)
	for _, v := range f.forkBlocks {
		u64(v)
	}
	u256(f.ttd)
	if f.ttdPassed {
		b.WriteByte(1)
	} else {
		b.WriteByte(0)
	}
	for _, v := range f.forkTimes {
		u64(v)
	}
	for _, e := range f.blobs {
		for _, v := range e {
			u64(v)
		}
	}
	text(f.consensus)
	text(f.stateScheme)
	b.WriteByte(byte(len(f.validators) >> 8))
	b.WriteByte(byte(len(f.validators)))
	for _, v := range f.validators {
		b.Write(v.address[:])
		b.Write(v.blsKey[:])
	}
	for _, v := range f.hotstuff {
		u64(v)
	}
	b.Write(f.seed[:])
	for _, v := range f.pool {
		u64(v)
	}
	u256(f.reward)
	b.Write(f.faucetAddress[:])
	if f.pqTxBlock != nil {
		u64(*f.pqTxBlock)
	}
	return b.Bytes()
}

func profile1Digest(f *profile1DigestFields) (types.Hash, []byte) {
	enc := f.encode()
	h := sha3.NewLegacyKeccak256()
	h.Write(enc)
	var out types.Hash
	h.Sum(out[:0])
	return out, enc
}

// Profile1ConfigDigestJSON computes the AM39 configDigest from the raw genesis
// "config" object, with no client default applied: every field of the AM39
// table must be present explicitly (a missing or null one refuses the config
// before anything is encoded). Integers may be written as a JSON number, a
// decimal string or a 0x hex string; the same integer encodes the same. It
// returns the digest and its pre-image.
func Profile1ConfigDigestJSON(rawConfig []byte) (types.Hash, []byte, error) {
	// Key and literal rules over the config subtree (duplicate keys, case
	// variants, number literals above 2^53-1), before any decoding.
	dec := json.NewDecoder(bytes.NewReader(rawConfig))
	dec.UseNumber()
	if err := profile1ScanValue(dec, "config"); err != nil {
		return types.Hash{}, nil, err
	}
	cfg, err := decodeStrictObject(rawConfig, "config")
	if err != nil {
		return types.Hash{}, nil, err
	}
	var hs, pool, blobs map[string]json.RawMessage
	if present(cfg, "hotstuff") {
		if hs, err = decodeStrictObject(cfg["hotstuff"], "config.hotstuff"); err != nil {
			return types.Hash{}, nil, err
		}
		if present(hs, "committeePool") {
			if pool, err = decodeStrictObject(hs["committeePool"], "config.hotstuff.committeePool"); err != nil {
				return types.Hash{}, nil, err
			}
		}
	}
	if present(cfg, "blobSchedule") {
		if blobs, err = decodeStrictObject(cfg["blobSchedule"], "config.blobSchedule"); err != nil {
			return types.Hash{}, nil, err
		}
	}

	// Presence first, over the whole table (AM39: refused before any digest).
	var missing []string
	for _, k := range profile1DigestConfig {
		if !present(cfg, k) {
			missing = append(missing, k)
		}
	}
	for _, k := range profile1DigestHotStuff {
		if hs != nil && !present(hs, k) {
			missing = append(missing, "hotstuff."+k)
		}
	}
	for _, k := range profile1DigestPool {
		if pool != nil && !present(pool, k) {
			missing = append(missing, "hotstuff.committeePool."+k)
		}
	}
	entries := make([]map[string]json.RawMessage, len(profile1DigestBlobForks))
	if blobs != nil {
		for k := range blobs {
			if !containsString(profile1DigestBlobForks, k) {
				return types.Hash{}, nil, fmt.Errorf("config.blobSchedule: key %q refused: exactly %s (AM39)", k, strings.Join(profile1DigestBlobForks, ", "))
			}
		}
		for i, fork := range profile1DigestBlobForks {
			if !present(blobs, fork) {
				missing = append(missing, "blobSchedule."+fork)
				continue
			}
			if entries[i], err = decodeStrictObject(blobs[fork], "config.blobSchedule."+fork); err != nil {
				return types.Hash{}, nil, err
			}
			for _, k := range profile1DigestBlobKeys {
				if !present(entries[i], k) {
					missing = append(missing, "blobSchedule."+fork+"."+k)
				}
			}
		}
	}
	if len(missing) > 0 {
		return types.Hash{}, nil, fmt.Errorf("refused: missing %s (AM39: every config field is explicit)", strings.Join(missing, ", "))
	}

	var f profile1DigestFields
	var errs []error
	num := func(raw json.RawMessage, where string, bits int) uint64 {
		v, err := profile1JSONUint(raw, bits)
		if err != nil {
			errs = append(errs, fmt.Errorf("config.%s: %w", where, err))
			return 0
		}
		return v.Uint64()
	}
	big256 := func(raw json.RawMessage, where string) *uint256.Int {
		v, err := profile1JSONUint(raw, 256)
		if err != nil {
			errs = append(errs, fmt.Errorf("config.%s: %w", where, err))
			return new(uint256.Int)
		}
		out, _ := uint256.FromBig(v)
		return out
	}
	str := func(raw json.RawMessage, where string) string {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			errs = append(errs, fmt.Errorf("config.%s must be a string", where))
			return ""
		}
		if len(s) > 255 || !isASCII(s) {
			errs = append(errs, fmt.Errorf("config.%s must be ASCII of at most 255 bytes", where))
		}
		return s
	}
	fixed := func(raw json.RawMessage, where string, dst []byte) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			errs = append(errs, fmt.Errorf("config.%s must be a hex string", where))
			return
		}
		b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
		if err != nil || len(b) != len(dst) {
			errs = append(errs, fmt.Errorf("config.%s: %q is not %d bytes of hex", where, s, len(dst)))
			return
		}
		copy(dst, b)
	}

	f.chainID = num(cfg["chainId"], "chainId", 64)
	f.profile = uint8(num(cfg["n42Profile"], "n42Profile", 8))
	for i, k := range profile1DigestForkBlocks {
		f.forkBlocks[i] = num(cfg[k], k, 64)
	}
	f.ttd = big256(cfg["terminalTotalDifficulty"], "terminalTotalDifficulty")
	switch s := string(bytes.TrimSpace(cfg["terminalTotalDifficultyPassed"])); s {
	case "true":
		f.ttdPassed = true
	case "false":
	default:
		errs = append(errs, fmt.Errorf("config.terminalTotalDifficultyPassed must be a JSON bool, got %s", s))
	}
	for i, k := range profile1DigestForkTimes {
		f.forkTimes[i] = num(cfg[k], k, 64)
	}
	for i, fork := range profile1DigestBlobForks {
		for j, k := range profile1DigestBlobKeys {
			f.blobs[i][j] = num(entries[i][k], "blobSchedule."+fork+"."+k, 64)
		}
	}
	f.consensus = str(cfg["consensus"], "consensus")
	f.stateScheme = str(cfg["stateScheme"], "stateScheme")
	var validators []json.RawMessage
	if err := json.Unmarshal(hs["validators"], &validators); err != nil {
		return types.Hash{}, nil, fmt.Errorf("config.hotstuff.validators must be an array: %w", err)
	}
	if len(validators) > 0xffff {
		return types.Hash{}, nil, fmt.Errorf("config.hotstuff.validators: %d entries exceed a u16 count", len(validators))
	}
	f.validators = make([]profile1DigestValidator, len(validators))
	for i, v := range validators {
		where := fmt.Sprintf("hotstuff.validators[%d]", i)
		obj, err := decodeStrictObject(v, "config."+where)
		if err != nil {
			return types.Hash{}, nil, err
		}
		for _, k := range profile1ValidatorKeys {
			if !present(obj, k) {
				return types.Hash{}, nil, fmt.Errorf("refused: missing %s.%s (AM39: every config field is explicit)", where, k)
			}
		}
		fixed(obj["address"], where+".address", f.validators[i].address[:])
		fixed(obj["blsKey"], where+".blsKey", f.validators[i].blsKey[:])
	}
	for i, k := range profile1DigestHotStuffUints {
		f.hotstuff[i] = num(hs[k], "hotstuff."+k, 64)
	}
	fixed(pool["seedHex"], "hotstuff.committeePool.seedHex", f.seed[:])
	for i, k := range profile1DigestPoolUints {
		f.pool[i] = num(pool[k], "hotstuff.committeePool."+k, 64)
	}
	f.reward = big256(hs["devBlockReward"], "hotstuff.devBlockReward")
	fixed(hs["devFaucetAddress"], "hotstuff.devFaucetAddress", f.faucetAddress[:])
	if raw, ok := cfg["pqTxBlock"]; ok {
		if v := bytes.TrimSpace(raw); len(v) > 0 && v[0] == '"' {
			errs = append(errs, fmt.Errorf("config.pqTxBlock must be a JSON number, got %s", v))
		}
		n := num(raw, "pqTxBlock", 64)
		f.pqTxBlock = &n
	}
	if err := errors.Join(errs...); err != nil {
		return types.Hash{}, nil, err
	}
	d, enc := profile1Digest(&f)
	return d, enc, nil
}

// Profile1ConfigDigest computes the AM39 configDigest from a parsed config,
// the copy a node reads back from its database on every start. A field the
// table names that the config does not hold refuses it, as in
// Profile1ConfigDigestJSON.
func (c *ChainConfig) Profile1ConfigDigest() (types.Hash, []byte, error) {
	if c == nil {
		return types.Hash{}, nil, errors.New("missing chain config")
	}
	var f profile1DigestFields
	var missing []string
	bigU := func(v *big.Int, name string) *big.Int {
		if v == nil {
			missing = append(missing, name)
			return new(big.Int)
		}
		return v
	}
	var errs []error
	u64 := func(v *big.Int, name string) uint64 {
		v = bigU(v, name)
		if v.Sign() < 0 || !v.IsUint64() {
			errs = append(errs, fmt.Errorf("config.%s %v does not fit a u64", name, v))
		}
		return v.Uint64()
	}
	if c.ChainID != nil {
		f.chainID = u64(c.ChainID, "chainId")
	} else {
		missing = append(missing, "chainId")
	}
	if c.N42Profile > 0xff {
		errs = append(errs, fmt.Errorf("config.n42Profile %d does not fit a u8", c.N42Profile))
	}
	f.profile = uint8(c.N42Profile)
	// eip158Block has no ChainConfig field (gov5 reads EIP-158 from
	// eip155Block), so the parsed config cannot carry it. P4 admits only the
	// JSON number 0 for it on profile 1 (ValidateProfile1ConfigJSON), and the
	// raw-file digest checked at init encoded that 0, so 0 is its value here.
	eip158Block := new(big.Int)
	forkBlocks := []*big.Int{
		c.HomesteadBlock, c.TangerineWhistleBlock, c.SpuriousDragonBlock, eip158Block,
		c.ByzantiumBlock, c.ConstantinopleBlock, c.PetersburgBlock, c.IstanbulBlock,
		c.BerlinBlock, c.LondonBlock, c.MergeNetsplitBlock,
	}
	for i, v := range forkBlocks {
		f.forkBlocks[i] = u64(v, profile1DigestForkBlocks[i])
	}
	ttd := bigU(c.TerminalTotalDifficulty, "terminalTotalDifficulty")
	if v, overflow := uint256.FromBig(ttd); overflow || ttd.Sign() < 0 {
		errs = append(errs, fmt.Errorf("config.terminalTotalDifficulty %v does not fit a u256", ttd))
	} else {
		f.ttd = v
	}
	f.ttdPassed = c.TerminalTotalDifficultyPassed
	for i, v := range []*big.Int{c.ShanghaiTime, c.CancunTime, c.PragueTime, c.OsakaTime, c.AmsterdamTime} {
		f.forkTimes[i] = u64(v, profile1DigestForkTimes[i])
	}
	if bs := c.BlobSchedule; bs == nil {
		missing = append(missing, "blobSchedule")
	} else {
		if bs.BPO1 != nil || bs.BPO2 != nil || bs.BPO3 != nil || bs.BPO4 != nil || bs.BPO5 != nil || bs.Amsterdam != nil {
			errs = append(errs, fmt.Errorf("config.blobSchedule: exactly %s (AM39)", strings.Join(profile1DigestBlobForks, ", ")))
		}
		for i, e := range []*BlobConfig{bs.Cancun, bs.Prague, bs.Osaka} {
			fork := profile1DigestBlobForks[i]
			if e == nil {
				missing = append(missing, "blobSchedule."+fork)
				continue
			}
			for j, v := range []*uint64{e.Target, e.Max, e.BaseFeeUpdateFraction} {
				if v == nil {
					missing = append(missing, "blobSchedule."+fork+"."+profile1DigestBlobKeys[j])
					continue
				}
				f.blobs[i][j] = *v
			}
		}
	}
	f.consensus = string(c.Consensus)
	f.stateScheme = c.StateScheme
	for _, s := range []string{f.consensus, f.stateScheme} {
		if len(s) > 255 || !isASCII(s) {
			errs = append(errs, fmt.Errorf("config string %q must be ASCII of at most 255 bytes", s))
		}
	}
	if c.PQTxBlock != nil {
		n := u64(c.PQTxBlock, "pqTxBlock")
		f.pqTxBlock = &n
	}
	h := c.HotStuff
	if h == nil {
		missing = append(missing, "hotstuff")
	} else {
		if len(h.Validators) > 0xffff {
			errs = append(errs, fmt.Errorf("config.hotstuff.validators: %d entries exceed a u16 count", len(h.Validators)))
		}
		f.validators = make([]profile1DigestValidator, len(h.Validators))
		for i, v := range h.Validators {
			if err := fixedHexInto(v.Address, f.validators[i].address[:]); err != nil {
				errs = append(errs, fmt.Errorf("config.hotstuff.validators[%d].address: %w", i, err))
			}
			if err := fixedHexInto(v.BLSKey, f.validators[i].blsKey[:]); err != nil {
				errs = append(errs, fmt.Errorf("config.hotstuff.validators[%d].blsKey: %w", i, err))
			}
		}
		f.hotstuff = [8]uint64{h.LeaderTenure, h.BaseTimeoutMs, h.MaxTimeoutMs, h.BlockIntervalMs,
			h.EpochLength, h.DeferredExecutionDepth, h.GasLimit, h.MaxBlockBytes}
		if cp := h.CommitteePool; cp == nil {
			missing = append(missing, "hotstuff.committeePool")
		} else {
			if err := fixedHexInto(cp.SeedHex, f.seed[:]); err != nil {
				errs = append(errs, fmt.Errorf("config.hotstuff.committeePool.seedHex: %w", err))
			}
			if cp.PoolSize < 0 || cp.CommitteeSize < 0 {
				errs = append(errs, errors.New("config.hotstuff.committeePool: negative size"))
			}
			f.pool = [3]uint64{uint64(cp.PoolSize), uint64(cp.CommitteeSize), cp.RampBlocks} // #nosec G115 -- checked non-negative above
		}
		f.reward = h.DevBlockReward.Amount()
		if h.DevFaucetAddress == nil {
			missing = append(missing, "hotstuff.devFaucetAddress")
		} else {
			f.faucetAddress = *h.DevFaucetAddress
		}
	}
	if len(missing) > 0 {
		return types.Hash{}, nil, fmt.Errorf("refused: missing %s (AM39: every config field is explicit)", strings.Join(missing, ", "))
	}
	if err := errors.Join(errs...); err != nil {
		return types.Hash{}, nil, err
	}
	d, enc := profile1Digest(&f)
	return d, enc, nil
}

// CheckProfile1ExtraData refuses a Profile-1 genesis extraData that is not
// exactly the 32-byte configDigest (AM39): empty, another length or another
// value.
func CheckProfile1ExtraData(extra []byte, digest types.Hash) error {
	if len(extra) != types.HashLength {
		return fmt.Errorf("profile 1: genesis extraData must be the 32-byte configDigest %s (AM39), got %d bytes", digest.Hex(), len(extra))
	}
	if !bytes.Equal(extra, digest[:]) {
		return fmt.Errorf("profile 1: genesis extraData 0x%x is not the configDigest %s of this config (AM39)", extra, digest.Hex())
	}
	return nil
}

// Profile1MaxJSONNumber is the largest JSON number literal a Profile-1
// genesis may hold (AM39 integer rule 2): 2^53-1, above which common JSON
// parsers round through float64. Larger values must be strings.
const Profile1MaxJSONNumber = 1<<53 - 1

// profile1JSONUint reads a non-negative integer of at most bits bits in the
// AM39 canonical forms: a JSON number literal up to 2^53-1, a decimal string
// ("0" or digits without a leading zero) or a hex string (lowercase "0x",
// at least one digit, no leading zero; the digits themselves in any case).
func profile1JSONUint(raw json.RawMessage, bits int) (*big.Int, error) {
	v := bytes.TrimSpace(raw)
	var (
		n  *big.Int
		ok bool
	)
	if len(v) > 0 && v[0] == '"' {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return nil, err
		}
		switch {
		case strings.HasPrefix(s, "0x"):
			if canonicalDigits(s[2:], 16) {
				n, ok = new(big.Int).SetString(s[2:], 16)
			}
		case canonicalDigits(s, 10):
			n, ok = new(big.Int).SetString(s, 10)
		}
		if !ok {
			return nil, fmt.Errorf("string integer %s is not canonical: decimal \"0\" or digits without a leading zero, or lowercase 0x hex without a leading zero (AM39)", v)
		}
	} else {
		if canonicalDigits(string(v), 10) {
			n, ok = new(big.Int).SetString(string(v), 10)
		}
		if !ok {
			return nil, fmt.Errorf("%s is not a non-negative integer (AM39)", v)
		}
		if n.Cmp(big.NewInt(Profile1MaxJSONNumber)) > 0 {
			return nil, fmt.Errorf("JSON number %s exceeds 2^53-1; write it as a string (AM39)", v)
		}
	}
	if n.BitLen() > bits {
		return nil, fmt.Errorf("%s does not fit %d bits", v, bits)
	}
	return n, nil
}

// canonicalDigits reports whether s is "0" or a non-empty digit string in
// the base without a leading zero.
func canonicalDigits(s string, base int) bool {
	return isDigits(s, base) && (s == "0" || s[0] != '0')
}

func fixedHexInto(s string, dst []byte) error {
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil || len(b) != len(dst) {
		return fmt.Errorf("%q is not %d bytes of hex", s, len(dst))
	}
	copy(dst, b)
	return nil
}

// present reports whether obj holds key with a non-null value.
func present(obj map[string]json.RawMessage, key string) bool {
	v, ok := obj[key]
	return ok && !bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func isDigits(s string, base int) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
		case base == 16 && (c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'):
		default:
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// profile1GenesisTopKeys are the top-level genesis keys gov5 reads.
var profile1GenesisTopKeys = []string{
	"config", "nonce", "timestamp", "extraData", "gasLimit", "difficulty", "mixHash", "coinbase",
	"stateRoot", "transactionsTrie", "receiptTrie", "hash", "miners", "alloc", "number", "gasUsed",
	"parentHash", "baseFeePerGas", "blobGasUsed", "excessBlobGas", "slotNumber",
}

// profile1SpecKeys returns the key names the specification gives the object
// at path, for the case-variant rule; nil where the keys are data (alloc
// addresses, storage slots).
func profile1SpecKeys(path string) []string {
	switch path {
	case "":
		return profile1GenesisTopKeys
	case "config":
		return append(append([]string(nil), profile1ConfigKeys...), profile1ConfigOptionalKeys...)
	case "config.hotstuff":
		return profile1HotStuffKeys
	case "config.hotstuff.committeePool":
		return profile1CommitteePoolKeys
	case "config.hotstuff.validators[]":
		return profile1ValidatorKeys
	case "config.blobSchedule":
		return profile1DigestBlobForks
	case "config.blobSchedule.cancun", "config.blobSchedule.prague", "config.blobSchedule.osaka":
		return profile1DigestBlobKeys
	case "alloc.*":
		return []string{"balance", "code", "storage", "nonce"}
	}
	return nil
}

// checkProfile1KeyCase refuses a key that differs only in case from a key
// the specification names for this object (AM39 key rule): refused, never
// normalised.
func checkProfile1KeyCase(key, path string) error {
	for _, k := range profile1SpecKeys(path) {
		if key != k && strings.EqualFold(key, k) {
			return fmt.Errorf("%s: key %q differs only in case from %q: refused, not normalised (AM39)", profile1Where(path), key, k)
		}
	}
	return nil
}

func profile1Where(path string) string {
	if path == "" {
		return "genesis"
	}
	return path
}

// CheckProfile1GenesisJSON applies the AM39 file-level rules to a whole
// Profile-1 genesis file, token by token, before any struct decoding (Go's
// encoding/json keeps the last of two equal keys and matches struct fields
// case-insensitively): a key repeated within one object is refused anywhere
// in the file, a key that differs only in case from a specified key is
// refused, and a JSON number literal above 2^53-1 is refused in any field.
func CheckProfile1GenesisJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := profile1ScanValue(dec, ""); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("genesis: trailing data after the object")
	}
	return nil
}

func profile1ScanValue(dec *json.Decoder, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%s: %w", profile1Where(path), err)
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			seen := make(map[string]string)
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return fmt.Errorf("%s: %w", profile1Where(path), err)
				}
				key, _ := kt.(string)
				id := profile1KeyIdentity(path, key)
				if prev, dup := seen[id]; dup {
					if prev == key {
						return fmt.Errorf("%s: duplicate key %q refused (AM39)", profile1Where(path), key)
					}
					return fmt.Errorf("%s: duplicate key %q refused: names the same %s as %q (AM39)", profile1Where(path), key, profile1KeyKind(path), prev)
				}
				seen[id] = key
				if err := checkProfile1KeyCase(key, path); err != nil {
					return err
				}
				if err := profile1ScanValue(dec, profile1ChildPath(path, key)); err != nil {
					return err
				}
			}
		case '[':
			for dec.More() {
				if err := profile1ScanValue(dec, path+"[]"); err != nil {
					return err
				}
			}
		}
		_, err := dec.Token() // closing delimiter
		return err
	case json.Number:
		f, _, err := big.ParseFloat(t.String(), 10, 256, big.ToNearestEven)
		if err != nil {
			return fmt.Errorf("%s: number %s: %w", profile1Where(path), t, err)
		}
		if f.Abs(f).Cmp(new(big.Float).SetInt64(Profile1MaxJSONNumber)) > 0 {
			return fmt.Errorf("%s: JSON number %s exceeds 2^53-1; write it as a string (AM39)", profile1Where(path), t)
		}
	}
	return nil
}

func profile1ChildPath(path, key string) string {
	switch {
	case path == "":
		return key
	case path == "alloc":
		return "alloc.*"
	case path == "alloc.*.storage":
		return path + ".*"
	}
	return path + "." + key
}

// profile1KeyIdentity is what a key names, for the duplicate-key rule (AM39
// 3a): an alloc key is a 20-byte address (with or without 0x, any letter
// case, left-padded like the reference script), a storage key a 32-byte slot
// ("0x1" and "0x00..01" are one slot).
// Any other key, or one that does not decode, is compared as written.
func profile1KeyIdentity(path, key string) string {
	var n int
	switch path {
	case "alloc":
		n = 20
	case "alloc.*.storage":
		n = 32
	default:
		return key
	}
	h := key
	if strings.HasPrefix(h, "0x") || strings.HasPrefix(h, "0X") {
		h = h[2:]
	}
	if len(h)%2 == 1 {
		h = "0" + h
	}
	b, err := hex.DecodeString(h)
	if err != nil || len(b) > n {
		return key
	}
	out := make([]byte, n)
	copy(out[n-len(b):], b)
	return "\x00" + string(out) // cannot equal a key compared as written
}

func profile1KeyKind(path string) string {
	if path == "alloc" {
		return "address"
	}
	return "storage slot"
}

// RefuseBuiltInProfile1 refuses a built-in (named or code-constructed) chain
// config that declares Profile 1. AM39 built-in specs: a Profile-1 source is
// only a canonical genesis JSON text that passes the raw-text checks; gov5
// embeds none, so a built-in Profile-1 config is never started.
func RefuseBuiltInProfile1(name string, cfg *ChainConfig) error {
	if cfg != nil && cfg.N42Profile != 0 {
		return fmt.Errorf("built-in chain %q declares n42Profile %d: a spec without its canonical genesis JSON text is not a Profile-1 source (AM39 built-in specs)", name, cfg.N42Profile)
	}
	return nil
}
