package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
)

func TestSetPayouts(t *testing.T) {
	bls1, bls2, a, b := types.Address{1}, types.Address{2}, types.Address{3}, types.Address{4}
	for name, x := range map[string]struct {
		list  []types.Address
		fails string
	}{
		"good":           {list: []types.Address{a, b}},
		"zero":           {list: []types.Address{a, {}}, fails: "address 1, 0x0000000000000000000000000000000000000000, is the zero address"},
		"twice":          {list: []types.Address{a, a}, fails: "is listed twice"},
		"own BLS hash":   {list: []types.Address{bls1, b}, fails: "is the hash of a BLS key"},
		"another's hash": {list: []types.Address{a, bls1}, fails: "is the hash of a BLS key"},
		"too few":        {list: []types.Address{a}, fails: "1 addresses for 2 validators"},
		"empty":          {fails: "0 addresses for 2 validators"},
	} {
		t.Run(name, func(t *testing.T) {
			vals := []map[string]string{{"address": bls1.Hex(), "blsKey": "k1"}, {"address": bls2.Hex(), "blsKey": "k2"}}
			raw, err := json.Marshal(x.list)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "p.json")
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			err = setPayouts(vals, path)
			if x.fails != "" {
				require.ErrorContains(t, err, x.fails)
				return
			}
			require.NoError(t, err)
			require.Equal(t, []map[string]string{{"address": a.Hex(), "blsKey": "k1"}, {"address": b.Hex(), "blsKey": "k2"}}, vals)
		})
	}
	path := filepath.Join(t.TempDir(), "p.json")
	require.NoError(t, os.WriteFile(path, []byte(`["0x03"]`), 0o600))
	require.Error(t, setPayouts(make([]map[string]string, 1), path))
	require.Error(t, setPayouts(nil, path+".none"))
}
