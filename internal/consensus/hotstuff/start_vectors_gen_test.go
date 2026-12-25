// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The generator of the vector files on the start of a member. Three are the files before
// them with "may_be_refused" at each floor that a client may refuse; the others are
// on what is left in a start command and on what a member signs below its floor.
//
//	N42_WRITE_START_VECTORS=<directory> go test -run TestStartVectorFiles

package hotstuff

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

const mayBeRefusedRule = "A step or start with 'may_be_refused': true gives a floor that a client may refuse: on a directory that lost its record, with the way out, a new and empty directory with that floor, in the refusal; " +
	"or equal to a view that the directory names, with the least floor that the client takes in the refusal. A refused start signs nothing. What a vector says after such a step holds for a client that takes the floor, and for one that goes on with the way out."

type leftOverFloor struct {
	Floor     uint64 `json:"operator_floor"`
	MayRefuse bool   `json:"may_be_refused"`
	LeftOut   bool   `json:"left_out_with_a_warning"`
	In24      int    `json:"votes_in_view_24"`
	Timeout24 bool   `json:"timeout_in_view_24"`
	In48      int    `json:"votes_in_view_48"`
}

type leftOverHandover struct {
	RecordView  uint64 `json:"record_in_view"`
	RecordFloor uint64 `json:"floor_in_the_record"`
	Floor       uint64 `json:"handover_floor"`
	SameKey     bool   `json:"same_key"`
	SameChain   bool   `json:"same_chain"`
	Starts      bool   `json:"starts"`
	LeftOut     bool   `json:"left_out_with_a_warning"`
}

type belowTheFloor struct {
	Start     string `json:"start"`
	Floor     uint64 `json:"operator_floor,omitempty"`
	MayRefuse bool   `json:"may_be_refused"`
	Abstains  bool   `json:"abstains"`
	In16      int    `json:"votes_in_view_16"`
	Timeout16 bool   `json:"timeout_in_view_16"`
	NewView24 bool   `json:"new_view_24"`
}

type waitsForTheBlock struct {
	BlockHere bool `json:"block_of_the_lock_is_here"`
	Abstains  bool `json:"abstains"`
	Votes     int  `json:"votes"`
	Timeout   bool `json:"timeout"`
	NewView   bool `json:"new_view"`
}

type startVector struct {
	Name  string `json:"name"`
	What  string `json:"what"`
	Cases any    `json:"cases"`
	Then  string `json:"then"`
}

const (
	startFirst    = "first start from the head P with its flag"
	startFloor    = "the same directory, with the floor alone"
	startWithNone = "the same directory, without a floor"
)

