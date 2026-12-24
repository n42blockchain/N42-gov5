// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	n42sync "github.com/n42blockchain/N42/internal/sync"
	"github.com/n42blockchain/N42/internal/testlog"
)

// The sync service of every profile-1 node knows the members, also of one that
// runs no consensus engine. An empty list gets a line, a wrong one ends the start.
func TestSyncMembersWithoutEngine(t *testing.T) {
	member, other := vaRandomID(t), vaRandomID(t)
	for _, c := range []struct {
		name          string
		profile1      bool
		list          []string
		listed, fails bool
		lines         int
	}{
		{"listed", true, []string{"2=" + member.String()}, true, false, 0},
		{"no index", true, []string{member.String()}, true, false, 1},
		{"no list", true, nil, false, false, 1},
		{"bad entry", true, []string{"x=" + member.String()}, false, true, 0},
		{"other chain", false, []string{member.String()}, false, false, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := followerTestChainConfig()
			if !c.profile1 {
				cfg.N42Profile = 0
			}
			a, _ := hotstuffAdapterLiveServices(t)
			s, err := n42sync.NewService(context.Background(), n42sync.WithP2P(a.P2P), n42sync.WithChainService(unnamedTestChain{cfg: cfg}))
			if err != nil {
				t.Fatal(err)
			}
			n := &Node{config: &conf.Config{ChainCfg: cfg, NodeCfg: conf.NodeConfig{ConsensusMemberPeers: c.list}},
				engine: hotstuff.New(cfg.HotStuff, cfg), sync: s}
			if resolveConsensusRuntimePlan(n.engine).startHotStuffService {
				t.Fatal("the node starts the consensus service")
			}
			lines := testlog.Lines(t, "--consensus.member-peers", func() { err = n.setSyncMembers() })
			if (err != nil) != c.fails || len(lines) != c.lines {
				t.Fatalf("error %v, %d lines", err, len(lines))
			}
			if s.ListedMember(member) != c.listed || s.ListedMember(other) {
				t.Fatalf("member listed %v, other peer %v", s.ListedMember(member), s.ListedMember(other))
			}
		})
	}
}
