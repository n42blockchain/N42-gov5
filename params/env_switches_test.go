// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package params

import (
	"slices"
	"strings"
	"testing"
)

func TestDescribeEnvSwitches(t *testing.T) {
	if !slices.IsSorted(EnvSwitches) {
		t.Fatal("EnvSwitches is not sorted")
	}
	set, unknown := DescribeEnvSwitches([]string{
		"PATH=/bin", "N42_PIPELINE=1", "N42_LOG_STDOUT=a=b", "N42_ATTEST_KEY=hunter2",
		"N42_BLS_POOL_SEED=hunter2", "N42_DDN_KEY_PASSWORD=hunter2", "N42_PIPELIN=hunter2",
	})
	want := []string{
		"N42_ATTEST_KEY (set, value not shown)", "N42_BLS_POOL_SEED (set, value not shown)",
		"N42_DDN_KEY_PASSWORD (set, value not shown)", "N42_LOG_STDOUT=a=b", "N42_PIPELINE=1",
	}
	if !slices.Equal(set, want) {
		t.Errorf("set = %q, want %q", set, want)
	}
	if !slices.Equal(unknown, []string{"N42_PIPELIN"}) {
		t.Errorf("unknown = %q", unknown)
	}
	if strings.Contains(strings.Join(append(set, unknown...), " "), "hunter2") {
		t.Error("a secret's value is shown")
	}
}
