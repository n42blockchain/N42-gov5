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
	"testing/synctest"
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
	return &sources{ctx: context.Background(), timeout: time.Minute, slow: time.Minute, peers: peers, faults: map[*Peer]int{}, kept: &kept{}, log: log.New()}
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
	alone := testSources(snapPeer("first", &wrong))
	if _, err := alone.twigs(right.PivotHash, right.NextSlot, roots, JoinOptions{TwigBatch: 3}); err == nil || alone.kept.n != 0 {
		t.Fatalf("%d twigs kept of a refused answer: %v", alone.kept.n, err)
	}
	src := testSources(snapPeer("first", &wrong), snapPeer("second", right))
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

// What was verified before a step failed is there in the next round, for the same
// pivot and for another one with the same twigs.
func TestVerifiedTwigsAreKept(t *testing.T) {
	rootsOf := func(snap *Snapshot) (roots []syncwire.TwigRoots) {
		for i := range snap.Twigs {
			roots = append(roots, snap.Twigs[i].Roots)
		}
		return roots
	}
	snap, later := testSnapshot(t, 5*syncwire.TwigSize+9, false), testSnapshot(t, 6*syncwire.TwigSize+6, false)
	same := 0
	for i := range snap.Twigs {
		if snap.Twigs[i].Roots == later.Twigs[i].Roots {
			same++
		}
	}
	if same != 5 {
		t.Fatalf("%d twigs are the same in both states", same)
	}
	timeout := errors.New("timeout")
	var asked int
	src := testSources(failing(snapPeer("a", snap), &asked, timeout, func(n int) bool { return n == 5 }))
	if _, err := src.twigs(snap.PivotHash, snap.NextSlot, rootsOf(snap), JoinOptions{TwigBatch: 1}); !errors.Is(err, timeout) || src.kept.n != 4 {
		t.Fatalf("%d twigs kept: %v", src.kept.n, err)
	}
	// The next round, for the same pivot: only twigs 4 and 5.
	if twigs, err := src.twigs(snap.PivotHash, snap.NextSlot, rootsOf(snap), JoinOptions{TwigBatch: 1}); err != nil || len(twigs) != 6 || asked != 7 {
		t.Fatalf("%d twigs after %d requests: %v", len(twigs), asked, err)
	}
	// Another pivot: only its last two twigs.
	asked = 0
	src.peers = []*Peer{failing(snapPeer("b", later), &asked, timeout, func(int) bool { return false })}
	twigs, err := src.twigs(later.PivotHash, later.NextSlot, rootsOf(later), JoinOptions{TwigBatch: 1})
	if err != nil || len(twigs) != 7 || asked != 2 {
		t.Fatalf("%d twigs of the later state after %d requests: %v", len(twigs), asked, err)
	}
	for i, tw := range twigs {
		if err := checkTwig(syncwire.TwigChunk{TwigID: tw.ID, Bits: tw.Bits, Records: tw.Records}, later.Twigs[i].Roots, later.NextSlot); err != nil || tw.ID != uint64(i) {
			t.Errorf("twig %d at position %d: %v", tw.ID, i, err)
		}
	}
	// One without a preimage is asked for again after the plain state was refused.
	src.kept.twigs[3].Records = slices.Clone(src.kept.twigs[3].Records)
	src.kept.twigs[3].Records[1] = syncwire.Record{Kind: syncwire.KindLive, Value: []byte{0}}
	src.kept.forgetUnnamed()
	if first, count := src.kept.missing(0, 9); first != 3 || count != 1 || src.kept.n != 6 {
		t.Errorf("missing from %d: %d, %d kept", first, count, src.kept.n)
	}
}

