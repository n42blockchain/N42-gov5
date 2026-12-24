// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package v11

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/log"
)

// snapPeer serves the manifest and the twigs of snap.
func snapPeer(name string, snap *Snapshot) *Peer {
	return &Peer{Name: name, Open: func(_ context.Context, proto string, req []byte) (io.ReadCloser, error) {
		var buf bytes.Buffer
		switch proto {
		case syncwire.ProtocolQMDBManifest:
			r, err := syncwire.DecodeManifestRequest(req)
			if err != nil {
				return nil, err
			}
			payload, code, msg := ServeManifest(snap, r)
			if code != syncwire.CodeSuccess {
				return nil, &syncwire.CodeError{Code: code, Msg: msg}
			}
			buf.Write(syncwire.AppendChunk(nil, syncwire.CodeSuccess, nil, payload))
		case syncwire.ProtocolQMDBTwigs:
			r, err := syncwire.DecodeTwigsRequest(req)
			if err != nil {
				return nil, err
			}
			ServeTwigs(snap, r, func(b []byte) bool { buf.Write(b); return true })
		default:
			return nil, errors.New("not served: " + proto)
		}
		return io.NopCloser(&buf), nil
	}}
}

func testSources(peers ...*Peer) *sources {
	return &sources{ctx: context.Background(), timeout: time.Minute, pause: time.Millisecond, peers: peers, faults: map[*Peer]int{}, log: log.New()}
}

// A first giver with a wrong next_slot costs only its turn: the next one gives the
// manifest from the beginning, and the first is asked last.
func TestManifestFromAnotherGiver(t *testing.T) {
	// 6 twigs, the last with 9 slots; pages of 2 twigs.
	right := testSnapshot(t, 5*syncwire.TwigSize+9, false)
	claim := func(nextSlot uint64, twigs int) *Snapshot {
		wrong := *right
		wrong.NextSlot, wrong.Twigs = nextSlot, slices.Clone(right.Twigs[:twigs])
		last := &wrong.Twigs[twigs-1]
		n := int(min(nextSlot-last.ID*syncwire.TwigSize, syncwire.TwigSize))
		last.Records = slices.Clone(last.Records)
		for len(last.Records) < n { // the leaf of a slot that was never written
			last.Records = append(last.Records, syncwire.Record{Kind: syncwire.KindDead})
		}
		last.Records = last.Records[:n]
		return &wrong // it keeps the roots of all twigs, so its proofs fold
	}
	opts := JoinOptions{ManifestPage: 2}
	for name, wrong := range map[string]*Snapshot{
		"more slots in the last twig":  claim(right.NextSlot+1, 6),
		"fewer slots in the last twig": claim(right.NextSlot-1, 6),
		"a full last twig":             claim(6*syncwire.TwigSize, 6),
		"fewer twigs":                  claim(5*syncwire.TwigSize, 5),
		"a count that does not fit":    claim(6*syncwire.TwigSize+1, 6),
	} {
		first, second, third := snapPeer("first", wrong), snapPeer("second", right), snapPeer("third", right)
		src := testSources([]*Peer{first, second, third}...)
		nextSlot, roots, err := src.manifest(right.Pivot, right.PivotHash, right.Root, opts)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if nextSlot != right.NextSlot || uint64(len(roots)) != right.TwigCount() {
			t.Errorf("%s: next_slot %d, %d twigs", name, nextSlot, len(roots))
		}
		if len(src.peers) != 3 || src.peers[0] != second || src.peers[2] != first {
			t.Errorf("%s: asked in the order %v", name, src.peers)
		}
		// Alone it ends with an error, after one turn.
		src = testSources([]*Peer{first}...)
		if _, _, err := src.manifest(right.Pivot, right.PivotHash, right.Root, opts); err == nil {
			t.Errorf("%s: taken from its giver alone", name)
		}
	}
}

