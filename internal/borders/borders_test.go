// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package borders holds the import rules between the two programs and their
// libraries.
package borders

import (
	"os/exec"
	"strings"
	"testing"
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
