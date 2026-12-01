// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-2 of the adopted v1.4 draft (rs 20dc9b60f): ProposalV2, message kind 8,
// signing phase 6, a 296-byte preimage. gov5 has no kind 8; the codec and
// preimage below are test-local, built on gov5's kind-1 proposal codec.

package hotstuff

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

const v14KindProposalV2 = 8

// v14ProposalV2 is a decoded kind-8 message: the kind-1 payload plus the
// justify's Commit-domain changes_hash.
type v14ProposalV2 struct {
	P                  *Proposal
	JustifyChangesHash types.Hash
}

// encodeV14ProposalV2: kind u8 || u32 LE payload length || (kind-1 payload ||
// u32 LE 32 || justify_changes_hash).
func encodeV14ProposalV2(m *v14ProposalV2) ([]byte, error) {
	payload, err := encodeProposal(m.P)
	if err != nil {
		return nil, err
	}
	payload = binary.LittleEndian.AppendUint32(payload, 32)
	payload = append(payload, m.JustifyChangesHash[:]...)
	out := []byte{v14KindProposalV2}
	out = binary.LittleEndian.AppendUint32(out, uint32(len(payload)))
	return append(out, payload...), nil
}

// decodeV14ProposalV2 decodes with gov5's kind-1 decoder (which ignores bytes
// after tx_root_hash), then requires the canonical kind-1 bytes, the one
// extra 32-byte field and nothing else.
func decodeV14ProposalV2(wire []byte) (*v14ProposalV2, error) {
	if len(wire) < 5 || wire[0] != v14KindProposalV2 {
		return nil, errors.New("not a kind-8 message")
	}
	payload := wire[5:]
	if binary.LittleEndian.Uint32(wire[1:5]) != uint32(len(payload)) {
		return nil, errors.New("payload length")
	}
	p, err := decodeProposal(payload)
	if err != nil {
		return nil, err
	}
	kind1, err := encodeProposal(p)
	if err != nil || !bytes.HasPrefix(payload, kind1) {
		return nil, errors.New("non-canonical kind-1 part")
	}
	rest := payload[len(kind1):]
	if len(rest) != 36 || binary.LittleEndian.Uint32(rest[:4]) != 32 {
		return nil, fmt.Errorf("justify_changes_hash field: %d bytes", len(rest))
	}
	m := &v14ProposalV2{P: p}
	copy(m.JustifyChangesHash[:], rest[4:])
	return m, nil
}

// v14ProposalV2Preimage follows the draft's 296-byte table.
func v14ProposalV2Preimage(id H2V4ChainIdentity, p *Proposal, epoch uint64, changes, justifyChanges types.Hash) []byte {
	justify, _ := EncodeQC(&p.JustifyQC)
	msg := h2V4Base(id, v14PhaseProposalV2, p.View, 240)
	msg = binary.LittleEndian.AppendUint64(msg, epoch)
	msg = append(msg, p.BlockHash[:]...)
	msg = append(msg, changes[:]...)
	msg = binary.LittleEndian.AppendUint64(msg, p.JustifyQC.View)
	msg = append(msg, p.JustifyQC.BlockHash[:]...)
	msg = append(msg, justifyChanges[:]...)
	msg = append(msg, crypto.Keccak256(justify)...)
	if p.PrepareQC != nil {
		prep, _ := EncodeQC(p.PrepareQC)
		msg = append(msg, crypto.Keccak256(prep)...)
	} else {
		msg = append(msg, make([]byte, 32)...)
	}
	return append(msg, p.TxRootHash[:]...)
}

