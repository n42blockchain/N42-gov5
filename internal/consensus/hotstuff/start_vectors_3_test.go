// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// testdata/v14_start_commands_3.json, the cross-client vector file
// "n42-v14-start-commands-3": its content and its reader.

package hotstuff

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

const startCommands3SHA256 = "bd6be9c5f3f6fd610847f1758395a24a6eb4f4994fa100a4a8720d36e5e53537"

const startCommands3Vectors = 9

type handoverFloor struct {
	Floor     uint64 `json:"floor_of_the_handover"`
	Command   uint64 `json:"floor_in_the_command"`
	SameFile  bool   `json:"command_names_the_same_file"`
	Starts    bool   `json:"starts"`
	WaitsWith uint64 `json:"floor_on_disk_afterwards"`
}

type handoverStage struct {
	OnDisk      string `json:"on_disk"`
	Command     string `json:"command"`
	File        bool   `json:"file_is_readable"`
	Sealed      bool   `json:"sealed_directory_is_readable"`
	Starts      bool   `json:"starts"`
	StartEnds   bool   `json:"the_start_ends_the_wait"`
	CommitEnds  bool   `json:"a_commit_above_the_floor_ends_the_wait"`
	ThenOnDisk  string `json:"on_disk_afterwards"`
	WithWarning bool   `json:"command_left_out_with_a_warning"`
}

type floorReporter struct {
	Member    int     `json:"member"`
	By        string  `json:"entered_by,omitempty"`
	CertView  uint64  `json:"of_view,omitempty"`
	SignedIn  uint64  `json:"signed_in_view,omitempty"`
	Floor     uint64  `json:"holds_floor,omitempty"`
	Restarted bool    `json:"restarted_right_after,omitempty"`
	Lies      bool    `json:"reports_genesis_falsely,omitempty"`
	Reports   *uint64 `json:"report_enters"`
}

type floorRound struct {
	Name     string          `json:"name"`
	What     string          `json:"what"`
	Kind     string          `json:"lost_member_signed"`
	View     uint64          `json:"in_view"`
	JoinedBy []uint64        `json:"joined_from_the_view_before_the_reports_by_timeouts_of,omitempty"`
	JoinedIn uint64          `json:"was_in_view_before_it_joined,omitempty"`
	Others   []floorReporter `json:"others_that_are_asked"`
	Floor    *uint64         `json:"collected_floor"`
	Follows  string          `json:"old_message_heard_after_the_return"`
}

type ownCount struct {
	Start  string `json:"start"`
	InWait int    `json:"own_messages_above_the_floor_in_the_wait"`
	First  string `json:"first_one_above_the_base_after_the_return"`
	Next   string `json:"first_one_after_the_next_return"`
}

type lossInWait struct {
	Before    string  `json:"member_before"`
	Own       uint64  `json:"own_message_heard_of_view"`
	Lost      bool    `json:"then_a_message_is_lost_unchecked"`
	Operator  *uint64 `json:"floor_in_the_command_of_the_next_start"`
	MayRefuse bool    `json:"that_start_may_be_refused"`
	Collected *uint64 `json:"floor_collected_after_that"`
	Above     uint64  `json:"commit_must_be_above"`
}

type givenFloorReader struct {
	Present uint64 `json:"present_view"`
	Enters  uint64 `json:"highest_certificate_enters"`
}

type givenFloor struct {
	What     string             `json:"what"`
	Others   []givenFloorReader `json:"other_members_read"`
	KeySeen  uint64             `json:"highest_view_found_for_the_key"`
	Before   uint64             `json:"highest_floor_ever_given_to_the_key"`
	Entry    uint64             `json:"view_entered_without_a_certificate"`
	Least    *uint64            `json:"least_floor"`
	TooLow   []uint64           `json:"too_low,omitempty"`
	SignedIn uint64             `json:"lost_member_signed_in_view,omitempty"`
}

type onlyValidator struct {
	Record  string  `json:"record"`
	Trace   string  `json:"beside_it"`
	Floor   *uint64 `json:"operator_floor"`
	Starts  bool    `json:"starts"`
	Signs   bool    `json:"signs_at_once"`
	MayWait bool    `json:"may_wait_for_floor_0,omitempty"`
}

type reportsStart struct {
	Record    string  `json:"record"`
	Allowed   bool    `json:"floor_from_reports_allowed"`
	Operator  *uint64 `json:"operator_floor"`
	Refuses   bool    `json:"start_is_refused,omitempty"`
	MayRefuse bool    `json:"that_start_may_be_refused,omitempty"`
	Collects  bool    `json:"collects_a_floor"`
	OnDisk    uint64  `json:"floor_on_disk_before_a_commit"`
	EndsAbove *uint64 `json:"a_commit_above_this_view_ends_the_wait"`
}

// lossCase is a wait in which messages have to give way. Each entry of Brings is a peer
// and what it brings, in this order.
type lossCase struct {
	Floor     string      `json:"floor"`
	Brings    []lossBrung `json:"brings"`
	NoCopy    bool        `json:"no_copy_can_come_any_more,omitempty"`
	EndsAbove *uint64     `json:"a_commit_above_this_view_ends_the_wait"`
}

type lossBrung struct {
	Peer string `json:"peer"`
	What string `json:"messages"`
}

const (
	lossGiven     = "22, from the operator"
	lossCollected = "22, from view reports"

	lossOthers   = "false ones that name another member, more than its bound"
	lossFalseOwn = "false ones that name the own key, more than its bound"
	lossTrueOwn  = "the true one of the own key in view 80"
	lossUnlooked = "one that names the own key, dropped before anybody looked at it"
	lossOther    = "one of another member, dropped before anybody looked at it"
)

