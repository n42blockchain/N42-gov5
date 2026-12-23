// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
)

type view1ProposalVector struct {
	Client       string        `json:"client"`
	Source       string        `json:"source"`
	PublicKey    hexutil.Bytes `json:"publicKey"`
	Signature    hexutil.Bytes `json:"signature"`
	H2v4Envelope hexutil.Bytes `json:"h2v4Envelope"`
	GossipSnappy hexutil.Bytes `json:"gossipSnappy"`
}

// TestView1ProposalGenesisQCVectors: the proposal at view 1 as each client
// encodes it. Its justify is exactly the genesis QC (no signature bytes, no
// bitmap), the signature verifies over our signing message, and our encoder
// returns the same bytes.
func TestView1ProposalGenesisQCVectors(t *testing.T) {
	raw := readPinned(t, "testdata/view1_proposal_genesis_qc_v1.json",
		"70273da4d705eebb1217e28d94d46d7adbf8176c5684fb9185d6cc62b71cfe6b")
	var f struct {
		ChainID         uint64                `json:"chainId"`
		GenesisHash     types.Hash            `json:"genesisHash"`
		SigningPreimage hexutil.Bytes         `json:"signingPreimage"`
		GenesisQC       hexutil.Bytes         `json:"genesisQc"`
		Vectors         []view1ProposalVector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	identity := H2V4ChainIdentity{ChainID: f.ChainID, GenesisHash: f.GenesisHash}
	block := repeatedHash(0x55)
	msg := H2V4ProposalSigningMessage(identity, 1, block, types.Hash{})
	if !bytes.Equal(msg, f.SigningPreimage) {
		t.Fatalf("signing message %x, want %x", msg, []byte(f.SigningPreimage))
	}
	genesisQC := GenesisQC()
	enc, err := EncodeQC(&genesisQC)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(enc, f.GenesisQC) {
		t.Fatalf("genesis QC %x, want %x", enc, []byte(f.GenesisQC))
	}

	// Our own vector: deterministic, so a drift of the encoder shows.
	var ikm [32]byte
	for i := range ikm {
		ikm[i] = byte(i + 1)
	}
	sk, err := bls.SecretKeyFromRandom32Byte(ikm)
	if err != nil {
		t.Fatal(err)
	}
	own := H2V4Envelope{Identity: identity, Message: &ConsensusMsg{Type: MsgProposal, Payload: &Proposal{
		View: 1, BlockHash: block, JustifyQC: genesisQC, Proposer: 1, Signature: sk.Sign(msg).Marshal(),
	}}}
	wire, err := EncodeH2V4Envelope(own)
	if err != nil {
		t.Fatal(err)
	}
	gossip, err := EncodeH2V4Gossip(own)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("gov5 vector:\npublicKey %#x\nsignature %#x\nh2v4Envelope %#x\ngossipSnappy %#x",
		sk.PublicKey().Marshal(), sk.Sign(msg).Marshal(), wire, gossip)

	clients := map[string]bool{}
	for _, v := range f.Vectors {
		clients[v.Client] = true
		if v.Client == "gov5" {
			if !bytes.Equal(v.H2v4Envelope, wire) || !bytes.Equal(v.GossipSnappy, gossip) {
				t.Error("gov5: the encoder no longer returns the pinned bytes")
			}
		}
		for name, decode := range map[string]func() (*H2V4Envelope, error){
			"envelope": func() (*H2V4Envelope, error) { return DecodeH2V4Envelope(v.H2v4Envelope, identity) },
			"gossip":   func() (*H2V4Envelope, error) { return DecodeH2V4Gossip(v.GossipSnappy, identity) },
		} {
			env, err := decode()
			if err != nil {
				t.Errorf("%s %s: %v", v.Client, name, err)
				continue
			}
			p, ok := env.Message.Payload.(*Proposal)
			if !ok || p.View != 1 || p.BlockHash != block || p.Proposer != 1 || !bytes.Equal(p.Signature, v.Signature) {
				t.Errorf("%s %s: decoded %+v", v.Client, name, env.Message.Payload)
				continue
			}
			if !isCanonicalGenesisQC(&p.JustifyQC) {
				t.Errorf("%s %s: justify %+v is not the genesis QC", v.Client, name, p.JustifyQC)
			}
			pk, err := bls.PublicKeyFromBytes(v.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			sig, err := bls.SignatureFromBytes(p.Signature)
			if err != nil {
				t.Fatal(err)
			}
			if !sig.Verify(pk, msg) {
				t.Errorf("%s %s: the signature does not verify", v.Client, name)
			}
			again, err := EncodeH2V4Envelope(*env)
			if err != nil || !bytes.Equal(again, v.H2v4Envelope) {
				t.Errorf("%s %s: encoded again: %x (%v)", v.Client, name, again, err)
			}
		}
	}
	if !clients["gov5"] || !clients["n42-rs"] || !clients["n42-26"] {
		t.Errorf("a client's vector is missing: %v", clients)
	}
}
