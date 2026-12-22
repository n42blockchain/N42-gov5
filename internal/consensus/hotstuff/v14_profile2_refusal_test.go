// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// v1.4 draft, V14-2 activation (n42-58 ruling): a v1.3 binary must refuse a
// Profile-2 genesis, so no chain mixes the v1.3 and ProposalV2 signing
// rules. This is the gov5 counterpart of n42-rs
// profile1_digest::tests::a_profile_2_genesis_is_refused, on the same
// mxa1-am39 genesis.
//
// The configDigest carries its encoding version only inside the hashed
// pre-image ("N42P1CFG" || version || fields), so nothing reads a version
// back from a genesis: a node recomputes the digest under the one version it
// implements (1) and compares.

package hotstuff

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/params"
)

const v14AM39Genesis = "../../testdata/profile1/am39/genesis-mxa1-am39.json"

// v14DigestAsVersion re-hashes a version-1 configDigest pre-image with its
// version byte (offset 8, after "N42P1CFG") replaced: the digest a client
// implementing that encoding version would write, given the same field
// layout.
func v14DigestAsVersion(t *testing.T, enc []byte, version byte) types.Hash {
	t.Helper()
	if !bytes.HasPrefix(enc, []byte(params.Profile1ConfigDigestMagic)) || enc[8] != params.Profile1ConfigDigestVersion {
		t.Fatalf("pre-image head 0x%x is not N42P1CFG || 0x01", enc[:9])
	}
	v := append([]byte(nil), enc...)
	v[8] = version
	return crypto.Keccak256Hash(v)
}

func v14RawConfig(t *testing.T, genesis []byte) []byte {
	t.Helper()
	var g struct {
		Config json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(genesis, &g); err != nil {
		t.Fatal(err)
	}
	return g.Config
}

func v14ReplaceOnce(t *testing.T, s, old, new string) string {
	t.Helper()
	if strings.Count(s, old) != 1 {
		t.Fatalf("fixture: %q occurs %d times", old, strings.Count(s, old))
	}
	return strings.Replace(s, old, new, 1)
}

func TestV14Profile2GenesisRefused(t *testing.T) {
	raw, err := os.ReadFile(v14AM39Genesis)
	if err != nil {
		t.Fatal(err)
	}
	// The profile-1 original loads and its extraData is its v1 digest.
	orig := new(conf.Genesis)
	if err := json.Unmarshal(raw, orig); err != nil {
		t.Fatalf("profile-1 mxa1-am39 refused: %v", err)
	}
	if err := orig.CheckProfile1ConfigDigest(); err != nil {
		t.Fatalf("profile-1 mxa1-am39 digest: %v", err)
	}
	const origExtra = `"extraData": "0x062330ca91e77245f8d629c1ceb3c7309bf2c765efe59a2a064aaf8156fca358"`

	// n42Profile = 2 with extraData = the version-2 digest of that config.
	p2 := v14ReplaceOnce(t, string(raw), `"n42Profile": 1,`, `"n42Profile": 2,`)
	_, enc2, err := params.Profile1ConfigDigestJSON(v14RawConfig(t, []byte(p2)))
	if err != nil {
		t.Fatalf("digest of the profile-2 config: %v", err)
	}
	if enc2[9+8] != 2 { // profile byte after magic, version, chainId
		t.Fatalf("pre-image profile byte %d, want 2", enc2[9+8])
	}
	p2v2 := v14DigestAsVersion(t, enc2, 2)
	p2 = v14ReplaceOnce(t, p2, origExtra, `"extraData": "`+p2v2.Hex()+`"`)

	// (1a) Parse (conf.Genesis.UnmarshalJSON: init and every JSON load).
	err = json.Unmarshal([]byte(p2), new(conf.Genesis))
	if err == nil || !strings.Contains(err.Error(), "n42Profile 2 is not implemented") {
		t.Fatalf("profile-2 genesis at parse: error %v, want refusal", err)
	}
	t.Logf("parse refusal: %v", err)

	// (1b) Start path (internal/node/node.go: every start re-checks the
	// stored config with ChainConfig.ValidateProfile1 when n42Profile != 0).
	// A stored config naming profile 2 (as a newer binary would write it):
	stored := *orig.Config
	stored.N42Profile = 2
	err = stored.ValidateProfile1()
	if err == nil || !strings.Contains(err.Error(), "n42Profile 2 is not implemented") {
		t.Fatalf("stored profile-2 config at start: error %v, want refusal", err)
	}
	t.Logf("start refusal: %v", err)
	// The refusal comes from the profile number alone: the AM39 digest
	// check is gated on IsProfile1 and passes a profile-2 config silently.
	if stored.IsProfile1() {
		t.Fatal("profile-2 config reports IsProfile1")
	}
	g2 := *orig
	g2.Config = &stored
	g2.ExtraData = p2v2[:]
	if err := g2.CheckProfile1ConfigDigest(); err != nil {
		t.Errorf("note changed: the digest check now refuses profile 2 too: %v", err)
	}

	// (2) Profile 1 whose extraData is the version-2 digest of its own
	// config: refused as a digest mismatch, at parse and at start.
	_, enc1, err := params.Profile1ConfigDigestJSON(v14RawConfig(t, raw))
	if err != nil {
		t.Fatal(err)
	}
	p1v2 := v14DigestAsVersion(t, enc1, 2)
	if p1v2 == types.BytesToHash(orig.ExtraData) {
		t.Fatal("version-2 digest equals the version-1 digest")
	}
	p1 := v14ReplaceOnce(t, string(raw), origExtra, `"extraData": "`+p1v2.Hex()+`"`)
	err = json.Unmarshal([]byte(p1), new(conf.Genesis))
	if err == nil || !strings.Contains(err.Error(), "is not the configDigest") {
		t.Fatalf("profile-1 genesis with a v2 digest at parse: error %v, want refusal", err)
	}
	t.Logf("v2-digest parse refusal: %v", err)
	// Start: checkProfile1GenesisDigest (internal/node) compares the stored
	// header's extraData with ChainConfig.Profile1ConfigDigest().
	d1, _, err := orig.Config.Profile1ConfigDigest()
	if err != nil {
		t.Fatal(err)
	}
	if d1 != types.BytesToHash(orig.ExtraData) {
		t.Fatalf("parsed-config digest %s differs from the file's %x", d1.Hex(), orig.ExtraData)
	}
	err = params.CheckProfile1ExtraData(p1v2[:], d1)
	if err == nil || !strings.Contains(err.Error(), "is not the configDigest") {
		t.Fatalf("profile-1 genesis with a v2 digest at start: error %v, want refusal", err)
	}
}
