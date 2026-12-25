// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The evidence of a found fork, on disk, profile 1 only.
//
// It has a key of its own in the HotStuffState table of each store with a consensus record,
// written once, when a fork is found: the certificates in full, whatever their kind, and the
// text of the halt file. The first one stays, but one with a single certificate gives way to
// one that has that and the other. Nothing here removes it: what happens to it is for the owner
// to decide.
//
// The member is halted in memory first, then the evidence is written, then the halt file
// (writeHaltAgain). A stop before the evidence leaves the record and the kept commits, which
// keep the commits of the other chain until the evidence is on disk, and the start compares
// them again. A stop after it leaves the key: a start that finds the key in one of the stores,
// or cannot decode it, is halted, writes the file if that is missing and the key where it is
// missing. The file alone halts too, and it has the evidence on a line of its own: a start that
// finds that line and no key writes the key before anything is taken up from the records.

package hotstuff

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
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

// evidenceLine begins the line of the halt file with the encoded evidence, in hex, and the first
// bytes of its SHA-256.
const (
	evidenceLine    = "evidence record: "
	evidenceSumSize = 8
)

func evidenceFileLine(raw []byte) string {
	sum := sha256.Sum256(raw)
	return evidenceLine + hex.EncodeToString(raw) + " " + hex.EncodeToString(sum[:evidenceSumSize]) + "\n"
}

// evidenceOfFile returns the evidence on the line of a halt file, nil if it has no such line.
// It is an error if the line is damaged, cut off or there twice, or if the file says that the
// stores do not have the evidence and there is no line.
func evidenceOfFile(body []byte) (raw []byte, err error) {
	lines := bytes.Split(body, []byte("\n"))
	for i, line := range lines {
		rest, ok := bytes.CutPrefix(line, []byte(evidenceLine))
		if !ok {
			continue
		}
		text, sum, _ := bytes.Cut(rest, []byte(" "))
		got, err := hex.DecodeString(string(text))
		want := sha256.Sum256(got)
		if raw != nil || err != nil || i == len(lines)-1 || string(sum) != hex.EncodeToString(want[:evidenceSumSize]) {
			return nil, fmt.Errorf("%w: its line in the halt file is damaged, cut off or there twice", errForkEvidence)
		}
		raw = got
	}
	if raw == nil && bytes.Contains(body, []byte(haltPending)) {
		return nil, fmt.Errorf("%w: the halt file has no line with it", errForkEvidence)
	}
	return raw, nil
}

