// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"lukechampine.com/blake3"
)

// The tombstone portable snapshot (n42-rs docs/QMDB_COMPACTION_DESIGN.md
// section 6, "v2" there). It is the v1 slot log with one more header field
// and records that may drop a dead slot's payload:
//
//	header  v1's header, magic N42QMDB\x03, then tombstones u64 after
//	        entry_count (the number of kind-2 and kind-3 records)
//	record  [slot u64][kind u8] then
//	        kind 0  [key 32][len u32][value]  dead slot with its payload
//	                (read, never written)
//	        kind 1  [key 32][len u32][value]  live slot
//	        kind 2  [leaf_hash 32]            dead slot, payload dropped
//	        kind 3  [count u16][leaf_root 32] a whole dead twig of tombstones:
//	                slot % 2048 == 0, count == 2048; the next record is at
//	                slot + count
//	trailer Blake3 of every byte before it
//
// The export is canonical (2026-11-09): every dead slot is written as kind 2
// and every full twig without a live slot as one kind-3 record, whether or
// not the exporter still holds the dead rows or the twig's leaves. A node
// that imports at head H has no history below H, so no undo it runs revives
// a slot dead at H and a dead payload is never needed; dropping it makes the
// bytes a function of the tree alone -- the same on gov5 and n42-rs, before
// or after a leaf-store FlushTo (which reclaims dead rows) and a reload.
// Kind 0 is still imported, so an older stream stays readable.
//
// The version byte is 3, not 2: N42QMDB\x02 is the leaf-form layout
// (portable_v2.go, WritePortableSnapshotV2), and two layouts must not share
// a magic.
var portableSnapshotMagicTombstone = [8]byte{'N', '4', '2', 'Q', 'M', 'D', 'B', 3}

// Record kinds of the tombstone layout.
const (
	PortableKindDead      byte = 0
	PortableKindLive      byte = 1
	PortableKindTombstone byte = 2
	PortableKindDeadTwig  byte = 3
)

const (
	portableTombstoneHeaderSize = portableSnapshotHeaderSize + 8
	portableTombstoneRecordSize = 8 + 1 + 32
	portableDeadTwigRecordSize  = 8 + 1 + 2 + 32
)

// PortableFormat names a portable snapshot layout by its magic's version byte.
type PortableFormat byte

const (
	PortableFormatV1        PortableFormat = 1 // every slot's key and value
	PortableFormatLeafForm  PortableFormat = 2 // per-twig leaves + live entries (write-only)
	PortableFormatTombstone PortableFormat = 3 // the tombstone layout above
)

func (f PortableFormat) String() string {
	switch f {
	case PortableFormatV1:
		return "v1"
	case PortableFormatLeafForm:
		return "leaf-form"
	case PortableFormatTombstone:
		return "tombstone"
	}
	return fmt.Sprintf("unknown(%d)", byte(f))
}

// DetectPortableFormat returns the layout named by encoded's magic.
func DetectPortableFormat(encoded []byte) (PortableFormat, bool) {
	if len(encoded) < 8 {
		return 0, false
	}
	var magic [8]byte
	copy(magic[:], encoded[:8])
	switch magic {
	case portableSnapshotMagic:
		return PortableFormatV1, true
	case portableSnapshotMagicV2:
		return PortableFormatLeafForm, true
	case portableSnapshotMagicTombstone:
		return PortableFormatTombstone, true
	}
	return 0, false
}

// ErrHashOnlySlot matches every *HashOnlySlotError.
var ErrHashOnlySlot = errors.New("qmdb: slot keeps only its leaf hash")

// HashOnlySlotError is the refusal of a path that needs a slot's key and
// value (an undo revival, a v1 export, a flush without a leaf store) on a
// slot imported from a tombstone.
type HashOnlySlotError struct {
	Slot uint64
	Op   string
}

func (e *HashOnlySlotError) Error() string {
	return fmt.Sprintf("qmdb: slot %d keeps only its leaf hash (imported from a tombstone); %s needs its key and value", e.Slot, e.Op)
}

func (e *HashOnlySlotError) Is(target error) bool { return target == ErrHashOnlySlot }

// isHashOnly reports whether slot is a resident hash-only slot.
func (t *Tree) isHashOnly(slot uint64) bool {
	if slot < t.entriesBase {
		return false
	}
	i := slot - t.entriesBase
	return i < uint64(len(t.entries)) && t.entries[i].hashOnly
}