const (
	reportsLost      = "lost"
	reportsEmpty     = "there, with 0 bytes"
	reportsZeros     = "there, with 32 zero bytes"
	reportsBegan     = "waits, no floor collected yet"
	reportsCollected = "waits, a collected floor of 24 is on disk"
	reportsLoss      = "waits, a collected floor of 24 is on disk, then a message was lost unchecked"
	reportsGiven     = "waits, a floor of 30 from the operator is on disk"

	countLost   = "lost record, collected floor"
	countGiven  = "lost record, given floor"
	countRecord = "complete record"
	countHalted = "second signer halt that people have ended"
	countWaits  = "waits"
	countHalts  = "halts"

	stageBegun     = "begun"
	stageNote      = "begun, note written"
	stageFinished  = "finished, the end of the wait not written"
	stageEnded     = "finished, the end of the wait written"
	stageByCommit  = "finished, by a commit"
	commandPlain   = "plain"
	commandTheSame = "the handover"
)

func startCommandVectors3() any {
	u := func(v uint64) *uint64 { return &v }
	silent := (*uint64)(nil)
	in := func(member int, qc, view uint64) floorReporter {
		return floorReporter{Member: member, By: "PrepareQC", CertView: qc, SignedIn: view, Reports: u(qc + 1)}
	}
	liar := func(member int) floorReporter { return floorReporter{Member: member, Lies: true, Reports: u(1)} }
	restarted := in(2, 16, 17)
	restarted.Restarted = true
	return struct {
		Schema  string         `json:"schema"`
		AddsTo  []string       `json:"adds_to"`
		Changes []string       `json:"changes"`
		Rules   []string       `json:"rules"`
		Setup   map[string]any `json:"setup"`
		Vectors []startVector  `json:"vectors"`
	}{
		"n42-v14-start-commands-3",
		[]string{"n42-v14-start-commands-1", "n42-v14-start-commands-2"},
		[]string{
			"The third rule of the second file, on the same handover, names the floor beside file, key and chain. The first rule here replaces it: the floor may be higher at a later start. The cases of the second file stay as they are.",
			"New: the vectors of this file.",
		},
		[]string{
			"The same handover is the same file, by the hash of the whole file, with the same key and chain. The floor in the command may be higher at a later start before the end: it goes to disk first and counts from then on. A lower floor and another file are refused.",
			"The first write into the new directory says that the member waits with the given floor and that the handover of this file was begun. Then the note of use goes into the sealed directory, then 'note written' into the new one, and only then blocks, lock and the rest.",
			"Between 'begun' and 'note written' nothing ends the wait, no commit above the floor either. Only the same command goes on. After 'note written' a plain start waits with the floor; a commit above it ends the wait, and the same write says that the handover is finished, by a commit.",
			"Once 'finished' is on disk, neither the note nor the sealed directory is needed. If the end of the wait is not written yet, the start goes on to it, without a further commit. A file that is named in the command and cannot be read refuses the start, with the text to take it out of the command.",
			"A collected floor is the view after a timeout of N, and N is the highest of the views that the certificates in the reports enter. 2f+1 distinct other members are counted. A member gives no report while its certificate enters below a view that it has signed in or below a floor that it holds, or while it waits. The wait ends with a commit above the floor.",
			"During a wait an own message above the floor raises the view that the commit must be above, on disk first, and never halts. Above a given floor the first one is a counted case, above a collected floor none is. After the return only an own message above the base is evidence: above every view in the record, the floor, the last such view and the commit that ended the wait. The first one sends the member back to wait and is counted; if the directory has a counted case already, it halts.",
			"A floor for a lost record is worked out after the old process has stopped for good and no copy of it runs. At least 2f+1 other members are read, of each the higher one of its present view and the view that its highest certificate enters. N is the highest single value of all that were read. The floor is at or above the view after a timeout of N, N plus one tenure, one above every view found for the key, every floor ever given to the key, and a view that the member entered without a certificate. With fewer members read there is no floor. A higher floor is always allowed.",
			"With more than one validator a member collects a floor from view reports only in a start that allows it, by a flag of the command line. The flag is not on by itself, not in a configuration file and not on disk: each start needs it anew. Without it a lost record waits for a floor from the operator, says so at intervals, and signs nothing; requests for reports are answered as before. After a restart a floor that was collected before is the least value of a later floor and ends nothing by itself; one that the operator gave still counts.",
			"A message that is lost unchecked ends a collected floor, and it is collected anew. A floor from the operator, or of a handover, is above all that the key may have signed: it ends only if the message names the own key and no copy of it can come any more. The messages that name the own key are checked first, and counted for each peer that brought them.",
			"The only validator of a chain with a lost record does not wait: with a floor above 0, or beside a trace of the chain, the start is refused with the reason. The way out is a new genesis. A complete record with a floor is as with more validators.",
		},
		map[string]any{
			"members": 7, "faulty": 2, "leader_tenure": 8, "lost_member": 1, "floor_from_reports_allowed": true,
			"note": "The view after a timeout of 9 is 16, of 12 is 16, of 17 and of 23 is 24, of 41 is 48. A report_enters of null is a member that gives no report, a collected_floor of null a round that does not complete. " +
				"Members that are not listed do not answer. Every start of a case allows a floor from reports, unless the case has that field itself; the same holds for the earlier files. A client without handovers has no command of the first two vectors. gov5 is one: its reader checks them against the rules only.",
		},
		[]startVector{
			{"the_floor_of_a_handover_that_was_begun", "The handover was begun here with a floor and is not finished. The member starts again with a handover in the command.",
				[]handoverFloor{
					{50, 50, true, true, 50},
					{50, 60, true, true, 60},
					{50, 40, true, false, 50},
					{50, 60, false, false, 50},
				},
				"A refused start signs nothing and leaves the directory as it was."},
			{"the_stages_of_a_handover", "The process stopped at a stage, and the member starts again. Then a commit above the floor comes, with its block and all blocks before it.",
				[]handoverStage{
					{stageBegun, commandPlain, true, true, true, false, false, stageBegun, false},
					{stageBegun, commandPlain, false, false, true, false, false, stageBegun, false},
					{stageNote, commandPlain, true, true, true, false, true, stageByCommit, false},
					{stageNote, commandPlain, false, false, true, false, true, stageByCommit, false},
					{stageFinished, commandPlain, false, false, true, true, false, stageEnded, false},
					{stageFinished, commandTheSame, true, false, true, true, false, stageEnded, false},
					{stageFinished, commandTheSame, false, true, false, false, false, stageFinished, false},
					{stageEnded, commandTheSame, true, true, true, false, false, stageEnded, true},
					{stageEnded, commandTheSame, true, false, true, false, false, stageEnded, true},
					{stageEnded, commandTheSame, false, true, false, false, false, stageEnded, false},
				},
				"In the first two cases the member goes on waiting after the commit. At 'finished, the end of the wait not written' the start writes the end and needs no further commit; while the block of the handover's lock is not here, nothing is signed. At 'the end of the wait written' the member does not wait: the record has passed the floor, and its lock is not below that of the handover. A refusal says to take the file out of the command."},
			{"a_collected_floor_covers_the_key", "Member 1 signed in a view, lost its record, and collects a floor from the others.",
				[]floorRound{
					{"a_timeout_certificate_over_a_tenure", "TC(9) brought member 1 to view 16. The others had signed Timeout(9).", "Timeout", 16, nil, 0,
						[]floorReporter{in(0, 8, 9), in(2, 8, 9), in(3, 8, 9), in(4, 8, 9), in(5, 8, 9)}, u(16), "nothing"},
					{"a_join", "Member 1 joined view 16 by the Timeouts of three others and signed there.", "Timeout", 16, []uint64{16, 16, 16}, 9,
						[]floorReporter{{Member: 0, By: "TC", CertView: 9, SignedIn: 16, Reports: u(16)}, {Member: 2, By: "TC", CertView: 9, SignedIn: 16, Reports: u(16)},
							{Member: 3, By: "TC", CertView: 9, SignedIn: 16, Reports: u(16)}, in(4, 8, 9), in(5, 8, 9)}, u(24), "nothing"},
					{"two_false_reports", "PrepareQC(17) of the members 0, 1, 2, 5 and 6 brought member 1 to view 18. The reports of 5 and 6 are false, and member 0 does not answer.", "Vote", 18, nil, 0,
						[]floorReporter{in(2, 16, 17), in(3, 11, 12), in(4, 11, 12), liar(5), liar(6)}, u(24), "nothing"},
					{"a_reporter_that_restarted", "As before, and member 2 restarted right after it signed in view 17. It has the block of PrepareQC(16); without it, it may give no report.", "Vote", 18, nil, 0,
						[]floorReporter{restarted, in(3, 11, 12), in(4, 11, 12), liar(5), liar(6)}, u(24), "nothing"},
					{"a_join_below_every_other_member", "Member 0 is in view 48 by TC(41). Member 1 joined view 44 by its Timeout(48) and two of view 44, and signed there. Member 0 does not answer.", "Timeout", 44, []uint64{48, 44, 44}, 41,
						[]floorReporter{in(2, 40, 41), in(3, 40, 41), in(4, 40, 41), liar(5), liar(6)}, u(48), "nothing"},
					{"a_reporter_with_a_floor", "PrepareQC(23) brought member 1 to view 24. Member 6 holds a floor that its certificate does not reach.", "Vote", 24, nil, 0,
						[]floorReporter{in(0, 22, 23), in(2, 11, 12), in(3, 11, 12), liar(4), liar(5), {Member: 6, By: "PrepareQC", CertView: 11, Floor: 1000, Reports: silent}}, u(24), "nothing"},
					{"a_reporter_with_a_floor_does_not_fill_a_round", "The same, and member 0 does not answer.", "Vote", 24, nil, 0,
						[]floorReporter{in(2, 11, 12), in(3, 11, 12), liar(4), liar(5), {Member: 6, By: "PrepareQC", CertView: 11, Floor: 1000, Reports: silent}}, nil, "it still waits"},
					{"all_new_from_one_head", "All members made their first start from one head of view 8, with floor 1000. Member 1 lost its record then.", "Timeout", 9, nil, 0,
						[]floorReporter{{Member: 0, By: "head", CertView: 8, Floor: 1000, Reports: silent}, {Member: 2, By: "head", CertView: 8, Floor: 1000, Reports: silent},
							{Member: 3, By: "head", CertView: 8, Floor: 1000, Reports: silent}, {Member: 4, By: "head", CertView: 8, Floor: 1000, Reports: silent},
							{Member: 5, By: "head", CertView: 8, Floor: 1000, Reports: silent}, {Member: 6, By: "head", CertView: 8, Floor: 1000, Reports: silent}}, nil, "it still waits"},
				},
				"A commit of the view after the floor comes, with its block and all blocks before it, and ends the wait. Then the old message of member 1 is handed to it, and it goes on signing. A higher floor is right too."},
			{"own_messages_and_the_count", "A member hears messages with its own signature, each one of a higher view than all before.",
				[]ownCount{
					{countLost, 0, countWaits, countHalts},
					{countLost, 4, countWaits, countHalts},
					{countGiven, 0, countWaits, countHalts},
					{countGiven, 1, countHalts, ""},
					{countGiven, 4, countHalts, ""},
					{countRecord, 0, countWaits, countHalts},
					{countHalted, 0, countHalts, ""},
					{countHalted, 4, countHalts, ""},
				},
				"None of the messages in the wait halts the member. Each return is a commit above every view heard. A restart after any step changes nothing."},
			{"a_loss_while_it_waits_above_an_own_message", "A member hears a message with its own signature that is not in its record and waits for a commit above its view. Then, where the case says so, a message is lost unchecked. The member starts again with a floor from its operator, and later collects one where the case has one.",
				[]lossInWait{
					{countRecord, 90, true, u(95), true, u(104), 104},
					{countGiven, 90, true, u(95), true, u(104), 104},
					{countLost, 90, true, u(95), true, u(104), 104},
					{countRecord, 90, true, nil, false, u(24), 90},
					{countGiven, 90, true, nil, false, u(24), 90},
					{countRecord, 90, false, u(95), true, nil, 90},
				},
				"The view of the own message stands in the place of any floor: one in the command does nothing, and the start goes on with a warning or is refused. After the loss only a floor from reports that were collected since lifts the bar; the commit must be above the own message and above that floor."},
			{"a_floor_that_an_operator_works_out", "The numbers are read after the old process has stopped for good. A 0 is: none found, none given, none entered.",
				[]givenFloor{
					{"the others are in about the same view", []givenFloorReader{{10, 10}, {9, 9}, {10, 10}, {10, 9}, {9, 9}}, 0, 0, 0, u(18), []uint64{11, 17}, 0},
					{"one member is ahead of the others", []givenFloorReader{{9, 9}, {10, 10}, {10, 10}, {16, 16}, {12, 12}}, 0, 0, 0, u(24), []uint64{17, 23}, 0},
					{"the views of the others are not equal", []givenFloorReader{{10, 10}, {10, 10}, {10, 10}, {10, 10}, {20, 20}}, 0, 0, 0, u(28), []uint64{11, 18, 24, 27}, 0},
					{"a certificate leads further than the present view", []givenFloorReader{{9, 9}, {10, 48}, {10, 10}, {16, 16}, {12, 12}, {9, 9}}, 0, 0, 0, u(56), []uint64{24, 55}, 0},
					{"the log of the lost member shows a view", []givenFloorReader{{10, 10}, {9, 9}, {10, 10}, {10, 9}, {9, 9}}, 30, 0, 0, u(31), []uint64{18, 30}, 30},
					{"an earlier floor", []givenFloorReader{{10, 10}, {9, 9}, {10, 10}, {10, 9}, {9, 9}}, 30, 40, 0, u(40), []uint64{31, 39}, 0},
					{"a view entered without a certificate", []givenFloorReader{{10, 10}, {9, 9}, {10, 10}, {10, 9}, {9, 9}}, 30, 40, 1000, u(1000), []uint64{40, 999}, 1000},
					{"four others only", []givenFloorReader{{10, 10}, {9, 9}, {10, 10}, {16, 16}}, 0, 0, 0, nil, nil, 0},
				},
				"Every floor from least_floor on is right. Those of too_low are not. A least_floor of null is: no floor, wait or ask."},
			{"the_only_validator", "The chain has one validator.",
				[]onlyValidator{
					{"lost", "nothing", nil, true, true, true},
					{"lost", "nothing", u(0), true, true, false},
					{"lost", "nothing", u(20), false, false, false},
					{"lost", "a block of view 16", nil, false, false, false},
					{"lost", "a block of view 16", u(17), false, false, false},
					{"lost", "a snapshot", nil, false, false, false},
					{"moved, without a signature and without an own mark", "nothing", nil, false, false, false},
					{"after a first start with its own mark, stopped before the first signature", "nothing", nil, true, true, false},
					{"complete", "nothing", nil, true, true, false},
					{"complete", "nothing", u(20), true, true, false},
				},
				"A refused start signs nothing and leaves the directory as it was. With floor 20 on the complete record the member votes above it only, and its Timeouts are as without. A client may let the first case wait until it is started with floor 0 ('may_wait_for_floor_0'); its first start writes the own mark with floor 0 only."},
			{"a_floor_from_reports_only_where_the_start_allows_it", "A member of four starts in the state that the case says. The three others answer each request for a view report; what they report gives floor 24. Then commits come, with their blocks and all blocks before them.",
				[]reportsStart{
					{Record: reportsLost},
					{Record: reportsEmpty, MayRefuse: true},
					{Record: reportsZeros, MayRefuse: true},
					{Record: reportsLost, Allowed: true, Collects: true, OnDisk: 24, EndsAbove: u(24)},
					{Record: reportsBegan},
					{Record: reportsBegan, Allowed: true, Collects: true, OnDisk: 24, EndsAbove: u(24)},
					{Record: reportsCollected, OnDisk: 24},
					{Record: reportsCollected, Allowed: true, Collects: true, OnDisk: 24, EndsAbove: u(24)},
					{Record: reportsCollected, Operator: u(23), Refuses: true, OnDisk: 24},
					{Record: reportsCollected, Operator: u(24), OnDisk: 24, EndsAbove: u(24)},
					{Record: reportsCollected, Operator: u(30), OnDisk: 30, EndsAbove: u(30)},
					{Record: reportsLoss, OnDisk: 24},
					{Record: reportsLoss, Allowed: true, Collects: true, OnDisk: 24, EndsAbove: u(24)},
					{Record: reportsLoss, Operator: u(23), Refuses: true, OnDisk: 24},
					{Record: reportsLoss, Operator: u(30), OnDisk: 30, EndsAbove: u(30)},
					{Record: reportsGiven, OnDisk: 30, EndsAbove: u(30)},
				},
				"While the member waits it signs nothing. A null for the commit is: none ends the wait. A member that does not collect asks for no report. A record without content is never taken for that of a new member, whether the start is refused or waits. A client that keeps the record in a file reads those two cases as the size of the file."},
			{"messages_that_give_way_in_the_wait", "A member of four waits with floor 22. The peers a and b bring gossip messages, in the order given, faster than the member checks them. Each peer has a bound for the messages that name the own key. Then commits come.",
				[]lossCase{
					{Floor: lossGiven, Brings: []lossBrung{{"a", lossOthers}}, EndsAbove: u(22)},
					{Floor: lossGiven, Brings: []lossBrung{{"a", lossFalseOwn}}, EndsAbove: u(22)},
					{Floor: lossGiven, Brings: []lossBrung{{"a", lossFalseOwn}, {"b", lossTrueOwn}}, EndsAbove: u(80)},
					{Floor: lossGiven, Brings: []lossBrung{{"b", lossTrueOwn}, {"a", lossFalseOwn}}, EndsAbove: u(80)},
					{Floor: lossGiven, Brings: []lossBrung{{"a", lossFalseOwn}, {"a", lossTrueOwn}, {"a", lossFalseOwn}, {"b", lossTrueOwn}}, EndsAbove: u(80)},
					{Floor: lossGiven, Brings: []lossBrung{{"a", lossOther}}, NoCopy: true, EndsAbove: u(22)},
					{Floor: lossGiven, Brings: []lossBrung{{"a", lossUnlooked}}, NoCopy: true},
					{Floor: lossCollected, Brings: []lossBrung{{"a", lossOther}}, NoCopy: true},
					{Floor: lossCollected, Brings: []lossBrung{{"a", lossUnlooked}}, NoCopy: true},
				},
				"A null for the commit is: none ends the wait with this floor. A given floor has to be given anew then, a collected one is collected anew. A message beyond the bound of its peer is dropped with a warning that names the peer; a copy of the same bytes from another peer counts all the same. 'no_copy_can_come_any_more' is a road on which that is not so; a client without such a road skips those cases."},
		},
	}
}

