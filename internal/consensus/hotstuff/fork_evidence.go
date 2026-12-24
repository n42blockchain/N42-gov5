// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The evidence of a found fork, on disk, profile 1 only.
//
// It has a key of its own in the HotStuffState table of each store with a consensus record,
// written once, when a fork is found: the certificates in full, whatever their kind, and the
// text of the halt file. The first one stays. Nothing here removes it: what happens to it is
// for the owner to decide.
//
// The member is halted in memory first, then the evidence is written, then the halt file
// (writeHaltAgain). A stop before the evidence leaves the record and the kept commits, which
// keep the commits of the other chain until the evidence is on disk, and the start compares
// them again. A stop after it leaves the key: a start that finds the key in one of the stores,
// or cannot decode it, is halted, writes the file if that is missing and the key where it is
// missing. The file alone halts too.

package hotstuff

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// forkEvidenceKey holds a version byte, the number of certificates (one byte), each
// certificate and then the text, these with their length (u32 LE) before them.
var forkEvidenceKey = []byte("fork_evidence")

const (
	forkEvidenceVersion = 1
	maxForkCertificates = 4
)

var errForkEvidence = errors.New("hotstuff: the evidence of a found fork is not readable")

// haltStays is the sentence of the halt file about what stays on disk without it.
var haltStays = fmt.Sprintf("Moving this file away alone does not free the member: the evidence is also in its store "+
	"(table %s, key %q), a start that finds it there is halted again, and the owner decides what happens to it.\n",
	modules.HotStuffState, forkEvidenceKey)

// haltPending stands in its place until the evidence is there.
var haltPending = fmt.Sprintf("Evidence not yet on disk: the stores (table %s, key %q) do not all have it, this file halts a start. "+
	"Leave it where it is; the owner decides what happens to it.\n", modules.HotStuffState, forkEvidenceKey)

func encodeForkEvidence(certs []QuorumCertificate, text string) ([]byte, error) {
	if len(certs) == 0 || len(certs) > maxForkCertificates {
		return nil, errForkEvidence
	}
	out := []byte{forkEvidenceVersion, byte(len(certs))}
	for i := range certs {
		b, err := encodeQC(&certs[i])
		if err != nil {
			return nil, err
		}
		out = append(binary.LittleEndian.AppendUint32(out, uint32(len(b))), b...)
	}
	return append(binary.LittleEndian.AppendUint32(out, uint32(len(text))), text...), nil
}

func decodeForkEvidence(v []byte) (certs []QuorumCertificate, text string, err error) {
	if len(v) < 2 || v[0] != forkEvidenceVersion || v[1] == 0 || v[1] > maxForkCertificates {
		return nil, "", errForkEvidence
	}
	n := int(v[1])
	v = v[2:]
	next := func() ([]byte, bool) {
		if len(v) < 4 {
			return nil, false
		}
		size := uint64(binary.LittleEndian.Uint32(v))
		if v = v[4:]; size > uint64(len(v)) {
			return nil, false
		}
		part := v[:size]
		v = v[size:]
		return part, true
	}
	for range n {
		b, ok := next()
		if !ok {
			return nil, "", errForkEvidence
		}
		qc, err := decodeQC(b)
		if err != nil {
			return nil, "", errors.Join(errForkEvidence, err)
		}
		certs = append(certs, *qc)
	}
	b, ok := next()
	if !ok || len(v) != 0 {
		return nil, "", errForkEvidence
	}
	return certs, string(b), nil
}

// namedCert names a certificate by its block and its view, 0 if that is not known.
type namedCert struct {
	hash types.Hash
	view ViewNumber
}

// certificates names the two that the fork rests on. Caller must hold e.mu.
func (f *foundFork) certificates() []namedCert {
	if f.pair[0].hash != (types.Hash{}) {
		return f.pair[:]
	}
	return []namedCert{{f.a, f.view}, {hash: f.b}}
}

// forkCertificates returns a verified certificate for each of the named blocks, as far as one
// is here: that of the named view before others, and a CommitQC before one of the first round.
// more are looked at besides those the engine and the stored headers have. Caller must hold e.mu.
func (e *ConsensusEngine) forkCertificates(named []namedCert, more []QuorumCertificate) (certs []QuorumCertificate) {
	if !e.profile1() || e.ch.chain == nil {
		return nil
	}
	from := slices.Clone(more)
	add := func(qc *QuorumCertificate) {
		if qc != nil && qc.View != 0 {
			from = append(from, *qc)
		}
	}
	if kept := e.kept.Load(); kept != nil {
		from = append(from, *kept...)
	}
	for _, qc := range []*QuorumCertificate{e.roundState.LastCommittedQC(), e.roundState.LockedQC(), &e.persistedCommitted,
		&e.ch.slot, &e.ch.heard, e.entryQC, e.ch.later.shown, e.ch.pulled.cert} {
		add(qc)
	}
	if tc := e.roundState.HighestTC(); tc != nil {
		add(&tc.HighQC)
	}
	for _, c := range named {
		if c.hash == (types.Hash{}) {
			continue
		}
		add(e.headerCommit(c.hash))
		if n, _, ok := e.boundHeader(c.hash); ok {
			if child, ok := e.ch.chain.CanonicalHash(n + 1); ok {
				add(e.headerCommit(child))
			}
		}
	}
	for _, c := range named {
		var best *QuorumCertificate
		rank := 0
		for i := range from {
			qc := &from[i]
			if c.hash == (types.Hash{}) || qc.BlockHash != c.hash || qc.View == 0 {
				continue
			}
			vs, exact := e.exactSetForViewLocked(qc.View)
			if !exact || e.verifyQCAnyDomainWithSet(qc, vs) != nil {
				continue
			}
			r := 1
			if e.verifiedCommitQC(qc) {
				r++
			}
			if qc.View == c.view {
				r += 2
			}
			if r > rank || r == rank && qc.View > best.View {
				best, rank = qc, r
			}
		}
		if best != nil {
			certs = append(certs, best.Clone())
		}
	}
	return certs
}