// An answer with one wrong twig is refused as a whole: the next giver sends the
// same twigs again, and none is there twice.
func TestTwigsOfARefusedAnswerAreNotKept(t *testing.T) {
	right := testSnapshot(t, 5*syncwire.TwigSize+9, false)
	wrong := *right
	wrong.Twigs = slices.Clone(right.Twigs)
	for _, id := range []int{1, 5} { // the second twig of an answer of three, and the third
		recs := slices.Clone(right.Twigs[id].Records)
		recs[0] = syncwire.Record{Kind: syncwire.KindDead, LeafHash: syncwire.Hash{1}}
		wrong.Twigs[id].Records = recs
	}
	roots := make([]syncwire.TwigRoots, len(right.Twigs))
	for i := range roots {
		roots[i] = right.Twigs[i].Roots
	}
	src := testSources([]*Peer{snapPeer("first", &wrong), snapPeer("second", right)}...)
	twigs, err := src.twigs(right.PivotHash, right.NextSlot, roots, JoinOptions{TwigBatch: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(twigs) != len(roots) {
		t.Fatalf("%d twigs of %d", len(twigs), len(roots))
	}
	for i, tw := range twigs {
		if tw.ID != uint64(i) {
			t.Errorf("twig %d at position %d", tw.ID, i)
		}
	}
}

// failing lets the requests of p fail that bad names by their number, from 1 on.
func failing(p *Peer, asked *int, err error, bad func(n int) bool) *Peer {
	return &Peer{Name: p.Name, Open: func(ctx context.Context, proto string, req []byte) (io.ReadCloser, error) {
		if *asked++; bad(*asked) {
			return nil, err
		}
		return p.Open(ctx, proto, req)
	}}
}

// A source that failed once is asked again, after the others.
func TestSourceThatFailedIsAskedLast(t *testing.T) {
	snap := testSnapshot(t, 5*syncwire.TwigSize+9, false)
	roots := make([]syncwire.TwigRoots, len(snap.Twigs))
	for i := range roots {
		roots[i] = snap.Twigs[i].Roots
	}
	var a, b int
	timeout := errors.New("timeout")
	// a: twig 0, then no answer for twig 1; b: twig 1, then none for twig 2; a again.
	src := testSources(failing(snapPeer("a", snap), &a, timeout, func(n int) bool { return n == 2 }),
		failing(snapPeer("b", snap), &b, timeout, func(n int) bool { return n == 2 }))
	twigs, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, JoinOptions{TwigBatch: 1})
	if err != nil || len(twigs) != 6 || a != 6 || b != 2 {
		t.Fatalf("%d twigs, a asked %d times, b %d: %v", len(twigs), a, b, err)
	}
}

// After a full round the sources are asked again, with a pause between two rounds
// and a limit on their number. A refused answer is not asked for again.
func TestFurtherRoundsOverTheSources(t *testing.T) {
	snap := testSnapshot(t, syncwire.TwigSize+9, false)
	var a, b int
	down := func(n int) bool { return n <= 3 }
	timeout := errors.New("timeout")
	src := testSources(failing(snapPeer("a", snap), &a, timeout, down), failing(snapPeer("b", snap), &b, timeout, down))
	src.pause = 20 * time.Millisecond
	begin := time.Now()
	if twigs, err := src.twigs(snap.PivotHash, snap.NextSlot, []syncwire.TwigRoots{snap.Twigs[0].Roots, snap.Twigs[1].Roots}, JoinOptions{TwigBatch: 2}); err != nil || len(twigs) != 2 {
		t.Fatalf("%d twigs: %v", len(twigs), err)
	}
	if took := time.Since(begin); took < 3*src.pause {
		t.Errorf("three rounds without an answer took %s", took)
	}
	for _, tc := range []struct {
		err   error
		asked int
	}{{timeout, 4}, {refused("no"), 1}, {&syncwire.CodeError{Code: syncwire.CodeResourceUnavailable}, 1}, {&syncwire.CodeError{Code: syncwire.CodeRateLimited}, 4}} {
		asked := 0
		src := testSources(snapPeer("a", snap))
		if err := src.try("x", 4, func(*Peer) error { asked++; return tc.err }); !errors.Is(err, tc.err) || asked != tc.asked {
			t.Errorf("%v: asked %d times, want %d: %v", tc.err, asked, tc.asked, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	src = testSources(snapPeer("a", snap))
	src.ctx = ctx
	if err := src.try("x", 4, func(*Peer) error { cancel(); return timeout }); !errors.Is(err, context.Canceled) {
		t.Errorf("after the end of the context: %v", err)
	}
}

// An answer without a chunk is a transfer that failed, not a refused one, whether
// the stream ends or an END comes alone.
func TestAnswerWithoutATwigIsAFailedTransfer(t *testing.T) {
	if _, _, err := ReadTwigs(bytes.NewReader(nil), syncwire.TwigsRequest{TwigCount: 1}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("an empty stream: %v", err)
	}
	snap := testSnapshot(t, 9, false)
	roots := []syncwire.TwigRoots{snap.Twigs[0].Roots}
	end := syncwire.AppendChunk(nil, syncwire.CodeEnd, nil, syncwire.TwigsEnd{Reason: syncwire.ReasonByteBudget}.Encode())
	for name, reply := range map[string][]byte{"nothing": nil, "only END": end} {
		empty := &Peer{Name: name, Open: func(context.Context, string, []byte) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(reply)), nil
		}}
		if _, err := testSources(empty).twigs(snap.PivotHash, snap.NextSlot, roots, JoinOptions{TwigBatch: 1}); err == nil || errors.Is(err, ErrJoinRefused) || errors.Is(err, ErrTwigsFault) {
			t.Errorf("%s: %v", name, err)
		}
		src := testSources(empty, snapPeer("next", snap))
		if twigs, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, JoinOptions{TwigBatch: 1}); err != nil || len(twigs) != 1 || src.peers[1] != empty {
			t.Errorf("%s, then the next source: %d twigs, %v", name, len(twigs), err)
		}
	}
}

// An answer may go over the byte budget of its request with its last twig only. The
// twig after that is refused by its length, before its bytes are read.
func TestTwigsAnswerKeepsToTheBudget(t *testing.T) {
	snap := testSnapshot(t, 3*syncwire.TwigSize, false)
	size := func(id int) uint32 {
		b, err := syncwire.TwigChunk{Bits: snap.Twigs[id].Bits, Records: snap.Twigs[id].Records}.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return uint32(len(b))
	}
	var all bytes.Buffer
	req := syncwire.TwigsRequest{PivotHash: syncwire.Hash(snap.PivotHash), TwigCount: 3}
	ServeTwigs(snap, req, func(b []byte) bool { all.Write(b); return true })
	for _, tc := range []struct {
		budget uint32
		ok     bool
	}{{0, true}, {size(0) + size(1), true}, {size(0) + size(1) - 1, false}, {1, false}} {
		req.MaxBytes = tc.budget
		r := bytes.NewReader(all.Bytes())
		chunks, end, err := ReadTwigs(r, req)
		if tc.ok && (err != nil || len(chunks) != 3 || end == nil) || !tc.ok && (!errors.Is(err, ErrTwigsFault) || len(chunks) != 0) {
			t.Errorf("budget %d: %d twigs, %v", tc.budget, len(chunks), err)
		}
		if !tc.ok && r.Len() < 1000 {
			t.Errorf("budget %d: the twig over it was read", tc.budget)
		}
		// What a server sends for that budget is taken.
		var own bytes.Buffer
		ServeTwigs(snap, req, func(b []byte) bool { own.Write(b); return true })
		if chunks, end, err := ReadTwigs(&own, req); err != nil || len(chunks) == 0 || end == nil {
			t.Errorf("budget %d, a server's answer: %d twigs, %v", tc.budget, len(chunks), err)
		}
	}
}