// hollowTwig reports whether twig id is pruned with no leaves anywhere: no
// node heap and no leaf blob -- a whole-dead twig imported from a kind-3
// record, after a reload. Its slots are hash-only for every purpose.
func (t *Tree) hollowTwig(id int) bool {
	if id >= len(t.twigs) || t.twigs[id] == nil {
		return false
	}
	tw := t.twigs[id]
	if !tw.pruned || tw.nodes != nil {
		return false
	}
	if t.leafStore == nil {
		return false // an in-memory tree: its hash-only slots carry the flag
	}
	_, ok := t.leafStore.Leaves(id)
	return !ok
}

// HasHashOnlySlots reports whether any resident slot keeps only its leaf hash.
func (t *Tree) HasHashOnlySlots() bool {
	for i := range t.entries {
		if t.entries[i].hashOnly {
			return true
		}
	}
	return false
}

// PortableVerification is what ImportPortableSnapshot checked.
type PortableVerification struct {
	Format     PortableFormat
	Metadata   PortableSnapshotMetadata
	LiveCount  uint64
	Tombstones uint64 // kind-2 and kind-3 records (0 for v1)
	// LastTwigHollow: the last twig came as one kind-3 record, so nothing in the
	// snapshot shows that all its slots were appended.
	LastTwigHollow bool
}

// LastTwigDead reports whether the last twig is full and has no live slot. The
// tombstone layout writes such a twig as one kind-3 record.
func (t *Tree) LastTwigDead() bool {
	n := len(t.twigs)
	return n > 0 && t.nextSlot == uint64(n)*TwigSize && t.twigs[n-1] != nil && t.twigs[n-1].live == 0
}

