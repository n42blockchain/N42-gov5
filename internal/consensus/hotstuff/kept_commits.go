// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The CommitQCs known here that are still to be compared, on disk, profile 1 only.
//
// The consensus record names at most two commits without a place, and one certificate of a
// block that was committed more than once. The others are kept beside it under a key of their
// own, so that a comparison that needs one of them can be made after a restart too
// (later_certificate.go). They are evidence and nothing else: neither the lock nor the views
// signed in, the floor or anything sent to others is taken from them, and a member without
// the key starts as before.
//
// The list is written in the transaction of the record, by whoever writes that, and always
// as it is then. So a stop between a record and the key cannot be, and a record written late
// brings no older list back. Of each block the certificates of the lowest and the highest
// view are kept. They go when the marker has passed the block, and those of blocks on another
// chain once that is found, as in the record, but not before the evidence of it is on disk
// (fork_evidence.go).

package hotstuff

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"slices"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// keptCommitsKey holds the list in the HotStuffState table: a version byte, then each
// certificate with its length (u32 LE) before it. Nothing but this file reads it.
var keptCommitsKey = []byte("kept_commits")

const (
	keptCommitsVersion = 1
	// maxKeptCommits bounds the list (trimKept).
	maxKeptCommits = 64
)

var errKeptCommits = errors.New("hotstuff: the kept commits are not readable")

func encodeKeptCommits(certs []QuorumCertificate) ([]byte, error) {
	out := []byte{keptCommitsVersion}
	for i := range certs {
		b, err := encodeQC(&certs[i])
		if err != nil {
			return nil, err
		}
		out = append(binary.LittleEndian.AppendUint32(out, uint32(len(b))), b...)
	}
	return out, nil
}

func decodeKeptCommits(v []byte) (certs []QuorumCertificate, err error) {
	if len(v) == 0 {
		return nil, nil
	}
	if v[0] != keptCommitsVersion {
		return nil, errKeptCommits
	}
	for v = v[1:]; len(v) > 0; {
		if len(v) < 4 || len(certs) >= maxKeptCommits {
			return nil, errKeptCommits
		}
		n := uint64(binary.LittleEndian.Uint32(v))
		if v = v[4:]; n > uint64(len(v)) {
			return nil, errKeptCommits
		}
		qc, err := decodeQC(v[:n])
		if err != nil {
			return nil, err
		}
		certs, v = append(certs, *qc), v[n:]
	}
	return certs, nil
}

// saveKeptCommits writes the engine's list beside its record, if it changed.
func (s *ConsensusState) saveKeptCommits(tx kv.RwTx) error {
	if s == nil || s.kept == nil || s.kept.Load() == nil {
		return nil
	}
	certs := *s.kept.Load()
	if s.others != nil && s.forkKept != nil && s.forkKept.Load() {
		if others := s.others.Load(); others != nil {
			certs = slices.DeleteFunc(slices.Clone(certs), func(qc QuorumCertificate) bool { return slices.Contains(*others, qc.BlockHash) })
		}
	}
	b, err := encodeKeptCommits(certs)
	if err != nil {
		// They are evidence only: the record is written all the same.
		log.Error("hotstuff: the commits still to be compared are not written", "err", err)
		return nil
	}
	old, err := tx.GetOne(modules.HotStuffState, keptCommitsKey)
	if err != nil || bytes.Equal(old, b) {
		return err
	}
	return tx.Put(modules.HotStuffState, keptCommitsKey, b)
}

// keepCommit puts a CommitQC on the list if it verifies. Those the marker has passed by now go,
// and of this block those between its lowest and highest view. Caller must hold e.mu.
func (e *ConsensusEngine) keepCommit(qc *QuorumCertificate) {
	if !e.profile1() || e.ch.chain == nil || e.checkCommitQCLocked(qc) != nil {
		return
	}
	e.unwritten.commit = true
	var certs []QuorumCertificate
	if old := e.kept.Load(); old != nil {
		certs = slices.Clone(*old) // a writer can have the old one
	}
	num, marker, present, err := e.readMarker()
	views := e.ch.commits.views[qc.BlockHash]
	certs = slices.DeleteFunc(certs, func(c QuorumCertificate) bool {
		if c.BlockHash == qc.BlockHash {
			return c.View == qc.View || c.View > views.low && c.View < views.high
		}
		if err != nil || !present || c.BlockHash == marker {
			return false
		}
		n, _, here := e.boundHeader(c.BlockHash)
		if !here || n >= num {
			return false
		}
		h, ok := e.ch.chain.CanonicalHash(n)
		return ok && h == c.BlockHash
	})
	at, _ := slices.BinarySearchFunc(certs, qc.View, func(c QuorumCertificate, v ViewNumber) int { return cmp.Compare(c.View, v) })
	certs = slices.Insert(certs, at, qc.Clone())
	certs = e.trimKept(certs, e.markerCommitView())
	e.kept.Store(&certs)
}

