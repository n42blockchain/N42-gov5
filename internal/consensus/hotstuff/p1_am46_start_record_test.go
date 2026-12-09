// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"testing"

	"github.com/n42blockchain/N42/params"
)

// TestProfile1AM46StartRecord: the AM45 item 5 record keeps its five fields
// with the AM46 values and adds, when I > 0, viewTimerAnchor =
// "slot-margin" (AM46a item 4) if the anchor is wired and "entry" if it is
// not.
func TestProfile1AM46StartRecord(t *testing.T) {
	cfg := &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{
		BlockIntervalMs: 8000, BaseTimeoutMs: 6000, MaxTimeoutMs: 30000,
	}}
	rec := profile1TimerRecord(cfg, true)
	got := map[string]interface{}{}
	for i := 0; i+1 < len(rec); i += 2 {
		got[rec[i].(string)] = rec[i+1]
	}
	want := map[string]interface{}{
		"genesisBaseTimeoutMs": uint64(6000), "genesisMaxTimeoutMs": uint64(30000), "blockIntervalMs": uint64(8000),
		"baseTimeoutMs": uint64(6000), "maxTimeoutMs": uint64(30000), "viewTimerAnchor": "slot-margin",
	}
	if len(got) != len(want) {
		t.Fatalf("record %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %v, want %v", k, got[k], w)
		}
	}
	anchorOf := func(r []interface{}) (interface{}, bool) {
		for i := 0; i+1 < len(r); i += 2 {
			if r[i] == "viewTimerAnchor" {
				return r[i+1], true
			}
		}
		return nil, false
	}
	if a, _ := anchorOf(profile1TimerRecord(cfg, false)); a != "entry" {
		t.Fatalf("unwired anchor recorded as %v, want entry", a)
	}
	cfg.HotStuff.BlockIntervalMs = 0
	if _, ok := func() (interface{}, bool) {
		r := profile1TimerRecord(cfg, false)
		for i := 0; i+1 < len(r); i += 2 {
			if r[i] == "viewTimerAnchor" {
				return r[i+1], true
			}
		}
		return nil, false
	}(); ok {
		t.Fatal("viewTimerAnchor recorded with I = 0")
	}
}
