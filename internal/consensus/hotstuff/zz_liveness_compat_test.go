// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Tree-specific glue for the liveness harness (zz_liveness_*_test.go).

package hotstuff

import (
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// ltSetRestoreSink wires the restore failure sink, as rsNet does.
func ltSetRestoreSink(e *ConsensusEngine, s *Service) {
	e.SetRestoreFailureSink(s.restoreFailureSink)
}

// ltProcess hands one inbound message to the service's ingress, as the
// gossip loop does after a topic-validator-decoded message (service.go
// subscribeMessages -> processConsensusMsg).
func ltProcess(s *Service, msg *ConsensusMsg, from peer.ID) {
	_ = s.processConsensusMsg(msg, from, time.Time{}, time.Time{}, "gossip")
}

// ltHotStuff wraps an engine as the service's HotStuff, as rsNet does.
func ltHotStuff(e *ConsensusEngine, dir string) *HotStuff {
	return &HotStuff{engine: e, dataDir: dir}
}
