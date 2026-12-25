// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The exporter writes the longest line the importer reads and no longer one.
func TestStateLinesBound(t *testing.T) {
	enc := json.NewEncoder(stateLines{io.Discard})
	require.NoError(t, enc.Encode(strings.Repeat("a", maxStateLine-2)))
	require.ErrorContains(t, enc.Encode(strings.Repeat("a", maxStateLine-1)), "the most is 67108864")
}
