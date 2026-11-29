package node

import (
	"os"
	"testing"
)

// TestGenesisHashesPinnedForUint256 pins the hash that WriteGenesisBlock
// computes today for every named chain, including mainnet, testnet and
// mainnet_compat whose registered constants are the deployed identities and
// no longer match a fresh build. It exists to gate dependency changes that
// can move genesis construction without touching any chainspec, most notably
// a holiman/uint256 upgrade (v1.3 switched String/MarshalText/MarshalJSON
// from hex to decimal). A failure here means every datadir built from that
// chain is unreproducible; do not update the table to make it pass.
//
// N42_PRINT_GENESIS_PINS=1 logs the computed values instead of failing.
func TestGenesisHashesPinnedForUint256(t *testing.T) {
	pins := map[string]string{
		"mainnet":                "0x8b255582f8def844927c29393c1bb025612f615e6de9d2b3415a4e5bb4211692",
		"mainnet_compat":         "0x8b255582f8def844927c29393c1bb025612f615e6de9d2b3415a4e5bb4211692",
		"mainnet_v2":             "0x005d94ae40f0ec0b1cac522420a687d30f078e8d1717841e6a5e9f7257f873ea",
		"mainnet_v2_staggered":   "0x3f833433dcdd45938946ab7953aa35a926898de3ccee8b4fbe6c541d51e77f80",
		"mainnet_mpt":            "0x005d94ae40f0ec0b1cac522420a687d30f078e8d1717841e6a5e9f7257f873ea",
		"mainnet_qmdb":           "0x5fcf94b7a5e7e337005c4b6333904983d9e5aa97e950bf1b63d42fb0be81ee69",
		"mainnet_qmdb_staggered": "0xa2d2ff5d814552bb9a113b68ad7ed2b824fbb52caed42dbe573068845b57be99",
		"qs_epoch_test":          "0xb0ff0c044f867741ab595d2756cc5cfb873cff42c6f2ebb913ac4a73a6ad5271",
		"testnet":                "0xc0c5d26123c6ecd4e19a4cfa966ad59da879e5328d21fd0c36a8c86c86c26657",
	}
	print := os.Getenv("N42_PRINT_GENESIS_PINS") == "1"
	for chain, want := range pins {
		t.Run(chain, func(t *testing.T) {
			got := computeGenesisHash(t, chain)
			if print {
				t.Logf("%q: %q,", chain, got)
				return
			}
			if got != want {
				t.Fatalf("%s genesis hash = %s, pinned %s", chain, got, want)
			}
		})
	}
}
