// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"strings"
	"testing"

	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/params"
)

// A Profile-1 replay with a packed form switched on would end in a store that
// no node takes; it is refused before it starts.
func TestReplayRefusesPacksOnProfile1(t *testing.T) {
	start := func(cfg *params.ChainConfig) error {
		_, err := NewEngineV2(ConfigV2{SourcePath: t.TempDir(), TargetPath: t.TempDir(), ChainConfig: cfg})
		return err
	}
	for name, on := range map[string]func() func(){
		"entries": func() func() { return qmdb.SetEntryPackForTest(true) },
		"changes": func() func() { return changeset.SetPackedForTest(true) },
	} {
		restore := on()
		err := start(&params.ChainConfig{N42Profile: params.N42Profile1})
		restore()
		if err == nil || !strings.Contains(err.Error(), "perf-only switch refused") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
