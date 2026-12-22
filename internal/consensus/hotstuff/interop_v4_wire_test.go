// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
)

type h2V4EnvelopeFixture struct {
	Schema      string `json:"schema"`
	EnvelopeHex string `json:"envelope_hex"`
	GossipHex   string `json:"gossip_hex"`
}

type h2V4FinalityFixture struct {
	Schema       string   `json:"schema"`
	ChainID      uint64   `json:"chain_id"`
	GenesisHash  string   `json:"genesis_hash"`
	ChangesHash  string   `json:"changes_hash"`
	ValidatorPKs []string `json:"validator_public_keys"`
	EnvelopeHex  string   `json:"envelope_hex"`
}

func TestH2V4CrossClientEnvelope(t *testing.T) {
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	items := crossClientH2Messages(t)
	commitVote := items[2].msg
	envelope := H2V4Envelope{
		Identity: identity, ChangesHash: repeatedHash(0x33), Message: commitVote,
	}
	wire, err := EncodeH2V4Envelope(envelope)
	if err != nil {
		t.Fatal(err)
	}
	gossip, err := EncodeH2V4Gossip(envelope)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeH2V4Gossip(gossip, identity)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.Message, commitVote) || decoded.ChangesHash != envelope.ChangesHash {
		t.Fatal("H2-v4 envelope round trip mismatch")
	}

	fixture := h2V4EnvelopeFixture{Schema: "n42-h2-v4-envelope-v1", EnvelopeHex: hex.EncodeToString(wire), GossipHex: hex.EncodeToString(gossip)}
	got, _ := json.MarshalIndent(fixture, "", "  ")
	got = append(got, '\n')
	want, err := os.ReadFile("testdata/h2_v4_envelope_v1.json")
	if os.IsNotExist(err) {
		t.Logf("fixture to pin:\n%s", got)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("H2-v4 envelope fixture drift\nwant:\n%s\ngot:\n%s", want, got)
	}

	wrong := identity
	wrong.GenesisHash[0] ^= 1
	if _, err := DecodeH2V4Envelope(wire, wrong); err == nil {
		t.Fatal("wrong chain identity accepted")
	}
	if _, err := DecodeH2V4Envelope(append(wire, 0), identity); err == nil {
		t.Fatal("trailing byte accepted")
	}
}

func TestH2V4CrossClientFinalityProof(t *testing.T) {
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	changesHash := repeatedHash(0x33)
	blockHash := repeatedHash(0x44)
	const view = uint64(9001)

	keys := make([]blscommon.SecretKey, 4)
	validators := make([]ValidatorInfo, 4)
	validatorPKs := make([]string, 4)
	for i := range keys {
		var ikm [32]byte
		for j := range ikm {
			ikm[j] = byte(1 + i*32 + j)
		}
		key, err := bls.SecretKeyFromRandom32Byte(ikm)
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = key
		pk := key.PublicKey()
		validatorPKs[i] = hex.EncodeToString(pk.Marshal())
		validators[i] = ValidatorInfo{Address: types.Address{byte(i + 1)}, PublicKey: pk}
	}
	vs := NewValidatorSet(validators, 1)
	message := H2V4CommitSigningMessage(identity, view, blockHash, changesHash)
	signatures := make([]blscommon.Signature, 3)
	for i := range signatures {
		signatures[i] = keys[i].Sign(message)
	}
	qc := QuorumCertificate{
		View:               view,
		BlockHash:          blockHash,
		AggregateSignature: bls.AggregateSignatures(signatures).Marshal(),
		Signers:            []bool{true, true, true, false},
	}
	envelope := H2V4Envelope{
		Identity:    identity,
		ChangesHash: changesHash,
		Message: &ConsensusMsg{Type: MsgDecide, Payload: &Decide{
			View: view, BlockHash: blockHash, CommitQC: qc,
		}},
	}
	// The pinned fixture carries a non-zero changes_hash that a quorum signed.
	// H2-v4 signs the Commit domain over the zero hash only, so the envelope
	// is refused before its signature is checked (cross-client rule A); the
	// wire bytes below stay pinned for the codec.
	if _, err := VerifyH2V4Decide(&envelope, vs); !errors.Is(err, ErrH2V4ChangesHashNonZero) {
		t.Fatalf("non-zero changes_hash Decide: err %v, want ErrH2V4ChangesHashNonZero", err)
	}
	zeroSigs := make([]blscommon.Signature, 3)
	for i := range zeroSigs {
		zeroSigs[i] = keys[i].Sign(H2V4CommitSigningMessage(identity, view, blockHash, types.Hash{}))
	}
	zero := H2V4Envelope{Identity: identity, Message: &ConsensusMsg{Type: MsgDecide, Payload: &Decide{
		View: view, BlockHash: blockHash, CommitQC: QuorumCertificate{
			View: view, BlockHash: blockHash, Signers: []bool{true, true, true, false},
			AggregateSignature: bls.AggregateSignatures(zeroSigs).Marshal(),
		},
	}}}
	if _, err := VerifyH2V4Decide(&zero, vs); err != nil {
		t.Fatalf("valid H2-v4 Decide rejected: %v", err)
	}
	relayEdit := zero
	relayEdit.ChangesHash[0] ^= 1
	if _, err := VerifyH2V4Decide(&relayEdit, vs); !errors.Is(err, ErrH2V4ChangesHashNonZero) {
		t.Fatalf("relay-edited changes_hash Decide: err %v, want ErrH2V4ChangesHashNonZero", err)
	}

	wire, err := EncodeH2V4Envelope(envelope)
	if err != nil {
		t.Fatal(err)
	}
	fixture := h2V4FinalityFixture{
		Schema: "n42-h2-v4-finality-v1", ChainID: identity.ChainID,
		GenesisHash:  hex.EncodeToString(identity.GenesisHash[:]),
		ChangesHash:  hex.EncodeToString(changesHash[:]),
		ValidatorPKs: validatorPKs, EnvelopeHex: hex.EncodeToString(wire),
	}
	got, err := json.MarshalIndent(fixture, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	want, err := os.ReadFile("testdata/h2_v4_finality_v1.json")
	if os.IsNotExist(err) {
		t.Logf("fixture to pin:\n%s", got)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("H2-v4 finality fixture drift\nwant:\n%s\ngot:\n%s", want, got)
	}
}

func TestServicePublishesH2V4DecideEnvelope(t *testing.T) {
	identity := H2V4ChainIdentity{ChainID: 94, GenesisHash: repeatedHash(0x11)}
	p2p := &routingTestP2P{}
	service := &Service{p2p: p2p, ctx: context.Background(), h2V4Identity: &identity}
	decide := &Decide{View: 7, BlockHash: repeatedHash(0x77), CommitQC: QuorumCertificate{
		View: 7, BlockHash: repeatedHash(0x77), AggregateSignature: make([]byte, 96), Signers: []bool{true},
	}}
	service.publishH2V4Decide(&ConsensusMsg{Type: MsgDecide, Payload: decide})
	if len(p2p.topics) != 1 || p2p.topics[0] != h2V4GossipTopic {
		t.Fatalf("unexpected H2-v4 publications: %v", p2p.topics)
	}
	envelope, err := DecodeH2V4Gossip(p2p.payloads[0], identity)
	if err != nil {
		t.Fatal(err)
	}
	if envelope.Message.Type != MsgDecide || envelope.ChangesHash != (types.Hash{}) {
		t.Fatalf("unexpected H2-v4 Decide envelope: %+v", envelope)
	}
}
