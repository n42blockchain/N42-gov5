// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package borders holds the import rules between the two programs and their
// libraries.
package borders

import (
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/params"
)

const module = "github.com/n42blockchain/N42/"

// goList runs go list with the tags of a full build and returns its lines.
func goList(t *testing.T, args ...string) []string {
	t.Helper()
	cmd := exec.Command("go", append([]string{"list", "-tags", "nosqlite,noboltdb,n42el"}, args...)...)
	cmd.Dir = "../.."
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %v: %v\n%s", args, err, stderr.String())
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

func under(pkg, dir string) bool {
	return pkg == module+dir || strings.HasPrefix(pkg, module+dir+"/")
}

func TestProgramsStayApart(t *testing.T) {
	for _, c := range []struct{ program, forbidden string }{
		{"cmd/eth-el", "internal/consensus/hotstuff"},
		{"cmd/n42", "internal/cl"},
	} {
		deps := goList(t, "-deps", "./"+c.program)
		if len(deps) < 100 {
			t.Fatalf("%s: only %d dependencies listed", c.program, len(deps))
		}
		for _, dep := range deps {
			if under(dep, c.forbidden) {
				t.Errorf("%s depends on %s", c.program, dep)
			}
		}
	}
}

// cmd/evmsdk is the package gomobile binds, so it stays where the mobile
// builds expect it; the node shares its packet format.
func TestLibrariesDoNotImportCommands(t *testing.T) {
	seen := 0
	for _, line := range goList(t, "-f", `{{.ImportPath}}{{range .Imports}} {{.}}{{end}}`, "./...") {
		f := strings.Fields(line)
		if under(f[0], "cmd") {
			continue
		}
		seen++
		for _, imp := range f[1:] {
			if under(imp, "cmd") && !under(imp, "cmd/evmsdk") {
				t.Errorf("%s imports %s", f[0], imp)
			}
		}
	}
	if seen < 100 {
		t.Fatalf("only %d library packages listed", seen)
	}
}

// TestEnvSwitchTableMatchesTheCode compares params.EnvSwitches with the N42_
// string literals of the two programs. A name put together at run time is not
// found.
func TestEnvSwitchTableMatchesTheCode(t *testing.T) {
	notSwitches := []string{"N42_DEFERRED_MISMATCH", "N42_STARK_AGGREGATE_V1", "N42_SYNC_LEGACY_"}
	literal := regexp.MustCompile(`"(N42_[A-Z0-9_]+)"`)
	inCode := map[string]bool{}
	files := goList(t, "-deps", "-f",
		`{{if not .Standard}}{{$d := .Dir}}{{range .GoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .CgoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{end}}`,
		"./cmd/n42", "./cmd/eth-el")
	for _, file := range files {
		if file == "" || strings.HasSuffix(file, "/params/env_switches.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range literal.FindAllSubmatch(src, -1) {
			if name := string(m[1]); !slices.Contains(notSwitches, name) {
				inCode[name] = true
			}
		}
	}
	for name := range inCode {
		if !slices.Contains(params.EnvSwitches, name) {
			t.Errorf("the code names %s, params.EnvSwitches does not", name)
		}
	}
	for _, name := range params.EnvSwitches {
		if !inCode[name] {
			t.Errorf("params.EnvSwitches lists %s, which no code names", name)
		}
	}
}