func startCommandVectors() any {
	return struct {
		Schema  string         `json:"schema"`
		Rules   []string       `json:"rules"`
		Refused string         `json:"rule_for_may_be_refused"`
		Setup   map[string]any `json:"setup"`
		Vectors []startVector  `json:"vectors"`
	}{
		"n42-v14-start-commands-1",
		[]string{
			"A floor that is still in the command at a later start has no effect, with a warning, only if the record has passed it: the member is in a view above it, or the record holds a floor at or above it. A floor above that binds: no vote and no proposal at or below it.",
			"A handover that is still in the command has no effect, with a warning, only if the record covers it: the same key, the same chain, and the floor of the handover passed. Otherwise the start is refused, and nothing is signed.",
			"A floor bars votes of both rounds and proposals at or below it. Timeouts and NewViews there are allowed for a member whose abstention is over or never began.",
			"A member that abstains, or that waits for the block of its lock, signs nothing: no vote, no proposal, no Timeout, no NewView.",
		},
		mayBeRefusedRule,
		map[string]any{
			"members": 4, "leader_tenure": 8, "leader_of_view_16": 2, "leader_of_view_24": 3, "leader_of_view_33": 0, "leader_of_view_40": 1, "leader_of_view_48": 2,
			"blocks": map[string]string{
				"P": "of view 8, on genesis; the head of the first start, with its CommitQC(8)",
				"A": "of view 16, on P", "C": "of view 24, on P", "F": "of view 48, on P", "L": "of view 32, on P", "D": "of view 33, on L",
			},
			"note": "Every proposal carries PrepareQC(8), but D, which carries PrepareQC(32). TC(9) enters view 16, TC(16) view 24, TC(33) view 40 and TC(40) view 48. All votes are of the first round.",
		},
		[]startVector{
			{"a_floor_left_in_the_command", "Member 1 started with floor 0, entered view 16 by TC(9) and voted for A there. Its record is complete, and it stops in view 16. Each floor is a case of its own, from the same record.",
				[]leftOverFloor{
					{15, false, true, 1, true, 1},
					{16, true, false, 1, true, 1},
					{33, false, false, 0, true, 1},
				},
				"The member restarts with the floor. TC(16) comes, C is offered in view 24, and the timer of view 24 ends. Then TC(40) comes, and F is offered in view 48. This is done again from the same record with two starts by the same command, one after the other, and the numbers are the same."},
			{"a_handover_left_in_the_command", "A member has an ordinary record, and its command names a handover.",
				[]leftOverHandover{
					{100, 0, 50, true, true, true, true},
					{100, 0, 500, true, true, false, false},
					{100, 0, 100, true, true, false, false},
					{100, 500, 500, true, true, true, true},
					{100, 0, 50, false, true, false, false},
					{100, 0, 50, true, false, false, false},
				},
				"A refused start signs nothing and leaves the directory as it was. A client without handovers has no such command."},
			{"timeouts_below_the_floor", "Member 3 has a new directory with P as its head and no record of its own. Each start is a case of its own, from the same directory.",
				[]belowTheFloor{
					{startFirst, 33, false, false, 0, true, true},
					{startFloor, 33, true, true, 0, false, false},
					{startWithNone, 0, false, true, 0, false, false},
				},
				"TC(9) comes, A is offered in view 16, and the timer of view 16 ends. Then the Timeouts of view 16 of the members 0, 1 and 2 come. With them member 3 can form TC(16), and it leads view 24."},
			{"nothing_before_the_block_of_the_lock", "Member 1 lost its record and starts with floor 17 from its operator ('may_be_refused': true). It gets CommitQC(32) for L, whose block is not here. The same holds for a start with a handover whose lock is L.",
				[]waitsForTheBlock{
					{false, true, 0, false, false},
					{true, false, 0, true, false},
				},
				"First case: D is offered in view 33, the timer of view 33 ends, and the Timeouts of view 33 of the members 0, 2 and 3 come, with which member 1 can form TC(33). It leads view 40. Second case: P and L come, and the timer of view 40 ends."},
		},
	}
}

