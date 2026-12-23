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
	labels         map[peer.ID]string
}

func (r *allowlistRecorder) SetConnectionAllowlist(members []peer.ID, labels map[peer.ID]string, extra []peer.ID) {
	r.calls++
	r.members, r.labels, r.extra = members, labels, extra
}

func (r *allowlistRecorder) PeerID() peer.ID { return "self" }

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

// The validator path hands the p2p layer the member ids with their labels
// (validator index when the entry names one, else the entry number) and the
// parsed --p2p.allow-peers; it refuses to start with a list and no fixed
// peer id, on a bad allow-peer entry, and on a p2p layer without the
// allowlist.
func TestSetValidatorConnectionAllowlist(t *testing.T) {
	m0, m1, relay := vaRandomID(t), vaRandomID(t), vaRandomID(t)
	rec := &allowlistRecorder{}
	cfg := &conf.Config{P2PCfg: &conf.P2PConfig{StaticPeerID: true, AllowPeers: []string{"/ip4/10.0.0.2/tcp/61016/p2p/" + relay.String()}}}
	n := &Node{config: cfg, p2p: rec}
	if err := n.setValidatorConnectionAllowlist([]peer.ID{m0, m1}, map[peer.ID]int{m1: 5}); err != nil {
		t.Fatal(err)
	}
	if rec.calls != 1 || len(rec.members) != 2 || len(rec.extra) != 1 || rec.extra[0] != relay ||
		rec.labels[m0] != "member entry 0" || rec.labels[m1] != "validator 5" {
		t.Fatalf("calls %d members %v labels %v extra %v", rec.calls, rec.members, rec.labels, rec.extra)
	}
	cfg.P2PCfg.StaticPeerID = false
	if err := n.setValidatorConnectionAllowlist([]peer.ID{m0}, nil); err == nil {
		t.Fatal("allowlist without a fixed peer id accepted")
	}
	cfg.P2PCfg.PrivateKey = "/keys/p2p.key"
	if err := n.setValidatorConnectionAllowlist([]peer.ID{m0}, nil); err != nil {
		t.Fatalf("allowlist with --p2p.priv-key refused: %v", err)
	}
	// No members: refused, also when relays are listed, except on a test network.
	calls := rec.calls
	if err := n.setValidatorConnectionAllowlist(nil, nil); err == nil || rec.calls != calls {
		t.Fatalf("no member list accepted: %v, %d calls", err, rec.calls-calls)
	}
	cfg.NodeCfg.ConsensusNoMemberList = true
	// An empty list needs no fixed id (the list stays off).
	cfg.P2PCfg.PrivateKey, cfg.P2PCfg.AllowPeers = "", nil
	if err := n.setValidatorConnectionAllowlist(nil, nil); err != nil {
		t.Fatalf("empty list refused: %v", err)
	}
	cfg.P2PCfg.StaticPeerID, cfg.P2PCfg.AllowPeers = true, []string{"not-a-peer-id"}
	if err := n.setValidatorConnectionAllowlist(nil, nil); err == nil {
		t.Fatal("bad --p2p.allow-peers entry accepted")
	}
	for _, c := range []struct {
		cfg  conf.P2PConfig
		want string
	}{
		{conf.P2PConfig{StaticPeerID: true}, "--p2p.static-id"},
		{conf.P2PConfig{PrivateKey: "/k"}, "--p2p.priv-key"},
		{conf.P2PConfig{StaticPeerID: true, PrivateKey: "/k"}, "--p2p.priv-key"},
		{conf.P2PConfig{}, ""},
	} {
		if got := p2pIdentityFixedBy(&c.cfg); got != c.want {
			t.Fatalf("fixed by %q, want %q (%+v)", got, c.want, c.cfg)
		}
	}
	n = &Node{config: &conf.Config{NodeCfg: conf.NodeConfig{ConsensusNoMemberList: true}, P2PCfg: &conf.P2PConfig{StaticPeerID: true}}, p2p: nilHostP2P{}}
	if err := n.setValidatorConnectionAllowlist(nil, nil); err == nil {
		t.Fatal("p2p layer without an allowlist accepted")
	}
}
