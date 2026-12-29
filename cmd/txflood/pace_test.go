package main

import (
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/internal/ingest"
)

// Two fast generators and a slow one: none may run more than the window ahead.
func TestFramePaceKeepsGeneratorsTogether(t *testing.T) {
	const n, frames, window = 3, 60, 4
	path := filepath.Join(t.TempDir(), "pace")
	var at [n]atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < n; g++ {
		p, err := openPace(path, g, n, window)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := int64(0); k < frames; k++ {
				p.wait(k)
				for o := range at {
					if behind := k - at[o].Load(); behind > window {
						t.Errorf("generator %d sends frame %d, %d ahead of %d", g, k, behind, o)
					}
				}
				if g == 0 {
					time.Sleep(time.Millisecond)
				}
				at[g].Store(k + 1)
				p.accepted(k)
			}
		}()
	}
	wg.Wait()
}

func TestOpenPaceRejectsBadShape(t *testing.T) {
	for _, c := range []struct {
		index, n int
		window   int64
	}{{3, 3, 1}, {-1, 3, 1}, {0, 0, 1}, {0, 1, 0}} {
		if _, err := openPace(filepath.Join(t.TempDir(), "pace"), c.index, c.n, c.window); err == nil {
			t.Errorf("index %d of %d, window %d accepted", c.index, c.n, c.window)
		}
	}
}

// With -frame-broadcast a frame counts only once every peer has it: neither
// generator sends frame k to any peer before frame k-window of both is held by
// all peers, and the runs end although one peer is slow.
func TestFramePaceBroadcast(t *testing.T) {
	const gens, peers, frames, window = 2, 3, 40, 4
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	path := filepath.Join(t.TempDir(), "pace")
	var held [gens][frames]atomic.Int64 // peers that hold frame k of generator g
	var slow atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < gens; g++ {
		p, err := openPace(path, g, gens, window)
		if err != nil {
			t.Fatal(err)
		}
		key, _ := crypto.GenerateKey()
		fr := &frameRun{key: key, conc: peers, total: frames * int64(frame.MaxTxs), broadcast: true, pace: p,
			rawAt: func(i int64) []byte { return []byte{0xAB, byte(i), byte(i >> 8)} }}
		for i := 0; i < peers; i++ {
			fr.peers = append(fr.peers, ln.Addr().String())
		}
		fr.sendFn = func(_ net.Conn, raw, buf []byte) (byte, []byte, error) {
			h, err := frame.ParseHeader(raw[:frame.HeaderSize])
			if err != nil {
				return 0, buf, err
			}
			if k := int64(h.Seq) - window; k >= 0 {
				for o := range held {
					if n := held[o][k].Load(); n != peers {
						t.Errorf("generator %d sends frame %d, frame %d of %d is at %d peers", g, h.Seq, k, o, n)
					}
				}
			}
			if slow.Add(1)%peers == 0 {
				time.Sleep(200 * time.Microsecond)
			}
			held[g][h.Seq].Add(1)
			return ingest.FrameAccepted, buf, nil
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res := fr.run(false); res.Frames != frames || res.Failed != 0 {
				t.Errorf("generator %d: %s", g, res)
			}
		}()
	}
	wg.Wait()
}

func TestFramePaceNeverGoesBack(t *testing.T) {
	p, err := openPace(filepath.Join(t.TempDir(), "pace"), 0, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	p.accepted(5)
	p.accepted(3)
	if n := p.done[0].Load(); n != 6 {
		t.Fatalf("counter %d after frames 5 and 3", n)
	}
}
