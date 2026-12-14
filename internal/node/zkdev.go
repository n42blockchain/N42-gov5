package node

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

// ParisDevGenesis keeps the ethdev allocation and MPT, pinning execution
// to the hardfork actually compiled into N42_ETHDEV. Never used on P2P.
func ParisDevGenesis(funded types.Address) *conf.Genesis {
	var cfg conf.Config
	cfg.Miner.Etherbase = funded.Hex()
	g := ethDevGenesisBlock(&cfg)
	c := g.Config
	c.ShanghaiTime = nil
	c.CancunTime = nil
	c.PragueTime = nil
	c.OsakaTime = nil
	c.BlobSchedule = nil
	return g
}
