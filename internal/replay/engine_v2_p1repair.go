// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The file format of the credits the prelude pays (public data).

package replay

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// P1AllocDeltaVersion is the format version of the alloc delta file.
const P1AllocDeltaVersion = 1

// P1DeltaEntry is the genesis credit of one address.
type P1DeltaEntry struct {
	Address    types.Address
	Wei        uint256.Int
	Precreate  bool   // credited one wei as a fresh transfer recipient
	Topups     uint64 // shortfall top-ups as a sender
	FirstBlock uint64 // target block of the first injection
	// SourceBlock is the source block that first needs the credit (0 when
	// unknown); an extension pays it no later than the start of that block.
	SourceBlock uint64
}

// P1AllocDelta is the accumulated alloc delta of a repair pass.
type P1AllocDelta struct {
	Entries map[types.Address]*P1DeltaEntry
	// SourceTo, when non-zero, marks a reward delta: the summed source body
	// rewards of source blocks up to SourceTo (replay-p1-genesis
	// --funder-reserve, or an extension). A prelude carrying it records
	// SourceTo as the target's funded source head.
	SourceTo uint64
	// source is the source block being replayed or read; new entries take
	// it as their SourceBlock.
	source uint64
}

// NewP1AllocDelta returns an empty delta.
func NewP1AllocDelta() *P1AllocDelta {
	return &P1AllocDelta{Entries: make(map[types.Address]*P1DeltaEntry)}
}

func (d *P1AllocDelta) entry(addr types.Address, number uint64) *P1DeltaEntry {
	e := d.Entries[addr]
	if e == nil {
		e = &P1DeltaEntry{Address: addr, FirstBlock: number, SourceBlock: d.source}
		d.Entries[addr] = e
	}
	return e
}

// AddPrecreate records a one-wei credit to a fresh transfer recipient.
func (d *P1AllocDelta) AddPrecreate(addr types.Address, number uint64) {
	e := d.entry(addr, number)
	e.Precreate = true
	e.Wei.AddUint64(&e.Wei, 1)
}

// AddTopup records a shortfall credit to a sender.
func (d *P1AllocDelta) AddTopup(addr types.Address, amount *uint256.Int, number uint64) {
	e := d.entry(addr, number)
	e.Topups++
	e.Wei.Add(&e.Wei, amount)
}

// Total returns the summed credit.
func (d *P1AllocDelta) Total() *uint256.Int {
	t := new(uint256.Int)
	for _, e := range d.Entries {
		t.Add(t, &e.Wei)
	}
	return t
}

type p1DeltaEntryJSON struct {
	Address    types.Address `json:"address"`
	Wei        string        `json:"wei"`
	Precreate  bool          `json:"precreate,omitempty"`
	Topups     uint64        `json:"topups,omitempty"`
	FirstBlock uint64        `json:"firstBlock"`
	// SourceBlock: see P1DeltaEntry.
	SourceBlock uint64 `json:"sourceBlock,omitempty"`
}

type p1DeltaFileJSON struct {
	Version    int                `json:"version"`
	SourceTo   uint64             `json:"sourceTo,omitempty"`
	Addresses  int                `json:"addresses"`
	Precreates int                `json:"precreates"`
	TotalWei   string             `json:"totalWei"`
	Entries    []p1DeltaEntryJSON `json:"entries"`
}

// MarshalJSON writes the delta sorted by address.
func (d *P1AllocDelta) MarshalJSON() ([]byte, error) {
	f := p1DeltaFileJSON{Version: P1AllocDeltaVersion, SourceTo: d.SourceTo, Addresses: len(d.Entries), TotalWei: d.Total().Dec()}
	f.Entries = make([]p1DeltaEntryJSON, 0, len(d.Entries))
	for _, e := range d.Entries {
		if e.Precreate {
			f.Precreates++
		}
		f.Entries = append(f.Entries, p1DeltaEntryJSON{Address: e.Address, Wei: e.Wei.Dec(), Precreate: e.Precreate, Topups: e.Topups, FirstBlock: e.FirstBlock, SourceBlock: e.SourceBlock})
	}
	sort.Slice(f.Entries, func(i, j int) bool {
		return string(f.Entries[i].Address[:]) < string(f.Entries[j].Address[:])
	})
	return json.Marshal(f)
}

// UnmarshalJSON reads a delta written by MarshalJSON.
func (d *P1AllocDelta) UnmarshalJSON(b []byte) error {
	var f p1DeltaFileJSON
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	if f.Version != P1AllocDeltaVersion {
		return fmt.Errorf("alloc delta version %d, want %d", f.Version, P1AllocDeltaVersion)
	}
	d.Entries = make(map[types.Address]*P1DeltaEntry, len(f.Entries))
	d.SourceTo = f.SourceTo
	for _, je := range f.Entries {
		if _, dup := d.Entries[je.Address]; dup {
			return fmt.Errorf("alloc delta: duplicate address %s", je.Address.Hex())
		}
		e := &P1DeltaEntry{Address: je.Address, Precreate: je.Precreate, Topups: je.Topups, FirstBlock: je.FirstBlock, SourceBlock: je.SourceBlock}
		if err := e.Wei.SetFromDecimal(je.Wei); err != nil {
			return fmt.Errorf("alloc delta %s: wei %q: %w", je.Address.Hex(), je.Wei, err)
		}
		d.Entries[je.Address] = e
	}
	return nil
}

// ReadP1AllocDelta reads an alloc delta file.
func ReadP1AllocDelta(path string) (*P1AllocDelta, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	d := NewP1AllocDelta()
	if err := json.Unmarshal(b, d); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

// WriteP1AllocDelta writes d to path atomically (temporary file + rename).
func WriteP1AllocDelta(path string, d *P1AllocDelta) error {
	b, err := json.MarshalIndent(d, "", " ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
