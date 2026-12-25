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
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params"
)

// checkVoteFloorNeedsMiner refuses an operator vote floor on a node that is
// not started as a validator. Only the validator path hands the floor to the
// HotStuff service, so on a follower it would be neither enforced nor
// journalled, and a later start with the key would sign below it.
func checkVoteFloorNeedsMiner(nodeCfg *conf.NodeConfig) error {
	if nodeCfg.ConsensusVoteFloor == nil || nodeCfg.Miner {
		return nil
	}
	return fmt.Errorf("--consensus.vote-floor %d refused: it has no effect without --engine.miner "+
		"(the floor would be neither enforced nor journalled); add --engine.miner or remove --consensus.vote-floor",
		*nodeCfg.ConsensusVoteFloor)
}

// checkVoteFloorConsensus refuses an operator vote floor, or a replayed head, on
// a chain whose consensus engine is not HotStuff: no other engine has a vote
// floor.
func checkVoteFloorConsensus(nodeCfg *conf.NodeConfig, chainConfig *params.ChainConfig) error {
	if chainConfig == nil || chainConfig.Consensus == params.HotStuffConsensus {
		return nil
	}
	if nodeCfg.ConsensusReplayHead != "" {
		return fmt.Errorf("--consensus.replay-head refused: this chain runs consensus %q, only a %q validator starts from a replayed head",
			chainConfig.Consensus, params.HotStuffConsensus)
	}
	if nodeCfg.ConsensusVoteFloor == nil {
		return nil
	}
	return fmt.Errorf("--consensus.vote-floor %d refused: this chain runs consensus %q, only a %q validator has a vote floor; remove --consensus.vote-floor",
		*nodeCfg.ConsensusVoteFloor, chainConfig.Consensus, params.HotStuffConsensus)
}

// errVoteFloorNoService is the last guard of Start: no HotStuff service is
// started, so nothing would receive the floor.
var errVoteFloorNoService = errors.New("--consensus.vote-floor refused: no HotStuff consensus service runs on this node " +
	"(it needs --engine.miner and a HotStuff validator key)")

// checkReplayHead refuses --consensus.replay-head on a node that is not started
// as a validator, and a value that is not a hash.
func checkReplayHead(nodeCfg *conf.NodeConfig) error {
	if nodeCfg.ConsensusReplayHead == "" {
		return nil
	}
	if !nodeCfg.Miner {
		return errors.New("--consensus.replay-head refused: it has no effect without --engine.miner")
	}
	_, err := parseReplayHead(nodeCfg.ConsensusReplayHead)
	return err
}

// parseReplayHead reads a full 0x hash. types.HexToHash pads and crops.
func parseReplayHead(v string) (types.Hash, error) {
	digits, prefixed := strings.CutPrefix(v, "0x")
	b, err := hex.DecodeString(digits)
	if !prefixed || err != nil || len(b) != types.HashLength {
		return types.Hash{}, fmt.Errorf("--consensus.replay-head %q refused: want a block hash, 0x and %d hex digits", v, 2*types.HashLength)
	}
	return types.BytesToHash(b), nil
}

// errReplayHeadNoService is errVoteFloorNoService for the replayed head.
var errReplayHeadNoService = errors.New("--consensus.replay-head refused: no HotStuff consensus service runs on this node " +
	"(it needs --engine.miner and a HotStuff validator key)")
