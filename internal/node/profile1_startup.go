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

package node

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/testhooks"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// profile1ForbiddenFlags are the command-line flags that set a value the
// Profile-1 genesis owns (standard P3): the block gas limit (A23), the block
// interval (A17) and the genesis hash of the fork digest (A1).
var profile1ForbiddenFlags = []string{"miner.gasceil", "block-interval-ms", "p2p.genesis-override"}

// enforceProfile1Startup refuses a Profile-1 start that carries a
// consensus-visible override in the environment or on the command line, and
// takes the miner's gas ceiling and block interval from the genesis.
func enforceProfile1Startup(cliCtx *cli.Context, cfg *conf.Config, chainConfig *params.ChainConfig, environ []string) error {
	refused := params.Profile1ForbiddenEnv(environ)
	for _, name := range profile1ForbiddenFlags {
		if cliCtx != nil && cliCtx.IsSet(name) {
			refused = append(refused, "--"+name)
		}
	}
	if cfg.P2PCfg != nil && strings.TrimSpace(cfg.P2PCfg.GenesisHashOverride) != "" &&
		(cliCtx == nil || !cliCtx.IsSet("p2p.genesis-override")) {
		refused = append(refused, "p2p genesis hash override (config file)")
	}
	if len(refused) > 0 {
		return fmt.Errorf("profile-1 chain: consensus-visible overrides are refused, the genesis is the only source (P3); unset: %s",
			strings.Join(refused, ", "))
	}
	if err := checkProfile1PersistentValidator(&cfg.NodeCfg); err != nil {
		return err
	}
	if cfg.NodeCfg.SyncServeState && cfg.NodeCfg.Miner {
		return errors.New("--sync.serve-state is refused on a profile-1 validator (--engine.miner): serve the state from a node without a validator key")
	}
	// The freezer deletes hot headers/bodies/receipts after freezing and the
	// node read path never falls back to it, so frozen blocks would become
	// unreadable.
	if cfg.NodeCfg.AncientDB {
		return errors.New("ancient_db (freezer) is not supported on Profile 1: frozen blocks would become unreadable")
	}
	if err := checkProfile1ParallelEVM(chainConfig, &cfg.NodeCfg); err != nil {
		return err
	}
	cfg.Miner.GasCeil = chainConfig.HotStuff.GasLimit
	cfg.Miner.BlockIntervalMs = chainConfig.HotStuff.BlockIntervalMs
	return nil
}

// checkProfile1AccountTable refuses a Profile-1 datadir that carries the
// accountFrozenAt marker: it once ran with N42_STATE_WRITE_QMDB_ONLY=1 and its
// plain Account table has missed every block since. A Profile-1 start executes
// from that table, so it would reject good blocks or propose bad ones. The
// QMDB read mode that hides the gap is refused on Profile 1, and no tool
// repairs the table, so only a new datadir helps.
func checkProfile1AccountTable(ctx context.Context, db kv.RoDB) error {
	var marker []byte
	if err := db.View(ctx, func(tx kv.Tx) error {
		v, err := tx.GetOne(modules.QMDBMeta, commitment.QMDBAccountFrozenAtKey)
		marker = bytes.Clone(v)
		return err
	}); err != nil {
		return fmt.Errorf("profile 1: read the accountFrozenAt marker: %w", err)
	}
	if len(marker) == 0 {
		return nil
	}
	since := "an unknown block"
	if len(marker) == 8 {
		since = fmt.Sprintf("block %d", binary.BigEndian.Uint64(marker))
	}
	return fmt.Errorf("profile-1 datadir refused: its plain Account table is frozen since %s (accountFrozenAt marker, "+
		"left by a run with N42_STATE_WRITE_QMDB_ONLY=1), so this node would execute blocks from stale accounts; "+
		"no environment setting makes the datadir usable: rebuild it from a snapshot or a replay", since)
}

// checkQMDBLiveRows compares the live entries of a loaded forest with those
// that have a usable row. A row that is missing or cut off is passed over by
// the load, and the next change of its key would give a wrong root. Older
// chains may carry such entries on every node, so they only get a warning.
func checkQMDBLiveRows(chainConfig *params.ChainConfig, t *qmdb.Tree) error {
	live, rows := t.LiveBits(), t.LiveCount()
	if live == rows {
		return nil
	}
	if !chainConfig.IsProfile1() {
		log.Warn("QMDB live entries without a row", "live", live, "rows", rows)
		return nil
	}
	return fmt.Errorf("profile-1 datadir refused: %d live state entries, but %d of them can be read; "+
		"run `n42 db verify-qmdb` on it to find the damage", live, rows)
}