func startCases3(t *testing.T, vector string, want int, cases any, n func() int) {
	t.Helper()
	startCasesOf(t, "3", startCommands3SHA256, startCommands3Vectors, vector, cases)
	if n() != want {
		t.Fatalf("%d cases, want %d", n(), want)
	}
}

// gov5 has no handover. The cases are checked against the rules only.
func TestStartCommandsFloorOfABegunHandover(t *testing.T) {
	var cases []handoverFloor
	startCases3(t, "the_floor_of_a_handover_that_was_begun", 4, &cases, func() int { return len(cases) })
	for i, c := range cases {
		want := c
		want.Starts, want.WaitsWith = c.SameFile && c.Command >= c.Floor, c.Floor
		if want.Starts {
			want.WaitsWith = c.Command
		}
		if c != want {
			t.Errorf("case %d: %+v, want %+v", i, c, want)
		}
	}
}

// gov5 has no handover. The cases are checked against the rules only.
func TestStartCommandsStagesOfAHandover(t *testing.T) {
	var cases []handoverStage
	startCases3(t, "the_stages_of_a_handover", 10, &cases, func() int { return len(cases) })
	after := map[string]string{stageBegun: stageBegun, stageNote: stageByCommit, stageFinished: stageEnded, stageEnded: stageEnded}
	done := map[string]bool{stageFinished: true, stageEnded: true} // then the sealed directory is not needed
	for i, c := range cases {
		want := c
		want.Starts = c.Command == commandPlain || c.File && (c.Sealed || done[c.OnDisk])
		want.StartEnds = want.Starts && c.OnDisk == stageFinished
		want.CommitEnds = want.Starts && c.OnDisk == stageNote
		want.ThenOnDisk = c.OnDisk
		if want.Starts {
			want.ThenOnDisk = after[c.OnDisk]
		}
		want.WithWarning = want.Starts && c.Command == commandTheSame && c.OnDisk == stageEnded
		if c != want {
			t.Errorf("case %d: %+v, want %+v", i, c, want)
		}
	}
}

