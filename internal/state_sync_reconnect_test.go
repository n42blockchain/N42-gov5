// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal_test

import (
	"context"
	"path/filepath"
	gosync "sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"

	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/p2p"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	n42sync "github.com/n42blockchain/N42/internal/sync"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	v11 "github.com/n42blockchain/N42/internal/sync/v11"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

// tcpGiver answers from a Responder over TCP. As a full node does, it cuts a
// connection on which a request comes before the status.
type tcpGiver struct {
	t    *testing.T
	key  libp2pcrypto.PrivKey
	resp *v11.Responder

	mu       gosync.Mutex
	h        host.Host
	addr     string // with the port of the first start
	greeted  map[string]bool
	statuses int
	served   map[string]int
	hook     func(proto string, nth int) bool // true: the request gets no answer
}

func (g *tcpGiver) start(listen string) {
	g.t.Helper()
	var h host.Host
	var err error
	for range 50 { // the port may be busy for a moment after a stop
		if h, err = libp2p.New(libp2p.Identity(g.key), libp2p.ListenAddrStrings(listen), libp2p.Transport(tcp.NewTCPTransport),
			libp2p.DefaultMuxers, libp2p.Security(noise.ID, noise.New)); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		g.t.Error(err)
		return
	}
	enc := encoder.SszNetworkEncoder{}
	h.SetStreamHandler(protocol.ID(p2p.RPCStatusTopicV1+enc.ProtocolSuffix()), func(s network.Stream) {
		defer s.Close()
		in := &sync_pb.Status{}
		if err := enc.DecodeWithMaxLength(s, in); err != nil {
			_ = s.Reset()
			return
		}
		g.mu.Lock()
		g.greeted[s.Conn().ID()] = true
		g.statuses++
		g.mu.Unlock()
		_, _ = s.Write([]byte{0})
		_, _ = enc.EncodeWithMaxLength(s, in)
	})
	for proto, max := range map[string]uint64{
		syncwire.ProtocolBodiesByRangeV2: syncwire.RangeRequestLen, syncwire.ProtocolCommitQC: syncwire.CommitQCRequestLen,
		syncwire.ProtocolQMDBStatus: 0, syncwire.ProtocolQMDBManifest: syncwire.ManifestRequestLen,
		syncwire.ProtocolQMDBTwigs: syncwire.TwigsRequestLen, syncwire.ProtocolCodeByHash: syncwire.MaxCodeRequest,
	} {
		h.SetStreamHandler(protocol.ID(proto), func(s network.Stream) {
			req, err := syncwire.ReadFramed(s, max)
			if err != nil {
				_ = s.Reset()
				return
			}
			g.mu.Lock()
			known := g.greeted[s.Conn().ID()]
			var reply []byte
			if known {
				g.served[proto]++
				reply = g.resp.Respond(proto, req)
			}
			nth := g.served[proto]
			g.mu.Unlock()
			if !known {
				_ = s.Conn().Close()
				return
			}
			if g.hook != nil && g.hook(proto, nth) {
				return
			}
			_, _ = s.Write(reply)
			_ = s.Close()
		})
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.h = h
	if g.addr == "" {
		g.addr = h.Addrs()[0].String()
	}
}

func (g *tcpGiver) stop() {
	g.mu.Lock()
	h := g.h
	g.mu.Unlock()
	_ = h.Close()
}

func newTCPGiver(t *testing.T, resp *v11.Responder) (*tcpGiver, string) {
	t.Helper()
	key, _, err := libp2pcrypto.GenerateKeyPair(libp2pcrypto.Ed25519, 0)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	g := &tcpGiver{t: t, key: key, resp: resp, greeted: map[string]bool{}, served: map[string]int{}}
	g.start("/ip4/127.0.0.1/tcp/0")
	t.Cleanup(g.stop)
	return g, g.addr + "/p2p/" + id.String()
}

// A join goes on after the connection to its only giver is lost: the next round
// connects again and begins with the status. A giver that was away at the start is
// asked as soon as it is there.
func TestStateSyncJoinConnectsAgain(t *testing.T) {
	resp, cfg, genesis := internal.StateSyncGiver(t)
	join := func(first string, addrs ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		h, peers, err := n42sync.DialStateSyncPeers(ctx, genesis, addrs)
		if err != nil {
			t.Fatalf("%s: %v", first, err)
		}
		defer h.Close()
		if len(peers) != len(addrs) {
			t.Fatalf("%s: %d peers of %d addresses", first, len(peers), len(addrs))
		}
		m, err := v11.FetchBundle(ctx, peers, v11.JoinOptions{Config: cfg, Genesis: genesis,
			Dir: filepath.Join(t.TempDir(), "fetched"), Pause: 300 * time.Millisecond, RequestTimeout: 5 * time.Second})
		if err != nil {
			t.Errorf("%s: %v", first, err)
		} else if m.PivotNumber != 8 {
			t.Errorf("%s: pivot %d", first, m.PivotNumber)
		}
	}

	// The connection is cut in the twig step (the first request is for the last twig).
	g, addr := newTCPGiver(t, resp)
	g.hook = func(proto string, nth int) bool {
		if proto != syncwire.ProtocolQMDBTwigs || nth != 2 {
			return false
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, c := range g.h.Network().Conns() {
			_ = c.Close()
		}
		return true
	}
	join("a cut connection", addr)
	if g.statuses != 2 {
		t.Errorf("%d statuses for two connections", g.statuses)
	}

	// The giver stops in the twig step and is back later, with the same address.
	g, addr = newTCPGiver(t, resp)
	back := make(chan struct{})
	g.hook = func(proto string, nth int) bool {
		if proto != syncwire.ProtocolQMDBTwigs || nth != 2 {
			return false
		}
		go func() {
			defer close(back)
			g.stop()
			time.Sleep(500 * time.Millisecond)
			g.start(g.addr)
		}()
		return true
	}
	join("a restarted giver", addr)
	<-back

	// The first address offers no state, the second is not there at the start.
	idle, idleAddr := newTCPGiver(t, &v11.Responder{Range: resp.Range, CommitQC: resp.CommitQC})
	g, addr = newTCPGiver(t, resp)
	g.stop()
	var once gosync.Once
	idle.hook = func(proto string, _ int) bool {
		if proto == syncwire.ProtocolQMDBStatus {
			once.Do(func() { g.start(g.addr) })
		}
		return false
	}
	h, peers, err := n42sync.DialStateSyncPeers(context.Background(), genesis, []string{idleAddr, addr})
	if err != nil || len(peers) != 2 {
		t.Fatalf("%d peers of two addresses: %v", len(peers), err)
	}
	defer h.Close()
	if _, err := v11.FetchBundle(context.Background(), peers, v11.JoinOptions{Config: cfg, Genesis: genesis,
		Dir: filepath.Join(t.TempDir(), "fetched"), StatusWait: 20 * time.Second, Pause: 100 * time.Millisecond, Rounds: 5}); err != nil {
		t.Errorf("a giver that came later: %v", err)
	}
	if _, _, err := n42sync.DialStateSyncPeers(context.Background(), genesis, []string{"/ip4/127.0.0.1/tcp/1/p2p/" + h.ID().String()}); err == nil {
		t.Error("no peer is reachable, and yet no error")
	}
}