// followV14ProposalV2 is the follower order: decode (canonical), leader
// check, proposer signature over the V2 preimage from the received fields,
// then justify (genesis, Vote, or Commit with justify_changes_hash) and
// prepare_qc (Vote only).
func (f *v14Fixture) followV14ProposalV2(wire []byte, leader uint32, epoch uint64, changes types.Hash) error {
	m, err := decodeV14ProposalV2(wire)
	if err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	if m.P.Proposer != leader {
		return errors.New("not the leader")
	}
	pk, err := f.vs.GetPublicKey(ValidatorIndex(m.P.Proposer))
	if err != nil {
		return err
	}
	if !VerifyBLSSignature(m.P.Signature, pk, v14ProposalV2Preimage(f.id, m.P, epoch, changes, m.JustifyChangesHash)) {
		return errors.New("proposer signature")
	}
	if err := f.verifyEmbedded(&m.P.JustifyQC, m.JustifyChangesHash); err != nil {
		return fmt.Errorf("justify: %w", err)
	}
	if m.P.PrepareQC != nil {
		pq := m.P.PrepareQC
		if err := verifyAggregateSignature(pq, f.vs, H2V4VoteSigningMessage(f.id, pq.View, pq.BlockHash), "PrepareQC"); err != nil {
			return fmt.Errorf("prepare_qc: %w", err)
		}
	}
	return nil
}