// floorCert is the certificate that a reporter entered its view by.
func floorCert(t *testing.T, setup *testSetup, r floorReporter) *VerifiedViewReport {
	t.Helper()
	switch r.By {
	case "TC":
		tc := p1TC(t, setup, r.CertView, GenesisQC())
		return &VerifiedViewReport{Kind: ViewReportKindTC, CertView: r.CertView, TC: &tc}
	case "PrepareQC":
		qc := p1VoteQC(t, setup, p1TestIdentity, r.CertView, types.Hash{0x51, byte(r.CertView)})
		return &VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: r.CertView, QC: &qc}
	}
	t.Fatalf("certificate %q", r.By)
	return nil
}

// reporter returns the member of r, where the case has it.
func (r floorReporter) reporter(t *testing.T, setup *testSetup) *ConsensusEngine {
	t.Helper()
	db, zero := memdb.NewTestDB(t), uint64(0)
	start := func(floor *uint64, head *types.Hash) (*ConsensusEngine, chan EngineOutput) {
		e, out, s := feMember(t, setup, r.Member, db, floor, FloorEntryOff)
		if head != nil {
			if err := s.SetFirstStartHead(NamedHead{Number: 1, Hash: *head}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.recoverState(); err != nil {
			t.Fatal(err)
		}
		e.SetVoteJournal(s)
		if _, waits := e.VoteFloor(); waits {
			t.Fatalf("member %d waits", r.Member)
		}
		return e, out
	}
	if r.By == "head" {
		head := replayedHead(t, setup, db)
		e, _ := start(&r.Floor, &head)
		return e
	}
	e, out := start(&zero, nil)
	if r.Lies {
		return e // what it reports is what it would have at genesis
	}
	if err := e.AdoptViewReport(floorCert(t, setup, r)); err != nil {
		t.Fatal(err)
	}
	if r.SignedIn > 0 {
		if err := timeoutNow(e); err != nil {
			t.Fatal(err)
		}
		if e.CurrentView() != r.SignedIn || countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout) != 1 {
			t.Fatalf("member %d signed nothing in view %d, or is in view %d", r.Member, r.SignedIn, e.CurrentView())
		}
	}
	if r.Floor > 0 {
		e, _ = start(&r.Floor, nil)
	}
	if r.Restarted {
		e, _ = start(nil, nil)
		if _, err := e.BuildViewReport(types.Hash{0x77}); err == nil {
			t.Fatalf("member %d reports without the block of its certificate", r.Member)
		}
		p1Executed(t, e, floorCert(t, setup, r).QC.BlockHash, types.Hash{})
	}
	return e
}

// joins checks that member 1 joins the view that the case says and signs there.
func (c floorRound) joins(t *testing.T, setup *testSetup) {
	t.Helper()
	zero := uint64(0)
	e, out, s := feMember(t, setup, 1, memdb.NewTestDB(t), &zero, FloorEntryOff)
	if err := s.recoverState(); err != nil {
		t.Fatal(err)
	}
	e.SetVoteJournal(s)
	if err := e.AdoptViewReport(floorCert(t, setup, floorReporter{By: "PrepareQC", CertView: c.JoinedIn - 1})); err != nil {
		t.Fatal(err)
	}
	drainOutputs(out)
	for k, view := range c.JoinedBy {
		if got := e.CurrentView(); got != c.JoinedIn {
			t.Fatalf("in view %d after %d Timeouts, want %d", got, k, c.JoinedIn)
		}
		i := []int{0, 5, 6}[k]
		if err := p1Deliver(e, MsgTimeout, signedTimeout(e, setup, view, i, i)); err != nil {
			t.Fatal(err)
		}
	}
	if got := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); e.CurrentView() != c.View || got != 1 {
		t.Fatalf("joined view %d with %d Timeouts, want view %d and one", e.CurrentView(), got, c.View)
	}
}