// trimKept makes certs, which are in the order of their views, no longer than the bound. First
// those go that hold no vote, the lowest view first: no header is here and the view is not
// above the marker's. Then one in the middle goes. The marker's own ones stay. view is the
// marker's, 0 if it is not known; it is then taken from the marker's own certificates. Caller
// must hold e.mu.
func (e *ConsensusEngine) trimKept(certs []QuorumCertificate, view ViewNumber) []QuorumCertificate {
	if len(certs) <= maxKeptCommits {
		e.ch.keptFull = false
		return certs
	}
	marker := types.Hash{}
	if e.ch.chain != nil {
		if _, h, present, err := e.readMarker(); err == nil && present {
			marker = h
		}
	}
	own := func(qc QuorumCertificate) bool { return marker != (types.Hash{}) && qc.BlockHash == marker }
	if i := slices.IndexFunc(certs, own); view == 0 && i >= 0 {
		view = certs[i].View
	}
	if !e.ch.keptFull {
		e.ch.keptFull = true
		log.Warn("hotstuff: too many commits are still to be compared, not all of them are kept on disk; those that hold no vote go first",
			"commits", len(certs), "limit", maxKeptCommits)
	}
	left := len(certs) - maxKeptCommits
	certs = slices.DeleteFunc(certs, func(qc QuorumCertificate) bool {
		if left == 0 || own(qc) || qc.View > view || e.ch.chain == nil {
			return false
		}
		if _, _, here := e.headerOrLink(qc.BlockHash); here {
			return false
		}
		left--
		return true
	})
	for len(certs) > maxKeptCommits {
		i := len(certs) / 2
		for own(certs[i]) { // two at most
			i++
		}
		certs = slices.Delete(certs, i, i+1)
	}
	return certs
}

// loadKeptCommits reads the lists of the stores before anything is written at a start. One
// that is not readable is left out.
func (s *Service) loadKeptCommits(ce *ConsensusEngine) {
	if ce == nil || !ce.isProfile1() {
		return
	}
	var all []QuorumCertificate
	for _, db := range s.recordStores(s.voteDB) {
		if err := db.View(s.ctx, func(tx kv.Tx) error {
			v, err := tx.GetOne(modules.HotStuffState, keptCommitsKey)
			if err != nil {
				return err
			}
			certs, err := decodeKeptCommits(v)
			all = append(all, certs...)
			return err
		}); err != nil {
			log.Error("hotstuff: the commits still to be compared are not readable, the start goes on without them", "err", err)
		}
	}
	if len(all) != 0 {
		ce.setKeptCommits(all)
	}
}

// setKeptCommits verifies certs again and makes the good ones the list.
func (e *ConsensusEngine) setKeptCommits(certs []QuorumCertificate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	slices.SortStableFunc(certs, func(a, b QuorumCertificate) int { return cmp.Compare(a.View, b.View) })
	type id struct {
		view ViewNumber
		hash types.Hash
	}
	seen := make(map[id]bool)
	certs = slices.DeleteFunc(certs, func(qc QuorumCertificate) bool {
		k := id{qc.View, qc.BlockHash}
		if seen[k] {
			return true
		}
		if err := e.checkCommitQCLocked(&qc); err != nil {
			log.Error("hotstuff: a kept commit does not verify, it is left out", "view", qc.View, "block", qc.BlockHash, "err", err)
			return true
		}
		seen[k] = true
		return false
	})
	certs = e.trimKept(certs, 0) // what the marker counts with is not known yet
	e.kept.Store(&certs)
}

// noteKeptCommits gives the list to the comparison once the record is taken up. A commit
// without a place holds the votes as it did before the stop. A member that knows no committed
// head has none by this list either: the commits are only compared. Those that the halt
// names as blocks of the other chain are left out: the member is halted by it.
func (e *ConsensusEngine) noteKeptCommits() {
	e.mu.Lock()
	defer e.mu.Unlock()
	kept := e.kept.Load()
	if kept == nil || !e.profile1() || e.ch.chain == nil {
		return
	}
	_, marker, present, err := e.readMarker()
	for i := range *kept {
		qc := &(*kept)[i]
		if slices.Contains(e.ch.refused, qc.BlockHash) {
			continue
		}
		e.noteViews(qc)
		e.compareOneView(qc) // the list can have two of one view
		if err == nil && present && qc.BlockHash != marker {
			e.noteVerifiedCommit(qc.BlockHash, qc.View)
		}
	}
}
