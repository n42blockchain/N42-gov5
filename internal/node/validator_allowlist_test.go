// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"crypto/rand"
	"testing"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/p2p"
)

type allowlistRecorder struct {
	p2p.P2P
	calls          int
	members, extra []peer.ID
}

func (r *allowlistRecorder) SetConnectionAllowlist(members, extra []peer.ID) {
	r.calls++
	r.members, r.extra = members, extra
}

func vaRandomID(t *testing.T) peer.ID {
	t.Helper()
	_, pub, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// The validator path hands the p2p layer the member ids and the parsed
// --p2p.allow-peers; a bad allow-peer entry fails the start, and a p2p
// layer without the allowlist is an error, not a silent skip.
func TestSetValidatorConnectionAllowlist(t *testing.T) {
	member, relay := vaRandomID(t), vaRandomID(t)
	rec := &allowlistRecorder{}
	n := &Node{config: &conf.Config{P2PCfg: &conf.P2PConfig{AllowPeers: []string{"/ip4/10.0.0.2/tcp/61016/p2p/" + relay.String()}}}, p2p: rec}
	if err := n.setValidatorConnectionAllowlist([]peer.ID{member}); err != nil {
		t.Fatal(err)
	}
	if rec.calls != 1 || len(rec.members) != 1 || rec.members[0] != member || len(rec.extra) != 1 || rec.extra[0] != relay {
		t.Fatalf("calls %d members %v extra %v", rec.calls, rec.members, rec.extra)
	}
	n.config.P2PCfg.AllowPeers = []string{"not-a-peer-id"}
	if err := n.setValidatorConnectionAllowlist(nil); err == nil {
		t.Fatal("bad --p2p.allow-peers entry accepted")
	}
	n = &Node{config: &conf.Config{P2PCfg: &conf.P2PConfig{}}, p2p: nilHostP2P{}}
	if err := n.setValidatorConnectionAllowlist(nil); err == nil {
		t.Fatal("p2p layer without an allowlist accepted")
	}
}
