// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Slashing detection and evidence persistence for HotStuff-2.
// Detects validator equivocation (two votes in the same view for
// different blocks) and surround-vote violations. Evidence is stored
// via modules/rawdb keyed by the offending validator and block height
// so governance can later apply slashing penalties on chain.

package hotstuff

import (
	"context"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// equivocationPrefix starts every persisted equivocation evidence key.
const equivocationPrefix = "equivocation/"

// equivocationUnknownKind replaces an empty evidence kind in a new-format key,
// so evidence without a kind still never lands on the legacy key.
const equivocationUnknownKind = "unknown"

// EquivocationRecord is a persisted proof of double-voting.
type EquivocationRecord struct {
	View      ViewNumber
	Validator ValidatorIndex
	// Kind is the evidence kind (EvidenceKindVote, EvidenceKindCommitVote,
	// EvidenceKindProposal, or equivocationUnknownKind). It is "" for a
	// legacy entry, whose key carries no kind.
	Kind     string
	PrevHash types.Hash
	NewHash  types.Hash
}

// Persisted key formats, both in modules.HotStuffState:
//
//	current: equivocation/<view>/<validator>/<kind>
//	legacy:  equivocation/<view>/<validator>
//
// The legacy key had no kind, so R1-vote, commit-vote and proposal evidence
// for one (view, validator) overwrote each other; it is no longer written.
// Legacy entries are never migrated or deleted on upgrade; they are only
// read, and removed when the slashing executor consumes them.
//
// Downgrade is UNSUPPORTED once any new-format key exists. A pre-fix binary
// parses "equivocation/%d/%d" and ignores the rest, so it loads a
// new-format entry, but its ClearEquivocationEvidence deletes only the legacy
// key, so the entry is never removed: the slashing executor would re-slash
// (DeleteDeposit, including any re-deposit) on every commit. Before
// downgrading, the operator must delete every equivocation/<v>/<i>/<kind>
// key from HotStuffState.
func equivocationKey(view ViewNumber, validator ValidatorIndex, kind string) []byte {
	if kind == "" {
		return fmt.Appendf(nil, "%s%d/%d", equivocationPrefix, view, validator)
	}
	return fmt.Appendf(nil, "%s%d/%d/%s", equivocationPrefix, view, validator, kind)
}

// parseEquivocationKey parses a current or legacy evidence key. kind is ""
// for a legacy key. ok is false for any other shape, and for any key that
// does not round-trip through equivocationKey (e.g. a leading-zero view
// "equivocation/05/3"): such a key is skipped, because clearing it by its
// parsed fields would delete a different key and leave it to be re-slashed.
func parseEquivocationKey(key string) (view ViewNumber, validator ValidatorIndex, kind string, ok bool) {
	rest, found := strings.CutPrefix(key, equivocationPrefix)
	if !found {
		return 0, 0, "", false
	}
	parts := strings.Split(rest, "/")
	switch len(parts) {
	case 2: // legacy
	case 3:
		if parts[2] == "" {
			return 0, 0, "", false
		}
		kind = parts[2]
	default:
		return 0, 0, "", false
	}
	v, err := strconv.ParseUint(parts[0], 10, 64)
	if err != nil {
		return 0, 0, "", false
	}
	idx, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return 0, 0, "", false
	}
	if string(equivocationKey(ViewNumber(v), ValidatorIndex(idx), kind)) != key {
		return 0, 0, "", false
	}
	return ViewNumber(v), ValidatorIndex(idx), kind, true
}

