// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// testdata/v14_own_bit_1.json, the cross-client vector file on certificates with the own
// key and on own messages of a member without a floor.

package hotstuff

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

const ownBit1SHA256 = "d6582a7633c28b65a9cc24446a4c22d6fbbae274332c628adb8163678c757086"

func TestOwnBitVectors(t *testing.T) {
	var file struct {
		Schema  string
		Vectors []struct {
			Name  string
			Floor *uint64
			Steps []struct {
				Do       string
				Round    string
				View     ViewNumber
				OwnBit   *bool `json:"own_bit"`
				Verifies *bool
				Then     string
			}
		}
	}
	if err := json.Unmarshal(readPinned(t, "testdata/v14_own_bit_1.json", ownBit1SHA256), &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-v14-own-bit-1" || len(file.Vectors) != 6 {
		t.Fatalf("schema %q, %d vectors", file.Schema, len(file.Vectors))
	}
	for _, v := range file.Vectors {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/separate=%v", v.Name, separate), func(t *testing.T) {
				n := newOpNode(t, separate)
				defer n.stop()
				n.mustStart(v.Floor)
				n.mustAbstain("at the start")
				for i, s := range v.Steps {
					what := fmt.Sprintf("step %d, %s of view %d", i, s.Do, s.View)
					switch s.Do {
					case "certificate":
						n.takesCert(ownCertRounds[s.Round], s.View, *s.OwnBit, s.Verifies == nil || *s.Verifies)
					case "own_vote":
						n.hears(MsgVote, s.View, types.Hash{0x90})
					case "commit":
						n.commit(s.View)
					case "restart":
						n.mustStart(nil)
					case "start_with_floor":
						n.mustStart(opFloor(uint64(s.View)))
					default:
						t.Fatal(what)
					}
					switch s.Then {
					case "waits":
						n.mustAbstain(what)
					case "signs":
						n.mustSign(what)
					default:
						t.Fatalf("%s: then %q", what, s.Then)
					}
				}
			})
		}
	}
}