func TestStartCommandsCollectedFloor(t *testing.T) {
	var cases []floorRound
	startCases3(t, "a_collected_floor_covers_the_key", 8, &cases, func() int { return len(cases) })
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			n := newOpNode(t, false)
			n.setup = newTestSetup(t, 7)
			defer n.stop()
			if len(c.JoinedBy) > 0 {
				c.joins(t, n.setup)
			}
			n.mustStart(nil)
			net := newV14Net("p1")
			for _, r := range c.Others {
				e := r.reporter(t, n.setup)
				net.addServer(fmt.Sprintf("p%d", r.Member), e.BuildViewReport)
				body, err := e.BuildViewReport(types.Hash{0x77})
				if r.Reports == nil {
					if err == nil {
						t.Fatalf("member %d reports", r.Member)
					}
					continue
				}
				if err != nil {
					t.Fatalf("member %d: %v", r.Member, err)
				}
				rep, err := VerifyViewReport(body, types.Hash{0x77}, 1, p1TestIdentity, n.setup.vs, n.e.EnterRule())
				if err != nil || rep.Enter != *r.Reports {
					t.Fatalf("member %d: %+v, %v, want one that enters %d", r.Member, rep, err, *r.Reports)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if c.Floor == nil {
				ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
			}
			defer cancel()
			go func() {
				for ctx.Err() == nil && n.e.collected() == 0 {
					time.Sleep(time.Millisecond)
				}
				cancel()
			}()
			RunViewReportCollection(ctx, n.e, net, v14Cfg())
			if c.Floor == nil {
				if got := n.e.collected(); got != 0 {
					t.Fatalf("floor %d, want none", got)
				}
				n.commit(c.View + 100)
				n.mustAbstain("no floor")
				return
			}
			if got := n.e.collected(); got != *c.Floor || got < c.View {
				t.Fatalf("floor %d, want %d, and at least the view %d that the key signed in", got, *c.Floor, c.View)
			}
			n.commit(*c.Floor)
			n.mustAbstain("a commit at the floor")
			n.commit(*c.Floor + 1)
			n.mustSign("came back")
			kind := map[string]ConsensusMsgType{"Timeout": MsgTimeout, "Vote": MsgVote}[c.Kind]
			for range 2 {
				n.hears(kind, c.View, types.Hash{0x18})
				n.mustSign("the old message")
				if n.note() != nil || n.s.SafetyHalted() || c.Follows != "nothing" {
					t.Fatalf("note %+v, halted %v", n.note(), n.s.SafetyHalted())
				}
				n.mustStart(nil)
			}
		})
	}
}

