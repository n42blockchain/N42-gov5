package api_test

import (
	"context"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/ethel/publicrpc"
	"github.com/n42blockchain/N42/internal/ethel/rpccaps"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/params"
)

func init() {
	api.EESTPublicRPC = func(cfg *params.ChainConfig, engine consensus.Engine, db kv.RwDB, pool common.ITxsPool) (string, func() error, error) {
		svc, err := publicrpc.New(publicrpc.Config{Enabled: true, Host: "127.0.0.1", Mode: rpccaps.Archive}, cfg, engine, db, pool)
		if err != nil {
			return "", nil, err
		}
		if err := svc.Start(context.Background()); err != nil {
			return "", nil, err
		}
		return "http://" + svc.Addr().String(), svc.Stop, nil
	}
}