// ImportPortableSnapshot authenticates a v1 or tombstone portable snapshot,
// binds it to (chainID, genesisHash) and rebuilds its tree, whose root must
// be the claimed one. A kind-0/1 record imports as in v1; a tombstone becomes
// a hash-only slot whose leaf is the stored hash; a kind-3 run becomes a
// pruned twig carrying only its leaf root (all bits clear), its slots
// hash-only. The leaf-form layout (N42QMDB\x02) has no reader.
func ImportPortableSnapshot(encoded []byte, chainID uint64, genesisHash Hash) (*Tree, *PortableVerification, error) {
	format, ok := DetectPortableFormat(encoded)
	if !ok {
		return nil, nil, errors.New("qmdb: unsupported portable snapshot version")
	}
	if format == PortableFormatLeafForm {
		return nil, nil, errors.New("qmdb: the leaf-form portable snapshot (N42QMDB\\x02) has no importer")
	}
	headerSize := portableSnapshotHeaderSize
	if format == PortableFormatTombstone {
		headerSize = portableTombstoneHeaderSize
	}
	if len(encoded) < headerSize+portableSnapshotDigestSize {
		return nil, nil, errors.New("qmdb: portable snapshot is truncated")
	}
	payload := encoded[:len(encoded)-portableSnapshotDigestSize]
	digest := blake3.Sum256(payload)
	if !bytes.Equal(digest[:], encoded[len(payload):]) {
		return nil, nil, errors.New("qmdb: portable snapshot content hash mismatch")
	}
	reader := portableReader{data: payload}
	if _, err := reader.take(8); err != nil {
		return nil, nil, err
	}
	var md PortableSnapshotMetadata
	var err error
	if md.ChainID, err = reader.u64(); err != nil {
		return nil, nil, err
	}
	if err = reader.hash(&md.GenesisHash); err != nil {
		return nil, nil, err
	}
	if md.BlockNumber, err = reader.u64(); err != nil {
		return nil, nil, err
	}
	if err = reader.hash(&md.BlockHash); err != nil {
		return nil, nil, err
	}
	if err = reader.hash(&md.Root); err != nil {
		return nil, nil, err
	}
	if md.NextSlot, err = reader.u64(); err != nil {
		return nil, nil, err
	}
	entryCount, err := reader.u64()
	if err != nil {
		return nil, nil, err
	}
	var claimedTombstones uint64
	if format == PortableFormatTombstone {
		if claimedTombstones, err = reader.u64(); err != nil {
			return nil, nil, err
		}
	}
	if md.ChainID != chainID {
		return nil, nil, fmt.Errorf("qmdb: portable snapshot chain id %d does not equal expected %d", md.ChainID, chainID)
	}
	if md.GenesisHash != genesisHash {
		return nil, nil, errors.New("qmdb: portable snapshot genesis hash does not match the expected chain")
	}
	if entryCount != md.NextSlot {
		return nil, nil, fmt.Errorf("qmdb: portable entry count %d does not equal next slot %d", entryCount, md.NextSlot)
	}
	// Every record covers at least its bytes' worth of slots: a kind-3 run
	// covers 2048 slots in 43 bytes, anything else one slot in >= 41.
	if maxSlots := uint64(reader.remaining()/portableDeadTwigRecordSize+1) * TwigSize; format == PortableFormatTombstone && entryCount > maxSlots ||
		format == PortableFormatV1 && entryCount > uint64(reader.remaining()/portableSnapshotEntrySize) {
		return nil, nil, errors.New("qmdb: portable entry count exceeds remaining bytes")
	}

	t := New()
	t.nextSlot = md.NextSlot
	t.entries = make([]entry, md.NextSlot)
	verification := &PortableVerification{Format: format, Metadata: md}
	for expected := uint64(0); expected < entryCount; {
		slot, err := reader.u64()
		if err != nil {
			return nil, nil, err
		}
		if slot != expected {
			return nil, nil, fmt.Errorf("qmdb: portable slot log is not contiguous: expected %d, got %d", expected, slot)
		}
		kind, err := reader.byte()
		if err != nil {
			return nil, nil, err
		}
		local := slot % TwigSize
		switch {
		case kind == PortableKindDead || kind == PortableKindLive:
			var keyHash Hash
			if err := reader.hash(&keyHash); err != nil {
				return nil, nil, err
			}
			valueLen, err := reader.u32()
			if err != nil {
				return nil, nil, err
			}
			if valueLen > maxPortableValueSize {
				return nil, nil, fmt.Errorf("qmdb: portable slot %d value is too large: %d", slot, valueLen)
			}
			raw, err := reader.take(int(valueLen))
			if err != nil {
				return nil, nil, err
			}
			value := append([]byte{}, raw...)
			tw := t.twigFor(slot)
			tw.nodes[TwigSize+local] = hashLeaf(keyHash, value)
			active := kind == PortableKindLive
			t.entries[slot] = entry{keyHash: keyHash, value: value, active: active}
			if active {
				if _, dup := t.idx.Get(keyHash); dup {
					return nil, nil, fmt.Errorf("qmdb: portable snapshot has duplicate active key %x", keyHash)
				}
				tw.setBit(local, true)
				tw.live++
				t.idx.Put(keyHash, slot)
				verification.LiveCount++
			}
			t.markTwigDirty(tw)
		case format == PortableFormatTombstone && kind == PortableKindTombstone:
			var leaf Hash
			if err := reader.hash(&leaf); err != nil {
				return nil, nil, err
			}
			if leaf == nullHash {
				// No written slot has the null leaf. Accepted, such records
				// after the last slot would raise nextSlot under the same root.
				return nil, nil, fmt.Errorf("qmdb: portable tombstone at slot %d has a zero leaf hash", slot)
			}
			tw := t.twigFor(slot)
			tw.nodes[TwigSize+local] = leaf
			t.entries[slot] = entry{hashOnly: true}
			t.markTwigDirty(tw)
			verification.Tombstones++
		case format == PortableFormatTombstone && kind == PortableKindDeadTwig:
			count, err := reader.u16()
			if err != nil {
				return nil, nil, err
			}
			var leafRoot Hash
			if err := reader.hash(&leafRoot); err != nil {
				return nil, nil, err
			}
			if local != 0 || count != TwigSize || slot+TwigSize > entryCount {
				return nil, nil, fmt.Errorf("qmdb: portable whole-dead-twig run at slot %d of %d slots does not cover exactly one twig from its start", slot, count)
			}
			id := int(slot / TwigSize)
			for len(t.twigs) < id {
				t.twigs = append(t.twigs, newTwig())
			}
			tw := newBareTwig()
			tw.leafRoot = leafRoot
			tw.root = hashNode(leafRoot, zeroBitsRoot)
			tw.pruned = true
			t.twigs = append(t.twigs, tw)
			for s := slot; s < slot+TwigSize; s++ {
				t.entries[s] = entry{hashOnly: true}
			}
			verification.Tombstones++
			verification.LastTwigHollow = slot+TwigSize == entryCount
			expected += TwigSize
			continue
		case format == PortableFormatV1:
			return nil, nil, fmt.Errorf("qmdb: portable slot %d has invalid active flag %d", slot, kind)
		default:
			return nil, nil, fmt.Errorf("qmdb: portable slot %d has invalid record kind %d", slot, kind)
		}
		expected++
	}
	if reader.remaining() != 0 {
		return nil, nil, fmt.Errorf("qmdb: portable snapshot has %d trailing bytes", reader.remaining())
	}
	if verification.Tombstones != claimedTombstones {
		return nil, nil, fmt.Errorf("qmdb: portable snapshot header claims %d tombstone records, the stream has %d", claimedTombstones, verification.Tombstones)
	}
	t.upRebuild = true
	t.rootDirty = true
	if root := t.Root(); root != md.Root {
		return nil, nil, fmt.Errorf("qmdb: portable snapshot root %x does not match its slot log (%x)", md.Root, root)
	}
	return t, verification, nil
}

