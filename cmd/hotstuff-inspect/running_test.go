package main

import (
	"os"
	"path/filepath"
	"testing"
)

func fakeProc(t *testing.T, root, pid, cmdline string) {
	t.Helper()
	d := filepath.Join(root, pid)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "cmdline"), []byte(cmdline), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFindLiveNode(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(t.TempDir(), "node0")
	if err := os.MkdirAll(filepath.Join(data, "chaindata"), 0o755); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()

	fakeProc(t, root, "100", "n42\x00--data.dir\x00"+other+"\x00")
	if _, ok := findLiveNode(root, data); ok {
		t.Fatal("unrelated process matched")
	}
	fakeProc(t, root, "200", "n42\x00--data.dir="+data+"\x00--chain\x00private\x00")
	if pid, ok := findLiveNode(root, data); !ok || pid != 200 {
		t.Fatalf("= form: pid=%d ok=%v", pid, ok)
	}
	if pid, ok := findLiveNode(root, filepath.Join(data, "chaindata")); !ok || pid != 200 {
		t.Fatalf("chaindata path: pid=%d ok=%v", pid, ok)
	}
	os.RemoveAll(filepath.Join(root, "200"))
	for i, flag := range []string{"--datadir", "-datadir", "--data.dir"} {
		pid := "30" + string(rune('0'+i))
		fakeProc(t, root, pid, "n42\x00"+flag+"\x00"+data+"\x00")
		if _, ok := findLiveNode(root, data); !ok {
			t.Fatalf("%s form not matched", flag)
		}
		os.RemoveAll(filepath.Join(root, pid))
	}
	if _, ok := findLiveNode(root, data); ok {
		t.Fatal("matched with no process")
	}
	// pid file: stale pid is ignored, live pid refused.
	if err := os.WriteFile(filepath.Join(data, "n42.pid"), []byte("400\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := findLiveNode(root, data); ok {
		t.Fatal("stale pid file refused")
	}
	fakeProc(t, root, "400", "something\x00")
	if pid, ok := findLiveNode(root, data); !ok || pid != 400 {
		t.Fatalf("pid file: pid=%d ok=%v", pid, ok)
	}
}
