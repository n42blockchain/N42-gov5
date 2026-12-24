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
	call := func(f func(context.Context) error) error { return f(context.Background()) }
	for name, wrong := range map[string]*Snapshot{
		"more slots in the last twig":  claim(right.NextSlot+1, 6),
		"fewer slots in the last twig": claim(right.NextSlot-1, 6),
		"a full last twig":             claim(6*syncwire.TwigSize, 6),
		"fewer twigs":                  claim(5*syncwire.TwigSize, 5),
		"a count that does not fit":    claim(6*syncwire.TwigSize+1, 6),
	} {
		first, second, third := snapPeer("first", wrong), snapPeer("second", right), snapPeer("third", right)
		src := &sources{peers: []*Peer{first, second, third}, log: log.New()}
		nextSlot, roots, err := src.manifest(call, right.Pivot, right.PivotHash, right.Root, opts)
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
		src = &sources{peers: []*Peer{first}, log: log.New()}
		if _, _, err := src.manifest(call, right.Pivot, right.PivotHash, right.Root, opts); err == nil {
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
	src := &sources{peers: []*Peer{snapPeer("first", &wrong), snapPeer("second", right)}, log: log.New()}
	call := func(f func(context.Context) error) error { return f(context.Background()) }
	twigs, err := src.twigs(call, right.PivotHash, right.NextSlot, roots, JoinOptions{TwigBatch: 3})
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
