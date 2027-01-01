// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package p2p

import (
	"context"
	"crypto/rand"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

const linkTestTopic = "/n42/msg/shard/0"

func linkTestKey(t *testing.T) crypto.PrivKey {
	t.Helper()
	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func linkTestHost(t *testing.T, key crypto.PrivKey) host.Host {
	t.Helper()
	// Dialing from the listening port, two dials at once meet in one TCP
	// connection, in which both are the client, and fail.
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.Identity(key),
		libp2p.Transport(tcp.NewTCPTransport, tcp.DisableReuseport()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func linkTestSubscribe(t *testing.T, ps *pubsub.PubSub) {
	t.Helper()
	topic, err := ps.Join(linkTestTopic)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := topic.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Cancel)
}

// linkTestService is a Service with its disconnect handler, subscribed to the
// topic. The counter says how often the handler was called.
func linkTestService(t *testing.T) (*Service, *atomic.Int32) {
	t.Helper()
	s := newTestServiceOnHost(t, linkTestHost(t, linkTestKey(t)))
	gone := new(atomic.Int32)
	s.AddDisconnectionHandler(func(context.Context, peer.ID) error { gone.Add(1); return nil })
	linkTestSubscribe(t, s.pubsub)
	return s, gone
}

func linkTestDial(t *testing.T, from, to host.Host) {
	t.Helper()
	if err := from.Connect(context.Background(), peer.AddrInfo{ID: to.ID(), Addrs: to.Addrs()}); err != nil {
		t.Fatal(err)
	}
}

func linkTestWait(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 10 s: %s", what)
		}
	}
}

func links(from, to host.Host) int { return len(from.Network().ConnsToPeer(to.ID())) }

func knowsTopicOf(ps *pubsub.PubSub, pid peer.ID) bool {
	return slices.Contains(ps.ListPeers(linkTestTopic), pid)
}

// A peer comes back over a new link while its old one still stands; then the old
// one closes. Two hosts with one key are the peer before and after.
func TestPeerTopicsKnownAfterOldLinkCloses(t *testing.T) {
	s, gone := linkTestService(t)
	key := linkTestKey(t)
	before, after := linkTestHost(t, key), linkTestHost(t, key)
	pid := after.ID()
	for _, h := range []host.Host{before, after} {
		ps, err := pubsub.NewGossipSub(s.ctx, h)
		if err != nil {
			t.Fatal(err)
		}
		linkTestSubscribe(t, ps)
	}
	linkTestDial(t, before, s.host)
	linkTestWait(t, "topic known over the first link", func() bool { return knowsTopicOf(s.pubsub, pid) })
	linkTestDial(t, after, s.host)
	linkTestWait(t, "second link", func() bool { return links(s.host, after) == 2 })
	time.Sleep(time.Second) // the announcement over the second link

	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	linkTestWait(t, "the other link closed too", func() bool { return links(s.host, after) == 0 })
	linkTestWait(t, "the disconnect handler called", func() bool { return gone.Load() > 0 })
	linkTestWait(t, "the peer sees it", func() bool { return links(after, s.host) == 0 })
	linkTestDial(t, after, s.host)
	linkTestWait(t, "topic known after the redial", func() bool { return knowsTopicOf(s.pubsub, pid) })
}

// Both sides dial at once and hold two links, and one closes. Both close the
// other; the redial leads to one link that stays, with the topics known.
func TestLinksSettleAfterSimultaneousDial(t *testing.T) {
	a, _ := linkTestService(t)
	b, _ := linkTestService(t)
	for range 50 { // until neither dial saw the other's link
		start, done := make(chan struct{}), make(chan error, 2)
		for _, p := range [][2]host.Host{{a.host, b.host}, {b.host, a.host}} {
			go func() {
				<-start
				done <- p[0].Connect(a.ctx, peer.AddrInfo{ID: p[1].ID(), Addrs: p[1].Addrs()})
			}()
		}
		close(start)
		<-done
		<-done
		time.Sleep(50 * time.Millisecond)
		if links(a.host, b.host) == 2 && links(b.host, a.host) == 2 {
			break
		}
		_ = a.Disconnect(b.host.ID())
		linkTestWait(t, "closed", func() bool { return links(a.host, b.host)+links(b.host, a.host) == 0 })
	}
	if n := links(a.host, b.host); n != 2 {
		t.Fatalf("%d links, want 2", n)
	}
	known := func() bool { return knowsTopicOf(a.pubsub, b.host.ID()) && knowsTopicOf(b.pubsub, a.host.ID()) }
	linkTestWait(t, "topics known", known)

	_ = a.host.Network().ConnsToPeer(b.host.ID())[0].Close()
	linkTestWait(t, "no link left", func() bool { return links(a.host, b.host)+links(b.host, a.host) == 0 })
	linkTestDial(t, a.host, b.host)
	link := a.host.Network().ConnsToPeer(b.host.ID())[0]
	linkTestWait(t, "topics known after the redial", known)
	time.Sleep(3 * time.Second)
	if link.IsClosed() || !known() || links(a.host, b.host) != 1 {
		t.Fatalf("link closed %v, topics known %v, %d links", link.IsClosed(), known(), links(a.host, b.host))
	}
}

// A close inside the interval waits for its end, one for each peer, and then
// leaves a link alone that was opened after the last one closed.
func TestLeftLinksClosedOnceInInterval(t *testing.T) {
	for _, redial := range []bool{false, true} {
		s, _ := linkTestService(t)
		other := linkTestHost(t, linkTestKey(t))
		linkTestDial(t, other, s.host)
		linkTestWait(t, "link", func() bool { return links(s.host, other) == 1 })
		next := time.Now().Add(3 * time.Second)
		s.leftLinks = map[peer.ID]*leftLinks{other.ID(): {next: next}}
		done := make(chan struct{})
		go func() { s.closeLeftLinks(s.host.Network(), other.ID()); close(done) }()
		time.Sleep(time.Second)
		for range 100 { // none of these may wait too
			s.closeLeftLinks(s.host.Network(), other.ID())
		}
		if links(s.host, other) != 1 || time.Now().After(next) {
			t.Fatal("closed inside the interval, or a second call waited")
		}
		if redial {
			if err := other.Network().ClosePeer(s.host.ID()); err != nil {
				t.Fatal(err)
			}
			linkTestWait(t, "first link gone", func() bool { return links(s.host, other) == 0 })
			linkTestDial(t, other, s.host)
		}
		<-done
		if time.Now().Before(next) {
			t.Fatal("did not wait for the end of the interval")
		}
		want, pause := 0, leftLinkInterval
		if redial {
			want, pause = 1, 0
		}
		if got := links(s.host, other); got != want {
			t.Fatalf("redial %v: %d links, want %d", redial, got, want)
		}
		if got := s.leftLinks[other.ID()].next; got.Before(next.Add(pause)) {
			t.Fatalf("redial %v: next close at %v, want %v after %v", redial, got, pause, next)
		}
	}
}
