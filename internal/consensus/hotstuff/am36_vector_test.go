// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The AM36 item 5 engine vector of n42-rs, vendored byte for byte from
// n42-rs 81b8dfe2e:crates/n42/h2-consensus/testdata/profile1/AM36/
// proposal_justify_view.json to params/testdata/profile1/AM36/ (sha256
// pinned below, the SHA256SUMS line beside it in n42-rs). Every row runs
// through the real proposal handling in Profile 1, legacy and legacy
// two-phase. The vector pins only "rejected, no vote" (its README: the
// rule-A view/lock effect of a rejected proposal's QC is deliberately not
// pinned), so no row asserts view or lock.

package hotstuff

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"testing"
)

const am36VectorSHA256 = "8e2bfe34ae38f7f8772411dd0cef77dfc20165f252d97c84733d6b09d64c0789"

type am36Vector struct {
	Vector       string            `json:"vector"`
	Standard     string            `json:"standard"`
	Rules        []string          `json:"rules"`
	Inputs       am36Inputs        `json:"inputs"`
	Expectations map[string]string `json:"expectations"`
	Rows         []am36Row         `json:"rows"`
}

type am36Inputs struct {
	Validators int    `json:"validators"`
	Quorum     int    `json:"quorum"`
	Proposer   string `json:"proposer"`
	JustifyQc  string `json:"justifyQc"`
	Block      string `json:"block"`
	NodeView   string `json:"nodeView"`
}

type am36Row struct {
	ID           string `json:"id"`
	Position     string `json:"position"`
	NodeView     uint64 `json:"nodeView"`
	ProposalView uint64 `json:"proposalView"`
	JustifyView  uint64 `json:"justifyView"`
	Expected     string `json:"expected"`
	Vote         *bool  `json:"vote"`
}

// loadAM36Vector reads the vendored vector strictly: pinned bytes, no
// unknown key at any level, no trailing data, every row key present.
func loadAM36Vector(t *testing.T) am36Vector {
	t.Helper()
	raw, err := os.ReadFile("../../../params/testdata/profile1/AM36/proposal_justify_view.json")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != am36VectorSHA256 {
		t.Fatalf("AM36 vector sha256 %s, want %s", got, am36VectorSHA256)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var v am36Vector
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		t.Fatalf("trailing data after the vector: %v", err)
	}
	// Every row key consumed: a missing key would decode to its zero value.
	var rawRows struct {
		Rows []map[string]json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(raw, &rawRows); err != nil {
		t.Fatal(err)
	}
	if v.Vector != "AM36-5-engine" || v.Inputs.Validators != 4 || v.Inputs.Quorum != 3 || len(v.Rules) != 4 {
		t.Fatalf("vector header %q, validators %d, quorum %d, rules %d", v.Vector, v.Inputs.Validators, v.Inputs.Quorum, len(v.Rules))
	}
	if len(v.Expectations) != 2 || v.Expectations["rejected"] == "" || v.Expectations["notRejectedByThisRule"] == "" {
		t.Fatalf("expectations %v", v.Expectations)
	}
	const wantRows = 8
	if len(v.Rows) != wantRows || len(rawRows.Rows) != wantRows {
		t.Fatalf("%d rows, want %d", len(v.Rows), wantRows)
	}
	for i, r := range v.Rows {
		keys := []string{"id", "position", "nodeView", "proposalView", "justifyView", "expected"}
		switch r.Expected {
		case "rejected":
			keys = append(keys, "vote")
			if r.Vote == nil || *r.Vote {
				t.Fatalf("row %s: rejected row without vote:false", r.ID)
			}
		case "notRejectedByThisRule":
			if r.Vote != nil {
				t.Fatalf("row %s: vote key on a not-rejected row", r.ID)
			}
		default:
			t.Fatalf("row %s: expected %q", r.ID, r.Expected)
		}
		if len(rawRows.Rows[i]) != len(keys) {
			t.Fatalf("row %s: %d keys, want %v", r.ID, len(rawRows.Rows[i]), keys)
		}
		for _, k := range keys {
			if _, ok := rawRows.Rows[i][k]; !ok {
				t.Fatalf("row %s: key %q missing", r.ID, k)
			}
		}
		switch {
		case r.Position == "current" && r.NodeView == r.ProposalView:
		case r.Position == "future" && r.NodeView+2 == r.ProposalView:
		default:
			t.Fatalf("row %s: position %q, node view %d, proposal view %d", r.ID, r.Position, r.NodeView, r.ProposalView)
		}
		if (r.Expected == "rejected") != (r.JustifyView >= r.ProposalView) {
			t.Fatalf("row %s: expected %q with justify %d, proposal %d", r.ID, r.Expected, r.JustifyView, r.ProposalView)
		}
	}
	return v
}

// TestAM36ProposalJustifyViewVector replays every row in every gov5 mode:
// a rejected row is refused (InvalidQCError), and neither on arrival nor
// after its block's import is reported does the node cast a Round-1 vote
// or a commit vote, journal either, or record the proposal; a
// notRejectedByThisRule row is not refused by this rule.
func TestAM36ProposalJustifyViewVector(t *testing.T) {
	v := loadAM36Vector(t)
	for _, mode := range []string{"p1", "legacy", "legacy2p"} {
		for _, r := range v.Rows {
			t.Run(mode+"/"+r.ID, func(t *testing.T) {
				row := justifyViewRow{Name: r.ID, ProposalView: ViewNumber(r.ProposalView),
					JustifyView: ViewNumber(r.JustifyView), WantRejected: r.Expected == "rejected"}
				runJustifyViewRow(t, mode, row, jvOpts{startView: ViewNumber(r.NodeView), importAfter: true})
			})
		}
	}
}
