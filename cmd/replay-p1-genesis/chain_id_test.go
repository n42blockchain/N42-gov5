package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckKeyFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(parts ...string) string {
		p := filepath.Join(append([]string{dir}, parts...)...)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	liveKey, testKey := write(liveSecretsDir, "chain", "k"), write("throwaway", "k")
	link := filepath.Join(dir, "throwaway", "link")
	if err := os.Symlink(liveKey, link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		id   uint64
		path string
		ok   bool
	}{
		{"live key on the live chain", 94, liveKey, true},
		{"no key file on the live chain", 94, "", true},
		{"throwaway key on the live chain", 94, testKey, false},
		{"throwaway key on another chain", 1210, testKey, true},
		{"live key on another chain", 1210, liveKey, false},
		{"link to a live key on another chain", 1210, link, false},
		{"no key file on another chain", 1210, "", false},
		{"missing file", 1210, filepath.Join(dir, "none"), false},
		{"chain id 0", 0, testKey, false},
	} {
		if err := checkKeyFiles(c.id, map[string]string{"validator-secrets-file": c.path}); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.name, err, c.ok)
		}
	}
}
