package conf

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCheckpointSyncEnabledIsRefused(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want error
	}{
		{"checkpoint:\n  checkpoint_sync: true\n  checkpoint_block: 100\n", ErrCheckpointSyncRemoved},
		{"checkpoint:\n  checkpoint_sync: false\n  checkpoint_hash: \"\"\n", nil},
	} {
		file := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(file, []byte(tc.yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		var cfg Config
		if err := LoadConfigFromFile(file, &cfg); err != nil {
			t.Fatal(err)
		}
		if err := ValidateAndApplyDefaults(&cfg); !errors.Is(err, tc.want) {
			t.Errorf("%q: got %v, want %v", tc.yaml, err, tc.want)
		}
	}
}
