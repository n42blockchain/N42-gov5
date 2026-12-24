// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/urfave/cli/v2"
)

const testLimit = 1000

// events records what a guard did, in order.
type events struct {
	mu   sync.Mutex
	list []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, s)
}

func (e *events) get() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.list)
}

func (e *events) Write(p []byte) (int, error) {
	e.add("line " + strings.TrimSuffix(string(p), "\n"))
	return len(p), nil
}

// testGuard reads the given free values in turn, then the last one again.
func testGuard(t *testing.T, readings ...uint64) (*diskGuard, *events, chan struct{}) {
	t.Helper()
	ev := &events{}
	stopped := make(chan struct{})
	g := newDiskGuard(t.TempDir(), testLimit)
	g.interval, g.muteEvery = time.Millisecond, time.Millisecond
	var n atomic.Int64
	g.free = func(string) (uint64, error) {
		i := int(n.Add(1)) - 1
		if i >= len(readings) {
			i = len(readings) - 1
		}
		return readings[i], nil
	}
	g.latch = func() { ev.add("latch") }
	g.height, g.view = func() uint64 { return 7 }, func() uint64 { return 9 }
	g.sync = func(f *os.File) error {
		body, err := os.ReadFile(f.Name())
		if err != nil || !strings.Contains(string(body), "height: 7\nview: 9\n") {
			t.Errorf("synced file holds %q (%v)", bytes.TrimRight(body, "\n"), err)
		}
		ev.add("synced")
		return f.Sync()
	}
	g.stderr = ev
	g.teardown = func() { ev.add("teardown"); close(stopped) }
	if err := g.prepare(42); err != nil {
		t.Fatal(err)
	}
	return g, ev, stopped
}

func runFor(g *diskGuard, stopped <-chan struct{}, d time.Duration) bool {
	quit := make(chan struct{})
	done := make(chan struct{})
	go func() { g.run(quit); close(done) }()
	select {
	case <-stopped:
		<-done
		return true
	case <-time.After(d):
		close(quit)
		<-done
		return false
	}
}

func TestDiskGuardNeedsTwoReadings(t *testing.T) {
	g, ev, stopped := testGuard(t, 1, testLimit, 1, testLimit)
	if runFor(g, stopped, 100*time.Millisecond) || len(ev.get()) != 0 {
		t.Fatalf("stopped on single low readings: %v", ev.get())
	}
	g, _, stopped = testGuard(t, testLimit, 1, 1)
	if !runFor(g, stopped, 10*time.Second) {
		t.Fatal("two low readings did not stop")
	}
}

func TestDiskGuardOrder(t *testing.T) {
	g, ev, stopped := testGuard(t, 500)
	body, err := os.ReadFile(filepath.Join(g.dir, stopReasonName))
	if err != nil || len(body) != stopReasonSize || !strings.HasPrefix(string(body), "running since ") {
		t.Fatalf("file at start: %d bytes (%v)", len(body), err)
	}
	if !runFor(g, stopped, 10*time.Second) {
		t.Fatal("no stop")
	}
	want := []string{"latch", "synced", fmt.Sprintf("line STOPPED: disk space: %s has 500.00 B free, limit 1000.00 B; make room and start again, nothing else", g.dir), "teardown"}
	if got := ev.get(); !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}
	if body, _ = os.ReadFile(filepath.Join(g.dir, stopReasonName)); len(body) != stopReasonSize || !strings.HasPrefix(string(body), "time: ") {
		t.Fatalf("reason: %d bytes %q", len(body), body[:40])
	}
}

func TestDiskGuardHeldForkEvidence(t *testing.T) {
	g, ev, stopped := testGuard(t, 500)
	var held atomic.Bool
	held.Store(true)
	g.evidenceUnwritten = held.Load
	done := make(chan struct{})
	go func() { g.run(nil); close(done) }()
	select {
	case <-stopped:
		t.Fatal("stopped while the evidence is not on disk")
	case <-time.After(100 * time.Millisecond):
	}
	if got := ev.get(); !slices.Equal(got, []string{"latch"}) {
		t.Fatalf("while held: %q", got)
	}
	sigc := make(chan os.Signal, 2)
	sigc <- syscall.SIGTERM
	if awaitStop(sigc, stopped, false) != syscall.SIGTERM {
		t.Fatal("SIGTERM does not end a held node")
	}
	sigc <- os.Interrupt
	sigc <- syscall.SIGTERM
	if awaitStop(sigc, stopped, true) != syscall.SIGTERM || len(sigc) != 0 {
		t.Fatal("console mode takes SIGINT")
	}
	held.Store(false)
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("no stop once the evidence is on disk")
	}
	<-done
}

