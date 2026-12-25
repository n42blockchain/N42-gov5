// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// testdata/v14_start_commands_2.json, the cross-client vector file
// "n42-v14-start-commands-2": its content and its reader.

package hotstuff

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

const startCommands2SHA256 = "dc7db0e9a49c4b2cef36cbd0d5c2f56d032ed397afff6186866b4ed5b06ba579"

type interruptedHandover struct {
	Begun     bool   `json:"first_sign_is_there"`
	Written   string `json:"taken_over"`
	Finished  bool   `json:"second_sign_is_there"`
	SameFile  bool   `json:"command_names_the_same_file"`
	Starts    bool   `json:"starts"`
	GoesOn    bool   `json:"takes_over_again"`
	LeftOut   bool   `json:"left_out_with_a_warning"`
	SignedMid int    `json:"signed_between_the_two_signs"`
}

type leftOverFirstStart struct {
	Flag        bool `json:"first_start_flag"`
	FlagLeftOut bool `json:"first_start_flag_left_out_with_a_warning"`
	leftOverFloor
}

type handoverLock struct {
	RecordView   uint64 `json:"record_in_view"`
	Floor        uint64 `json:"handover_floor"`
	RecordLock   uint64 `json:"lock_of_the_record"`
	HandoverLock uint64 `json:"lock_of_the_handover"`
	SameBlock    bool   `json:"same_block"`
	Starts       bool   `json:"starts"`
	LeftOut      bool   `json:"left_out_with_a_warning"`
	Lost         bool   `json:"record_counts_as_lost"`
}

type firstStartWhileAbstaining struct {
	FlagLeftOut bool `json:"first_start_flag_left_out_with_a_warning"`
	leftOverWhileAbstaining
}

type leftOverWhileAbstaining struct {
	Floor     *uint64 `json:"operator_floor"`
	MayRefuse bool    `json:"may_be_refused"`
	LeftOut   bool    `json:"left_out_with_a_warning"`
	Abstains  bool    `json:"abstains"`
	In32      int     `json:"votes_in_view_32"`
	Timeout32 bool    `json:"timeout_in_view_32"`
	NewView40 bool    `json:"new_view_40"`
	After     bool    `json:"abstains_after_the_commit"`
	Timeout42 bool    `json:"timeout_in_view_42"`
}