// certificateLines name the certificates of the two blocks for the halt file, each on a line of
// its own with its block, view and kind: those in certs, which are verified, and of a block
// without one that it is not here. Caller must hold e.mu.
func (e *ConsensusEngine) certificateLines(named []namedCert, certs []QuorumCertificate) string {
	if !e.profile1() || e.ch.chain == nil {
		return ""
	}
	var lines strings.Builder
	for _, c := range named {
		if c.hash == (types.Hash{}) {
			continue
		}
		i := slices.IndexFunc(certs, func(qc QuorumCertificate) bool { return qc.BlockHash == c.hash })
		switch {
		case i >= 0 && e.verifiedCommitQC(&certs[i]):
			fmt.Fprintf(&lines, "certificate: block %s view %d, a CommitQC\n", c.hash.Hex(), uint64(certs[i].View))
		case i >= 0:
			fmt.Fprintf(&lines, "certificate: block %s view %d, of the first round\n", c.hash.Hex(), uint64(certs[i].View))
		case c.view != 0:
			fmt.Fprintf(&lines, "certificate: block %s view %d, not at hand\n", c.hash.Hex(), uint64(c.view))
		default:
			fmt.Fprintf(&lines, "certificate: block %s, not at hand, its view is not known\n", c.hash.Hex())
		}
	}
	return lines.String()
}

// forkStores are the stores for the evidence once the service runs.
func (s *Service) forkStores() []kv.RwDB {
	if s.db == nil {
		return nil
	}
	return s.recordStores(s.voteDB)
}

// haltInMemory halts the member and reports whether it was not halted before.
func (s *Service) haltInMemory() bool {
	first := s.safetyHalted.CompareAndSwap(false, true)
	if first {
		metricSafetyHalted.Set(1)
	}
	return first
}

// newHalt is what is still to be written for a halt: the file for the first one, and the
// evidence in the stores with the first one that has a certificate. It is nil if there is
// nothing to write. links begin with the lines of the certificates.
func (s *Service) newHalt(first bool, dataDir, evidence, links string, certs []QuorumCertificate, stores []kv.RwDB) *haltRecord {
	keyed := len(certs) > 0 && len(stores) > 0 && s.forkNoted.CompareAndSwap(false, true)
	if !first && !keyed {
		return nil
	}
	r := &haltRecord{dataDir: dataDir, evidence: evidence, links: links}
	if !keyed {
		return r
	}
	raw, err := encodeForkEvidence(certs, evidence+"\n"+haltStays+links)
	if err != nil {
		log.Error("hotstuff: the evidence of the found fork cannot be encoded, only the halt file is written", "err", err)
		s.forkNoted.Store(false)
		return r
	}
	r.raw, r.stores, r.keyed = raw, stores, true
	return r
}

// keep writes the evidence to the stores that have none.
func (r *haltRecord) keep() (err error) {
	if r.raw == nil {
		return nil
	}
	for _, db := range r.stores {
		err = errors.Join(err, db.Update(context.Background(), func(tx kv.RwTx) error {
			has, err := tx.Has(modules.HotStuffState, forkEvidenceKey)
			if err != nil || has {
				return err // the first one stays
			}
			return tx.Put(modules.HotStuffState, forkEvidenceKey, r.raw)
		}))
	}
	return err
}

// restoreForkEvidence halts the member if one of the stores holds the evidence of a found
// fork, also if that cannot be decoded. It is asked before anything is taken up from the
// records. A read that fails says nothing about a fork: the start ends with the error, and
// nothing is written.
func (s *Service) restoreForkEvidence(stores []kv.RwDB) error {
	var raw []byte
	var text string
	var bad error
	for _, db := range stores {
		var v []byte
		found := false
		err := db.View(s.ctx, func(tx kv.Tx) (err error) {
			if found, err = tx.Has(modules.HotStuffState, forkEvidenceKey); err != nil || !found {
				return err
			}
			b, err := tx.GetOne(modules.HotStuffState, forkEvidenceKey)
			v = slices.Clone(b)
			return err
		})
		if err != nil {
			return fmt.Errorf("read the evidence of a found fork: %w", err)
		}
		if !found {
			continue
		}
		_, t, err := decodeForkEvidence(v)
		if err == nil && raw == nil {
			raw, text = v, t
		}
		bad = errors.Join(bad, err)
	}
	if raw == nil && bad == nil {
		return nil
	}
	s.haltInMemory()
	s.forkNoted.Store(true)
	if raw == nil {
		text = fmt.Sprintf("source: the evidence of a found fork at a start\nit cannot be read: %v\n%s", bad, haltStays)
	}
	if ce := s.consensusEngine(); ce != nil {
		ce.takeHaltLinks(text)
		ce.forkKept.Store(raw != nil)
	}
	log.Error("hotstuff: STARTING HALTED -- the evidence of a found fork is on disk. This node neither votes nor produces, "+
		"and it answers no view report request. The owner decides which chain is correct and what happens to the evidence.",
		"key", string(forkEvidenceKey), "err", bad, "evidence", text[:min(len(text), maxHaltFileLogged)])
	s.writeHalt(&haltRecord{dataDir: s.engine.DataDir(), evidence: text, raw: raw, stores: stores, stands: true}, true)
	return nil
}
