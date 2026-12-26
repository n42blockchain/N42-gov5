// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"fmt"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// voidViewsKey holds the void views in the HotStuffState table, as the text of the
// setting. Nothing rewrites or removes it.
var voidViewsKey = []byte("void_views")

// LoadVoidViews returns the stored range, nil when there is none.
func LoadVoidViews(tx kv.Tx) (*VoidViews, error) {
	b, err := readRecoveryRecord(tx, voidViewsKey, "void views")
	if err != nil || b == nil {
		return nil, err
	}
	v, err := ParseVoidViews(string(b))
	if err != nil {
		return nil, fmt.Errorf("the void views record in this data directory: %w", err)
	}
	return &v, nil
}

// VoidHead says how the head of the range stands to the blocks of a store.
type VoidHead int

const (
	VoidHeadChecked VoidHead = iota // its hash and view are right
	VoidHeadBelow                   // the store begins above it
	VoidHeadNotHere                 // the store lacks the head or its CommitQC
)

// StoredCert is a certificate that a store holds, and the place it lies in.
type StoredCert struct {
	Place string
	QC    *QuorumCertificate
}

// TakeVoidViews returns the range that is in force for this data directory, nil for
// none: the stored one, or given, which is written then. It refuses one that differs
// from the stored one, that does not fit the head, or whose views the store has a
// certificate, an own vote or a canonical block of. A refusal writes nothing.
// anchorQC and anchorHeaders are those of a snapshot, from its top down.
func TakeVoidViews(tx kv.RwTx, given *VoidViews, anchorQC *QuorumCertificate, anchorHeaders []*block.Header) (*VoidViews, VoidHead, error) {
	stored, err := LoadVoidViews(tx)
	if err != nil {
		return nil, 0, err
	}
	v := stored
	switch {
	case stored == nil && given == nil:
		return nil, 0, nil
	case stored == nil:
		v = given
		if err := v.check(); err != nil {
			return nil, 0, err
		}
	case given != nil && *given != *stored:
		return nil, 0, fmt.Errorf("%w: this data directory has %s and the start gives %s; the range of a data directory never changes", ErrVoidViews, stored, given)
	}
	head, err := v.fits(tx, anchorQC, anchorHeaders, stored != nil)
	if err != nil {
		return nil, 0, err
	}
	if stored == nil {
		if err := tx.Put(modules.HotStuffState, voidViewsKey, []byte(v.String())); err != nil {
			return nil, 0, err
		}
	}
	return v, head, nil
}

// fits checks v against the store. With taken an earlier start did so already: then a
// store may have lost the block or the certificate of the head since, by pruning.
func (v *VoidViews) fits(tx kv.Tx, anchorQC *QuorumCertificate, anchorHeaders []*block.Header, taken bool) (VoidHead, error) {
	refuse := func(format string, args ...any) (VoidHead, error) {
		return 0, fmt.Errorf("%w: %s", ErrVoidViews, fmt.Sprintf(format, args...))
	}
	st, err := LoadConsensusState(tx)
	if err != nil {
		return 0, err
	}
	if err := v.inRecord(st); err != nil {
		return 0, err
	}
	certs := storedCerts(st)
	if certs, err = v.otherCerts(tx, certs); err != nil {
		return 0, err
	}
	certs = append(certs, StoredCert{"the snapshot's anchor", anchorQC})

	headers := make(map[string]*block.Header)
	for _, h := range anchorHeaders {
		headers[fmt.Sprintf("the snapshot's header %v", h.Number)] = h
	}
	canonical := func(number uint64) (types.Hash, *block.Header, error) {
		hash, err := rawdb.ReadCanonicalHash(tx, number)
		if err != nil || hash == (types.Hash{}) {
			return types.Hash{}, nil, err
		}
		return hash, rawdb.ReadHeader(tx, hash, number), nil
	}
	headHash, _, err := canonical(v.Number)
	if err != nil {
		return 0, err
	}
	child, childHeader, err := canonical(v.Number + 1)
	if err != nil {
		return 0, err
	}
	if childHeader != nil {
		headers[fmt.Sprintf("the canonical block %d %x", v.Number+1, child[:4])] = childHeader
	}
	current := rawdb.ReadCurrentHeader(tx)
	if current != nil {
		headers["the header of the chain's head"] = current
	}
	if marker := rawdb.ReadHotStuffCommittedHead(tx); marker != (types.Hash{}) {
		if number := rawdb.ReadHeaderNumber(tx, marker); number != nil {
			if h := rawdb.ReadHeader(tx, marker, *number); h != nil {
				headers["the committed block"] = h
			}
		}
	}
	for place, h := range headers {
		if v.wrongParent(h) {
			return refuse("%s has parent %#x, the setting names %#x", place, h.ParentHash[:], v.Hash[:])
		}
		view, qc, _, err := decodeProfile1Extra(h.Extra)
		if err != nil {
			continue // the genesis has no view
		}
		if v.Has(view) {
			return refuse("%s is of view %d, which is one of the void views; this data directory can't be used for this chain", place, view)
		}
		certs = append(certs, StoredCert{"the certificate in " + place, qc})
	}
	for _, c := range certs {
		if c.QC != nil && v.Has(c.QC.View) {
			return 0, v.refuseCert(c)
		}
	}

	// The head itself.
	top, low := uint64(0), (*block.Header)(nil)
	if current != nil && current.Number != nil && current.Number.IsUint64() {
		top = current.Number.Uint64()
	}
	for _, h := range anchorHeaders {
		if h.Number == nil || !h.Number.IsUint64() {
			return refuse("a header of the snapshot has no number")
		}
		number := h.Number.Uint64()
		if top = max(top, number); number == v.Number {
			if headHash != (types.Hash{}) && headHash != h.Hash() {
				return refuse("the snapshot disagrees with the canonical hash at block %d", number)
			}
			headHash = h.Hash()
		}
		if low == nil || number < low.Number.Uint64() {
			low = h
		}
	}
	switch {
	case headHash != (types.Hash{}):
		if headHash != v.Hash {
			return refuse("block %d is %#x here, the setting names %#x", v.Number, headHash[:], v.Hash[:])
		}
		known := false
		for _, c := range certs {
			if c.QC != nil && c.QC.View != 0 && c.QC.BlockHash == v.Hash {
				if known = true; c.QC.View != v.Low {
					return 0, v.refuseCert(c)
				}
			}
		}
		if !known {
			if taken {
				// The setting can predate both the head and its certificate.
				return VoidHeadNotHere, nil
			}
			return refuse("no certificate on the head %d is stored here, so its view %d can't be checked", v.Number, v.Low)
		}
		return VoidHeadChecked, nil
	case top < v.Number:
		return VoidHeadNotHere, nil
	case taken, low != nil && low.Number.Uint64() > v.Number && anchorQC != nil && anchorQC.View > v.High && profile1HeaderView(low) > v.High:
		return VoidHeadBelow, nil
	}
	return refuse("block %d is neither above nor below what this data directory holds, and it isn't here", v.Number)
}

