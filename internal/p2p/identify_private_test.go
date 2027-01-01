package p2p

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

// tcpForwarder is a minimal stand-in for the netfault proxy: it accepts on
// 127.0.0.1:0 and pipes every connection to target, counting accepts.
type tcpForwarder struct {
	ln       net.Listener
	target   string
	accepted atomic.Int64
	wg       sync.WaitGroup
}

func newTCPForwarder(t *testing.T, target string) *tcpForwarder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &tcpForwarder{ln: ln, target: target}
	f.wg.Add(1)
	go f.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *tcpForwarder) serve() {
	defer f.wg.Done()
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.accepted.Add(1)
		go func(in net.Conn) {
			out, err := net.Dial("tcp", f.target)
			if err != nil {
				_ = in.Close()
				return
			}
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
			_, _ = io.Copy(in, out)
			_ = in.Close()
		}(c)
	}
}

func (f *tcpForwarder) multiaddr(t *testing.T) ma.Multiaddr {
	t.Helper()
	port := f.ln.Addr().(*net.TCPAddr).Port
	m, err := ma.NewMultiaddr(fmt.Sprintf("/ip4/127.0.0.1/tcp/%d", port))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func newIdentifyTestService(t *testing.T, private bool, staticPeers []string) *Service {
	t.Helper()
	cfg := &conf.P2PConfig{
		NoDiscovery:     true,
		StaticPeers:     staticPeers,
		LocalIP:         "127.0.0.1",
		TCPPort:         0,
		MaxPeers:        16,
		DataDir:         t.TempDir(),
		IdentifyPrivate: private,
	}
	s, err := NewService(context.Background(), types.Hash{}, cfg, conf.NodeConfig{})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(func() {
		_ = s.Stop()
		_ = s.host.Close()
	})
	return s
}

func realTCPAddr(t *testing.T, h host.Host) ma.Multiaddr {
	t.Helper()
	for _, a := range h.Network().ListenAddresses() {
		if _, err := a.ValueForProtocol(ma.P_TCP); err == nil {
			return a
		}
	}
	t.Fatal("no tcp listen address")
	return nil
}

// waitIdentified waits until h has processed identify from p (the agent
// version is stored after the listen addresses).
func waitIdentified(t *testing.T, h host.Host, p peer.ID) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if v, err := h.Peerstore().Get(p, "AgentVersion"); err == nil && v != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("identify from %s not completed", p)
}

func waitConnected(t *testing.T, h host.Host, p peer.ID) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.Network().ConnsToPeer(p)) > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("not connected to %s", p)
}

func sameAddrs(got []ma.Multiaddr, want ma.Multiaddr) bool {
	return len(got) == 1 && got[0].Equal(want)
}

// setupProxiedPair starts A, a forwarder to A's real port, and B with A's
// proxy address as its only static peer; it returns once B is connected to
// A and identify has completed.
func setupProxiedPair(t *testing.T, private bool) (a, b *Service, fwd *tcpForwarder, proxy ma.Multiaddr) {
	t.Helper()
	a = newIdentifyTestService(t, private, nil)
	a.Start()
	real := realTCPAddr(t, a.host)
	realHostPort, err := realAddrHostPort(real)
	if err != nil {
		t.Fatal(err)
	}
	fwd = newTCPForwarder(t, realHostPort)
	proxy = fwd.multiaddr(t)
	if proxy.Equal(real) {
		t.Fatal("proxy address must differ from the real address")
	}
	static := fmt.Sprintf("%s/p2p/%s", proxy, a.host.ID())
	b = newIdentifyTestService(t, private, []string{static})
	b.Start()
	waitConnected(t, b.host, a.host.ID())
	waitIdentified(t, b.host, a.host.ID())
	return a, b, fwd, proxy
}

func realAddrHostPort(m ma.Multiaddr) (string, error) {
	ip, err := m.ValueForProtocol(ma.P_IP4)
	if err != nil {
		return "", err
	}
	port, err := m.ValueForProtocol(ma.P_TCP)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(ip, port), nil
}

