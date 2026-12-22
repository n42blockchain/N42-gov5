// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import "fmt"

// WalkLive calls fn for every live entry in slot order. It walks the twigs'
// live bits, not the index, so it works with every index type (IndexRange
// needs an IterableIndex, which the default index is not) and allocates
// nothing per key. It succeeds only when every live entry was visited: an
// entry that cannot be read, that the index does not map to its slot, or a
// number of live bits other than LiveCount is an error. An error from fn stops
// the walk and is returned. fn must not modify the tree or keep value. Like the
// other reads, WalkLive takes no lock: the caller must keep writers out.
func (t *Tree) WalkLive(fn func(slot uint64, keyHash Hash, value []byte) error) error {
	var visited uint64
	for id, tw := range t.twigs {
		if tw == nil {
			return fmt.Errorf("qmdb: twig %d is not loaded", id)
		}
		if tw.live == 0 {
			continue
		}
		for local := uint64(0); local < TwigSize; local++ {
			if !tw.bit(local) {
				continue
			}
			slot := uint64(id)*TwigSize + local
			if slot >= t.nextSlot {
				return fmt.Errorf("qmdb: live bit beyond the entry log at slot %d", slot)
			}
			if t.isHashOnly(slot) {
				return fmt.Errorf("qmdb: live slot %d has no key and value", slot)
			}
			keyHash, value, ok, err := t.rowAtChecked(slot)
			if err != nil {
				return fmt.Errorf("qmdb: read live slot %d: %w", slot, err)
			}
			if !ok {
				return fmt.Errorf("qmdb: live slot %d has no entry", slot)
			}
			if indexed, ok := t.idx.Get(keyHash); !ok || indexed != slot {
				return fmt.Errorf("qmdb: the index does not map live slot %d to its key", slot)
			}
			visited++
			if err := fn(slot, keyHash, value); err != nil {
				return err
			}
		}
	}
	if visited != uint64(t.LiveCount()) {
		return fmt.Errorf("qmdb: %d live entries but %d indexed keys", visited, t.LiveCount())
	}
	return nil
}
