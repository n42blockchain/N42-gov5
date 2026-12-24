// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/lib/qmdb"
)

// The importer wants qmdb_next_slot, and the one its tree has; a last twig that
// is full without a live slot is like any other.
func TestImportSettlesNextSlot(t *testing.T) {
	importOf := func(slots, live int) *qmdb.Tree {
		tree := qmdb.New()
		key := func(i int) (k qmdb.Hash) { binary.BigEndian.PutUint32(k[:], uint32(i+1)); return k }
		for i := range slots {
			tree.Set(key(i), []byte{1})
		}
		for i := range slots - live {
			tree.Delete(key(i))
		}
		var buf bytes.Buffer
		md := qmdb.PortableSnapshotMetadata{ChainID: 7, BlockNumber: 1, Root: tree.Root(), NextSlot: tree.NextSlot()}
		if _, err := qmdb.WritePortableSnapshotTombstone(&buf, md, tree, nil); err != nil {
			t.Fatal(err)
		}
		tree, _, err := qmdb.ImportPortableSnapshot(buf.Bytes(), 7, qmdb.Hash{})
		if err != nil {
			t.Fatal(err)
		}
		return tree
	}
	manifest := func(text string) *Manifest {
		m := new(Manifest)
		if err := json.Unmarshal([]byte(text), m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for _, tc := range []struct{ slots, live int }{
		{40, 0}, {40, 1}, {qmdb.TwigSize, 1}, {qmdb.TwigSize, 0},
		{qmdb.TwigSize + 1, 1}, {2 * qmdb.TwigSize, qmdb.TwigSize}, {2 * qmdb.TwigSize, 0},
	} {
		tree := importOf(tc.slots, tc.live)
		for named, want := range map[string]string{
			fmt.Sprintf(`{"qmdb_next_slot":%d}`, tc.slots):   "",
			fmt.Sprintf(`{"qmdb_next_slot":%d}`, tc.slots-1): fmt.Sprintf("qmdb_next_slot is %d, the bundle has %d", tc.slots-1, tc.slots),
			fmt.Sprintf(`{"qmdb_next_slot":%d}`, tc.slots+1): fmt.Sprintf("qmdb_next_slot is %d, the bundle has %d", tc.slots+1, tc.slots),
			`{"qmdb_next_slot":0}`:                           "qmdb_next_slot is 0, ",
			`{"qmdb_next_slot":null}`:                        "qmdb_next_slot is missing",
			`{}`:                                             "qmdb_next_slot is missing",
		} {
			err := checkNextSlot(manifest(named), tree)
			if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Errorf("%d slots, %d live, %s: %v", tc.slots, tc.live, named, err)
			}
		}
	}
}