func TestV14DraftProposalV2(t *testing.T) {
	f := loadV14Fixture(t)
	it := f.v.Item2
	block := v14Hash(t, "block_hash", it.BlockHash)
	if block != v14Keccak("n42-v14-vector-block-12") || it.View != 12 || it.Leader != 3 || it.Epoch != 0 {
		t.Errorf("inputs: view %d leader %d epoch %d block %s", it.View, it.Leader, it.Epoch, block.Hex())
	}
	changes := v14Hash(t, "changes_hash", it.ChangesHash)
	jch := v14Hash(t, "justify_changes_hash", it.JustifyChangesHash)
	if changes != (types.Hash{}) || jch != (types.Hash{}) {
		t.Errorf("changes_hash %s justify_changes_hash %s, want zero", changes.Hex(), jch.Hex())
	}
	parent := v14Keccak("n42-v14-vector-block-11")
	qa := f.checkQCVector(t, "justify_a", it.JustifyA)
	qb := f.checkQCVector(t, "justify_b", it.JustifyB)
	if qa.BlockHash != parent || qb.BlockHash != parent || qa.View != 11 || qb.View != 11 {
		t.Error("justify A/B are not view-11 QCs on block-11")
	}
	v14Bytes(t, "justify A (gov5 blst)", v14EncQC(t, f.voteQC(11, parent, parent, 0, 1, 2)), v14EncQC(t, *qa))
	v14Bytes(t, "justify B (gov5 blst)", v14EncQC(t, f.voteQC(11, parent, parent, 1, 2, 3)), v14EncQC(t, *qb))
	if !it.BothJustifyValid {
		t.Error("file: both_justify_qcs_valid false")
	}
	v14Bytes(t, "keccak256(qc_ssz(A))", crypto.Keccak256(v14EncQC(t, *qa)), v14Hex(t, "draft", "0xe3034fcb8d2c16d2171e1c3b967fad88245672c85149cc61d17c869d6d893d64"))
	v14Bytes(t, "keccak256(qc_ssz(B))", crypto.Keccak256(v14EncQC(t, *qb)), v14Hex(t, "draft", "0xcb0ed31d987fd0ef1d82ac83459fad58947821285e301cee28e2c87c6481c6f8"))

	// gov5 v1.3 refuses kind 8 at decode.
	wire := v14Hex(t, "proposal_v2_wire_kind8", it.ProposalV2WireKind8)
	if _, err := DecodeConsensusMsg(wire); err == nil {
		t.Error("gov5 DecodeConsensusMsg accepted a kind-8 message")
	}
	m, err := decodeV14ProposalV2(wire)
	if err != nil {
		t.Fatalf("decode kind 8: %v", err)
	}
	re, _ := encodeV14ProposalV2(m)
	v14Bytes(t, "proposal_v2_wire_kind8 re-encoded", re, wire)
	p := m.P
	if p.View != 12 || p.BlockHash != block || p.Proposer != 3 || p.PrepareQC != nil ||
		p.TxRootHash != v14Keccak("n42-v14-vector-txroot-12") || m.JustifyChangesHash != jch {
		t.Errorf("kind-8 fields: view %d block %s proposer %d prepare %v tx_root %s jch %s",
			p.View, p.BlockHash.Hex(), p.Proposer, p.PrepareQC != nil, p.TxRootHash.Hex(), m.JustifyChangesHash.Hex())
	}
	v14Bytes(t, "kind-8 justify", v14EncQC(t, p.JustifyQC), v14EncQC(t, *qa))
	v2Sig := v14Hex(t, "v2_signature", it.V2Signature)
	v14Bytes(t, "kind-8 signature", p.Signature, v2Sig)

	v2Pre := v14ProposalV2Preimage(f.id, p, it.Epoch, changes, jch)
	if len(v2Pre) != 296 {
		t.Errorf("v2 preimage length %d, want 296", len(v2Pre))
	}
	v14Bytes(t, "v2_preimage", v2Pre, v14Hex(t, "v2_preimage", it.V2Preimage))
	v14Bytes(t, "v2_signature (gov5 blst, sk_3)", f.sks[3].Sign(v2Pre).Marshal(), v2Sig)
	if err := f.followV14ProposalV2(wire, 3, it.Epoch, changes); (err == nil) != it.V2Accept {
		t.Errorf("v2 accept: expected %v, got %v", it.V2Accept, err)
	}
	if err := f.followV14ProposalV2(wire, 2, it.Epoch, changes); err == nil {
		t.Error("kind 8 accepted from a non-leader")
	}

	swapped := *p
	swapped.JustifyQC = *qb
	swappedPre := v14ProposalV2Preimage(f.id, &swapped, it.Epoch, changes, jch)
	v14Bytes(t, "swapped_v2_preimage", swappedPre, v14Hex(t, "swapped_v2_preimage", it.SwappedV2Preimage))
	swappedWire, _ := encodeV14ProposalV2(&v14ProposalV2{P: &swapped, JustifyChangesHash: jch})
	err = f.followV14ProposalV2(swappedWire, 3, it.Epoch, changes)
	if (err != nil && err.Error() == "proposer signature") != it.V2RefuseSwapped {
		t.Errorf("v2 refuse swapped justify: expected %v, got %v", it.V2RefuseSwapped, err)
	}

	// v1.3: gov5's own preimage, rebuilt from the swapped proposal.
	v13Pre := H2V4ProposalSigningMessage(f.id, p.View, p.BlockHash, changes)
	v14Bytes(t, "v13_preimage", v13Pre, v14Hex(t, "v13_preimage", it.V13Preimage))
	v13Sig := v14Hex(t, "v13_signature", it.V13Signature)
	v14Bytes(t, "v13_signature (gov5 blst, sk_3)", f.sks[3].Sign(v13Pre).Marshal(), v13Sig)
	v13Swapped := H2V4ProposalSigningMessage(f.id, swapped.View, swapped.BlockHash, changes)
	v14Bytes(t, "v13_preimage_rebuilt_from_swapped_proposal", v13Swapped, v14Hex(t, "v13 swapped", it.V13PreimageFromSwapped))
	if got := VerifyBLSSignature(v13Sig, f.pks[3], v13Swapped); got != it.V13VerifiesOnSwapped {
		t.Errorf("v1.3 signature on the swapped proposal: expected %v, got %v", it.V13VerifiesOnSwapped, got)
	}
	if got := !VerifyBLSSignature(v13Sig, f.pks[3], v2Pre); got != it.V13RefusedUnderV2 {
		t.Errorf("v1.3 signature refused under V2: expected %v, got %v", it.V13RefusedUnderV2, got)
	}
	if VerifyBLSSignature(v2Sig, f.pks[3], v13Pre) {
		t.Error("a V2 signature verifies under gov5's v1.3 proposal domain")
	}
}