// PortableSlotSource reads t's slots for WritePortableSnapshot (v1). A
// hash-only slot is refused with a *HashOnlySlotError: v1 carries every
// slot's key and value.
func (t *Tree) PortableSlotSource() PortableSlotSource {
	return func(slot uint64) (SlotEntry, error) {
		if t.isHashOnly(slot) {
			return SlotEntry{}, &HashOnlySlotError{Slot: slot, Op: "a v1 portable export"}
		}
		keyHash, value, ok := t.slotRow(slot, t.cold)
		active, _ := t.SlotActive(slot)
		if !ok && !active {
			// A dead slot whose row a leaf-store flush reclaimed (or that a
			// reload of an imported tombstone left rowless): only its frozen
			// leaf is left, as for a hash-only slot.
			return SlotEntry{}, &HashOnlySlotError{Slot: slot, Op: "a v1 portable export"}
		}
		if !ok {
			return SlotEntry{}, fmt.Errorf("qmdb: slot %d has no entry row for a v1 portable export", slot)
		}
		return SlotEntry{Slot: slot, KeyHash: keyHash, Value: value, Active: active}, nil
	}
}

// slotRow is a slot's payload as an exporter reads it: from the resident
// window, else from cold (the persisted entry log); ok is false for a
// hash-only slot and for a dead slot whose row was reclaimed.
func (t *Tree) slotRow(slot uint64, cold ColdReader) (keyHash Hash, value []byte, ok bool) {
	if slot >= t.entriesBase {
		i := slot - t.entriesBase
		if i < uint64(len(t.entries)) {
			e := t.entries[i]
			// markPruned zeroes a pruned twig's rows: a zero row is no row.
			if e.hashOnly || (e.keyHash == Hash{} && e.value == nil && !e.active) {
				return Hash{}, nil, false
			}
			return e.keyHash, e.value, true
		}
		return Hash{}, nil, false
	}
	if cold == nil {
		return Hash{}, nil, false
	}
	return cold.ColdEntry(slot)
}

// WritePortableSnapshotTombstone streams the canonical tombstone layout of t,
// whose root must equal metadata.Root: a live slot as kind 1 with its row, a
// dead slot as a kind-2 tombstone carrying its leaf hash (from the twig's
// leaves, else hashed from its row), and a full twig without a live slot as
// one kind-3 record carrying its leaf root. g supplies cold rows and leaf
// blobs and may be nil for an in-memory tree. The records are produced twice
// -- once to count the tombstones the header carries.
func WritePortableSnapshotTombstone(w io.Writer, metadata PortableSnapshotMetadata, t *Tree, g Getter) (int64, error) {
	n, _, err := WritePortableSnapshotTombstoneStats(w, metadata, t, g)
	return n, err
}