// checkEvidence decodes evidence read from a store or a halt file, and verifies its certificates.
func (s *Service) checkEvidence(raw []byte) ([]QuorumCertificate, string, error) {
	certs, text, err := decodeForkEvidence(raw)
	if err != nil {
		return nil, "", err
	}
	ce := s.consensusEngine()
	if ce == nil {
		return nil, "", fmt.Errorf("%w: no engine to verify it", errForkEvidence)
	}
	ce.mu.Lock()
	defer ce.mu.Unlock()
	for i := range certs {
		vs, exact := ce.exactSetForViewLocked(certs[i].View)
		if !exact {
			return nil, "", fmt.Errorf("%w: the validator set of view %d is not known", errForkEvidence, uint64(certs[i].View))
		}
		if err := ce.verifyRestoreQCLocked(&certs[i], vs); err != nil {
			return nil, "", fmt.Errorf("%w: the certificate of view %d does not verify: %w", errForkEvidence, uint64(certs[i].View), err)
		}
	}
	return certs, text, nil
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
	if !wholeEvidence(certs) {
		log.Error("hotstuff: not both certificates of the found fork are at hand, the evidence is not whole; the kept commits stay, and the other one is added if it comes", "named", len(named), "found", len(certs))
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

// wholeEvidence reports whether certs name two blocks.
func wholeEvidence(certs []QuorumCertificate) bool {
	return slices.ContainsFunc(certs, func(qc QuorumCertificate) bool { return qc.BlockHash != certs[0].BlockHash })
}

// completes reports whether certs are whole evidence that contains the single one of old.
func completes(certs, old []QuorumCertificate) bool {
	return wholeEvidence(certs) && len(old) == 1 &&
		slices.ContainsFunc(certs, func(qc QuorumCertificate) bool { return qc.View == old[0].View && qc.BlockHash == old[0].BlockHash })
}

// completeEvidence is asked when a commit is noted after a fork was found: it writes the
// evidence again if it was not whole and is now. Caller must hold e.mu.
func (e *ConsensusEngine) completeEvidence() {
	f := &e.ch.fork
	if f.halt == nil || f.named == nil || wholeEvidence(f.certs) {
		return
	}
	now := e.forkCertificates(f.named, f.certs)
	if len(f.certs) == 0 && len(now) > 0 || completes(now, f.certs) {
		f.halt(f.evidence)
	}
}

// completeLater has completeEvidence look for the second certificate of evidence that a start
// found with a single one; text names both. It is called before anything is taken up.
func (e *ConsensusEngine) completeLater(text string, certs []QuorumCertificate) {
	if len(certs) != 1 {
		return
	}
	var named []namedCert
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(line, "certificate: block "); ok {
			block, _, _ := strings.Cut(rest, " ")
			block = strings.TrimSuffix(block, ",")
			if h := types.HexToHash(block); h != (types.Hash{}) && h.Hex() == block {
				named = append(named, namedCert{hash: h})
			}
		}
	}
	if len(named) != 2 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ch.fork.evidence, _, _ = strings.Cut(text, "\n"+haltStays)
	e.ch.fork.named, e.ch.fork.certs = named, certs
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

// haltOnTwoChains is haltInMemory for commits on two chains. It reports whether no such halt
// was recorded before: a member that is halted for another reason records this one too.
func (s *Service) haltOnTwoChains() bool {
	s.haltInMemory()
	return s.conflictRecorded.CompareAndSwap(false, true)
}

// newHalt is what is still to be written for a halt: the file for the first one, and the
// evidence in the stores with the first one that has a certificate, and again with the first
// that has both. It is nil if there is nothing to write. links begin with the lines of the
// certificates.
func (s *Service) newHalt(first bool, dataDir, evidence, links string, certs []QuorumCertificate, stores []kv.RwDB) *haltRecord {
	keyed, before := false, s.forkNoted.Load()
	for !keyed && len(stores) > 0 && (before == nil && len(certs) > 0 || before != nil && completes(certs, *before)) {
		if keyed = s.forkNoted.CompareAndSwap(before, &certs); !keyed {
			before = s.forkNoted.Load()
		}
	}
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
		s.forkNoted.Store(before)
		return r
	}
	r.certs, r.raw, r.stores, r.keyed = certs, raw, stores, true
	return r
}

// keep writes the evidence to the stores that have none, and reports whether each of them has
// both certificates then.
func (r *haltRecord) keep() (whole bool, err error) {
	if r.raw == nil {
		return false, nil
	}
	whole = wholeEvidence(r.certs)
	for _, db := range r.stores {
		err = errors.Join(err, db.Update(context.Background(), func(tx kv.RwTx) error {
			has, err := tx.Has(modules.HotStuffState, forkEvidenceKey)
			if err != nil {
				return err
			}
			if has {
				old, err := tx.GetOne(modules.HotStuffState, forkEvidenceKey)
				if err != nil {
					return err
				}
				if have, _, bad := decodeForkEvidence(old); bad != nil || !completes(r.certs, have) {
					whole = whole && bad == nil && wholeEvidence(have)
					return nil // the first one stays
				}
			}
			return tx.Put(modules.HotStuffState, forkEvidenceKey, r.raw)
		}))
	}
	return whole && err == nil, err
}

// restoreForkEvidence halts the member if one of the stores holds the evidence of a found
// fork, also if that cannot be decoded or does not verify. The evidence in the halt file is
// written to the stores without one. It is asked before anything is taken up from the records.
// A read that fails says nothing about a fork: the start ends with the error, and nothing is
// written.
func (s *Service) restoreForkEvidence(stores []kv.RwDB) error {
	var raw []byte
	var certs []QuorumCertificate
	var text string
	var bad error
	stands := false // a store has the key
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
		stands = true
		c, t, err := s.checkEvidence(v)
		if err == nil && (raw == nil || completes(c, certs)) {
			raw, certs, text = v, c, t
		}
		bad = errors.Join(bad, err)
	}
	v, err := evidenceOfFile(s.haltBody)
	if err == nil && v != nil {
		var c []QuorumCertificate
		var t string
		if c, t, err = s.checkEvidence(v); err == nil && (raw == nil || completes(c, certs)) {
			raw, certs, text = v, c, t
			log.Warn("hotstuff: the evidence of a found fork is taken from the halt file and written to the stores", "certificates", len(c))
		}
	}
	if err != nil {
		log.Error("hotstuff: the evidence in the halt file cannot be used, it is written nowhere. The file halts this node all the same: leave it where it is, the owner decides",
			"inTheStores", stands, "err", err)
	}
	if raw == nil && bad == nil {
		return nil
	}
	s.haltOnTwoChains()
	s.forkNoted.Store(&certs)
	if raw == nil {
		text = fmt.Sprintf("source: the evidence of a found fork at a start\nit cannot be read: %v\n%s", bad, haltStays)
	}
	if ce := s.consensusEngine(); ce != nil {
		ce.takeHaltLinks(text)
		ce.completeLater(text, certs)
	}
	log.Error("hotstuff: STARTING HALTED -- the evidence of a found fork is on disk. This node neither votes nor produces, "+
		"and it answers no view report request. "+SafetyHaltAction,
		"key", string(forkEvidenceKey), "err", bad, "evidence", text[:min(len(text), maxHaltFileLogged)])
	s.writeHalt(&haltRecord{dataDir: s.engine.DataDir(), evidence: text, certs: certs, raw: raw, stores: stores, stands: stands}, true)
	return nil
}
