package apos

import (
	"encoding/json"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// TestAPIResponseJSONUint256Pinned pins the APoS RPC response quantities to
// hex. holiman/uint256 v1.3 marshals *uint256.Int as a decimal string, which
// would silently change these RPC outputs on upgrade.
func TestAPIResponseJSONUint256Pinned(t *testing.T) {
	mined := MinedBlockResponse{
		MinedBlocks:        []MinedBlock{{BlockNumber: uint256.NewInt(16), Timestamp: 5, Reward: uint256.NewInt(1_000_000_000)}},
		CurrentBlockNumber: uint256.NewInt(32),
	}
	enc, err := json.Marshal(mined)
	if err != nil {
		t.Fatal(err)
	}
	const wantMined = `{"minedBlocks":[{"blockNumber":"0x10","timestamp":5,"reward":"0x3b9aca00"}],"currentBlockNumber":"0x20"}`
	if string(enc) != wantMined {
		t.Fatalf("mined block JSON\n  got  %s\n  want %s", enc, wantMined)
	}

	reward := RewardResponse{
		Address: types.HexToAddress("0x01"),
		// BlockNumber is built the way GetRewards builds it (blockNr.String()).
		Data:  RewardResponseValues{{Value: *uint256.NewInt(10), Timestamp: 1, BlockNumber: uint256.NewInt(0x100).String()}},
		Total: uint256.NewInt(10),
	}
	enc, err = json.Marshal(reward)
	if err != nil {
		t.Fatal(err)
	}
	const wantReward = `{"address":"0x0000000000000000000000000000000000000001","data":[{"value":"0xa","timestamp":"0x1","blockNumber":"0x100"}],"total":"0xa"}`
	if string(enc) != wantReward {
		t.Fatalf("reward JSON\n  got  %s\n  want %s", enc, wantReward)
	}
}
