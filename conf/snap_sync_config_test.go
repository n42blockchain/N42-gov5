package conf

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapSyncEnabledIsRefused(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want error
	}{
		{"snap_sync:\n  enable: true\n", ErrSnapSyncRemoved},
		{"snap_sync:\n  enable: false\n  pivot_distance: 64\n", nil},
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
