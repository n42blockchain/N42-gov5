package main

import (
	"strings"
	"testing"

	"github.com/n42blockchain/N42/conf"
)

func TestRefuseVoteFloorAtInit(t *testing.T) {
	if err := refuseVoteFloorAtInit(&conf.NodeConfig{}); err != nil {
		t.Fatalf("init without the flag refused: %v", err)
	}
	for _, v := range []uint64{0, 42} {
		err := refuseVoteFloorAtInit(&conf.NodeConfig{ConsensusVoteFloor: &v})
		if err == nil || !strings.Contains(err.Error(), "--consensus.vote-floor") || !strings.Contains(err.Error(), "--engine.miner") {
			t.Fatalf("floor %d at init: %v", v, err)
		}
	}
	err := refuseVoteFloorAtInit(&conf.NodeConfig{ConsensusFirstStartHead: "0x01"})
	if err == nil || !strings.Contains(err.Error(), "--consensus.first-start-head refused") {
		t.Fatalf("replayed head at init: %v", err)
	}
	if err := refuseVoteFloorAtInit(&conf.NodeConfig{ConsensusVoidViews: "1"}); err == nil || !strings.Contains(err.Error(), "consensus.void-views") {
		t.Fatalf("void views at init: %v", err)
	}
}