// LoadEquivocationEvidence reads all persisted equivocation evidence from MDBX,
// current-format and legacy entries alike.
//
// Order: raw key order of the table (byte-wise, so views compare as decimal
// strings, not numerically). A legacy key equivocation/<v>/<i> is a strict
// prefix of its current-format siblings equivocation/<v>/<i>/<kind>, so it
// comes immediately before them.
//
// Dedup: none. Every key is its own record. A legacy entry is reported with
// Kind "" even when a current-format entry for the same (view, validator)
// holds the same hash pair: a node writes one format per detection, so the
// two are separate writes, and both must stay visible so the slashing
// executor clears each key. Entries with a malformed key or a value shorter
// than 64 bytes are skipped.
func LoadEquivocationEvidence(tx kv.Tx) ([]EquivocationRecord, error) {
	c, err := tx.Cursor(modules.HotStuffState)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	prefix := []byte(equivocationPrefix)
	var records []EquivocationRecord
	for k, v, err := c.Seek(prefix); k != nil; k, v, err = c.Next() {
		if err != nil {
			return nil, err
		}
		key := string(k)
		if !strings.HasPrefix(key, equivocationPrefix) {
			break
		}
		if len(v) < 64 {
			continue
		}
		view, validator, kind, ok := parseEquivocationKey(key)
		if !ok {
			continue // skip malformed keys
		}

		rec := EquivocationRecord{View: view, Validator: validator, Kind: kind}
		copy(rec.PrevHash[:], v[:32])
		copy(rec.NewHash[:], v[32:64])
		records = append(records, rec)
	}
	return records, nil
}

// ClearEquivocationEvidence removes a specific evidence entry. An empty kind
// names the legacy key equivocation/<view>/<validator>.
func ClearEquivocationEvidence(tx kv.RwTx, view ViewNumber, validator ValidatorIndex, kind string) error {
	return tx.Delete(modules.HotStuffState, equivocationKey(view, validator, kind))
}

// SlashingExecutor reads persisted equivocation evidence and slashes validator deposits.
type SlashingExecutor struct {
	db     kv.RwDB
	valSet func() *ValidatorSet
}

// NewSlashingExecutor creates a slashing executor.
func NewSlashingExecutor(db kv.RwDB, valSetFn func() *ValidatorSet) *SlashingExecutor {
	return &SlashingExecutor{db: db, valSet: valSetFn}
}

// ProcessPendingSlashing reads evidence, resolves addresses, and slashes deposits.
// Returns count of slashed validators: a validator with several evidence
// records in one pass (e.g. vote and commit-vote evidence) counts once.
func (se *SlashingExecutor) ProcessPendingSlashing(ctx context.Context) (int, error) {
	vs := se.valSet()
	if vs == nil {
		return 0, fmt.Errorf("validator set not available")
	}

	slashed := 0
	counted := make(map[ValidatorIndex]struct{})
	if err := se.db.Update(ctx, func(tx kv.RwTx) error {
		records, err := LoadEquivocationEvidence(tx)
		if err != nil {
			return err
		}
		for _, rec := range records {
			addr, err := vs.GetAddress(rec.Validator)
			if err != nil {
				log.Warn("slashing: validator index not found", "index", rec.Validator)
				continue
			}

			if err := rawdb.DeleteDeposit(tx, addr); err != nil {
				log.Error("slashing: failed to delete deposit", "addr", addr, "err", err)
				continue
			}

			// Record slash event for audit.
			slashKey := fmt.Appendf(nil, "slashed/%d/%d", rec.View, rec.Validator)
			var slashVal [8]byte
			binary.LittleEndian.PutUint64(slashVal[:], uint64(rec.View))
			if err := tx.Put(modules.HotStuffState, slashKey, slashVal[:]); err != nil {
				return err
			}

			if err := ClearEquivocationEvidence(tx, rec.View, rec.Validator, rec.Kind); err != nil {
				return err
			}

			log.Warn("validator slashed for equivocation",
				"validator", addr.Hex(),
				"view", rec.View,
				"kind", rec.Kind,
				"prevHash", rec.PrevHash.Hex(),
				"newHash", rec.NewHash.Hex())
			if _, done := counted[rec.Validator]; !done {
				counted[rec.Validator] = struct{}{}
				slashed++
			}
		}
		return nil
	}); err != nil {
		return slashed, err
	}
	return slashed, nil
}