// TestIdentifyPrivatePeerstoreHoldsOnlyProxy: with the option on, B only
// knows A's configured (proxy) address after connect + identify, and A
// announces no listen addresses (also checked from a plain observer host).
func TestIdentifyPrivatePeerstoreHoldsOnlyProxy(t *testing.T) {
	a, b, fwd, proxy := setupProxiedPair(t, true)
	aID := a.host.ID()

	if got := b.host.Peerstore().Addrs(aID); !sameAddrs(got, proxy) {
		t.Fatalf("B peerstore addrs for A = %v, want only proxy %v", got, proxy)
	}
	for _, c := range b.host.Network().ConnsToPeer(aID) {
		if !c.RemoteMultiaddr().Equal(proxy) {
			t.Fatalf("B connected to A at %v, want proxy %v", c.RemoteMultiaddr(), proxy)
		}
	}
	if fwd.accepted.Load() < 1 {
		t.Fatal("forwarder saw no connection")
	}
	if addrs := a.host.Addrs(); len(addrs) != 0 {
		t.Fatalf("A announces %v, want none", addrs)
	}

	// A plain (non-private) observer dials A directly: after identify it has
	// no address for A, because A announced none.
	obs, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := obs.Connect(ctx, peer.AddrInfo{ID: aID, Addrs: []ma.Multiaddr{realTCPAddr(t, a.host)}}); err != nil {
		t.Fatalf("observer connect: %v", err)
	}
	waitIdentified(t, obs, aID)
	if got := obs.Peerstore().Addrs(aID); len(got) != 0 {
		t.Fatalf("observer learned %v for A from identify, want none", got)
	}

	// Address writes from other sources (identify, PX, discovery, Connect
	// hints) are dropped for remote peers.
	b.host.Peerstore().AddAddrs(aID, []ma.Multiaddr{realTCPAddr(t, a.host)}, time.Hour)
	b.host.Peerstore().UpdateAddrs(aID, peerstore.PermanentAddrTTL, 0)
	b.host.Peerstore().ClearAddrs(aID)
	if got := b.host.Peerstore().Addrs(aID); !sameAddrs(got, proxy) {
		t.Fatalf("B peerstore addrs for A after foreign writes = %v, want only proxy %v", got, proxy)
	}
	stranger := peer.ID("unconfigured-peer")
	b.host.Peerstore().AddAddrs(stranger, []ma.Multiaddr{proxy}, time.Hour)
	if got := b.host.Peerstore().Addrs(stranger); len(got) != 0 {
		t.Fatalf("unconfigured peer got addrs %v", got)
	}
}

// TestIdentifyPrivateRedialUsesProxy: after the connection to A is closed, a
// redial from B (even with A's real address as a hint) goes through the
// proxy again.
func TestIdentifyPrivateRedialUsesProxy(t *testing.T) {
	a, b, fwd, proxy := setupProxiedPair(t, true)
	aID := a.host.ID()
	before := fwd.accepted.Load()

	if err := b.host.Network().ClosePeer(aID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hint := peer.AddrInfo{ID: aID, Addrs: []ma.Multiaddr{realTCPAddr(t, a.host)}}
	if err := b.host.Connect(ctx, hint); err != nil {
		t.Fatalf("redial: %v", err)
	}
	conns := b.host.Network().ConnsToPeer(aID)
	if len(conns) == 0 {
		t.Fatal("no connection after redial")
	}
	for _, c := range conns {
		if !c.RemoteMultiaddr().Equal(proxy) {
			t.Fatalf("redial went to %v, want proxy %v", c.RemoteMultiaddr(), proxy)
		}
	}
	if after := fwd.accepted.Load(); after <= before {
		t.Fatalf("forwarder accepts %d -> %d, redial bypassed the proxy", before, after)
	}

	// A stream-triggered redial (no address hint) also uses the proxy.
	// Counted before the close: the node may redial by itself right after it.
	before = fwd.accepted.Load()
	_ = b.host.Network().ClosePeer(aID)
	if err := b.host.Connect(ctx, peer.AddrInfo{ID: aID}); err != nil {
		t.Fatalf("redial without hint: %v", err)
	}
	if after := fwd.accepted.Load(); after <= before {
		t.Fatalf("forwarder accepts %d -> %d, hintless redial bypassed the proxy", before, after)
	}
}

// TestIdentifyPrivateOffKeepsIdentifyAddrs: with the option off, identify
// still teaches B A's real listen address (unchanged behaviour).
func TestIdentifyPrivateOffKeepsIdentifyAddrs(t *testing.T) {
	a, b, _, _ := setupProxiedPair(t, false)
	aID := a.host.ID()
	if a.pinnedStore != nil || b.pinnedStore != nil {
		t.Fatal("pinned peerstore must not exist with the option off")
	}
	if len(a.host.Addrs()) == 0 {
		t.Fatal("A announces no addresses with the option off")
	}
	real := realTCPAddr(t, a.host)
	found := false
	for _, m := range b.host.Peerstore().Addrs(aID) {
		if m.Equal(real) {
			found = true
		}
	}
	if !found {
		t.Fatalf("B peerstore addrs for A = %v, want identify addr %v present", b.host.Peerstore().Addrs(aID), real)
	}
}