// startVectorFiles returns the files.
func startVectorFiles(t *testing.T) map[string][]byte {
	t.Helper()
	edit := func(path string, pairs ...string) []byte {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		for i := 0; i < len(pairs); i += 2 {
			re := regexp.MustCompile(pairs[i])
			if !re.MatchString(s) {
				t.Fatalf("%s: nothing matches %q", path, pairs[i])
			}
			s = re.ReplaceAllString(s, pairs[i+1])
		}
		return []byte(s)
	}
	rule := `"rule_for_may_be_refused": "` + mayBeRefusedRule + `",`
	const changes = `"A floor that a client may refuse has 'may_be_refused': true. Nothing else is new."`
	// The floors of the starts on a directory without its vote record.
	starts := []string{`(?m)^( *)"accepted": true$`, "$1\"accepted\": true,\n$1\"may_be_refused\": true"}
	encode := func(file any) []byte {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", " ")
		if err := enc.Encode(file); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	return map[string][]byte{
		"v14_lost_records_7.json": edit("testdata/v14_lost_records_6.json", append(starts,
			`"n42-v14-lost-records-6"`, `"n42-v14-lost-records-7"`,
			`"n42-v14-lost-records-5"`, `"n42-v14-lost-records-6"`,
			`(?s)"changes": \[.*?\n \]`, "\"changes\": [\n  "+changes+"\n ]",
			`(?m)^ "setup"`, " "+rule+"\n \"setup\"",
			`(?m)^( *)("operator_floor": \d+,)$`, "$1$2\n$1\"may_be_refused\": true,",
		)...),
		"v14_lost_records_view1_2.json": edit("testdata/v14_lost_records_view1.json", append(starts,
			`"n42-v14-lost-records-view-1",`, "\"n42-v14-lost-records-view-1-2\",\n \"replaces\": \"n42-v14-lost-records-view-1\",\n \"changes\": [\n  "+changes+"\n ],",
			`(?m)^ "setup"`, " "+rule+"\n \"setup\"",
		)...),
		"v14_lost_records_late_floor_6.json": edit("testdata/v14_lost_records_late_floor_5.json",
			`"n42-v14-lost-records-late-floor-5"`, `"n42-v14-lost-records-late-floor-6"`,
			`"n42-v14-lost-records-late-floor-4"`, `"n42-v14-lost-records-late-floor-5"`,
			`(?s)"changes": \[.*?\n \]`, "\"changes\": [\n  "+changes+"\n ]",
			`(?m)^ "setup"`, " "+rule+"\n \"setup\"",
			// Floor 17 after a loss, and floor 16 of a member in view 16.
			`("operator_floor": 17,\n *"may_be_refused": )false(,\n *"abstains": true)`, "${1}true$2",
			`("operator_floor": 16,\n *"may_be_refused": )false`, "${1}true",
			`(?m)^( *)("operator_floor": 17,)(\n *"floor_below")`, "$1$2\n$1\"may_be_refused\": true,$3",
		),
		"v14_start_commands_1.json": encode(startCommandVectors()),
		"v14_start_commands_2.json": encode(startCommandVectors2()),
		"v14_start_commands_3.json": encode(startCommandVectors3()),
	}
}

// The files in testdata are what the generator writes.
func TestStartVectorFiles(t *testing.T) {
	dir := os.Getenv("N42_WRITE_START_VECTORS")
	for name, want := range startVectorFiles(t) {
		if !json.Valid(want) {
			t.Fatalf("%s is not JSON", name)
		}
		if dir != "" {
			if err := os.WriteFile(filepath.Join(dir, name), want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if got, err := os.ReadFile("testdata/" + name); err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from what the generator writes (%v)", name, err)
		}
	}
}

// Without "may_be_refused" and its rule the new files say what the ones before them say.
func TestStartVectorsSayTheSameOtherwise(t *testing.T) {
	read := func(name string) []any {
		var file struct {
			Vectors []any `json:"vectors"`
		}
		raw, err := os.ReadFile("testdata/" + name)
		if err == nil {
			err = json.Unmarshal(raw, &file)
		}
		if err != nil || len(file.Vectors) == 0 {
			t.Fatalf("%s: %d vectors, %v", name, len(file.Vectors), err)
		}
		return file.Vectors
	}
	var cut func(any) any
	cut = func(x any) any {
		switch v := x.(type) {
		case map[string]any:
			delete(v, "may_be_refused")
			for k := range v {
				v[k] = cut(v[k])
			}
		case []any:
			for i := range v {
				v[i] = cut(v[i])
			}
		}
		return x
	}
	text := func(name string) string {
		raw, err := json.Marshal(cut(read(name)))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for after, before := range map[string]string{
		"v14_lost_records_7": "v14_lost_records_6", "v14_lost_records_view1_2": "v14_lost_records_view1", "v14_lost_records_late_floor_6": "v14_lost_records_late_floor_5",
	} {
		if a, b := text(after+".json"), text(before+".json"); a != b {
			t.Errorf("%s and %s differ in more than may_be_refused", after, before)
		}
	}
}
