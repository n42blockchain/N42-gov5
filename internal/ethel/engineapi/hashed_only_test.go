package engineapi

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/ethel"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// TestStartRefusesAHashedOnlyDatabase: without the plain accounts the service
// does not start; with them, and with an empty database, it does.
func TestStartRefusesAHashedOnlyDatabase(t *testing.T) {
	prev := kv.ChaindataTablesCfg
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	db := memdb.New("")
	defer db.Close()
	ctx, dir := context.Background(), t.TempDir()
	start := func() error {
		svc := New(conf.EngineAPICfg{Enabled: true, Host: "127.0.0.1", Port: pickFreePort(t), JWTSecretPath: filepath.Join(dir, "jwt.hex")},
			params.EthereumMainnetChainConfig, ethel.NewEthReplayEngine(params.EthereumMainnetChainConfig), db, nil)
		defer svc.Stop()
		return svc.Start(ctx)
	}
	put := func(table string, key []byte) {
		require.NoError(t, db.Update(ctx, func(tx kv.RwTx) error { return tx.Put(table, key, []byte{1}) }))
	}
	require.NoError(t, start())
	put(kv.HashedAccounts, make([]byte, 32))
	require.ErrorIs(t, start(), ethel.ErrHashedOnlyState)
	put(modules.Account, make([]byte, 20))
	require.NoError(t, start())
}
