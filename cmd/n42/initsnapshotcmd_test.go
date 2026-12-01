package main

import (
	"strings"
	"testing"
)

func TestRefuseProfile1ForbiddenEnv(t *testing.T) {
	if err := refuseProfile1ForbiddenEnv([]string{"PATH=/bin", "HOME=/root"}); err != nil {
		t.Fatalf("clean environment refused: %v", err)
	}
	err := refuseProfile1ForbiddenEnv([]string{"PATH=/bin", "N42_PROPOSE_BEFORE_WRITE=1"})
	if err == nil || !strings.Contains(err.Error(), "N42_PROPOSE_BEFORE_WRITE") {
		t.Fatalf("forbidden variable not refused: %v", err)
	}
}