// TombstoneStats describes what a tombstone export wrote. It is gathered in
// the counting pass and never changes an output byte.
type TombstoneStats struct {
	Twigs            uint64 `json:"twigs"`
	DeadTwigRecords  uint64 `json:"kind3_dead_twigs"`  // full twigs with no live slot, one kind-3 record
	PartlyDeadTwigs  uint64 `json:"partly_dead_twigs"` // full twigs with >=1 dead and >=1 live slot
	FullyLiveTwigs   uint64 `json:"fully_live_twigs"`  // full twigs with every slot live
	TrailingPartial  uint64 `json:"trailing_partial"`  // 1 if the last twig is not full
	DeadFromNodes    uint64 `json:"dead_leaf_from_twig_nodes"`
	DeadFromLeafBlob uint64 `json:"dead_leaf_from_leaf_store"`
	DeadFromRowHash  uint64 `json:"dead_leaf_from_row_hash"` // no twig leaves; hashLeaf of a kept entry row
	LiveSlots        uint64 `json:"live_slots"`
	TotalSlots       uint64 `json:"total_slots"`
	Kind1Bytes       uint64 `json:"kind1_bytes"`
	Kind2Bytes       uint64 `json:"kind2_bytes"`
	Kind3Bytes       uint64 `json:"kind3_bytes"`
}

// DeadSlotsWritten is the number of kind-2 records.
func (s *TombstoneStats) DeadSlotsWritten() uint64 {
	return s.DeadFromNodes + s.DeadFromLeafBlob + s.DeadFromRowHash
}

// WritePortableSnapshotTombstoneStats is WritePortableSnapshotTombstone that
// also returns the export's statistics.
func WritePortableSnapshotTombstoneStats(w io.Writer, metadata PortableSnapshotMetadata, t *Tree, g Getter) (int64, *TombstoneStats, error) {
	if t == nil {
		return 0, nil, errors.New("qmdb: nil tree for the tombstone portable snapshot")
	}
	if t.Root() != metadata.Root {
		return 0, nil, fmt.Errorf("qmdb: tree root %x is not the snapshot root %x", t.Root(), metadata.Root)
	}
	if t.nextSlot != metadata.NextSlot {
		return 0, nil, fmt.Errorf("qmdb: tree next slot %d is not the snapshot next slot %d", t.nextSlot, metadata.NextSlot)
	}
	counter := &countingWriter{w: io.Discard}
	stats := &TombstoneStats{}
	tombstones, err := t.writeTombstoneRecords(counter, metadata, g, stats)
	if err != nil {
		return 0, nil, err
	}
	n, err := t.writeTombstoneStream(w, metadata, g, tombstones)
	return n, stats, err
}

func (t *Tree) writeTombstoneStream(w io.Writer, metadata PortableSnapshotMetadata, g Getter, tombstones uint64) (int64, error) {
	hasher := blake3.New(32, nil)
	payload := &countingWriter{w: io.MultiWriter(w, hasher)}
	header := make([]byte, 0, portableTombstoneHeaderSize)
	header = append(header, portableSnapshotMagicTombstone[:]...)
	header = binary.LittleEndian.AppendUint64(header, metadata.ChainID)
	header = append(header, metadata.GenesisHash[:]...)
	header = binary.LittleEndian.AppendUint64(header, metadata.BlockNumber)
	header = append(header, metadata.BlockHash[:]...)
	header = append(header, metadata.Root[:]...)
	header = binary.LittleEndian.AppendUint64(header, metadata.NextSlot)
	header = binary.LittleEndian.AppendUint64(header, metadata.NextSlot)
	header = binary.LittleEndian.AppendUint64(header, tombstones)
	if _, err := payload.Write(header); err != nil {
		return payload.n, err
	}
	if _, err := t.writeTombstoneRecords(payload, metadata, g, nil); err != nil {
		return payload.n, err
	}
	n, err := w.Write(hasher.Sum(nil))
	return payload.n + int64(n), err
}

