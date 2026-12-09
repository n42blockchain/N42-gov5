package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// dataDirFlags are the command-line spellings that carry a node's data dir.
var dataDirFlags = []string{"--data.dir", "--datadir", "-datadir"}

// canonPath returns a cleaned absolute path, with symlinks resolved when the
// path exists. base is used to anchor a relative path.
func canonPath(p, base string) string {
	if !filepath.IsAbs(p) && base != "" {
		p = filepath.Join(base, p)
	}
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return filepath.Clean(p)
}

// dataDirArgs extracts the data dir values from a NUL-separated cmdline.
func dataDirArgs(cmdline []byte) []string {
	args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
	var out []string
	for i, a := range args {
		for _, f := range dataDirFlags {
			if a == f && i+1 < len(args) {
				out = append(out, args[i+1])
			} else if strings.HasPrefix(a, f+"=") {
				out = append(out, strings.TrimPrefix(a, f+"="))
			}
		}
	}
	return out
}

// findLiveNode reports the pid of a live node process using dir (a data dir or
// its chaindata dir). procRoot is normally "/proc". A process is matched when
// its command line names the data dir after a data-dir flag, or when
// <datadir>/n42.pid names a pid that is alive under procRoot.
func findLiveNode(procRoot, dir string) (int, bool) {
	want := map[string]bool{}
	d := canonPath(dir, "")
	want[d] = true
	datadir := d
	if filepath.Base(d) == "chaindata" {
		datadir = filepath.Dir(d)
		want[datadir] = true
	}
	self := os.Getpid()

	if b, err := os.ReadFile(filepath.Join(datadir, "n42.pid")); err == nil {
		if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 && pid != self {
			if fi, err := os.Stat(filepath.Join(procRoot, strconv.Itoa(pid))); err == nil && fi.IsDir() {
				return pid, true
			}
		}
	}

	ents, err := os.ReadDir(procRoot)
	if err != nil {
		return 0, false
	}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == self {
			continue
		}
		cmd, err := os.ReadFile(filepath.Join(procRoot, e.Name(), "cmdline"))
		if err != nil || len(cmd) == 0 {
			continue
		}
		cwd, _ := os.Readlink(filepath.Join(procRoot, e.Name(), "cwd"))
		for _, v := range dataDirArgs(cmd) {
			if want[canonPath(v, cwd)] {
				return pid, true
			}
		}
	}
	return 0, false
}
