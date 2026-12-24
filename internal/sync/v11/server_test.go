// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package v11

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/lib/qmdb"
)

// testSnapshot builds a tree of n appended keys (every third deleted; with
// hollow, the whole first twig dead) and its snapshot at pivot 7.
func testSnapshot(t testing.TB, n int, hollow bool) *Snapshot {
	t.Helper()
	tree := qmdb.New()
	preimages := map[syncwire.Hash][]byte{}
	key := func(i int) qmdb.Hash {
		pre := []byte(fmt.Sprintf("account %012d", i))
		h := syncwire.KeyHash(pre)
		preimages[h] = pre
		return qmdb.Hash(h)
	}
	for i := 0; i < n; i++ {
		tree.Set(key(i), []byte(fmt.Sprintf("v%d", i)))
	}
	for i := 0; i < n; i += 3 {
		tree.Delete(key(i))
	}
	if hollow {
		for i := 0; i < syncwire.TwigSize && i < n; i++ {
			tree.Delete(key(i))
		}
	}
	var buf bytes.Buffer
	md := qmdb.PortableSnapshotMetadata{ChainID: 1144, BlockNumber: 7, BlockHash: qmdb.Hash{7}, Root: tree.Root(), NextSlot: tree.NextSlot()}
	if _, err := qmdb.WritePortableSnapshotTombstone(&buf, md, tree, nil); err != nil {
		t.Fatal(err)
	}
	h, twigs, err := syncwire.TwigsFromPortable(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	for i := range twigs {
		for j := range twigs[i].Records {
			if r := &twigs[i].Records[j]; r.Kind == syncwire.KindLive {
				r.Kind, r.Preimage = syncwire.KindLiveP, preimages[r.KeyHash]
			}
		}
	}
	return NewSnapshot(h.BlockNumber, types.Hash(h.BlockHash), types.Hash(h.Root), h.NextSlot, twigs)
}

func readManifest(t *testing.T, snap *Snapshot, req syncwire.ManifestRequest) (syncwire.ManifestPage, error) {
	t.Helper()
	payload, code, msg := ServeManifest(snap, req)
	if code != syncwire.CodeSuccess {
		return syncwire.ManifestPage{}, &syncwire.CodeError{Code: code, Msg: msg}
	}
	return syncwire.DecodeManifestPage(payload)
}

func TestManifestPagesVerifyAtTheEdges(t *testing.T) {
	for _, n := range []int{1, syncwire.TwigSize + 1, 2*syncwire.TwigSize + 5, 4*syncwire.TwigSize + 9} {
		snap := testSnapshot(t, n, false)
		total := snap.TwigCount()
		for first := uint64(0); first < total; first++ {
			for count := uint32(1); uint64(count) <= total-first+1; count++ {
				page, err := readManifest(t, snap, syncwire.ManifestRequest{PivotHash: snap.PivotHash, FirstTwig: first, Count: count})
				if err != nil {
					t.Fatal(err)
				}
				if err := syncwire.VerifyManifestPage(page, snap.Root); err != nil {
					t.Fatalf("n=%d first=%d count=%d: %v", n, first, count, err)
				}
				// The wrong root (a pivot that is not the anchored one) fails.
				if syncwire.VerifyManifestPage(page, types.Hash{1}) == nil {
					t.Fatal("page verified against a wrong root")
				}
			}
		}
		if _, err := readManifest(t, snap, syncwire.ManifestRequest{PivotHash: snap.PivotHash, FirstTwig: total, Count: 1}); err == nil {
			t.Fatal("out-of-range manifest page served")
		}
	}
	if _, err := readManifest(t, nil, syncwire.ManifestRequest{Count: 1}); err == nil {
		t.Fatal("manifest for an unknown pivot served")
	}
}

func readTwigs(t *testing.T, snap *Snapshot, req syncwire.TwigsRequest) ([]syncwire.TwigChunk, *syncwire.TwigsEnd, error) {
	t.Helper()
	var buf bytes.Buffer
	ServeTwigs(snap, req, func(b []byte) bool { buf.Write(b); return true })
	var chunks []syncwire.TwigChunk
	for {
		c, err := syncwire.ReadChunk(&buf, false, syncwire.MaxTwigChunkPayload)
		if errors.Is(err, io.EOF) {
			return chunks, nil, nil
		}
		if err != nil {
			return chunks, nil, err
		}
		switch c.Code {
		case syncwire.CodeSuccess:
			tc, err := syncwire.DecodeTwigChunk(c.Payload)
			if err != nil {
				return chunks, nil, err
			}
			chunks = append(chunks, tc)
		case syncwire.CodeEnd:
			e, err := syncwire.DecodeTwigsEnd(c.Payload)
			return chunks, &e, err
		default:
			return chunks, nil, &syncwire.CodeError{Code: c.Code, Msg: string(c.Payload)}
		}
	}
}

func TestTwigsServeVerify(t *testing.T) {
	snap := testSnapshot(t, 3*syncwire.TwigSize+17, true)
	chunks, end, err := readTwigs(t, snap, syncwire.TwigsRequest{PivotHash: snap.PivotHash, TwigCount: 256})
	if err != nil || end == nil {
		t.Fatal(err)
	}
	if len(chunks) != 4 || end.Reason != syncwire.ReasonNotAvailable || end.NextTwig != 4 || end.NextSlot != snap.NextSlot {
		t.Fatalf("%d chunks, END %+v", len(chunks), end)
	}
	if chunks[0].Records[0].Kind != syncwire.KindHollow {
		t.Fatal("first twig is not hollow")
	}
	for _, c := range chunks {
		if err := syncwire.VerifyTwig(c, snap.Twigs[c.TwigID].Roots, snap.NextSlot); err != nil {
			t.Fatal(err)
		}
	}
	// Byte budget: one twig per reply when the budget is below two.
	chunks, end, _ = readTwigs(t, snap, syncwire.TwigsRequest{PivotHash: snap.PivotHash, FirstTwig: 1, TwigCount: 3, MaxBytes: 1})
	if len(chunks) != 1 || end.Reason != syncwire.ReasonByteBudget || end.NextTwig != 2 {
		t.Fatalf("budget: %d chunks END %+v", len(chunks), end)
	}
	// BITS_ONLY: bits without records.
	chunks, end, _ = readTwigs(t, snap, syncwire.TwigsRequest{PivotHash: snap.PivotHash, FirstTwig: 1, TwigCount: 2, Flags: syncwire.FlagBitsOnly})
	if len(chunks) != 2 || len(chunks[0].Records) != 0 || end.Reason != syncwire.ReasonComplete {
		t.Fatalf("bits only: %d chunks END %+v", len(chunks), end)
	}
	// Out of range and unknown pivot.
	if _, _, err := readTwigs(t, snap, syncwire.TwigsRequest{PivotHash: snap.PivotHash, FirstTwig: 4, TwigCount: 1}); err == nil {
		t.Fatal("twig past the end served")
	}
	if _, _, err := readTwigs(t, nil, syncwire.TwigsRequest{TwigCount: 1}); err == nil {
		t.Fatal("twigs of an unknown pivot served")
	}
}

// A twig with a wrong leaf, a flipped tag or forged bits fails verification.
func TestTwigTampering(t *testing.T) {
	snap := testSnapshot(t, syncwire.TwigSize+40, false)
	chunks, _, err := readTwigs(t, snap, syncwire.TwigsRequest{PivotHash: snap.PivotHash, FirstTwig: 1, TwigCount: 1})
	if err != nil {
		t.Fatal(err)
	}
	want := snap.Twigs[1].Roots
	c := chunks[0]
	var live, dead int = -1, -1
	for i, r := range c.Records {
		if r.Kind == syncwire.KindLiveP && live < 0 {
			live = i
		}
		if r.Kind == syncwire.KindDead && dead < 0 {
			dead = i
		}
	}
	wrongValue := c
	wrongValue.Records = append([]syncwire.Record(nil), c.Records...)
	wrongValue.Records[live].Value = []byte("forged")
	if syncwire.VerifyTwig(wrongValue, want, snap.NextSlot) == nil {
		t.Fatal("wrong value verified")
	}
	wrongTag := c
	wrongTag.Records = append([]syncwire.Record(nil), c.Records...)
	wrongTag.Records[dead] = syncwire.Record{Kind: syncwire.KindLive, Value: []byte("x")}
	if syncwire.VerifyTwig(wrongTag, want, snap.NextSlot) == nil {
		t.Fatal("dead slot tagged live verified")
	}
	wrongBits := c
	wrongBits.Bits[0] ^= 1
	if syncwire.VerifyTwig(wrongBits, want, snap.NextSlot) == nil {
		t.Fatal("forged bits verified")
	}
}

func TestCodeServe(t *testing.T) {
	code := []byte{0x60, 0x00}
	have := syncwire.Hash{1}
	var buf bytes.Buffer
	ServeCode(func(h syncwire.Hash) []byte {
		if h == have {
			return code
		}
		return nil
	}, []syncwire.Hash{have, {2}}, func(b []byte) bool { buf.Write(b); return true })
	c, err := syncwire.ReadChunk(&buf, false, syncwire.MaxCodeBytes)
	if err != nil || c.Code != 0 || !bytes.Equal(c.Payload, code) {
		t.Fatalf("hit: %v %x", err, c.Payload)
	}
	c, err = syncwire.ReadChunk(&buf, false, syncwire.MaxCodeBytes)
	if err != nil || c.Code != syncwire.CodeResourceUnavailable {
		t.Fatalf("miss: %v %d", err, c.Code)
	}
}

// A build that failed counts for the least time between two builds, and the older
// snapshot is let go before a build starts.
func TestRefreshKeepsItsDistance(t *testing.T) {
	s := &Server{RefreshBlocks: 10, BuildGap: time.Hour, builds: func(context.Context) error { return errors.New("no state") }}
	older, newer := &Snapshot{Pivot: 1, PivotHash: types.Hash{1}}, &Snapshot{Pivot: 5, PivotHash: types.Hash{5}}
	s.Publish(older)
	s.Publish(newer)
	idle := func() bool { s.mu.Lock(); defer s.mu.Unlock(); return !s.building && !s.builtAt.IsZero() }

	s.MaybeRefresh(context.Background(), 14) // not far enough
	if s.Lookup(syncwire.Hash{1}) == nil || idle() {
		t.Fatal("a build started below the refresh distance")
	}
	s.MaybeRefresh(context.Background(), 15)
	if s.Lookup(syncwire.Hash{1}) != nil || s.Lookup(syncwire.Hash{5}) == nil {
		t.Fatal("a build must let go of the older snapshot and keep the current one")
	}
	for !idle() {
		time.Sleep(time.Millisecond)
	}
	s.mu.Lock()
	first := s.builtAt
	s.mu.Unlock()
	again := func() bool {
		s.MaybeRefresh(context.Background(), 1000)
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.building || !s.builtAt.Equal(first)
	}
	if again() {
		t.Fatal("a second build right after the failed one")
	}
	s.mu.Lock()
	s.builtAt = first.Add(-2 * time.Hour)
	first = s.builtAt
	s.mu.Unlock()
	if !again() {
		t.Fatal("no build after the least time")
	}
}

// While there is nothing to serve, a failed build is followed by the next one after
// FailGap.
func TestFailedBuildIsTriedAgainSoon(t *testing.T) {
	built := make(chan struct{}, 9)
	s := &Server{RefreshBlocks: 10, BuildGap: time.Hour, FailGap: time.Minute,
		builds: func(context.Context) error { built <- struct{}{}; return errors.New("no state") }}
	startsAfter := func(past time.Duration) bool {
		t.Helper()
		s.mu.Lock()
		s.builtAt = time.Now().Add(-past)
		s.mu.Unlock()
		s.MaybeRefresh(context.Background(), 1000)
		s.mu.Lock()
		started := s.building || time.Since(s.builtAt) < past/2
		s.mu.Unlock()
		if started {
			<-built
			for busy := true; busy; time.Sleep(time.Millisecond) {
				s.mu.Lock()
				busy = s.building
				s.mu.Unlock()
			}
		}
		return started
	}
	if !startsAfter(2 * time.Hour) {
		t.Fatal("no first build")
	}
	if startsAfter(30 * time.Second) {
		t.Error("a build within FailGap of the failed one")
	}
	if !startsAfter(2 * time.Minute) {
		t.Error("no build after FailGap while there is nothing to serve")
	}
	s.Publish(&Snapshot{Pivot: 1})
	if startsAfter(2 * time.Minute) {
		t.Error("a build within BuildGap although a snapshot is served")
	}
}

// A build waits for the readers of the snapshot it lets go, so that at most two
// copies exist with its own; readers of the current one don't hold it up.
func TestBuildWaitsForReaders(t *testing.T) {
	var most int
	built := make(chan struct{}, 9)
	s := &Server{RefreshBlocks: 10}
	s.builds = func(context.Context) error {
		most = max(most, s.Copies()+1)
		s.Publish(&Snapshot{Pivot: 1000, PivotHash: types.Hash{9}})
		built <- struct{}{}
		return nil
	}
	s.Publish(&Snapshot{Pivot: 1, PivotHash: types.Hash{1}})
	s.Publish(&Snapshot{Pivot: 5, PivotHash: types.Hash{5}})
	_, releaseCur := s.Acquire(syncwire.Hash{5})
	old, release1 := s.Acquire(syncwire.Hash{1})
	_, release2 := s.Acquire(syncwire.Hash{1})
	if old == nil || s.Copies() != 2 {
		t.Fatalf("%d copies", s.Copies())
	}
	building := func() bool {
		s.MaybeRefresh(context.Background(), 100)
		select {
		case <-built:
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}
	if building() {
		t.Error("a build started with two readers on the older snapshot")
	}
	if snap, _ := s.Acquire(syncwire.Hash{1}); snap != nil {
		t.Error("a new reader got the snapshot that was let go")
	}
	release1()
	if building() {
		t.Error("a build started with one reader on the older snapshot")
	}
	release2()
	if !building() {
		t.Error("no build after the last reader")
	}
	releaseCur()
	if most > 2 || s.Copies() != 2 {
		t.Errorf("up to %d copies during a build, %d after it", most, s.Copies())
	}
}

// What the padding check leaves open, the records of the last twig settle: a slot
// that was never appended has a zero leaf, and a hollow record shows no slots.
func TestLastTwigSettlesNextSlot(t *testing.T) {
	last := func(snap *Snapshot) syncwire.TwigChunk {
		id := snap.TwigCount() - 1
		chunks, _, err := readTwigs(t, snap, syncwire.TwigsRequest{PivotHash: snap.PivotHash, FirstTwig: id, TwigCount: 1, FromSlot: id * syncwire.TwigSize})
		if err != nil || len(chunks) != 1 {
			t.Fatalf("last twig: %d chunks, %v", len(chunks), err)
		}
		return chunks[0]
	}
	snap := testSnapshot(t, syncwire.TwigSize+40, false)
	want, c := snap.Twigs[1].Roots, last(snap)
	if err := syncwire.VerifyTwig(c, want, snap.NextSlot); err != nil {
		t.Fatal(err)
	}
	more := c
	more.Records = append(append([]syncwire.Record(nil), c.Records...), syncwire.Record{Kind: syncwire.KindDead})
	if syncwire.VerifyTwig(more, want, snap.NextSlot+1) == nil {
		t.Error("next_slot one too high taken with a DEAD zero leaf")
	}
	fewer := c
	fewer.Records = c.Records[:len(c.Records)-1]
	if syncwire.VerifyTwig(fewer, want, snap.NextSlot-1) == nil {
		t.Error("next_slot one too low taken")
	}

	// 40 slots, all dead: claimed as a full twig with one hollow record.
	tree := qmdb.New()
	for i := range 40 {
		tree.Set(qmdb.Hash{byte(i + 1)}, []byte{1})
	}
	for i := range 40 {
		tree.Delete(qmdb.Hash{byte(i + 1)})
	}
	dead := deadSnapshot(t, tree)
	leafRoot := dead.Twigs[0].Roots.LeafRoot
	hollow := syncwire.TwigChunk{Records: []syncwire.Record{{Kind: syncwire.KindHollow, LeafRoot: leafRoot}}}
	if err := syncwire.VerifyTwig(last(dead), dead.Twigs[0].Roots, 40); err != nil {
		t.Fatal(err)
	}
	if syncwire.VerifyTwig(hollow, dead.Twigs[0].Roots, syncwire.TwigSize) == nil {
		t.Error("a hollow last twig taken as proof of a full one")
	}
	if err := syncwire.VerifyTwig(hollow, dead.Twigs[0].Roots, syncwire.TwigSize+1); err != nil {
		t.Errorf("a hollow twig below the last one refused: %v", err)
	}
	if tree.LastTwigDead() {
		t.Error("40 slots are not a full twig")
	}
}

func deadSnapshot(t *testing.T, tree *qmdb.Tree) *Snapshot {
	t.Helper()
	var buf bytes.Buffer
	md := qmdb.PortableSnapshotMetadata{ChainID: 1144, BlockNumber: 7, BlockHash: qmdb.Hash{7}, Root: tree.Root(), NextSlot: tree.NextSlot()}
	if _, err := qmdb.WritePortableSnapshotTombstone(&buf, md, tree, nil); err != nil {
		t.Fatal(err)
	}
	h, twigs, err := syncwire.TwigsFromPortable(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return NewSnapshot(h.BlockNumber, types.Hash(h.BlockHash), types.Hash(h.Root), h.NextSlot, twigs)
}