func startCommandVectors2() any {
	floor := uint64(17)
	return struct {
		Schema  string         `json:"schema"`
		AddsTo  string         `json:"adds_to"`
		Changes []string       `json:"changes"`
		Rules   []string       `json:"rules"`
		Setup   map[string]any `json:"setup"`
		Vectors []startVector  `json:"vectors"`
	}{
		"n42-v14-start-commands-2",
		"n42-v14-start-commands-1",
		[]string{
			"This file replaces the one of the same name with the sha256 3f1cfcbd2d7690f1cee08825f6cee5f07d3731a692a249c56ef8f5c1ab67d73c.",
			"New: the words 'or with another block at the same view' in the rule for a handover that is still in the command. All cases are as they were. That file had replaced the one with the sha256 38e9ceaf405bcfbbe70409ab3fe7a4c7caa4aac8b29c5db9928b7c24c2b4d3c5, and had two new cases, the last one of a_handover_start_that_was_interrupted and the last one of a_lock_below_that_of_the_handover, and a new first rule.",
		},
		[]string{
			"Read the first file together with this one. Its rule for a floor that is still in the command is for a member that does not abstain, and its rule for a handover that is still in the command does not name the lock. The rules here say the rest, and where they are narrower, they count.",
			"The start with a handover writes two signs into the directory. The first one says that this handover was begun here, and is durable before anything of it is taken over. The second one says that it is finished, and is written after everything of it is durable. Between the two nothing is signed, and every step may be done again.",
			"The same handover is the same file: the hash of the whole file is the same, besides key, chain and floor. The first sign holds that hash.",
			"The first sign goes only onto a record that could take the handover. It does not make another record a fitting one.",
			"A start with the command of a handover that was begun here and is not finished goes on with it. With another file it is refused. Once it is finished, the command has no effect, with a warning.",
			"The rule of the first file for a handover that is still in the command is narrower: the command has no effect, with a warning, only if the record has passed the floor of the handover and its lock is not below that of the handover, by view, and at the same view for the same block. Otherwise the start is refused and names both locks. A record that has passed the floor with a lower lock, or with another block at the same view, counts as lost.",
			"The flag of a first start that is still in the command of a member with a record of its own has no effect, with a warning. A floor beside it has the effect that it has without the flag.",
			"A floor that is still in the command of a member that abstains ends nothing, also in a view above that floor. The abstention goes on until a commit above the floor is held durably, with the block and all blocks before it.",
			"The flag of a first start at a member that abstains has no effect, with a warning: it ends nothing and takes no floor away. A client may refuse that start instead ('may_be_refused': true). Then nothing is signed, the directory stays as it was, and the numbers hold for the next start, without the flag.",
		},
		map[string]any{
			"members": 4, "leader_tenure": 8, "leader_of_view_16": 2, "leader_of_view_24": 3, "leader_of_view_32": 0, "leader_of_view_40": 1, "leader_of_view_48": 2,
			"blocks": map[string]string{"P": "of view 8, on genesis", "L": "of view 32, on P", "E": "of view 41, on P",
				"A": "of view 16, on P", "C": "of view 24, on P", "F": "of view 48, on P"},
			"note": "Every proposal carries PrepareQC(8). TC(9) enters view 16, TC(16) view 24, TC(24) view 32, TC(32) view 40, TC(40) view 48, and CommitQC(41) view 42. All votes are of the first round. " +
				"A client without handovers has no command of the vectors a_handover_start_that_was_interrupted and a_lock_below_that_of_the_handover. gov5 is one: its reader checks those cases against the rules only.",
		},
		[]startVector{
			{"a_handover_start_that_was_interrupted", "A record that could take the handover. The start with it was stopped, and the member starts again with a handover in the command. 'taken_over' is what of the handover was durable at the stop.",
				[]interruptedHandover{
					{true, "nothing", false, true, true, true, false, 0},
					{true, "half", false, true, true, true, false, 0},
					{true, "half", false, false, false, false, false, 0},
					{true, "all", true, true, true, false, true, 0},
					{true, "all", false, true, true, true, false, 0},
				},
				"In the first two cases and in the last one the start ends as one that was never stopped. In the third one the other file has the same key, chain and floor, and the refused start leaves the directory as it was. In the fourth one the member starts by its own record. In the last one the second sign is missing, so the handover is not finished, although everything of it is there."},
			{"a_floor_left_in_the_command_of_an_abstaining_member", "Member 1 lost its record and started with floor 17 from its operator. It abstains. TC(9) and then TC(24) brought it to view 32, above the floor, and it stops there. Each start is a case of its own, from the same record; null is a start without the floor.",
				[]leftOverWhileAbstaining{
					{&floor, false, true, true, 0, false, false, false, true},
					{nil, false, false, true, 0, false, false, false, true},
				},
				"The member restarts. L is offered in view 32, the timer of view 32 ends, and the Timeouts of view 32 of the members 0, 2 and 3 come, with which member 1 can form TC(32). It leads view 40. Then P and E come, and CommitQC(41) for E, and the timer of view 42 ends. This is done again from the same record with two starts by the same command, one after the other, and the numbers are the same."},
			{"a_first_start_flag_left_beside_a_floor", "Member 1 has the complete record of a_floor_left_in_the_command in the first file: it started with floor 0, entered view 16 by TC(9), voted for A there, and stopped in view 16. The floor is above the record. The command has the flag of a first start from a head, or not. Each case is of its own, from the same record.",
				[]leftOverFirstStart{
					{true, true, leftOverFloor{33, false, false, 0, true, 1}},
					{false, false, leftOverFloor{33, false, false, 0, true, 1}},
				},
				"The steps are those of the first file. The member restarts with the command. TC(16) comes, C is offered in view 24, and the timer of view 24 ends. Then TC(40) comes, and F is offered in view 48. This is done again from the same record with two starts by the same command, one after the other, and the numbers are the same."},
			{"a_lock_below_that_of_the_handover", "A member has an ordinary record that has passed the floor of the handover in its command. Key and chain are the same. The locks are given by view.",
				[]handoverLock{
					{100, 50, 30, 40, false, false, false, true},
					{100, 50, 40, 40, true, true, true, false},
					{100, 50, 90, 40, false, true, true, false},
					{100, 50, 40, 40, false, false, false, true},
				},
				"The refused start signs nothing, leaves the directory as it was, and names both locks. No other command mends that record."},
			{"a_first_start_flag_at_an_abstaining_member", "Member 1 is where a_floor_left_in_the_command_of_an_abstaining_member has it: abstaining, with floor 17 given, in view 32. Its command has the flag of a first start from a head beside the floor.",
				[]firstStartWhileAbstaining{
					{true, leftOverWhileAbstaining{&floor, true, true, true, 0, false, false, false, true}},
				},
				"The steps are those of that vector."},
		},
	}
}

// gov5 has no handover. The cases are checked against the rules only.
func TestStartCommandsInterruptedHandover(t *testing.T) {
	var cases []interruptedHandover
	startCasesOf(t, "2", startCommands2SHA256, 5, "a_handover_start_that_was_interrupted", &cases)
	if len(cases) != 5 {
		t.Fatalf("%d cases", len(cases))
	}
	for i, c := range cases {
		want := c
		want.Starts, want.GoesOn, want.LeftOut, want.SignedMid = c.SameFile, c.SameFile && !c.Finished, c.SameFile && c.Finished, 0
		if c != want || !c.Begun || c.Finished && c.Written != "all" {
			t.Errorf("case %d: %+v, want %+v", i, c, want)
		}
	}
}

func TestStartCommandsLeftOverFloorWhileAbstaining(t *testing.T) {
	var cases []leftOverWhileAbstaining
	startCasesOf(t, "2", startCommands2SHA256, 5, "a_floor_left_in_the_command_of_an_abstaining_member", &cases)
	if len(cases) != 2 {
		t.Fatalf("%d cases", len(cases))
	}
	for _, c := range cases {
		for starts := 1; starts <= 2; starts++ {
			t.Run(fmt.Sprintf("floor=%v/starts=%d", c.Floor != nil, starts), func(t *testing.T) { c.play(t, starts, nil) })
		}
	}
}

