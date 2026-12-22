package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/params"
)

const runMainEnv = "N42_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		os.Unsetenv(runMainEnv)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runNode(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	timer := time.AfterFunc(60*time.Second, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// A refused import leaves an empty database. A node started on it used to run
// the built-in private chain, with another chain id and no error.
func TestNoNodeStartsOnARefusedImport(t *testing.T) {
	dir := t.TempDir()
	genesis := filepath.Join(dir, "genesis.json")
	raw, err := os.ReadFile("../../internal/testdata/profile1/standard_genesis.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	digest, _, err := params.Profile1ConfigDigestJSON(doc["config"])
	if err != nil {
		t.Fatal(err)
	}
	doc["extraData"], _ = json.Marshal(hexutil.Encode(digest[:]))
	if raw, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(genesis, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"--chain", "private", "--profile", "n42", "--data.dir", dir}
	out, err := runNode(t, append(append([]string{"init-snapshot"}, base...), "--bundle", filepath.Join(dir, "none"), genesis)...)
	if err == nil || !strings.Contains(out, "init-snapshot refused") {
		t.Fatalf("err %v, output %s", err, out)
	}
	for i := 1; i <= 2; i++ { // the first start must not repair it for the second
		out, err = runNode(t, append(base, "--p2p.no-discovery", "--p2p.host-ip", "127.0.0.1", "--p2p.local-ip", "127.0.0.1",
			"--p2p.tcp-port", "0", "--p2p.udp-port", "0")...)
		if err == nil || !strings.Contains(out, node.ErrDatadirNetworkMismatch.Error()) {
			t.Fatalf("start %d: err %v, output %.2000s", i, err, out)
		}
	}
}
