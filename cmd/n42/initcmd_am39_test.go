package main

import (
	"path/filepath"
	"strings"
	"testing"
)

const am39InitDir = "../../internal/testdata/profile1/am39"

// TestReadInitGenesisFileAM39: init accepts a Profile-1 genesis whose
// extraData is its configDigest and refuses an empty extraData, the digest
// of another configuration and a config that omits a table field.
func TestReadInitGenesisFileAM39(t *testing.T) {
	if _, err := readInitGenesisFile(filepath.Join(am39InitDir, "genesis-mxa1-am39.json")); err != nil {
		t.Fatalf("AM39 genesis refused at init: %v", err)
	}
	for name, want := range map[string]string{
		"genesis-mxa1.json":                    "must be the 32-byte configDigest",
		"genesis-mxd1.json":                    "must be the 32-byte configDigest",
		"refused/other_config_digest.json":     "is not the configDigest",
		"refused/epoch_length_changed.json":    "is not the configDigest",
		"refused/missing_blob_schedule.json":   "refused: missing blobSchedule",
		"refused/extra_data_33_bytes.json":     "got 33 bytes",
		"refused/blob_schedule_extra_key.json": `key "bpo1" refused`,
	} {
		_, err := readInitGenesisFile(filepath.Join(am39InitDir, name))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want %q", name, err, want)
		}
	}
}