func TestPauseGrows(t *testing.T) {
	first := 15 * time.Second
	pause := first
	for _, want := range []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		if pause = nextPause(pause, first, false); pause != want {
			t.Errorf("pause %s, want %s", pause, want)
		}
	}
	if pause = nextPause(pause, first, true); pause != first {
		t.Errorf("pause %s after a round with new twigs", pause)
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

// slowLine lets every answer of p take this long.
func slowLine(p *Peer, after time.Duration, asked *int) *Peer {
	return &Peer{Name: p.Name, Open: func(ctx context.Context, proto string, raw []byte) (io.ReadCloser, error) {
		*asked++
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(after):
		}
		return p.Open(ctx, proto, raw)
	}}
}

// slowPeer lets every answer of p take this long, with one entry only. A twig comes
// with an END for the byte budget.
func slowPeer(p *Peer, after time.Duration, asked *int) *Peer {
	line := slowLine(p, after, asked)
	return &Peer{Name: p.Name, Open: func(ctx context.Context, proto string, raw []byte) (io.ReadCloser, error) {
		switch proto {
		case syncwire.ProtocolQMDBTwigs:
			req, err := syncwire.DecodeTwigsRequest(raw)
			if err != nil {
				return nil, err
			}
			req.MaxBytes = 1
			raw = req.Encode()
		case syncwire.ProtocolQMDBManifest:
			req, err := syncwire.DecodeManifestRequest(raw)
			if err != nil {
				return nil, err
			}
			req.Count = 1
			raw = req.Encode()
		}
		return line.Open(ctx, proto, raw)
	}}
}

// A source with short or slow answers is asked last, without a fault. When all of
// them are slow with little in them, the step ends and keeps what was fetched.
func TestSlowSourcesDoNotHoldAStep(t *testing.T) {
	synctest.Test(t, testSlowSources) // on a clock of its own: the load of the machine is no part of it
}

func testSlowSources(t *testing.T) {
	snap := testSnapshot(t, 19*syncwire.TwigSize+9, false)
	roots := make([]syncwire.TwigRoots, len(snap.Twigs))
	for i := range roots {
		roots[i] = snap.Twigs[i].Roots
	}
	opts := JoinOptions{TwigBatch: 4, ManifestPage: 4}
	var a, b int

	short := snapPeer("short", snap)
	src := testSources(&Peer{Name: "short", Open: func(ctx context.Context, proto string, raw []byte) (io.ReadCloser, error) {
		r, err := slowPeer(short, 0, &a).Open(ctx, proto, raw)
		if err != nil {
			return nil, err
		}
		reply, err := io.ReadAll(r)
		return io.NopCloser(bytes.NewReader(reply[:len(reply)-3])), err // the END is cut off
	}}, snapPeer("next", snap))
	if twigs, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, opts); err != nil || len(twigs) != 20 || a != 1 || len(src.faults) != 0 {
		t.Errorf("short answers: asked %d times, %d twigs, %d with faults, %v", a, len(twigs), len(src.faults), err)
	}

	a = 0
	src = testSources(slowPeer(snapPeer("slow", snap), 30*time.Second, &a))
	src.slow = 20 * time.Second
	if _, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, opts); err == nil || settled(err) || a != poorAnswers || src.kept.n != poorAnswers {
		t.Errorf("one slow source: asked %d times, %d twigs kept, %v", a, src.kept.n, err)
	}
	// Complete answers are not poor ones, however slow they are.
	a = 0
	src = testSources(slowLine(snapPeer("slow", snap), 25*time.Second, &a))
	src.slow = 20 * time.Second
	if twigs, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, JoinOptions{TwigBatch: 2}); err != nil || len(twigs) != 20 || a != 10 {
		t.Errorf("complete slow answers: asked %d times, %d twigs, %v", a, len(twigs), err)
	}
	// Another one takes over before that.
	a = 0
	src = testSources(slowPeer(snapPeer("slow", snap), 30*time.Second, &a), snapPeer("next", snap))
	src.slow = 20 * time.Second
	if _, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, opts); err != nil || a != 1 {
		t.Errorf("a slow source and another one: asked %d times, %v", a, err)
	}
	// Also when its answers are complete.
	a = 0
	src = testSources(slowLine(snapPeer("slow", snap), 30*time.Second, &a), snapPeer("next", snap))
	src.slow = 20 * time.Second
	if _, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, opts); err != nil || a != 1 || len(src.faults) != 0 {
		t.Errorf("a slow source with complete answers and another one: asked %d times, %v", a, err)
	}
	// Just below the time of a slow one, with one twig and an END for the byte budget.
	a = 0
	src = testSources(slowPeer(snapPeer("nearly slow", snap), 19*time.Second, &a), snapPeer("next", snap))
	src.slow = 20 * time.Second
	if _, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, opts); err != nil || a != 1 || len(src.faults) != 0 {
		t.Errorf("a nearly slow source and another one: asked %d times, %v", a, err)
	}

	// One source has a bounded time for all pages of the manifest.
	a, b = 0, 0
	src = testSources(slowPeer(snapPeer("slow", snap), 30*time.Second, &a), failing(snapPeer("next", snap), &b, nil, func(int) bool { return false }))
	src.timeout = 40 * time.Second
	if _, got, err := src.manifest(snap.Pivot, snap.PivotHash, snap.Root, opts); err != nil || len(got) != 20 || a != 14 || b == 0 {
		t.Errorf("slow pages: asked %d and %d times, %d roots, %v", a, b, len(got), err)
	}
}