func TestStartCommandsOwnMessagesAndTheCount(t *testing.T) {
	var cases []ownCount
	startCases3(t, "own_messages_and_the_count", 8, &cases, func() int { return len(cases) })
	for _, c := range cases {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%d/restart=%v", c.Start, c.InWait, restart), func(t *testing.T) {
				n, view := newOpNode(t, false), ViewNumber(60)
				defer func() { n.stop() }()
				again := func() {
					if restart {
						n.mustStart(nil)
					}
				}
				hears := func() {
					view += 10
					n.hears(MsgTimeout, view, types.Hash{})
				}
				collect := func() {
					if c.Start == countLost && n.e.collected() == 0 {
						if _, set, err := n.e.SetViewReportFloor(20, 0); err != nil || !set {
							t.Fatalf("set %v err %v", set, err)
						}
					}
				}
				returns := func() {
					t.Helper()
					collect()
					if view > 60 {
						n.commit(view)
						n.mustAbstain("a commit at the last view heard")
					}
					n.commit(view + 1)
					n.mustSign("came back")
					view++
				}
				switch c.Start {
				case countLost:
					n.mustStart(nil)
					collect()
				case countGiven:
					n.mustStart(opFloor(20))
				case countRecord, countHalted:
					n = ownRecordNode(t, false)
				default:
					t.Fatalf("start %q", c.Start)
				}
				if c.Start == countHalted {
					hears()
					returns()
					hears()
					if !n.s.SafetyHalted() {
						t.Fatal("no halt to end")
					}
					n.withoutHaltFile()
				}
				again()
				for range c.InWait {
					collect()
					hears()
					again()
					if n.s.SafetyHalted() {
						t.Fatal("halted in the wait")
					}
				}
				if c.Start != countRecord {
					returns()
				}
				for _, want := range []string{c.First, c.Next} {
					again()
					if want == "" {
						break
					}
					hears()
					again()
					if got := n.s.SafetyHalted(); got != (want == countHalts) {
						t.Fatalf("halted %v, want it %s", got, want)
					}
					n.mustAbstain(want)
					if want == countWaits {
						returns()
					}
				}
			})
		}
	}
}

