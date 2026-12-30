//go:build n42el

package das

import (
	"encoding/binary"
	"errors"
	"slices"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/utils"
)

type ColumnPlan struct {
	Custody, Samples []uint64
}

// CustodyGroups takes a big-endian discovery node ID. Fulu hashes the
// little-endian serialization of each successive uint256, including wraparound.
func CustodyGroups(nodeID [32]byte, count, groups uint64) ([]uint64, error) {
	if count > groups || groups == 0 {
		return nil, errors.New("invalid custody group count")
	}
	id := new(uint256.Int).SetBytes(nodeID[:])
	var drawn []uint64
	for uint64(len(drawn)) < count {
		b := id.Bytes32()
		slices.Reverse(b[:])
		hash := utils.Sha256(b[:])
		index := binary.LittleEndian.Uint64(hash[:8]) % groups
		if !slices.Contains(drawn, index) {
			drawn = append(drawn, index)
		}
		id.AddUint64(id, 1)
	}
	slices.Sort(drawn)
	return drawn, nil
}

func GroupColumns(group uint64, cfg *clparams.BeaconChainConfig) []uint64 {
	var cols []uint64
	if group >= cfg.NumberOfCustodyGroups {
		return nil
	}
	for i := group; i < cfg.NumberOfColumns; i += cfg.NumberOfCustodyGroups {
		cols = append(cols, i)
	}
	return cols
}

func NewColumnPlan(id [32]byte, cfg *clparams.BeaconChainConfig) (ColumnPlan, error) {
	groups := cfg.NumberOfCustodyGroups
	if groups == 0 || cfg.NumberOfColumns != 128 || cfg.NumberOfColumns%groups != 0 || cfg.CustodyRequirement == 0 {
		return ColumnPlan{}, errors.New("invalid PeerDAS geometry")
	}
	columns := func(count uint64) ([]uint64, error) {
		selected, err := CustodyGroups(id, count, groups)
		if err != nil {
			return nil, err
		}
		var cols []uint64
		for _, g := range selected {
			cols = append(cols, GroupColumns(g, cfg)...)
		}
		slices.Sort(cols)
		return cols, nil
	}
	custody, err := columns(cfg.CustodyRequirement)
	if err != nil {
		return ColumnPlan{}, err
	}
	samples, err := columns(max(8, cfg.SamplesPerSlot, cfg.CustodyRequirement))
	if err != nil {
		return ColumnPlan{}, err
	}
	return ColumnPlan{Custody: custody, Samples: samples}, nil
}
