// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package snapshotjoin writes and reads the profile-1 offline snapshot
// bundle (gate 4a, agreed with n42-rs): the chain's state at a committed
// pivot P as reth init-state JSONL plus the portable QMDB snapshot, anchored
// by a commit QC. Both clients label the state "P" and check it against
// header(P+1).Root (deferred execution, k = 1, SYNC §5.3.1), and verify the
// QC before trusting that root.
package snapshotjoin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/n42blockchain/N42/common/types"
)

// Bundle file names, all in one directory.
const (
	// FileState is reth init-state JSONL: {"root": R} with R the pivot's
	// post-state root (= header(P+1).Root), then one account per line in
	// ascending address order.
	FileState = "state.jsonl"
	// FileHeader is header(P), RLP: the pivot's own header (its Root is the
	// state after P-1).
	FileHeader = "state.jsonl.header.rlp"
	// FileQMDB is the portable QMDB snapshot, tombstone layout (N42QMDB\x03),
	// labelled (P, hash(P)) with root R.
	FileQMDB = "qmdb.bin"
	// FileNextHeader is header(P+1), RLP: its Root is R.
	FileNextHeader = "next-header.rlp"
	// FileAnchor is the commit_qc/1 payload: a commit QC on a canonical
	// block A >= P+1 and the headers A down to max(P-255, 1).
	FileAnchor = "commit-qc.bin"
	// FileBlock is block P (header and body), gov5 RLP. gov5's importer
	// stores it as the head block; n42-rs may ignore it.
	FileBlock = "block.rlp"
	// FileNextBlock is block P+1 (header and body), RLP, optional (CP1
	// next-block amendment). When the manifest lists it, the importer
	// checks it against next-header.rlp and stores it non-canonically so
	// the node executes P+1 at start without a peer holding it.
	FileNextBlock = "next-block.rlp"
	// FileManifest describes the bundle (Manifest).
	FileManifest = "bundle.json"
)

// ManifestFormat names the bundle layout (CP1, the cross-client checkpoint
// start). It is the only name a profile-1 import accepts.
const ManifestFormat = "n42-cp1-bundle/1"

// LegacyManifestFormat is the name earlier gov5 builds wrote. Only
// non-profile-1 tooling reads it; a profile-1 import refuses it.
const LegacyManifestFormat = "n42-profile1-snapshot-bundle/1"

// Manifest is bundle.json. An importer authenticates the bundle from the
// anchor, not from the manifest; it checks the file digests to catch a damaged
// copy early, and refuses a manifest that states something else than the files
// hold.
type Manifest struct {
	Format        string `json:"format"`
	ChainID       uint64 `json:"chain_id"`
	GenesisHash   string `json:"genesis_hash"`
	PivotNumber   uint64 `json:"pivot_number"`
	PivotHash     string `json:"pivot_hash"`
	PostStateRoot string `json:"post_state_root"`
	DeferredDepth uint64 `json:"deferred_depth"`
	RootLabel     string `json:"root_label"`
	AnchorQCView  uint64 `json:"anchor_qc_view"`
	AnchorNumber  uint64 `json:"anchor_block_number"`
	AnchorHash    string `json:"anchor_block_hash"`
	AnchorDomain  string `json:"anchor_domain"`
	AnchorLow     uint64 `json:"anchor_lowest_header"`
	Accounts      uint64 `json:"accounts"`
	StorageSlots  uint64 `json:"storage_slots"`
	// EmptyCountsComplete says the three empty-account counters were
	// counted by a full export. Only then are they written to and read from
	// the JSON (see MarshalJSON); a manifest without the flag (an older
	// bundle, or a limited export) has NOT counted them, and its counters
	// read as zero without meaning zero. Readers must check the flag.
	EmptyCountsComplete bool              `json:"empty_counts_complete,omitempty"`
	EmptyAccounts       uint64            `json:"-"`
	EmptyWithStorage    uint64            `json:"-"`
	RetainedEmpty       uint64            `json:"-"`
	LiveLeaves          uint64            `json:"qmdb_live_leaves"`
	NextSlot            uint64            `json:"qmdb_next_slot"`
	Files               map[string]string `json:"files_sha256"`

	// present holds the names a read manifest gave a value (not null).
	present map[string]bool
}

// has reports whether the manifest that was read names field.
func (m *Manifest) has(field string) bool { return m.present[field] }

// compare refuses a named field whose value is not the one the bundle holds.
func (m *Manifest) compare(field string, given, found uint64) error {
	if m.has(field) && given != found {
		return fmt.Errorf("%s: %s is %d, the bundle has %d", FileManifest, field, given, found)
	}
	return nil
}

// compareHash is compare for a hash.
func (m *Manifest) compareHash(field, given string, found types.Hash) error {
	if m.has(field) && !strings.EqualFold(given, found.Hex()) {
		return fmt.Errorf("%s: %s is %q, the bundle has %s", FileManifest, field, given, found.Hex())
	}
	return nil
}

// plainManifest has the fields of Manifest without its JSON methods.
type plainManifest Manifest

// manifestCounts are the three counters, present only when counted.
type manifestCounts struct {
	EmptyAccounts    *uint64 `json:"empty_accounts,omitempty"`
	EmptyWithStorage *uint64 `json:"empty_accounts_with_storage,omitempty"`
	RetainedEmpty    *uint64 `json:"retained_empty,omitempty"`
}

