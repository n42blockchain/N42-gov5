// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// The cases that all clients share; they lie outside the repository.
func TestVoidViewsVectors(t *testing.T) {
	dir := os.Getenv("N42_BUNDLE_VECTORS")
	if dir == "" {
		t.Skip("N42_BUNDLE_VECTORS is not set")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "vectors-void-views-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Setting struct{ Good, Bad []string }
		L, F    ViewNumber
		Views   []struct {
			View ViewNumber
			Void bool
		}
		Messages []struct {
			Name, Kind  string
			View        ViewNumber
			Justify, QC ViewNumber
			HighQC      ViewNumber `json:"high_qc"`
			TC          ViewNumber
			TCHigh      ViewNumber `json:"tc_high_qc"`
			Refused     bool
		}
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	for _, s := range f.Setting.Good {
		if v, err := ParseVoidViews(s); err != nil || v.String() != s {
			t.Errorf("%q: %v", s, err)
		}
	}
	for _, s := range f.Setting.Bad {
		if _, err := ParseVoidViews(s); err == nil {
			t.Errorf("%q was taken", s)
		}
	}
	g := &voidGuard{VoidViews: VoidViews{Number: 7, Hash: types.Hash{7}, Low: f.L, High: f.F}}
	for _, c := range f.Views {
		if g.Has(c.View) != c.Void {
			t.Errorf("view %d", c.View)
		}
	}
	if len(f.Views) == 0 || len(f.Messages) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range f.Messages {
		q := func(v ViewNumber) QuorumCertificate { return QuorumCertificate{View: v} }
		var tc *TimeoutCertificate
		if c.TC != 0 {
			tc = &TimeoutCertificate{View: c.TC, HighQC: q(c.TCHigh)}
		}
		var p any
		switch c.Kind {
		case "proposal":
			p = &Proposal{View: c.View, JustifyQC: q(c.Justify)}
		case "vote":
			p = &Vote{View: c.View, HighTC: tc}
		case "commit_vote":
			p = &CommitVote{View: c.View, HighTC: tc}
		case "decide":
			p = &Decide{View: c.View, CommitQC: q(c.QC)}
		case "prepare_qc":
			p = &PrepareQCMsg{View: c.View, QC: q(c.QC)}
		case "timeout":
			p = &TimeoutMessage{View: c.View, HighQC: q(c.HighQC), HighTC: tc}
		case "new_view":
			p = &NewViewMsg{View: c.View, TimeoutCert: *tc}
		default:
			t.Fatalf("%s: kind %q", c.Name, c.Kind)
		}
		if err := g.message(&ConsensusMsg{Payload: p}); errors.Is(err, ErrVoidView) != c.Refused {
			t.Errorf("%s: %v", c.Name, err)
		}
	}
}