// play starts member 1, which abstains in view 32, again, starts times with the same
// command, and compares what it signs afterwards. head is the block that a first start
// flag names, nil for no flag. gov5 refuses the flag there, so the last start is without.
func (c leftOverWhileAbstaining) play(t *testing.T, starts int, head *types.Hash) {
	n, db, floor := newLostNet(t), memdb.NewTestDB(t), uint64(17)
	n.blocks["L"], n.blocks["E"] = types.Hash{0x4c, 32}, types.Hash{0x45, 41}
	if err := n.start(1, db, &floor); err != nil {
		t.Fatal(err)
	}
	n.enters(1, 9, 16)
	n.enters(1, 24, 32)
	if head != nil {
		if !c.MayRefuse {
			t.Fatal("gov5 refuses this start, and the file does not allow it")
		}
		before := rsTable(t, db)
		for k := range starts {
			if err := n.startFrom(1, db, c.Floor, head); !errors.Is(err, ErrReplayStart) {
				t.Fatalf("start %d with the flag: %v, want refused", k+1, err)
			} else {
				t.Log(err)
			}
		}
		if !bytes.Equal(before, rsTable(t, db)) {
			t.Fatal("the refused start wrote")
		}
	}
	for k := range starts {
		lines := testlog.Lines(t, "--consensus.vote-floor has no effect", func() {
			if err := n.start(1, db, c.Floor); err != nil {
				t.Fatalf("start %d: %v", k+1, err)
			}
		})
		if (len(lines) == 1) != c.LeftOut {
			t.Fatalf("start %d: left out %v, want %v", k+1, len(lines) == 1, c.LeftOut)
		}
	}
	if view := n.engines[1].CurrentView(); view != 32 {
		t.Fatalf("back in view %d, want 32", view)
	}
	got := c
	_, got.Abstains = n.engines[1].VoteFloor()
	got.In32 = n.offered(1, "L", "P", 32, n.qc8)
	got.Timeout32, _ = n.sends(1, 32, func() { n.timerEnds(1) })
	_, got.NewView40 = n.sends(1, 40, func() { n.othersTimeOut(1, 32, 40) })
	p1Executed(t, n.engines[1], n.blocks["E"], n.blocks["P"])
	n.receive(1, "CommitQC E", 41)
	_, got.After = n.engines[1].VoteFloor()
	got.Timeout42, _ = n.sends(1, 42, func() { n.timerEnds(1) })
	if got != c {
		t.Fatalf("%+v, want %+v", got, c)
	}
}

func TestStartCommandsFirstStartFlagWhileAbstaining(t *testing.T) {
	var cases []firstStartWhileAbstaining
	startCasesOf(t, "2", startCommands2SHA256, 5, "a_first_start_flag_at_an_abstaining_member", &cases)
	if len(cases) != 1 || !cases[0].FlagLeftOut {
		t.Fatalf("cases %+v", cases)
	}
	for starts := 1; starts <= 2; starts++ {
		t.Run(fmt.Sprintf("starts=%d", starts), func(t *testing.T) { cases[0].play(t, starts, &types.Hash{9}) })
	}
}

// gov5 has no handover. The cases are checked against the rule only.
func TestStartCommandsLockOfTheHandover(t *testing.T) {
	var cases []handoverLock
	startCasesOf(t, "2", startCommands2SHA256, 5, "a_lock_below_that_of_the_handover", &cases)
	if len(cases) != 4 {
		t.Fatalf("%d cases", len(cases))
	}
	for i, c := range cases {
		covers := c.RecordLock > c.HandoverLock || c.RecordLock == c.HandoverLock && c.SameBlock
		if c.RecordView <= c.Floor || c.Starts != covers || c.LeftOut != covers || c.Lost == covers {
			t.Errorf("case %d: %+v, the lock covers that of the handover: %v", i, c, covers)
		}
	}
}

func TestStartCommandsFirstStartFlagBesideAFloor(t *testing.T) {
	var cases, first []leftOverFirstStart
	startCasesOf(t, "2", startCommands2SHA256, 5, "a_first_start_flag_left_beside_a_floor", &cases)
	startCases(t, "a_floor_left_in_the_command", &first)
	if len(cases) != 2 || !cases[0].Flag || cases[1].Flag {
		t.Fatalf("cases %+v", cases)
	}
	for _, c := range cases {
		if c.leftOverFloor != first[2].leftOverFloor {
			t.Fatalf("%+v, and %+v in the first file", c.leftOverFloor, first[2].leftOverFloor)
		}
		var head *types.Hash
		if c.Flag {
			head = &types.Hash{9}
		}
		for starts := 1; starts <= 2; starts++ {
			t.Run(fmt.Sprintf("flag=%v/starts=%d", c.Flag, starts), func(t *testing.T) { c.play(t, starts, head, c.FlagLeftOut) })
		}
	}
}
