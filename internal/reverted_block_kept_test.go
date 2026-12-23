// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb"
)

const revertedAt = 7 // a block with two transactions

// requireRevertedBlock reads the reverted block by its hash as the chain
// serves it to a peer, and requires the bytes a peer gets to be the block's.
func requireRevertedBlock(t *testing.T, n *p1Node, c *cupChain) {
	t.Helper()
	want := c.blocks[revertedAt-1]
	if num, h := cupApplied(t, n); num != revertedAt-1 || h != c.blocks[revertedAt-2].Hash() {
		t.Fatalf("applied %d %x: the block is not reverted", num, h)
	}
	if served, err := n.bc.GetBlockByHash(want.Hash()); err != nil || served == nil {
		t.Fatalf("the reverted block is not served: %v", err)
	}
	// From the store, not from the chain's cache.
	var got *block.Block
	if err := n.db.View(context.Background(), func(tx kv.Tx) error {
		got = rawdb.ReadBlock(tx, want.Hash(), revertedAt)
		return nil
	}); err != nil || got == nil {
		t.Fatalf("the reverted block is gone: %v", err)
	}
	if len(got.Transactions()) != 2 || got.Hash() != want.Hash() {
		t.Fatalf("read %d transactions, hash %x", len(got.Transactions()), got.Hash())
	}
	wire, err := rlp.EncodeToBytes(got)
	if err != nil {
		t.Fatal(err)
	}
	orig, err := rlp.EncodeToBytes(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wire, orig) {
		t.Fatal("a peer would get other bytes than the block's")
	}
}

func TestRevertedBlockKeptChild(t *testing.T) {
	dir := os.Getenv(cupCrashDirEnv)
	if dir == "" {
		t.Skip("child of TestRevertedBlockIsKept")
	}
	c := buildCupChain(t, revertedAt)
	n := cupOpen(t, dir, c)
	cupSerial(t, n, c, 0)
	if err := n.bc.AlignAppliedBranch(revertedAt, c.blocks[revertedAt-2].Hash()); err != nil {
		t.Fatal(err)
	}
	requireRevertedBlock(t, n, c)
	fmt.Println("reverted")
	select {} // killed here
}

// A branch switch reverts a block's state, not the block: header, body and
// transactions stay readable by hash, also after a kill, so a member can serve
// a block it voted for and reverted.
func TestRevertedBlockIsKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "crash")
	cmd := exec.Command(os.Args[0], "-test.run=^TestRevertedBlockKeptChild$", "-test.v")
	cmd.Env = append(os.Environ(), cupCrashDirEnv+"="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reverted := false
	for sc := bufio.NewScanner(out); !reverted && sc.Scan(); {
		reverted = sc.Text() == "reverted"
		if strings.Contains(sc.Text(), "_test.go:") {
			t.Log(sc.Text())
		}
	}
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()
	if !reverted {
		t.Fatal("the child did not come to the revert")
	}

	c := buildCupChain(t, revertedAt)
	n := cupOpen(t, dir, c)
	requireRevertedBlock(t, n, c)
	// It can be applied again from there.
	if _, err := n.bc.InsertChain([]block.IBlock{c.blocks[revertedAt-1]}); err != nil {
		t.Fatal(err)
	}
	if num, h := cupApplied(t, n); num != revertedAt || h != c.blocks[revertedAt-1].Hash() {
		t.Fatalf("applied %d %x after the import", num, h)
	}
}
