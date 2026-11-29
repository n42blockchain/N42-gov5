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

package params

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io/fs"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/params/networkname"
)

// TestAM39BuiltInSpecs enforces the AM39 built-in-spec rule: every embedded
// chainspec that declares n42Profile (any key case) must be a canonical
// genesis JSON text passing the raw-text scan, P4 and the configDigest check
// against its extraData. gov5 embeds none today, which the test also pins:
// adding one must list its sha256 and configDigest in the standard first.
func TestAM39BuiltInSpecs(t *testing.T) {
	var profile1 []string
	err := fs.WalkDir(chainspecs, "chainspecs", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".json") {
			return err
		}
		raw, err := chainspecs.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(bytes.ToLower(raw), []byte("n42profile")) {
			return nil
		}
		profile1 = append(profile1, path)
		if err := CheckProfile1GenesisJSON(raw); err != nil {
			t.Errorf("%s: raw-text scan: %v", path, err)
			return nil
		}
		var g struct {
			Config    json.RawMessage `json:"config"`
			ExtraData string          `json:"extraData"`
		}
		if err := json.Unmarshal(raw, &g); err != nil || g.Config == nil {
			t.Errorf("%s: not a genesis JSON text (a bare config is not a Profile-1 source): %v", path, err)
			return nil
		}
		if err := ValidateProfile1ConfigJSON(g.Config); err != nil {
			t.Errorf("%s: P4: %v", path, err)
			return nil
		}
		digest, _, err := Profile1ConfigDigestJSON(g.Config)
		if err != nil {
			t.Errorf("%s: configDigest: %v", path, err)
			return nil
		}
		extra, err := hexutil.Decode(g.ExtraData)
		if err != nil {
			t.Errorf("%s: extraData: %v", path, err)
			return nil
		}
		if err := CheckProfile1ExtraData(extra, digest); err != nil {
			t.Errorf("%s: %v", path, err)
		}
		t.Logf("%s: sha256 %x configDigest %s", path, sha256.Sum256(raw), digest.Hex())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(profile1) != 0 {
		t.Errorf("embedded Profile-1 specs %v: the standard lists none for gov5 (AM39 built-in specs)", profile1)
	}

	// No named chain config (embedded or constructed in code) declares a
	// profile, and the node start refuses one that would.
	names := append([]string{"mainnet_compat", "mainnet_v2", "mainnet_v2_staggered", "mainnet_mpt",
		"mainnet_qmdb", "mainnet_qmdb_staggered", "qs_epoch_test", "h2_interop_test",
		networkname.N42MainnetAlias, networkname.EthereumTestnetAlias}, networkname.All...)
	for _, name := range names {
		if err := RefuseBuiltInProfile1(name, ChainConfigByChainName(name)); err != nil {
			t.Errorf("%v", err)
		}
	}
	if err := RefuseBuiltInProfile1("x", &ChainConfig{N42Profile: N42Profile1}); err == nil {
		t.Error("a built-in Profile-1 config was not refused")
	}
}
