// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/n42blockchain/N42/lib/qmdb"
)

// The importer takes next_slot only where the records settle it, and only the one
// the manifest names.
func TestImportSettlesNextSlot(t *testing.T) {
	importOf := func(slots, live int) (*qmdb.Tree, *qmdb.PortableVerification) {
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
		_, v, err := qmdb.ImportPortableSnapshot(buf.Bytes(), 7, qmdb.Hash{})
		if err != nil {
			t.Fatal(err)
		}
		return tree, v
	}
	for _, tc := range []struct {
		slots, live int
		dead        bool
	}{
		{40, 0, false}, {40, 1, false}, {qmdb.TwigSize, 1, false}, {qmdb.TwigSize, 0, true},
		{qmdb.TwigSize + 1, 1, false}, {2 * qmdb.TwigSize, qmdb.TwigSize, false}, {2 * qmdb.TwigSize, 0, true},
	} {
		tree, v := importOf(tc.slots, tc.live)
		if tree.LastTwigDead() != tc.dead {
			t.Errorf("%d slots, %d live: LastTwigDead is %v", tc.slots, tc.live, !tc.dead)
		}
		if err := checkNextSlot(&Manifest{NextSlot: uint64(tc.slots)}, v); errors.Is(err, errLastTwigDead) != tc.dead || !tc.dead && err != nil {
			t.Errorf("%d slots, %d live: %v", tc.slots, tc.live, err)
		}
	}
	_, v := importOf(40, 1)
	for named, ok := range map[uint64]bool{0: true, 39: false, 40: true, 41: false} {
		if err := checkNextSlot(&Manifest{NextSlot: named}, v); (err == nil) != ok {
			t.Errorf("a manifest that names %d: %v", named, err)
		}
	}
}