func deref(v *uint64) uint64 {
	if v == nil {
		return 0
	}
	return *v
}

func TestStartCommandsLossInTheWait(t *testing.T) {
	var cases []lossInWait
	startCases3(t, "a_loss_while_it_waits_above_an_own_message", 6, &cases, func() int { return len(cases) })
	for i, c := range cases {
		if c.MayRefuse != (c.Operator != nil) || c.Lost != (c.Collected != nil) || c.Above != max(c.Own, deref(c.Collected)) {
			t.Errorf("case %d: %+v", i, c)
		}
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/separate=%v", i, separate), func(t *testing.T) {
				var n *opNode
				defer func() { n.stop() }()
				collect := func(floor ViewNumber) {
					t.Helper()
					if _, set, err := n.e.SetViewReportFloor(floor-8, 0); err != nil || !set || n.e.collected() != floor {
						t.Fatalf("set %v err %v, floor %d, want %d", set, err, n.e.collected(), floor)
					}
				}
				switch c.Before {
				case countRecord:
					n = ownRecordNode(t, separate)
				case countGiven:
					n = newOpNode(t, separate)
					n.mustStart(opFloor(20))
				case countLost:
					n = newOpNode(t, separate)
					n.mustStart(nil)
					collect(24)
				default:
					t.Fatalf("before %q", c.Before)
				}
				n.hears(MsgVote, c.Own, types.Hash{0x90})
				if c.Lost && !n.e.dropFloor(true) {
					t.Fatal("the loss cost nothing")
				}
				if c.Operator != nil {
					if err := n.start(c.Operator); err == nil || !strings.Contains(err.Error(), "Start without the flag") {
						t.Fatalf("%v, want refused", err)
					}
				}
				n.mustStart(nil)
				if c.Collected != nil {
					collect(max(*c.Collected, n.e.CurrentView()))
				}
				n.commit(max(c.Above, n.e.collected()))
				n.mustAbstain("a commit at the view that it must be above")
				n.commit(max(c.Above, n.e.collected()) + 1)
				n.mustSign("came back")
			})
		}
	}
}

func TestStartCommandsFloorOfAnOperator(t *testing.T) {
	var cases []givenFloor
	startCases3(t, "a_floor_that_an_operator_works_out", 8, &cases, func() int { return len(cases) })
	rule := EnterRule{Tenure: 8, Rotate: true}
	for _, c := range cases {
		t.Run(c.What, func(t *testing.T) {
			if len(c.Others) < 5 {
				if c.Least != nil {
					t.Fatalf("floor %d from %d members", *c.Least, len(c.Others))
				}
				return
			}
			var highest uint64
			for _, o := range c.Others {
				highest = max(highest, o.Present, o.Enters)
			}
			least := max(rule.VAT(highest), highest+8, c.Before, c.Entry)
			if c.KeySeen > 0 {
				least = max(least, c.KeySeen+1)
			}
			if c.Least == nil || *c.Least != least || slices.ContainsFunc(c.TooLow, func(f uint64) bool { return f >= least }) {
				t.Fatalf("least floor %d of %+v", least, c)
			}
			if c.SignedIn == 0 {
				return
			}
			n := newOpNode(t, false)
			defer n.stop()
			n.mustStart(c.Least)
			n.commit(least)
			n.mustAbstain("a commit at the floor")
			n.commit(least + 1)
			n.mustSign("came back")
			n.hears(MsgTimeout, c.SignedIn, types.Hash{})
			n.mustSign("the old message")
			if n.note() != nil {
				t.Fatalf("note %+v", n.note())
			}
		})
	}
}

func TestStartCommandsOnlyValidator(t *testing.T) {
	var cases []onlyValidator
	startCases3(t, "the_only_validator", 10, &cases, func() int { return len(cases) })
	for i, c := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			setup, db := newTestSetup(t, 1), memdb.NewTestDB(t)
			start := func(floor *uint64) (*ConsensusEngine, error) {
				e, _, s := feMember(t, setup, 0, db, floor, FloorEntryOff)
				return e, s.recoverState()
			}
			switch c.Trace {
			case "nothing":
			case "a block of view 16":
				storeHeader(t, &Service{db: db}, 1, 16, 1)
			case "a snapshot":
				rsUpdate(t, db, func(tx kv.RwTx) error { return WriteCP1AnchorView(tx, 16) })
			default:
				t.Fatalf("beside it %q", c.Trace)
			}
			switch c.Record {
			case "lost":
			case "moved, without a signature and without an own mark":
				saveState(t, db, &ConsensusState{View: 9, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()})
			case "after a first start with its own mark, stopped before the first signature":
				if _, err := start(new(uint64)); err != nil {
					t.Fatal(err)
				}
				st := loadState(t, db)
				if st.showsSignature() || !st.VoteFloorZero {
					t.Fatalf("record %+v", st)
				}
				st.View = 9
				saveState(t, db, st)
			case "complete":
				if _, err := start(new(uint64)); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatalf("record %q", c.Record)
			}
			e, err := start(c.Floor)
			if !c.Starts {
				if err == nil || !strings.Contains(err.Error(), "only validator") {
					t.Fatalf("%v, want refused", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, waits := e.VoteFloor(); waits == c.Signs && !(waits && c.MayWait) {
				t.Fatalf("waits %v", waits)
			}
		})
	}
}