// checkTestHooksStartup applies AM41 at start: a release build refuses a
// fault-injection variable on a Profile-1 chain and logs it elsewhere; a
// -tags testhooks build refuses it on the production chain id 1144.
func checkTestHooksStartup(chainConfig *params.ChainConfig, environ []string) error {
	var chainID uint64
	profile1 := false
	if chainConfig != nil {
		if chainConfig.ChainID != nil && chainConfig.ChainID.IsUint64() {
			chainID = chainConfig.ChainID.Uint64()
		}
		profile1 = chainConfig.N42Profile != 0
	}
	return testhooks.CheckStartup(chainID, profile1, environ)
}

// checkProfile1GenesisDigest refuses to start a Profile-1 chain whose stored
// genesis header extraData is not the configDigest of the stored config
// (AM39). Runs on every start, after the config passed ValidateProfile1.
func checkProfile1GenesisDigest(chainConfig *params.ChainConfig, genesis block.IBlock) error {
	if !chainConfig.IsProfile1() {
		return nil
	}
	if genesis == nil {
		return fmt.Errorf("profile 1: genesis block missing")
	}
	head, ok := genesis.Header().(*block.Header)
	if !ok {
		return fmt.Errorf("profile 1: unexpected genesis header type %T", genesis.Header())
	}
	digest, _, err := chainConfig.Profile1ConfigDigest()
	if err != nil {
		return fmt.Errorf("profile 1: configDigest: %w", err)
	}
	return params.CheckProfile1ExtraData(head.Extra, digest)
}

// checkProfile1PersistentValidator (v1.3.1 G8) refuses a Profile-1
// validator (--engine.miner) without persistent storage: with no datadir
// the chaindata, and with it the vote journal, live in an in-memory
// database (OpenDatabase), and the keystore falls back to a fresh temp dir
// (getKeyStoreDir). Such a node forgets its votes, lock and timeouts on
// every restart and could sign twice in a view. A fresh but persistent
// datadir that simply has no journal yet is not refused here: that is
// AM43 (abstain, or --consensus.vote-floor).
func checkProfile1PersistentValidator(nodeCfg *conf.NodeConfig) error {
	if nodeCfg == nil || !nodeCfg.Miner {
		return nil
	}
	if strings.TrimSpace(nodeCfg.DataDir) == "" {
		return fmt.Errorf("profile-1 validator (--engine.miner) refused: no persistent --data.dir " +
			"(the chaindata and vote journal would be in memory and the keystore in a temp dir)")
	}
	keydir, err := nodeCfg.KeyDirConfig()
	if err != nil {
		return fmt.Errorf("profile-1 validator (--engine.miner) refused: keystore dir: %w", err)
	}
	if strings.TrimSpace(keydir) == "" {
		return fmt.Errorf("profile-1 validator (--engine.miner) refused: the keystore would fall back to a temp dir")
	}
	return nil
}

// errProfile1ParallelEVM refuses Block-STM on Profile 1: the parallel
// executor halted a bench chain on 2026-09-02 and is unmeasured under load
// since the fix, so a chain whose blocks matter must execute sequentially.
// Before it may ever be allowed here, ParallelStateReader has to answer whether
// an address has any storage (EIP-7610); it looks at slots 0 and 1 only.
var errProfile1ParallelEVM = errors.New("parallel_evm (Block-STM) is not supported on Profile 1: " +
	"the parallel executor is experimental and unmeasured under load; unset parallel_evm")

// checkProfile1ParallelEVM returns errProfile1ParallelEVM when a Profile-1
// chain is started with ParallelEVM enabled, and nil otherwise.
func checkProfile1ParallelEVM(chainConfig *params.ChainConfig, nodeCfg *conf.NodeConfig) error {
	if chainConfig.IsProfile1() && nodeCfg != nil && nodeCfg.ParallelEVM {
		return errProfile1ParallelEVM
	}
	return nil
}