func TestV14DraftProposalV2CommitJustify(t *testing.T) {
	f := loadV14Fixture(t)
	c := f.v.Item2.Profile2CommitJustify
	changes := v14Hash(t, "changes_hash", c.ChangesHash)
	jch := v14Hash(t, "justify_changes_hash", c.JustifyChangesHash)
	if c.Epoch != 1 || changes != v14Keccak("n42-v14-vector-changes-12") || jch != v14Keccak("n42-v14-vector-changes-11") {
		t.Errorf("inputs: epoch %d changes %s jch %s", c.Epoch, changes.Hex(), jch.Hex())
	}
	qc := f.checkQCVector(t, "profile2 justify", c.Justify)
	parent := v14Keccak("n42-v14-vector-block-11")
	v14Bytes(t, "Commit-domain justify (gov5 blst)", v14EncQC(t, f.commitQC(11, parent, jch, 0, 2, 3)), v14EncQC(t, *qc))
	voteErr := verifyAggregateSignature(qc, f.vs, H2V4VoteSigningMessage(f.id, 11, parent), "QC")
	if (voteErr == nil) != c.JustifyVoteDomainOK {
		t.Errorf("justify Vote domain: expected ok=%v, got %v", c.JustifyVoteDomainOK, voteErr)
	}
	if err := f.verifyEmbedded(qc, jch); (err == nil) != c.JustifyCommitDomainOK {
		t.Errorf("justify Commit domain with justify_changes_hash: expected ok=%v, got %v", c.JustifyCommitDomainOK, err)
	}
	if err := f.verifyEmbedded(qc, types.Hash{}); (err == nil) != c.JustifyCommitDomainWrongOK {
		t.Errorf("justify Commit domain with zero hash: expected ok=%v, got %v", c.JustifyCommitDomainWrongOK, err)
	}
	// gov5 today checks a Commit-domain justify with a zero changes_hash
	// only (commitSigningMessage); it would refuse this justify.
	if err := verifyAggregateSignature(qc, f.vs, H2V4CommitSigningMessage(f.id, 11, parent, types.Hash{}), "CommitQC"); err == nil {
		t.Error("Profile-2 justify verifies with gov5's zero changes_hash")
	}

	wire := v14Hex(t, "proposal_v2_wire_kind8", c.ProposalV2WireKind8)
	m, err := decodeV14ProposalV2(wire)
	if err != nil {
		t.Fatalf("decode kind 8: %v", err)
	}
	re, _ := encodeV14ProposalV2(m)
	v14Bytes(t, "profile2 kind-8 re-encoded", re, wire)
	if m.JustifyChangesHash != jch {
		t.Errorf("justify_changes_hash in the message: %s", m.JustifyChangesHash.Hex())
	}
	v14Bytes(t, "profile2 kind-8 justify", v14EncQC(t, m.P.JustifyQC), v14EncQC(t, *qc))
	pre := v14ProposalV2Preimage(f.id, m.P, c.Epoch, changes, jch)
	v14Bytes(t, "profile2 v2_preimage", pre, v14Hex(t, "v2_preimage", c.V2Preimage))
	sig := v14Hex(t, "v2_signature", c.V2Signature)
	v14Bytes(t, "profile2 v2_signature (gov5 blst, sk_3)", f.sks[3].Sign(pre).Marshal(), sig)
	v14Bytes(t, "profile2 kind-8 signature", m.P.Signature, sig)
	if err := f.followV14ProposalV2(wire, 3, c.Epoch, changes); (err == nil) != c.V2Accept {
		t.Errorf("profile2 v2 accept: expected %v, got %v", c.V2Accept, err)
	}
	// The same message carrying another justify_changes_hash.
	other, _ := encodeV14ProposalV2(&v14ProposalV2{P: m.P, JustifyChangesHash: types.Hash{}})
	err = f.followV14ProposalV2(other, 3, c.Epoch, changes)
	if (err != nil && err.Error() == "proposer signature") != c.V2RefuseOtherJustifyChanges {
		t.Errorf("profile2 refuse other justify_changes_hash: expected %v, got %v", c.V2RefuseOtherJustifyChanges, err)
	}
	// A kind-8 with a trailing byte, or without the extra field, is refused.
	if _, err := decodeV14ProposalV2(append(append([]byte(nil), wire...), 0)); err == nil {
		t.Error("kind 8 with a trailing byte decoded")
	}
	kind1, _ := encodeProposal(m.P)
	short := append([]byte{v14KindProposalV2}, binary.LittleEndian.AppendUint32(nil, uint32(len(kind1)))...)
	if _, err := decodeV14ProposalV2(append(short, kind1...)); err == nil {
		t.Error("kind 8 without justify_changes_hash decoded")
	}
}