// MarshalJSON writes the counters only when EmptyCountsComplete is set.
func (m Manifest) MarshalJSON() ([]byte, error) {
	var c manifestCounts
	if m.EmptyCountsComplete {
		c = manifestCounts{&m.EmptyAccounts, &m.EmptyWithStorage, &m.RetainedEmpty}
	}
	w := struct {
		plainManifest
		manifestCounts
	}{plainManifest(m), c}
	return json.Marshal(w)
}

// UnmarshalJSON ignores counters that are not marked complete.
func (m *Manifest) UnmarshalJSON(raw []byte) error {
	var p plainManifest
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	var c manifestCounts
	if err := json.Unmarshal(raw, &c); err != nil {
		return err
	}
	var names map[string]json.RawMessage
	if err := json.Unmarshal(raw, &names); err != nil {
		return err
	}
	*m = Manifest(p)
	m.present = make(map[string]bool, len(names))
	for name, value := range names {
		m.present[name] = string(value) != "null"
	}
	if m.EmptyCountsComplete {
		if c.EmptyAccounts == nil || c.EmptyWithStorage == nil || c.RetainedEmpty == nil {
			return errors.New("manifest: empty_counts_complete without all three counters")
		}
		m.EmptyAccounts, m.EmptyWithStorage, m.RetainedEmpty = *c.EmptyAccounts, *c.EmptyWithStorage, *c.RetainedEmpty
	}
	return nil
}

// rootLabelText is the manifest's statement of the k = 1 label rule.
const rootLabelText = "post_state_root is the state after executing pivot_number; it equals header(pivot_number+1).Root (deferred depth 1); header(pivot_number).Root is the state after pivot_number-1"

// anchorDomainText names the QC's signing domain.
const anchorDomainText = "H2-v4 commit (phase 3, changesHash 0), genesis validator set, >= n-f signers"

// Bundle is a bundle directory read into memory (except the JSONL, which an
// importer streams).
type Bundle struct {
	Dir        string
	Manifest   *Manifest
	Header     []byte
	NextHeader []byte
	QMDB       []byte
	Anchor     []byte
	Block      []byte
	// NextBlock is next-block.rlp, nil when the manifest does not list it.
	NextBlock []byte
}

// ReadBundle reads dir and checks every file against the manifest digests.
// profile1 says the target chain is profile 1, which accepts only
// ManifestFormat; other tooling also accepts LegacyManifestFormat.
func ReadBundle(dir string, profile1 bool) (*Bundle, error) {
	b := &Bundle{Dir: dir}
	raw, err := os.ReadFile(filepath.Join(dir, FileManifest))
	if err != nil {
		return nil, fmt.Errorf("bundle manifest: %w", err)
	}
	m := new(Manifest)
	if err := json.Unmarshal(raw, m); err != nil {
		return nil, fmt.Errorf("bundle manifest: %w", err)
	}
	if err := checkManifestFormat(m.Format, profile1); err != nil {
		return nil, err
	}
	b.Manifest = m
	for _, f := range []struct {
		name string
		dst  *[]byte
	}{{FileHeader, &b.Header}, {FileNextHeader, &b.NextHeader}, {FileQMDB, &b.QMDB}, {FileAnchor, &b.Anchor}, {FileBlock, &b.Block}} {
		data, err := os.ReadFile(filepath.Join(dir, f.name))
		if err != nil {
			return nil, fmt.Errorf("bundle file: %w", err)
		}
		if err := checkDigest(m, f.name, data); err != nil {
			return nil, err
		}
		*f.dst = data
	}
	// Optional: a listed next-block.rlp must be present and match its digest,
	// and on profile 1 one that is present must be listed (no silent fallback).
	if _, listed := m.Files[FileNextBlock]; listed {
		data, err := os.ReadFile(filepath.Join(dir, FileNextBlock))
		if err != nil {
			return nil, fmt.Errorf("bundle file: the manifest lists %s: %w", FileNextBlock, err)
		}
		if err := checkDigest(m, FileNextBlock, data); err != nil {
			return nil, err
		}
		b.NextBlock = data
	} else if profile1 {
		if _, err := os.Lstat(filepath.Join(dir, FileNextBlock)); err == nil {
			return nil, fmt.Errorf("bundle manifest: %s is in the bundle and not listed", FileNextBlock)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("bundle file: %w", err)
		}
	}
	return b, nil
}

func checkManifestFormat(format string, profile1 bool) error {
	switch {
	case format == ManifestFormat:
		return nil
	case format == LegacyManifestFormat && !profile1:
		return nil
	case format == LegacyManifestFormat:
		return fmt.Errorf("bundle manifest: format %q is the pre-CP1 name, a profile-1 import reads only %q (re-export the bundle)", format, ManifestFormat)
	}
	return fmt.Errorf("bundle manifest: format %q, this importer reads %q", format, ManifestFormat)
}

func checkDigest(m *Manifest, name string, data []byte) error {
	want, ok := m.Files[name]
	if !ok {
		return fmt.Errorf("bundle manifest lists no digest for %s", name)
	}
	got := sha256.Sum256(data)
	if hex.EncodeToString(got[:]) != want {
		return fmt.Errorf("bundle file %s: sha256 %x, manifest %s (damaged copy)", name, got, want)
	}
	return nil
}

// fileDigest returns the hex sha256 of a file.
func fileDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// errBundleExists: the export directory already holds a bundle file.
var errBundleExists = errors.New("the export directory already holds bundle files; use an empty directory")
