// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"sync"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// Cross-client divergence line (agreed among the three profile-1 clients):
// whenever a header's carried deferred fields differ from this node's own
// execution of the parent, one line per mismatching field, the whole line as
// the log message:
//
//	N42_DEFERRED_MISMATCH number=<n> hash=<0x..> parent_number=<n> parent_hash=<0x..>
//	  field=<state_root|receipts_root|logs_bloom|gas_used|requests_hash>
//	  carried=<header value> own=<executed value> coinbase=<0x..>
//	  leader_index=<i|unknown> view=<v|unknown>
//
// (printed on one line). Logging only: the verdict is the caller's.

const deferredMismatchTag = "N42_DEFERRED_MISMATCH"

// deferredMismatchEmit writes one divergence line; tests replace it to
// capture the exact message.
var deferredMismatchEmit = func(line string) { log.Warn(line) }

// deferredMismatchDedupeSize bounds the (hash, field) set that keeps the
// vote check and the import from logging the same divergence twice.
const deferredMismatchDedupeSize = 1024

type deferredMismatchKey struct {
	hash  types.Hash
	field string
}

// deferredMismatchSeen is a bounded FIFO set of (block hash, field) pairs
// already logged.
type deferredMismatchSeen struct {
	mu    sync.Mutex
	set   map[deferredMismatchKey]struct{}
	ring  []deferredMismatchKey
	next  int
	limit int
}

func newDeferredMismatchSeen(limit int) *deferredMismatchSeen {
	return &deferredMismatchSeen{set: make(map[deferredMismatchKey]struct{}, limit), limit: limit}
}

// firstTime records k and reports whether it was not recorded before.
func (s *deferredMismatchSeen) firstTime(k deferredMismatchKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.set[k]; ok {
		return false
	}
	if len(s.ring) < s.limit {
		s.ring = append(s.ring, k)
	} else {
		delete(s.set, s.ring[s.next])
		s.ring[s.next] = k
		s.next = (s.next + 1) % s.limit
	}
	s.set[k] = struct{}{}
	return true
}

var deferredMismatchLogged = newDeferredMismatchSeen(deferredMismatchDedupeSize)

// logDeferredMismatches emits the divergence line for every deferred field
// of header that differs from want, this node's executed result of parent.
// The comparisons mirror checkDeferredHeaderAgainst.
func logDeferredMismatches(config *params.ChainConfig, header, parent *block.Header, want rawdb.ExecutedResult) {
	type mismatch struct{ field, carried, own string }
	var ms []mismatch
	if header.Root != want.Root {
		ms = append(ms, mismatch{"state_root", header.Root.Hex(), want.Root.Hex()})
	}
	if header.ReceiptHash != want.ReceiptHash {
		ms = append(ms, mismatch{"receipts_root", header.ReceiptHash.Hex(), want.ReceiptHash.Hex()})
	}
	if header.Bloom != want.Bloom {
		ms = append(ms, mismatch{"logs_bloom", fmt.Sprintf("0x%x", header.Bloom[:]), fmt.Sprintf("0x%x", want.Bloom[:])})
	}
	if header.GasUsed != want.GasUsed {
		ms = append(ms, mismatch{"gas_used", strconv.FormatUint(header.GasUsed, 10), strconv.FormatUint(want.GasUsed, 10)})
	}
	if RequestsHashDeferred(config, header.Time) && (header.RequestsHash == nil || *header.RequestsHash != want.RequestsHash) {
		carried := "absent"
		if header.RequestsHash != nil {
			carried = header.RequestsHash.Hex()
		}
		ms = append(ms, mismatch{"requests_hash", carried, want.RequestsHash.Hex()})
	}
	if len(ms) == 0 {
		return
	}
	hash := header.Hash()
	view, leader := "unknown", "unknown"
	if v, ok := deferredHeaderView(header.Extra); ok {
		view = strconv.FormatUint(v, 10)
		if i, ok := deferredHeaderLeader(config, v); ok {
			leader = strconv.FormatUint(i, 10)
		}
	}
	parentNumber := header.Number.Uint64() - 1
	if parent != nil && parent.Number != nil {
		parentNumber = parent.Number.Uint64()
	}
	for _, m := range ms {
		if !deferredMismatchLogged.firstTime(deferredMismatchKey{hash, m.field}) {
			continue
		}
		deferredMismatchEmit(fmt.Sprintf("%s number=%d hash=%s parent_number=%d parent_hash=%s field=%s carried=%s own=%s coinbase=%s leader_index=%s view=%s",
			deferredMismatchTag, header.Number.Uint64(), hash.Hex(), parentNumber, header.ParentHash.Hex(),
			m.field, m.carried, m.own, header.Coinbase.Hex(), leader, view))
	}
}

// deferredHeaderView decodes the HotStuff view from a header's extraData:
// "N42H" || view u64 LE || ... (hotstuff.ExtractViewFromExtra, restated here
// because the hotstuff package imports this one).
func deferredHeaderView(extra []byte) (uint64, bool) {
	if len(extra) < 12 || string(extra[:4]) != "N42H" {
		return 0, false
	}
	return binary.LittleEndian.Uint64(extra[4:12]), true
}

// deferredHeaderLeader is the leader index of view on a profile-1 chain,
// whose validator set is fixed by the chain config (AM5):
// (view / max(tenure, 1)) % n, hotstuff.LeaderForViewWithTenure. Outside
// profile 1 the set may rotate and the index is not derivable here.
func deferredHeaderLeader(config *params.ChainConfig, view uint64) (uint64, bool) {
	if !config.IsProfile1() || config.HotStuff == nil || len(config.HotStuff.Validators) == 0 {
		return 0, false
	}
	return (view / max(config.HotStuff.LeaderTenure, 1)) % uint64(len(config.HotStuff.Validators)), true
}
