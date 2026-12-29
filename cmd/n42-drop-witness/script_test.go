//go:build linux

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runScript runs scripts/replay-drop-witness.sh with a stub tool binary whose
// body is stubBody (a POSIX sh fragment; $DST is the --dst argument).
func runScript(t *testing.T, stubBody string, prepare func(dst string)) (int, string, string) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "replay-drop-witness.sh"))
	must(t, err)
	root := t.TempDir()
	src := filepath.Join(root, "src")
	must(t, os.MkdirAll(filepath.Join(src, "chaindata"), 0o755))
	must(t, os.WriteFile(filepath.Join(src, "chaindata", "mdbx.dat"), []byte("stub"), 0o644))
	dst := filepath.Join(root, "dst")
	if prepare != nil {
		prepare(dst)
	}
	stub := filepath.Join(root, "stub-tool")
	must(t, os.WriteFile(stub, []byte("#!/bin/sh\nset -e\nwhile [ $# -gt 0 ]; do case \"$1\" in --dst) DST=\"$2\"; shift;; esac; shift; done\n"+stubBody+"\n"), 0o755))

	cmd := exec.Command(bash, script)
	cmd.Env = append(os.Environ(), "SRC="+src, "DST="+dst, "BIN="+stub)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, stdout.String(), stderr.String()
}

func TestScriptRequiresMarker(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		want   int
		stderr string
	}{
		{"ok", `mkdir -p "$DST"; printf 'report\nVERIFY OK\n' > "$DST/` + markerName + `"`, 0, ""},
		{"exit0-no-marker", `mkdir -p "$DST"`, 4, "completion marker"},
		{"marker-not-ok", `mkdir -p "$DST"; printf 'VERIFY OK\ntruncated\n' > "$DST/` + markerName + `"`, 4, "completion marker"},
		{"tool-fails", `exit 1`, 1, "tool failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out, errOut := runScript(t, c.body, nil)
			if code != c.want || !strings.Contains(errOut, c.stderr) {
				t.Fatalf("exit %d (want %d)\nstdout:\n%s\nstderr:\n%s", code, c.want, out, errOut)
			}
			if c.want == 0 && !strings.Contains(out, "marker") {
				t.Fatalf("success output does not mention the marker:\n%s", out)
			}
		})
	}
}

func TestScriptRefusesLeftoverPartial(t *testing.T) {
	code, _, errOut := runScript(t, `echo stub-ran >&2`, func(dst string) {
		must(t, os.MkdirAll(dst+partialSuffix, 0o755))
	})
	if code != 2 || !strings.Contains(errOut, "unfinished earlier run") || strings.Contains(errOut, "stub-ran") {
		t.Fatalf("want refusal before the tool runs, exit %d\n%s", code, errOut)
	}
}

func TestHoldersSeesOpenFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "mdbx.dat")
	fh, err := os.Create(f)
	must(t, err)
	defer fh.Close()
	if h := holders(f, false); len(h) == 0 {
		t.Fatal("holders did not report this process")
	}
	if h := holders(f, true); len(h) != 0 {
		t.Fatalf("unexpected holders: %v", h)
	}
}