func TestStartCommandsFloorFromReports(t *testing.T) {
	var cases []reportsStart
	startCases3(t, "a_floor_from_reports_only_where_the_start_allows_it", 16, &cases, func() int { return len(cases) })
	for i, c := range cases {
		for _, separate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/separate=%v", i, separate), func(t *testing.T) {
				n := newOpNode(t, separate)
				defer func() { n.stopAll() }()
				collect := func() {
					n.mustStart(nil)
					n.reports(3, true)
					n.eventually("no floor collected", func() bool { return n.e.collected() == 24 })
				}
				switch c.Record {
				case reportsLost:
				case reportsEmpty, reportsZeros:
					raw := make([]byte, map[string]int{reportsEmpty: 0, reportsZeros: 32}[c.Record])
					if separate {
						n.mustStart(opFloor(0)) // the store is there, and so is its marker
						rsUpdate(t, n.s.voteDB, func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, hotstuffStateKey, raw) })
					} else {
						rsUpdate(t, n.db, func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, hotstuffStateKey, raw) })
					}
				case reportsBegan:
					n.mustStart(nil)
					net := n.reports(2, true)
					n.eventually("no round", func() bool { return net.asked() > 0 })
				case reportsCollected:
					collect()
				case reportsLoss:
					collect()
					if !n.e.dropFloor(true) {
						t.Fatal("the loss cost nothing")
					}
				case reportsGiven:
					n.mustStart(opFloor(30))
				default:
					t.Fatalf("record %q", c.Record)
				}
				n.stopAll()
				before := rsTable(t, n.db)
				err := n.start(c.Operator)
				if c.Refuses {
					if err == nil {
						t.Fatal("not refused")
					}
					// With a separate vote store the start has merged the two before.
					if st := storedState(t, n.db); !st.VoteFloorPending || uint64(st.LeastVoteFloor) != c.OnDisk {
						t.Fatalf("on disk: pending %v, least %d", st.VoteFloorPending, st.LeastVoteFloor)
					}
					return
				}
				if err != nil {
					if !c.MayRefuse || !reflect.DeepEqual(before, rsTable(t, n.db)) {
						t.Fatal(err)
					}
					return // a member that does not start signs nothing
				}
				net := n.reports(3, c.Allowed)
				if net.serve == nil {
					t.Fatal("the member does not answer view report requests")
				}
				if c.Collects {
					n.eventually("no floor collected", func() bool { return n.e.collected() > 0 })
				} else {
					time.Sleep(50 * time.Millisecond)
				}
				if got := n.e.collected() > 0; got != c.Collects || net.asked() > 0 != c.Collects {
					t.Fatalf("collected %d in %d rounds", n.e.collected(), net.asked())
				}
				n.mustAbstain("before a commit")
				db := n.db
				if separate {
					db = n.s.voteDB
				}
				if st := storedState(t, db); st.VoteFloor != 0 || uint64(st.LeastVoteFloor) != c.OnDisk {
					t.Fatalf("on disk: floor %d, least %d, want %d", st.VoteFloor, st.LeastVoteFloor, c.OnDisk)
				}
				if c.EndsAbove == nil {
					n.commit(90)
					n.mustAbstain("no floor counts")
					return
				}
				n.commit(*c.EndsAbove)
				n.mustAbstain("a commit at the floor")
				n.commit(*c.EndsAbove + 1)
				n.mustSign("came back")
			})
		}
	}
}

func TestStartCommandsMessagesThatGiveWay(t *testing.T) {
	var cases []lossCase
	startCases3(t, "messages_that_give_way_in_the_wait", 9, &cases, func() int { return len(cases) })
	for i, c := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			r := newGivenRig(t, "a", "b")
			if c.Floor == lossCollected {
				r = newArrivedRig(t)
				r.configure("a", "b")
			}
			if r.floor != 22 {
				t.Fatalf("floor %d", r.floor)
			}
			for j, m := range c.Brings {
				switch from := peer.ID(m.Peer); m.What {
				case lossOthers:
					r.flood(from, 1, j*1000, 1000)
				case lossFalseOwn:
					r.flood(from, arrivedSelf, j*1000, 1000)
				case lossTrueOwn:
					r.n.s.takeConsensusMessage(from, vtfGossip(t, r.ownVote(MsgCommitVote, 80)))
				case lossUnlooked, lossOther:
					r.n.s.lostUnchecked(r.e, from, m.What == lossUnlooked)
				default:
					t.Fatalf("messages %q", m.What)
				}
			}
			switch {
			case c.EndsAbove == nil:
				r.commit(90)
				r.staysSilent("no floor counts")
			case *c.EndsAbove > uint64(r.floor):
				r.waitsAbove(ViewNumber(*c.EndsAbove))
			default:
				r.commit(r.floor)
				r.staysSilent("a commit at the floor")
				r.commit(r.floor + 1)
				r.ends()
			}
		})
	}
}
