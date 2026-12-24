// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package v11

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
)

// The shared vectors on the last twig, written by lib/qmdb
// (TestLastTwigVectorsAreTheTrees) from a tree.
const (
	lastTwigVectorsFile   = "../testdata/qmdb_last_twig_1.json"
	lastTwigVectorsSHA256 = "d81776f3332c0e1d3f927a288cab50563d7753279621e44820abacfbfa17b9b3"
)

type lastTwigCase struct {
	Name      string `json:"name"`
	Verdict   string `json:"verdict"`
	RefusedBy string `json:"refused_by"`
	Control   string `json:"control"`
	Root      string `json:"root"`
	Pages     []struct {
		Payload string `json:"payload"`
		Verdict string `json:"verdict"`
	} `json:"pages"`
	LastTwig string `json:"last_twig"`

	root  types.Hash
	pages []syncwire.ManifestPage
	last  []byte // payload of the chunk
}

type lastTwigJoin struct {
	Name      string   `json:"name"`
	Verdict   string   `json:"verdict"`
	Control   string   `json:"control"`
	Givers    []string `json:"givers"`
	NextSlot  uint64   `json:"next_slot"`
	AskedLast *int     `json:"asked_last"`
	Gov5      struct { // not binding for another client
		Asked      []int `json:"asked"`
		OrderAfter []int `json:"order_after"`
	} `json:"gov5"`
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func readLastTwigVectors(t *testing.T) (map[string]*lastTwigCase, []lastTwigJoin) {
	t.Helper()
	raw, err := os.ReadFile(lastTwigVectorsFile)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != lastTwigVectorsSHA256 {
		t.Fatalf("%s sha256 %x, want %s", lastTwigVectorsFile, sum, lastTwigVectorsSHA256)
	}
	var file struct {
		Schema string          `json:"schema"`
		Cases  []*lastTwigCase `json:"cases"`
		Joins  []lastTwigJoin  `json:"joins"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-state-sync-last-twig-1" || len(file.Cases) != 20 || len(file.Joins) != 3 {
		t.Fatalf("schema %q, %d cases, %d joins", file.Schema, len(file.Cases), len(file.Joins))
	}
	cases := map[string]*lastTwigCase{}
	for _, c := range file.Cases {
		c.root = types.BytesToHash(unhex(t, c.Root))
		for _, p := range c.Pages {
			payload := unhex(t, p.Payload)
			page, err := syncwire.DecodeManifestPage(payload)
			if err != nil || !bytes.Equal(page.Encode(), payload) {
				t.Fatalf("%s: a page does not encode to its bytes again: %v", c.Name, err)
			}
			c.pages = append(c.pages, page)
		}
		if c.LastTwig != "" {
			c.last = unhex(t, c.LastTwig)
			chunk, err := syncwire.DecodeTwigChunk(c.last)
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			if again, err := chunk.Encode(); err != nil || !bytes.Equal(again, c.last) {
				t.Fatalf("%s: the last twig does not encode to its bytes again: %v", c.Name, err)
			}
		}
		if len(c.pages) == 0 || cases[c.Name] != nil {
			t.Fatalf("%q: %d pages, or named twice", c.Name, len(c.pages))
		}
		cases[c.Name] = c
	}
	return cases, file.Joins
}

var errNotInVector = errors.New("the vector has no such reply")

// peer answers with the bytes of the vector and with nothing else.
func (c *lastTwigCase) peer(asked func()) *Peer {
	return &Peer{Name: c.Name, Open: func(_ context.Context, proto string, req []byte) (io.ReadCloser, error) {
		var reply []byte
		switch proto {
		case syncwire.ProtocolQMDBManifest:
			r, err := syncwire.DecodeManifestRequest(req)
			if err != nil {
				return nil, err
			}
			if r.FirstTwig == 0 {
				asked()
			}
			for _, p := range c.pages {
				if p.FirstTwig == r.FirstTwig {
					reply = syncwire.AppendChunk(nil, syncwire.CodeSuccess, nil, p.Encode())
				}
			}
		case syncwire.ProtocolQMDBTwigs:
			r, err := syncwire.DecodeTwigsRequest(req)
			if err != nil {
				return nil, err
			}
			if last := c.pages[0].TwigCount - 1; c.last != nil && r.FirstTwig == last && r.TwigCount == 1 {
				end := syncwire.TwigsEnd{NextTwig: last + 1, NextSlot: c.pages[0].NextSlot, Reason: syncwire.ReasonComplete}
				reply = syncwire.AppendChunk(nil, syncwire.CodeSuccess, nil, c.last)
				reply = syncwire.AppendChunk(reply, syncwire.CodeEnd, nil, end.Encode())
			}
		}
		if reply == nil {
			return nil, errNotInVector
		}
		return io.NopCloser(bytes.NewReader(reply)), nil
	}}
}

func callNow(f func(context.Context) error) error { return f(context.Background()) }

// refusedBy takes the case as a joining node does and names the step that refuses
// it, "" when it is taken.
func (c *lastTwigCase) refusedBy(t *testing.T) string {
	t.Helper()
	first := c.pages[0]
	for i, p := range c.pages {
		err := syncwire.VerifyManifestPage(p, syncwire.Hash(c.root))
		if (err == nil) != (c.Pages[i].Verdict == "taken") {
			t.Errorf("page %d is %s in the vector: %v", i, c.Pages[i].Verdict, err)
		}
	}
	nextSlot, roots, err := manifestFrom(c.peer(func() {}), callNow, first.PivotNumber, types.Hash(first.PivotHash), c.root, JoinOptions{ManifestPage: 4096})
	switch {
	case errors.Is(err, errNotInVector):
		return "no page that ends at twig_count"
	case err != nil && !errors.Is(err, ErrJoinRefused):
		t.Fatal(err)
	case err != nil:
		for _, p := range c.pages {
			if syncwire.VerifyManifestPage(p, syncwire.Hash(c.root)) != nil {
				return "page"
			}
		}
		return "last twig"
	}
	if nextSlot != first.NextSlot || uint64(len(roots)) != first.TwigCount {
		t.Errorf("taken with next_slot %d and %d twigs", nextSlot, len(roots))
	}
	chunk, err := syncwire.DecodeTwigChunk(c.last)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := plainRows([]syncwire.ServedTwig{{ID: chunk.TwigID, Bits: chunk.Bits, Records: chunk.Records}}); err != nil {
		t.Errorf("the plain state of the last twig: %v", err)
	}
	return ""
}

func TestLastTwigVectors(t *testing.T) {
	cases, joins := readLastTwigVectors(t)
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if (c.Verdict == "taken") != (c.RefusedBy == "") || c.Verdict != "taken" && c.Verdict != "refused" {
				t.Fatalf("verdict %q, refused by %q", c.Verdict, c.RefusedBy)
			}
			if got := c.refusedBy(t); got != c.RefusedBy {
				t.Errorf("refused by %q, want %q", got, c.RefusedBy)
			}
			if c.Verdict == "taken" {
				return
			}
			control := cases[c.Control]
			if control == nil || control.Verdict != "taken" || control.root != c.root {
				t.Fatalf("the control %q is not a case of the same state that is taken", c.Control)
			}
			if got := control.refusedBy(t); got != "" {
				t.Errorf("the control %s is refused by %q", c.Control, got)
			}
		})
	}
	for _, j := range joins {
		t.Run(j.Name, func(t *testing.T) {
			var asked []int
			var peers []*Peer
			for i, name := range j.Givers {
				if cases[name] == nil {
					t.Fatalf("no case %q", name)
				}
				peers = append(peers, cases[name].peer(func() { asked = append(asked, i) }))
			}
			src := testSources(slices.Clone(peers)...)
			c := cases[j.Givers[0]]
			nextSlot, roots, err := src.manifest(c.pages[0].PivotNumber, types.Hash(c.pages[0].PivotHash), c.root, JoinOptions{ManifestPage: 4096})
			if j.Verdict != "taken" || err != nil {
				t.Fatalf("verdict %q, got %v", j.Verdict, err)
			}
			if nextSlot != j.NextSlot || uint64(len(roots)) != (j.NextSlot+syncwire.TwigSize-1)/syncwire.TwigSize {
				t.Errorf("next_slot %d with %d twigs, want %d", nextSlot, len(roots), j.NextSlot)
			}
			if !slices.Equal(asked, j.Gov5.Asked) {
				t.Errorf("asked %v, want %v", asked, j.Gov5.Asked)
			}
			var order []int
			for _, p := range src.peers {
				order = append(order, slices.Index(peers, p))
			}
			if (j.AskedLast == nil) != (cases[j.Givers[0]].Verdict == "taken") || j.AskedLast != nil && order[len(order)-1] != *j.AskedLast {
				t.Errorf("the order afterwards is %v, asked last must be %v", order, j.AskedLast)
			}
			if !slices.Equal(order, j.Gov5.OrderAfter) {
				t.Errorf("the order afterwards is %v, want %v", order, j.Gov5.OrderAfter)
			}
		})
	}
}

// A hollow last twig counts against nobody; another record that is refused does.
func TestHollowLastTwigIsNobodysFault(t *testing.T) {
	cases, _ := readLastTwigVectors(t)
	for name, faults := range map[string]int{"hollow-last-twig-of-2048-slots": 0, "next-slot-one-too-high": 1} {
		c := cases[name]
		src := testSources(c.peer(func() {}))
		_, _, err := src.manifest(c.pages[0].PivotNumber, types.Hash(c.pages[0].PivotHash), c.root, JoinOptions{ManifestPage: 4096})
		if errors.Is(err, syncwire.ErrHollowLastTwig) != (faults == 0) || !errors.Is(err, ErrJoinRefused) {
			t.Errorf("%s: %v", name, err)
		}
		if got := src.faults[src.peers[0]]; got != faults {
			t.Errorf("%s: %d faults, want %d", name, got, faults)
		}
	}
}
