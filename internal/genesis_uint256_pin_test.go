package internal

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params"
)

// These tests gate a holiman/uint256 upgrade (v1.3 switched String,
// MarshalText and MarshalJSON from hex to decimal and widened
// UnmarshalText/UnmarshalJSON). Genesis balances are strings decoded by
// decodeGenesisBalance, so the genesis state root and hash must not depend on
// the balance spelling nor on the linked uint256 version.

func TestDecodeGenesisBalanceFormsPinned(t *testing.T) {
	const twoEth = "0x1bc16d674ec80000"
	for _, tc := range []struct{ in, want string }{
		{"", "0x0"},
		{"0", "0x0"},
		{"0x0", "0x0"},
		{"2000000000000000000", twoEth},
		{"0x1bc16d674ec80000", twoEth},
		{"0X1BC16D674EC80000", twoEth},
		{"0x01bc16d674ec80000", twoEth},
		{"0x0001bc16d674ec80000", twoEth},
		{"1000000000000000000000000000", "0x33b2e3c9fd0803ce8000000"},
		{"115792089237316195423570985008687907853269984665640564039457584007913129639935",
			"0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"},
	} {
		got, err := decodeGenesisBalance(tc.in)
		if err != nil {
			t.Errorf("decodeGenesisBalance(%q): %v", tc.in, err)
			continue
		}
		if got.Hex() != tc.want {
			t.Errorf("decodeGenesisBalance(%q) = %s, want %s", tc.in, got.Hex(), tc.want)
		}
	}
	for _, bad := range []string{"-1", "1e9", "0x1g", "abc", " 1",
		"115792089237316195423570985008687907853269984665640564039457584007913129639936",
		"0x10000000000000000000000000000000000000000000000000000000000000000"} {
		if v, err := decodeGenesisBalance(bad); err == nil {
			t.Errorf("decodeGenesisBalance(%q) accepted as %s", bad, v.Hex())
		}
	}
}

// respellBalances rewrites every alloc balance with spell(value).
func respellBalances(t *testing.T, g *conf.Genesis, spell func(*uint256.Int) string) {
	t.Helper()
	for addr, acct := range g.Alloc {
		v, err := decodeGenesisBalance(acct.Balance)
		if err != nil {
			t.Fatalf("alloc %s balance %q: %v", addr.Hex(), acct.Balance, err)
		}
		acct.Balance = spell(v)
		g.Alloc[addr] = acct
	}
}

var balanceSpellings = map[string]func(*uint256.Int) string{
	"decimal":     func(v *uint256.Int) string { return v.Dec() },
	"hex":         func(v *uint256.Int) string { return v.Hex() },
	"hex upper":   func(v *uint256.Int) string { return "0X" + strings.ToUpper(v.Hex()[2:]) },
	"hex padded":  func(v *uint256.Int) string { return "0x00" + v.Hex()[2:] },
	"decimal pad": func(v *uint256.Int) string { return "000" + v.Dec() },
}

func TestProfile1GenesisHashIndependentOfBalanceSpelling(t *testing.T) {
	for name, spell := range balanceSpellings {
		t.Run(name, func(t *testing.T) {
			g, err := loadProfile1Genesis(t, filepath.Join(profile1Dir, profile1StandardFile))
			if err != nil {
				t.Fatal(err)
			}
			respellBalances(t, g, spell)
			blk, _, err := (&GenesisBlock{GenesisConfig: g}).ToBlock()
			if err != nil {
				t.Fatal(err)
			}
			if blk.Hash() != profile1StandardGenesisHash {
				t.Fatalf("hash = %s, pinned %s", blk.Hash().Hex(), profile1StandardGenesisHash.Hex())
			}
		})
	}
}

func TestNamedGenesisHashIndependentOfBalanceSpelling(t *testing.T) {
	for chain, want := range map[string]string{
		"mainnet_v2":    params.MainnetV2GenesisHash.Hex(),
		"mainnet_qmdb":  params.MainnetQMDBGenesisHash.Hex(),
		"qs_epoch_test": params.QSEpochTestGenesisHash.Hex(),
		"testnet":       "0xc0c5d26123c6ecd4e19a4cfa966ad59da879e5328d21fd0c36a8c86c86c26657",
	} {
		for _, name := range []string{"decimal", "hex"} {
			t.Run(chain+"/"+name, func(t *testing.T) {
				g := GenesisByChainName(chain)
				respellBalances(t, g, balanceSpellings[name])
				blk, _, err := (&GenesisBlock{GenesisConfig: g}).ToBlock()
				if err != nil {
					t.Fatal(err)
				}
				if got := blk.Hash().Hex(); got != want {
					t.Fatalf("%s genesis hash = %s, pinned %s", chain, got, want)
				}
			})
		}
	}
}