func (t *Tree) writeTombstoneRecords(w io.Writer, metadata PortableSnapshotMetadata, g Getter, st *TombstoneStats) (uint64, error) {
	if st == nil {
		st = new(TombstoneStats)
	}
	st.TotalSlots = metadata.NextSlot
	var leafStore LeafStore = t.leafStore
	if leafStore == nil && g != nil {
		leafStore = LeafStoreFromGetter(g)
	}
	cold := t.cold
	if cold == nil && g != nil {
		cold = ColdReaderFromGetter(g)
	}
	scratch := new([2 * TwigSize]Hash)
	var tombstones uint64
	var fixed [8 + 1 + 32 + 4]byte
	for id := 0; id < len(t.twigs); id++ {
		tw := t.twigs[id]
		if tw == nil {
			return tombstones, fmt.Errorf("qmdb: twig %d is not loaded", id)
		}
		base := uint64(id) * TwigSize
		appended := metadata.NextSlot - base
		if appended > TwigSize {
			appended = TwigSize
		}
		st.Twigs++
		switch {
		case appended < TwigSize:
			st.TrailingPartial++
		case tw.live == 0:
			st.DeadTwigRecords++
		case tw.live == TwigSize:
			st.FullyLiveTwigs++
		default:
			st.PartlyDeadTwigs++
		}
		// A full twig without a live slot: one kind-3 record, its leaves
		// and rows not consulted. Root() above left no twig dirty.
		if appended == TwigSize && tw.live == 0 {
			binary.LittleEndian.PutUint64(fixed[:8], base)
			fixed[8] = PortableKindDeadTwig
			binary.LittleEndian.PutUint16(fixed[9:11], TwigSize)
			leafRoot := tw.leafRoot
			if tw.nodes != nil && !tw.dirty {
				leafRoot = tw.nodes[1]
			}
			copy(fixed[11:43], leafRoot[:])
			if _, err := w.Write(fixed[:43]); err != nil {
				return tombstones, err
			}
			tombstones++
			st.Kind3Bytes += 43
			continue
		}
		var leaves *[2 * TwigSize]Hash
		leafSrc := 0 // 1 twig nodes, 2 leaf store
		switch {
		case tw.nodes != nil:
			leaves = tw.nodes
			leafSrc = 1
		case leafStore != nil:
			clear(scratch[:])
			if li, ok := leafStore.(LeafStoreInto); ok && li.LeavesInto(id, scratch) {
				leaves = scratch
			} else if blob, ok := leafStore.Leaves(id); ok && len(blob) == TwigSize*32 {
				for i := 0; i < TwigSize; i++ {
					copy(scratch[TwigSize+i][:], blob[i*32:(i+1)*32])
				}
				leaves = scratch
			}
			if leaves != nil {
				leafSrc = 2
				for start := TwigSize - 1; start >= 1; start-- {
					scratch[start] = hashNode(scratch[start*2], scratch[start*2+1])
				}
				if scratch[1] != tw.leafRoot {
					return tombstones, fmt.Errorf("qmdb: twig %d leaf blob does not reproduce its frozen leaf root", id)
				}
			}
		}
		for local := uint64(0); local < appended; local++ {
			slot := base + local
			binary.LittleEndian.PutUint64(fixed[:8], slot)
			keyHash, value, has := t.slotRow(slot, cold)
			if tw.bit(local) {
				if !has {
					return tombstones, fmt.Errorf("qmdb: live slot %d has no entry row", slot)
				}
				if len(value) > maxPortableValueSize {
					return tombstones, fmt.Errorf("qmdb: portable slot %d value is too large: %d", slot, len(value))
				}
				fixed[8] = PortableKindLive
				copy(fixed[9:41], keyHash[:])
				binary.LittleEndian.PutUint32(fixed[41:45], uint32(len(value)))
				if _, err := w.Write(fixed[:45]); err != nil {
					return tombstones, err
				}
				if _, err := w.Write(value); err != nil {
					return tombstones, err
				}
				st.LiveSlots++
				st.Kind1Bytes += 45 + uint64(len(value))
				continue
			}
			var leaf Hash
			switch {
			case leaves != nil:
				leaf = leaves[TwigSize+local]
				if leafSrc == 1 {
					st.DeadFromNodes++
				} else {
					st.DeadFromLeafBlob++
				}
			case has:
				leaf = hashLeaf(keyHash, value)
				st.DeadFromRowHash++
			default:
				return tombstones, fmt.Errorf("qmdb: dead slot %d has neither a row nor a leaf hash", slot)
			}
			fixed[8] = PortableKindTombstone
			copy(fixed[9:41], leaf[:])
			if _, err := w.Write(fixed[:41]); err != nil {
				return tombstones, err
			}
			tombstones++
			st.Kind2Bytes += 41
		}
	}
	return tombstones, nil
}
