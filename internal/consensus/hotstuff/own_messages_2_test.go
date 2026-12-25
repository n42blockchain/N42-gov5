// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// testdata/v14_own_messages_2.json, the cross-client vector file on own messages of an
// entered view and on two blocks for one view.

package hotstuff

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

const ownMessages2SHA256 = "e72261b7b3aafc4fece767e0f44ceb25371e3e526c30207e99e6cca1f0e4128b"

func TestOwnMessageVectors2(t *testing.T) {
	var file struct {
		Schema  string
		Vectors []struct {
			Name       string
			Messages   []string
			HandedBack []string `json:"handed_back"`
			Follows    []string `json:"follows_one_of"`
		}
	}
	if err := json.Unmarshal(readPinned(t, "testdata/v14_own_messages_2.json", ownMessages2SHA256), &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-v14-own-messages-2" || len(file.Vectors) != 4 {
		t.Fatalf("schema %q, %d vectors", file.Schema, len(file.Vectors))
	}
	kinds := map[string]ConsensusMsgType{"proposal": MsgProposal, "vote": MsgVote, "commit_vote": MsgCommitVote, "timeout": MsgTimeout, "new_view": MsgNewView}
	for _, v := range file.Vectors {
		for _, message := range v.Messages {
			for _, when := range v.HandedBack {
				for _, separate := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/separate=%v", v.Name, message, when, separate), func(t *testing.T) {
						kind, ok := kinds[message]
						if !ok {
							t.Fatalf("message %q", message)
						}
						var n *opNode
						var view ViewNumber
						switch v.Name {
						case "own_message_for_another_block", "own_message_for_another_block_after_a_restart":
							n = ownRecordNode(t, separate)
							view = 49
							if kind == MsgCommitVote {
								view = 48
							}
						default:
							n = signingMembers["ended abstention"](t, separate)
							floor, _ := n.e.VoteFloor()
							n.follow(max(floor, n.e.CurrentView()))
							view = n.e.CurrentView()
							if st := n.e.SnapshotState(); view <= max(st.highestSigned(), st.VoteFloor) {
								t.Fatalf("view %d is not above all that is signed: %+v", view, st)
							}
						}
						defer n.stop()
						m := n.ownMessage(kind, view, types.Hash{0xee}, 1)
						switch when {
						case "after_the_return":
						case "after_a_restart":
							n.mustStart(nil)
						case "during_the_wait":
							n.hears(MsgTimeout, 90, types.Hash{})
							n.mustAbstain("before")
						default:
							t.Fatalf("handed back %q", when)
						}
						n.takes(m)
						follows := "nothing"
						if n.s.SafetyHalted() {
							follows = "halts"
						} else if _, pending := n.e.VoteFloor(); pending {
							follows = "waits"
						}
						if !slices.Contains(v.Follows, follows) {
							t.Fatalf("follows %q, want one of %q", follows, v.Follows)
						}
						if n.s.SafetyHalted() != strings.HasPrefix(v.Name, "own_message_for_another_block") {
							t.Fatalf("follows %q", follows) // the record here has the block
						}
						switch follows {
						case "nothing":
							n.mustSign("after its message")
						case "waits":
							n.comesBack(view)
						case "halts":
							n.mustBeHalted(90)
						}
					})
				}
			}
		}
	}
}