// A slow source with enough in its answers isn't asked after those that failed. One
// with little in them is, or it would keep its place before a source that failed once.
func TestSlowSourceComesBeforeOnesThatFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		snap := testSnapshot(t, 39*syncwire.TwigSize+9, false)
		roots := make([]syncwire.TwigRoots, len(snap.Twigs))
		for i := range roots {
			roots[i] = snap.Twigs[i].Roots
		}
		var honest int
		var hung [3]int
		peers := []*Peer{slowLine(snapPeer("slow", snap), 25*time.Second, &honest)}
		for i := range hung {
			peers = append(peers, slowLine(snapPeer("hangs", snap), time.Hour, &hung[i]))
		}
		src := testSources(peers...)
		src.slow = 20 * time.Second
		twigs, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, JoinOptions{TwigBatch: 4})
		if err != nil || len(twigs) != 40 || honest != 10 || hung != [3]int{1, 1, 1} {
			t.Errorf("%d twigs, the slow source asked %d times, the others %v: %v", len(twigs), honest, hung, err)
		}

		little, once := 0, 0
		src = testSources(slowPeer(snapPeer("little", snap), time.Second, &little), failing(snapPeer("once", snap), &once, nil, func(int) bool { return false }))
		src.faults[src.peers[1]] = 1
		if _, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, JoinOptions{TwigBatch: 4}); err != nil || little != 1 || once != 10 {
			t.Errorf("little in the answers: asked %d times, the other one %d: %v", little, once, err)
		}
	})
}

