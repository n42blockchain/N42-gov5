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
	"errors"
	"fmt"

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

// checkVoteFloorConsensus refuses an operator vote floor on a chain whose
// consensus engine is not HotStuff: no other engine has a vote floor.
func checkVoteFloorConsensus(nodeCfg *conf.NodeConfig, chainConfig *params.ChainConfig) error {
	if nodeCfg.ConsensusVoteFloor == nil || chainConfig == nil || chainConfig.Consensus == params.HotStuffConsensus {
		return nil
	}
	return fmt.Errorf("--consensus.vote-floor %d refused: this chain runs consensus %q, only a %q validator has a vote floor; remove --consensus.vote-floor",
		*nodeCfg.ConsensusVoteFloor, chainConfig.Consensus, params.HotStuffConsensus)
}

// errVoteFloorNoService is the last guard of Start: no HotStuff service is
// started, so nothing would receive the floor.
var errVoteFloorNoService = errors.New("--consensus.vote-floor refused: no HotStuff consensus service runs on this node " +
	"(it needs --engine.miner and a HotStuff validator key)")