func TestDiskGuardLogDirectoryOnlyWarns(t *testing.T) {
	g, ev, stopped := testGuard(t, 1<<40)
	if err := os.Mkdir(g.logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := g.dir
	g.free = func(p string) (uint64, error) {
		if p == dir {
			return 1 << 40, nil
		}
		return 1, nil
	}
	g.sameDevice = func(string, string) bool { return false }
	if runFor(g, stopped, 50*time.Millisecond) || len(ev.get()) != 0 || g.logWarned.IsZero() {
		t.Fatalf("log directory: %v, warned %v", ev.get(), !g.logWarned.IsZero())
	}
}

func TestMinFreeDiskFlag(t *testing.T) {
	if MinFreeDiskSpaceFlag.Value != 0 {
		t.Fatal("the flag names a default other than off")
	}
	for args, want := range map[string]uint64{"": 0, "0": 0, "-1": 0, "2": 2 << 30} {
		var got uint64
		app := &cli.App{Name: "n42", Flags: []cli.Flag{MinFreeDiskSpaceFlag}, Action: func(c *cli.Context) error {
			got = minFreeDiskBytes(c)
			return nil
		}}
		argv := []string{"n42"}
		if args != "" {
			argv = append(argv, "--data.minfreedisk="+args)
		}
		if err := app.Run(argv); err != nil || got != want {
			t.Fatalf("%q: %d (%v), want %d", args, got, err, want)
		}
	}
}

func TestRefuseLowDisk(t *testing.T) {
	var asked string
	free := func(n uint64) freeSpaceFunc {
		return func(p string) (uint64, error) { asked = p; return n, nil }
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, "a", "b")
	var out bytes.Buffer
	if err := refuseLowDisk(dir, testLimit, free(testLimit+diskStartMargin-1), &out); err == nil {
		t.Fatal("started below limit + 1 GB")
	}
	if asked != parent || !strings.HasPrefix(out.String(), "STOPPED: disk space: "+dir+" has ") {
		t.Fatalf("asked %s, said %q", asked, out.String())
	}
	if err := refuseLowDisk(dir, testLimit, free(testLimit+diskStartMargin), &out); err != nil {
		t.Fatal(err)
	}
	if err := refuseLowDisk(dir, 0, free(0), &out); err != nil {
		t.Fatal("refused with the guard off")
	}
}

// digest is every name and content under dir.
func digest(t *testing.T, dir string) string {
	t.Helper()
	sum := sha256.New()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fmt.Fprintln(sum, p, d.Type())
		if !d.IsDir() {
			b, err := os.ReadFile(p)
			sum.Write(b)
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sum.Sum(nil))
}

// A start below the limit changes no byte of the data directory.
func TestStartBelowTheDiskLimitChangesNothing(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stopReasonName), []byte("an earlier reason\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := digest(t, dir)
	// No disk has a billion GB free.
	cmd := exec.Command(os.Args[0], "-test.run=^TestStartGuardChild$", "--",
		"--data.dir", dir, "--data.minfreedisk", "1000000000")
	cmd.Dir = t.TempDir()
	cmd.Env = append(os.Environ(), guardChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "STOPPED: disk space: "+dir+" has ") {
		t.Fatalf("not refused (%v):\n%s", err, out)
	}
	if digest(t, dir) != before {
		t.Fatalf("the refused start changed the directory:\n%s", out)
	}
}

// A sync that never returns holds the stop for a bounded time only.
func TestDiskGuardHangingSync(t *testing.T) {
	g, ev, stopped := testGuard(t, 500)
	g.reasonWait = 100 * time.Millisecond
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	g.sync = func(*os.File) error { <-hang; return nil }
	quit := make(chan struct{})
	defer close(quit)
	go g.run(quit)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatalf("no teardown with the sync hanging: %q", ev.get())
	}
	got := ev.get()
	if len(got) != 3 || !strings.HasPrefix(got[1], "line STOPPED: disk space: ") || got[2] != "teardown" {
		t.Fatalf("got %q", got)
	}
}