// A step ends when all its sources together stay below the least rate, though no
// single answer is slow. A line of 1 Mbit/s goes on to the end.
func TestStepHasALeastRate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		snap := testSnapshot(t, 39*syncwire.TwigSize+9, false)
		roots := make([]syncwire.TwigRoots, len(snap.Twigs))
		for i := range roots {
			roots[i] = snap.Twigs[i].Roots
		}
		for name, tc := range map[string]struct {
			batch uint32
			asked int
		}{"one twig of four": {4, 32}, "one of one": {1, 32}} { // 32 answers take 608 s
			asked := 0
			src := testSources(slowPeer(snapPeer("a", snap), 19*time.Second, &asked))
			src.slow = 20 * time.Second
			_, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, JoinOptions{TwigBatch: tc.batch})
			if err == nil || settled(err) || asked != tc.asked || src.kept.n != asked {
				t.Errorf("%s: asked %d times, %d twigs kept, %v", name, asked, src.kept.n, err)
			}
		}

		// The answer that ends the time is the last one: everything is there.
		done := testSnapshot(t, 31*syncwire.TwigSize+9, false)
		roots = roots[:0]
		for i := range done.Twigs {
			roots = append(roots, done.Twigs[i].Roots)
		}
		asked := 0
		one := testSources(slowPeer(snapPeer("a", done), 19*time.Second, &asked))
		one.slow = 20 * time.Second
		if twigs, err := one.twigs(done.PivotHash, done.NextSlot, roots, JoinOptions{TwigBatch: 4}); err != nil || len(twigs) != 32 || asked != 32 {
			t.Errorf("the last answer: asked %d times, %d twigs, %v", asked, len(twigs), err)
		}

		// 2.1 GB of twigs, 64 an answer, then 100000 codes.
		src := testSources(snapPeer("a", snap))
		src.slow = 20 * time.Second
		answer := func(size uint64, short bool) {
			t.Helper()
			took := time.Duration(size) * time.Second / 125000 // 1 Mbit/s
			took += time.Second
			time.Sleep(took)
			if err := src.pace(took, size, short, short); err != nil {
				t.Fatal(err)
			}
		}
		for range 504 {
			answer(4_250_000, false)
			answer(70_000, true) // a single one that was missing
		}
		for range 1500 {
			time.Sleep(time.Second)
			if err := src.pace(time.Second, codeSize(make([][]byte, 256)), false, false); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func TestHoldIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		more  bool
		other bool
		want  int // rounds
	}{
		{"no progress", false, false, heldRounds},
		{"progress, no other pivot", true, false, 100},
		{"progress, another pivot", true, true, heldRounds},
	} {
		var h hold
		n := 1
		for n < 100 && h.on(tc.more, tc.other) {
			n++
		}
		if n != tc.want {
			t.Errorf("%s: %d rounds, want %d", tc.name, n, tc.want)
		}
	}
	if (JoinOptions{}).progress(63) || !(JoinOptions{}).progress(64) || (JoinOptions{Progress: 2}).progress(1) {
		t.Error("a round counts as progress from another number of twigs")
	}
}

// A pivot far below the newest on offer costs nothing of what was fetched before it.
func TestFarPivotKeepsTheTwigs(t *testing.T) {
	old, now := testSnapshot(t, 5*syncwire.TwigSize+9, false), testSnapshot(t, 6*syncwire.TwigSize+6, false)
	var asked int
	src := testSources()
	fetch := func(snap *Snapshot, far bool, want int) {
		t.Helper()
		asked, src.far = 0, far
		src.peers = []*Peer{failing(snapPeer("a", snap), &asked, nil, func(int) bool { return false })}
		roots := make([]syncwire.TwigRoots, len(snap.Twigs))
		for i := range roots {
			roots[i] = snap.Twigs[i].Roots
		}
		twigs, err := src.twigs(snap.PivotHash, snap.NextSlot, roots, JoinOptions{TwigBatch: 1})
		if err != nil || len(twigs) != len(roots) || asked != want {
			t.Fatalf("%d twigs of %d after %d requests, want %d: %v", len(twigs), len(roots), asked, want, err)
		}
		for i, tw := range twigs {
			if tw.Roots != roots[i] {
				t.Errorf("twig %d has other roots", i)
			}
		}
	}
	fetch(now, false, 7)
	fetch(old, true, 1) // five twigs are the same in both
	fetch(old, true, 0)
	fetch(now, false, 0)
	if src.kept.aside != nil {
		t.Error("twigs are still aside")
	}
	fetch(old, false, 1)
	fetch(now, false, 2) // not far: only one state is kept

	// One without a preimage is let go among the twigs put aside too.
	fetch(old, true, 1)
	aside := src.kept.aside
	aside.twigs[3].Records = slices.Clone(aside.twigs[3].Records)
	aside.twigs[3].Records[1] = syncwire.Record{Kind: syncwire.KindLive, Value: []byte{0}}
	src.kept.forgetUnnamed()
	if first, count := aside.missing(0, 9); first != 3 || count != 1 || aside.n != 6 || src.kept.n != 6 {
		t.Errorf("missing aside from %d: %d, %d kept there, %d for the pivot", first, count, aside.n, src.kept.n)
	}
}
