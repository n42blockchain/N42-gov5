package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	// "<link>/../k": the kernel follows the link first and opens the live key,
	// a cleaned path names the decoy.
	if err := os.Symlink(filepath.Join(dir, liveSecretsDir, "chain", "sub"), filepath.Join(dir, "throwaway", "sub")); err != nil {
		t.Fatal(err)
	}
	write(liveSecretsDir, "chain", "sub", "x")
	dotdot := filepath.Join(dir, "throwaway") + "/sub/../k"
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
		{"live key behind a link and ..", 1210, dotdot, false},
		{"live key behind a link and .., live chain", 94, dotdot, true},
		{"no key file on another chain", 1210, "", false},
		{"missing file", 1210, filepath.Join(dir, "none"), false},
		{"chain id 0", 0, testKey, false},
	} {
		if err := checkKeyFiles(c.id, map[string]string{"validator-secrets-file": c.path}); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", c.name, err, c.ok)
		}
	}
}

func TestCheckOutFiles(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, liveSecretsDir, "chain")
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(live, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(live, "new.json"), filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id   uint64
		path string
		ok   bool
	}{
		{1210, filepath.Join(dir, "g.json"), true},
		{1210, filepath.Join(dir, "dangling"), false},
		{1210, dir + "/link/../new.json", false},
		{1210, "g.json", true},
		{1210, filepath.Join(live, "g.json"), false},
		{1210, filepath.Join(dir, "link", "g.json"), false},
		{94, filepath.Join(live, "g.json"), true},
	} {
		if err := checkOutFiles(c.id, map[string]string{"out": c.path}); (err == nil) != c.ok {
			t.Errorf("chain %d, %s: err = %v, want ok %v", c.id, c.path, err, c.ok)
		}
	}
}

// The flag reaches the genesis, and each of the three key files is required.
func TestChainIDFlag(t *testing.T) {
	src, dir := leanTestSource(t), t.TempDir()
	std := lateAmsterdam(t, filepath.Join(dir, "std.json"))
	file := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	var secrets []string
	for i := 1; i <= 4; i++ {
		secrets = append(secrets, "0x"+strings.Repeat("00", 31)+"0"+string(rune('0'+i)))
	}
	list, err := json.Marshal(secrets)
	if err != nil {
		t.Fatal(err)
	}
	flags := map[string]string{
		"pool-seed-file":         file("seed", strings.Repeat("11", 32)),
		"validator-secrets-file": file("vals", string(list)),
		"prelude-funder-key":     file("funder", strings.Repeat("22", 32)),
	}
	out := filepath.Join(dir, "g.json")
	run := func(leaveOut string) (string, error) {
		args := []string{"--chain-id", "1210", "--std", std, "--out", out, "--keys", filepath.Join(dir, "k.json"),
			"--source", src, "--source-to", "3", "--gaslimit", "60000000", "--funding-out", filepath.Join(dir, "f.json")}
		for name, path := range flags {
			if name != leaveOut {
				args = append(args, "--"+name, path)
			}
		}
		cmd := exec.Command(os.Args[0], args...)
		cmd.Env = append(os.Environ(), "REPLAY_P1_GENESIS_AS_MAIN=1")
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	for name := range flags {
		if b, err := run(name); err == nil || !strings.Contains(b, "needs --"+name) {
			t.Errorf("without --%s: err %v, output %s", name, err, b)
		}
	}
	if b, err := run(""); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var g struct{ Config struct{ ChainID uint64 } }
	if err := json.Unmarshal(raw, &g); err != nil || g.Config.ChainID != 1210 {
		t.Fatalf("chain id %d, err %v", g.Config.ChainID, err)
	}
}