// inRecord refuses a consensus record with a certificate or an own vote of a void view.
// Timeouts and entered views may lie there.
func (v *VoidViews) inRecord(st *ConsensusState) error {
	if st == nil {
		return nil
	}
	for _, own := range []struct {
		what string
		view ViewNumber
	}{{"vote", st.LastVotedView}, {"commit vote", st.LastCommitVotedView}, {"sealed block", st.SealReservedView}} {
		if v.Has(own.view) {
			return fmt.Errorf("%w: the record of this member shows an own %s in view %d, which is one of the void views; this data directory can't be used for this chain",
				ErrVoidViews, own.what, own.view)
		}
	}
	for _, c := range storedCerts(st) {
		if c.QC != nil && v.Has(c.QC.View) {
			return v.refuseCert(c)
		}
	}
	return nil
}

// refuseCert names a certificate that a store must not hold.
func (v *VoidViews) refuseCert(c StoredCert) error {
	if c.QC.BlockHash == v.Hash {
		return fmt.Errorf("%w: %s certifies the head in view %d, the setting says %d", ErrVoidViews, c.Place, c.QC.View, v.Low)
	}
	return fmt.Errorf("%w: %s is of view %d, which is one of the void views; this data directory can't be used for this chain", ErrVoidViews, c.Place, c.QC.View)
}

// storedCerts are the certificates on blocks in a consensus record.
func storedCerts(st *ConsensusState) []StoredCert {
	if st == nil {
		return nil
	}
	certs := []StoredCert{
		{"the lock", &st.LockedQC}, {"the committed certificate", &st.LastCommittedQC},
		{"the certificate of the entered view", st.EntryQC}, {"the undecided commit", st.UndecidedCommit},
	}
	if st.EntryTC != nil {
		certs = append(certs, StoredCert{"the high QC of the entered view's TC", &st.EntryTC.HighQC})
	}
	return certs
}

// otherCerts appends the certificates that lie beside the consensus record.
func (v *VoidViews) otherCerts(tx kv.Tx, certs []StoredCert) ([]StoredCert, error) {
	follower, err := LoadFollowerCommitQC(tx)
	if err != nil {
		return nil, err
	}
	replay, err := LoadReplayHead(tx)
	if err != nil {
		return nil, err
	}
	if certs = append(certs, StoredCert{"the follower's certificate", follower}); replay != nil {
		certs = append(certs, StoredCert{"the certificate of the replayed head", &replay.QC})
	}
	b, err := tx.GetOne(modules.HotStuffState, keptCommitsKey)
	if err != nil || len(b) == 0 {
		return certs, err
	}
	kept, err := decodeKeptCommits(b)
	if err != nil {
		return nil, err
	}
	for i := range kept {
		certs = append(certs, StoredCert{"a kept commit", &kept[i]})
	}
	return certs, nil
}

// checkVoidStart compares the flags of this start and the merged record with the void
// views, and makes their upper end the least vote floor.
func (s *Service) checkVoidStart() error {
	g := s.voidGuard()
	if g == nil {
		return nil
	}
	if f := s.operatorVoteFloor; f != nil && *f < g.High {
		return fmt.Errorf("%w: the vote floor %d is below the end %d of the void views", ErrVoidViews, *f, g.High)
	}
	if h := s.firstStartHead; h != nil && (g.Number > h.Number || g.Number == h.Number && g.Hash != h.Hash) {
		return fmt.Errorf("%w: their head %d %#x is not at or below the head %d %#x of --consensus.first-start-head", ErrVoidViews, g.Number, g.Hash[:], h.Number, h.Hash[:])
	}
	return nil
}

// applyVoidFloor is called once the record is restored, before any event.
func (s *Service) applyVoidFloor(ce *ConsensusEngine) error {
	g := ce.voids.Load()
	if g == nil {
		return nil
	}
	if s.db != nil {
		if err := s.db.View(s.ctx, func(tx kv.Tx) error {
			st, err := LoadConsensusState(tx)
			if err != nil {
				return err
			}
			return g.inRecord(st)
		}); err != nil {
			return err
		}
	}
	ce.raiseFloorOverVoid(g.High)
	return nil
}
