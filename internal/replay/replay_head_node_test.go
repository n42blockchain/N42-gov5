// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/lib/kv"
)

// A whole validator node starts on the output of a replay with
// --consensus.vote-floor and --consensus.first-start-head as a member locked on the
// replayed head, and the next start needs no flag.
func TestNodeStartsFromTheReplayedHead(t *testing.T) {
	env := p1xNewEnv(t, p1xEth(1000))
	dir := t.TempDir()
	_, err := env.run(t, p1xRun{dst: dir, to: 6})
	require.NoError(t, err)
	head := p1xReadHead(t, dir)

	key := env.sks[0]
	addr := types.BytesToAddress(crypto.Keccak256(key.PublicKey().Marshal())[12:])
	keys := filepath.Join(t.TempDir(), "keystore")
	require.NoError(t, os.Mkdir(keys, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(keys, "bls_"+strings.ToLower(addr.Hex())+".key"), []byte(hex.EncodeToString(key.Marshal())), 0o600))

	record := func(db kv.RoDB) (st *hotstuff.ConsensusState, mark *hotstuff.ReplayHead) {
		require.NoError(t, db.View(context.Background(), func(tx kv.Tx) (err error) {
			if st, err = hotstuff.LoadConsensusState(tx); err != nil {
				return err
			}
			mark, err = hotstuff.LoadReplayHead(tx)
			return err
		}))
		require.NotNil(t, st)
		return st, mark
	}
	floor := uint64(hotstuff.EnterRuleForChain(env.g.Config).VAT(hotstuff.ViewNumber(head.chainHead))) + 10
	start := func(floor *uint64, hash string, check func(*hotstuff.ConsensusState, *hotstuff.ReplayHead)) error {
		cfg := &conf.Config{
			NodeCfg: conf.NodeConfig{Profile: "n42", Chain: "private", DataDir: dir, KeyStoreDir: keys, Miner: true,
				ConsensusNoMemberList: true, ConsensusVoteFloor: floor, ConsensusFirstStartHead: hash},
			P2PCfg: &conf.P2PConfig{NoDiscovery: true, LocalIP: "127.0.0.1"},
		}
		cfg.MobileVerifyCfg = conf.DefaultMobileVerifyCfg() // no HTTP address
		cfg.MobileVerifyCfg.Enabled = true                  // the genesis has the MobileAnchor fork
		cfg.Miner.Etherbase = addr.Hex()
		cctx := cli.NewContext(cli.NewApp(), nil, nil)
		cctx.Context = context.Background()
		// A closed node keeps the lock on its directory until the process ends.
		require.NoError(t, os.RemoveAll(filepath.Join(dir, "LOCK")))
		n, err := node.NewNode(cctx, cfg)
		require.NoError(t, err)
		defer n.Close()
		err = n.Start()
		check(record(n.ChainDb()))
		return err
	}

	member := func(st *hotstuff.ConsensusState, mark *hotstuff.ReplayHead) {
		require.False(t, st.VoteFloorPending)
		require.EqualValues(t, floor, st.VoteFloor)
		require.Equal(t, head.hash, st.LockedQC.BlockHash)
		require.Zero(t, st.LastVotedView)
		require.Nil(t, mark)
	}
	require.NoError(t, start(&floor, fmt.Sprintf("%d:%s", head.chainHead, head.hash.Hex()), member))
	require.NoError(t, start(nil, "", member))
}
