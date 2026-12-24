// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package qmdb

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"lukechampine.com/blake3"
)

// The shared state-sync vectors on twig_count, next_slot and the records of the
// last twig (N42-SYNC-SPEC 5.3.3 and 5.3.4 with the addenda of 2026-12-24).
// Roots, proof nodes, leaves and bits are read out of a Tree, and the wire bytes
// are written here from the text of the spec: nothing comes from
// internal/sync/syncwire, whose verifier reads the file (internal/sync/v11,
// TestLastTwigVectors). N42_UPDATE_LAST_TWIG_VECTORS=1 rewrites it.
const (
	lastTwigVectorsFile   = "../../internal/sync/testdata/qmdb_last_twig_1.json"
	lastTwigVectorsUpdate = "N42_UPDATE_LAST_TWIG_VECTORS"
)

type ltPage struct {
	Payload string `json:"payload"`
	Verdict string `json:"verdict"`
}

type ltCase struct {
	Name      string   `json:"name"`
	Verdict   string   `json:"verdict"`
	Reason    string   `json:"reason"`
	RefusedBy string   `json:"refused_by,omitempty"`
	Control   string   `json:"control,omitempty"`
	PutRight  string   `json:"put_right,omitempty"`
	Root      string   `json:"root"`
	WrittenTo uint64   `json:"slots_written"`
	Pages     []ltPage `json:"pages"`
	LastTwig  string   `json:"last_twig,omitempty"`
}

type ltJoin struct {
	Name     string   `json:"name"`
	Verdict  string   `json:"verdict"`
	Reason   string   `json:"reason"`
	Control  string   `json:"control,omitempty"`
	Givers   []string `json:"givers"`
	NextSlot uint64   `json:"next_slot"`
	Last     *int     `json:"asked_last,omitempty"`
	Gov5     ltOrder  `json:"gov5"`
}

// ltOrder is what this client does and the spec leaves open.
type ltOrder struct {
	Asked      []int `json:"asked"`
	OrderAfter []int `json:"order_after"`
}

type ltFile struct {
	Schema string   `json:"schema"`
	Rule   []string `json:"rule"`
	Format []string `json:"format"`
	Cases  []ltCase `json:"cases"`
	Joins  []ltJoin `json:"joins"`
}

// ltState is a tree with the preimage of every key it was given.
type ltState struct {
	t     *Tree
	pre   map[Hash][]byte
	pivot byte
}

func ltAddress(i int) []byte { return []byte(fmt.Sprintf("vector account %05d", i)) }

func ltKey(pre []byte) Hash { return Hash(blake3.Sum256(pre)) }

// newLTState writes one account a slot (nonce slot+1, so the value is 01 and the
// nonce as a varint) and deletes those that dead names.
func newLTState(pivot byte, slots int, dead func(slot int) bool) *ltState {
	s := &ltState{t: New(), pre: map[Hash][]byte{}, pivot: pivot}
	for i := range slots {
		s.set(ltAddress(i), binary.AppendUvarint([]byte{1}, uint64(i+1)))
	}
	for i := range slots {
		if dead(i) {
			s.t.Delete(ltKey(ltAddress(i)))
		}
	}
	s.t.Root()
	return s
}

func (s *ltState) set(pre, value []byte) {
	s.pre[ltKey(pre)] = pre
	s.t.Set(ltKey(pre), value)
}

func (s *ltState) root() string {
	r := s.t.Root()
	return hex.EncodeToString(r[:])
}

// proof lists the nodes of the upper tree beside twigs [first, first+n), from the
// leaves up and left before right, as they stand in the tree.
func (s *ltState) proof(first, n int) (out []Hash) {
	for lo, hi := s.t.upCap+first, s.t.upCap+first+n-1; lo > 1; lo, hi = lo/2, hi/2 {
		if lo%2 == 1 {
			out = append(out, s.t.upper[lo-1])
		}
		if hi%2 == 0 {
			out = append(out, s.t.upper[hi+1])
		}
	}
	return out
}

// page is a ManifestPage of twigs [first, first+n) that names nextSlot and the
// twig count that follows from it. A twig the tree doesn't have goes in as one
// without a written slot.
func (s *ltState) page(nextSlot uint64, first, n int, proof []Hash) string {
	le := binary.LittleEndian
	root := s.t.Root()
	b := le.AppendUint64(nil, uint64(s.pivot))
	b = append(b, bytes.Repeat([]byte{s.pivot}, 32)...)
	b = append(b, root[:]...)
	b = le.AppendUint64(b, nextSlot)
	b = le.AppendUint64(b, (nextSlot+TwigSize-1)/TwigSize)
	b = le.AppendUint64(b, uint64(first))
	b = le.AppendUint32(b, uint32(n))
	for id := first; id < first+n; id++ {
		tw := newBareTwig()
		if id < len(s.t.twigs) {
			tw = s.t.twigs[id]
		}
		b = append(b, tw.leafRoot[:]...)
		b = append(b, tw.bitsRoot[:]...)
	}
	b = le.AppendUint32(b, uint32(len(proof)))
	for _, h := range proof {
		b = append(b, h[:]...)
	}
	return hex.EncodeToString(b)
}

func ltDead(leaf Hash) []byte { return append([]byte{2}, leaf[:]...) }

func ltLive(key Hash, value []byte) []byte {
	b := append([]byte{1}, key[:]...)
	return append(binary.LittleEndian.AppendUint32(b, uint32(len(value))), value...)
}

func ltHollow(leafRoot Hash) []byte {
	return append(binary.LittleEndian.AppendUint16([]byte{3}, TwigSize), leafRoot[:]...)
}

// records are those of the last twig, one a written slot: DEAD, LIVE_P, or LIVE
// for an account with the value 00.
func (s *ltState) records(t *testing.T) (out [][]byte) {
	t.Helper()
	id := len(s.t.twigs) - 1
	for slot := uint64(id) * TwigSize; slot < s.t.NextSlot(); slot++ {
		tw, local := s.t.twigs[id], slot%TwigSize
		if !tw.bit(local) {
			out = append(out, ltDead(tw.leaf(local)))
			continue
		}
		e, ok := s.t.entryAt(slot)
		if !ok {
			t.Fatalf("slot %d has no entry", slot)
		}
		if bytes.Equal(e.value, []byte{0}) {
			out = append(out, ltLive(e.keyHash, e.value))
			continue
		}
		pre := s.pre[e.keyHash]
		b := append([]byte{4, byte(len(pre))}, pre...)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(e.value)))
		out = append(out, append(b, e.value...))
	}
	return out
}

// chunk is a TwigChunk of the last twig with these records.
func (s *ltState) chunk(records [][]byte) string {
	id := len(s.t.twigs) - 1
	b := binary.LittleEndian.AppendUint64(nil, uint64(id))
	b = append(b, s.t.twigs[id].bits[:]...)
	b = binary.LittleEndian.AppendUint32(b, uint32(len(records)))
	return hex.EncodeToString(append(b, bytes.Join(records, nil)...))
}

func lastTwigVectors(t *testing.T) ltFile {
	const taken, refused = "taken", "refused"
	page := func(verdict, payload string) ltPage { return ltPage{Payload: payload, Verdict: verdict} }
	var cases []ltCase
	add := func(s *ltState, c ltCase) {
		c.Root, c.WrittenTo = s.root(), s.t.NextSlot()
		cases = append(cases, c)
	}

	// Six twigs, one live slot in each of the first five; the last has 9 slots, of
	// which 2, 5 and 8 are dead.
	six := newLTState(6, 5*TwigSize+9, func(i int) bool {
		if i < 5*TwigSize {
			return i%TwigSize != 7
		}
		return i%TwigSize%3 == 2
	})
	n6, rec6 := six.t.NextSlot(), six.records(t)
	last6 := six.chunk(rec6)
	add(six, ltCase{Name: "six-twigs", Verdict: taken,
		Reason: "One page with all six twigs; the 9 records of the last twig fold to its leaf root.",
		Pages:  []ltPage{page(taken, six.page(n6, 0, 6, six.proof(0, 6)))}, LastTwig: last6})
	add(six, ltCase{Name: "six-twigs-in-pages-5-and-1", Verdict: taken,
		Reason: "The first page holds the root of twig 5 as a proof node, which is right for a count of 6.",
		Pages: []ltPage{page(taken, six.page(n6, 0, 5, six.proof(0, 5))),
			page(taken, six.page(n6, 5, 1, six.proof(5, 1)))}, LastTwig: last6})
	add(six, ltCase{Name: "six-twigs-in-pages-4-and-2", Verdict: taken,
		Reason: "The second page ends at the twig count and settles it.",
		Pages: []ltPage{page(taken, six.page(n6, 0, 4, six.proof(0, 4))),
			page(taken, six.page(n6, 4, 2, six.proof(4, 2)))}, LastTwig: last6})
	add(six, ltCase{Name: "six-twigs-claimed-as-five", Verdict: refused, RefusedBy: "page",
		Reason:  "The proof node over twig 5 lies at the twig count and is not padding.",
		Control: "six-twigs-in-pages-5-and-1", PutRight: "next_slot and twig_count; then the page of twig 5 follows",
		Pages: []ltPage{page(refused, six.page(5*TwigSize, 0, 5, six.proof(0, 5)))}})
	add(six, ltCase{Name: "six-twigs-claimed-as-five-by-pages-0-to-3-alone", Verdict: refused, RefusedBy: "no page that ends at twig_count",
		Reason:  "The page folds, since its one proof node also spans twig 4, but it does not show that twig 4 is the last.",
		Control: "six-twigs-in-pages-4-and-2", PutRight: "next_slot and twig_count; then the page of twigs 4 and 5 follows",
		Pages: []ltPage{page(taken, six.page(5*TwigSize, 0, 4, six.proof(0, 4)))}})
	add(six, ltCase{Name: "six-twigs-claimed-as-five-in-pages-4-and-1", Verdict: refused, RefusedBy: "page",
		Reason:  "The second page has the root of twig 5 as a proof node where padding belongs.",
		Control: "six-twigs-in-pages-4-and-2", PutRight: "next_slot and twig_count in both pages, and twig 5 in the second",
		Pages: []ltPage{page(taken, six.page(5*TwigSize, 0, 4, six.proof(0, 4))),
			page(refused, six.page(5*TwigSize, 4, 1, six.proof(4, 1)))}})
	add(six, ltCase{Name: "six-twigs-claimed-as-seven", Verdict: refused, RefusedBy: "page",
		Reason:  "A twig without a written slot has a root other than padding, so the page does not fold to the root.",
		Control: "six-twigs", PutRight: "next_slot, twig_count and the seventh entry",
		Pages: []ltPage{page(refused, six.page(6*TwigSize+1, 0, 7, six.proof(0, 7)))}})
	add(six, ltCase{Name: "six-twigs-claimed-as-seven-by-pages-0-to-5-alone", Verdict: refused, RefusedBy: "no page that ends at twig_count",
		Reason:  "The page folds, since its one proof node also spans twig 6, but no page shows a twig 6.",
		Control: "six-twigs", PutRight: "next_slot and twig_count",
		Pages: []ltPage{page(taken, six.page(6*TwigSize+1, 0, 6, six.proof(0, 6)))}})

	// The slot count inside the last twig: the page is right in all but next_slot.
	add(six, ltCase{Name: "next-slot-one-too-high", Verdict: refused, RefusedBy: "last twig",
		Reason:  "The record of the slot too many is DEAD with a zero leaf hash, which no written slot has.",
		Control: "six-twigs", PutRight: "next_slot and the record too many",
		Pages:    []ltPage{page(taken, six.page(n6+1, 0, 6, six.proof(0, 6)))},
		LastTwig: six.chunk(append(append([][]byte(nil), rec6...), ltDead(Hash{})))})
	add(six, ltCase{Name: "next-slot-one-too-low", Verdict: refused, RefusedBy: "last twig",
		Reason:  "Without the record of the last slot, which is dead, the records do not fold to the leaf root.",
		Control: "six-twigs", PutRight: "next_slot and the missing record",
		Pages:    []ltPage{page(taken, six.page(n6-1, 0, 6, six.proof(0, 6)))},
		LastTwig: six.chunk(rec6[:len(rec6)-1])})

	// Four twigs: the upper tree has no padding.
	four := newLTState(4, 3*TwigSize+5, func(i int) bool { return i%TwigSize%2 == 0 })
	n4, last4 := four.t.NextSlot(), four.chunk(four.records(t))
	add(four, ltCase{Name: "four-twigs", Verdict: taken,
		Reason: "The twig count is a power of two: the page has all leaves of the upper tree and no proof node.",
		Pages:  []ltPage{page(taken, four.page(n4, 0, 4, four.proof(0, 4)))}, LastTwig: last4})
	add(four, ltCase{Name: "four-twigs-in-pages-3-and-1", Verdict: taken,
		Reason: "The first page holds the root of twig 3 as a proof node, which is right for a count of 4.",
		Pages: []ltPage{page(taken, four.page(n4, 0, 3, four.proof(0, 3))),
			page(taken, four.page(n4, 3, 1, four.proof(3, 1)))}, LastTwig: last4})
	add(four, ltCase{Name: "four-twigs-claimed-as-three", Verdict: refused, RefusedBy: "page",
		Reason:  "The proof node over twig 3 lies at the twig count and is not padding.",
		Control: "four-twigs-in-pages-3-and-1", PutRight: "next_slot and twig_count; then the page of twig 3 follows",
		Pages: []ltPage{page(refused, four.page(3*TwigSize, 0, 3, four.proof(0, 3)))}})
	add(four, ltCase{Name: "four-twigs-claimed-as-five", Verdict: refused, RefusedBy: "page",
		Reason:  "A count of 5 doubles the width of the upper tree, and the page does not fold to the root.",
		Control: "four-twigs", PutRight: "next_slot, twig_count and the proof node of the wider tree",
		Pages: []ltPage{page(refused, four.page(4*TwigSize+1, 0, 4, []Hash{nullLevel[2]}))}})

	// A last twig without a live slot, partly and wholly written.
	const deadHollow = "HOLLOW for the last twig is not taken: one record shows no slots. An honest server can send it, so another pivot is asked for and nobody is charged."
	some := newLTState(2, TwigSize+40, func(i int) bool { return i >= TwigSize || i%5 == 0 })
	add(some, ltCase{Name: "dead-last-twig-of-40-slots", Verdict: taken,
		Reason: "40 DEAD records fold to the leaf root with zero leaves behind them.",
		Pages:  []ltPage{page(taken, some.page(some.t.NextSlot(), 0, 2, some.proof(0, 2)))}, LastTwig: some.chunk(some.records(t))})
	add(some, ltCase{Name: "hollow-last-twig-of-40-slots", Verdict: refused, RefusedBy: "last twig",
		Reason:  deadHollow + " Here 2048 slots are claimed and 40 were written, which a receiver cannot see.",
		Control: "dead-last-twig-of-40-slots", PutRight: "next_slot, and a record for each slot",
		Pages:    []ltPage{page(taken, some.page(2*TwigSize, 0, 2, some.proof(0, 2)))},
		LastTwig: some.chunk([][]byte{ltHollow(some.t.twigs[1].leafRoot)})})
	full := newLTState(3, 2*TwigSize, func(i int) bool { return i >= TwigSize || i%5 == 0 })
	pageFull := page(taken, full.page(full.t.NextSlot(), 0, 2, full.proof(0, 2)))
	add(full, ltCase{Name: "dead-last-twig-of-2048-slots", Verdict: taken,
		Reason: "A full and wholly dead last twig, sent record by record.",
		Pages:  []ltPage{pageFull}, LastTwig: full.chunk(full.records(t))})
	add(full, ltCase{Name: "hollow-last-twig-of-2048-slots", Verdict: refused, RefusedBy: "last twig",
		Reason:  deadHollow + " Here next_slot is right.",
		Control: "dead-last-twig-of-2048-slots", PutRight: "a record for each slot",
		Pages: []ltPage{pageFull}, LastTwig: full.chunk([][]byte{ltHollow(full.t.twigs[1].leafRoot)})})

	// Kind 1: slot 3 is an empty account (value 00), and goes without its preimage.
	small := newLTState(1, 3, func(i int) bool { return i == 1 })
	small.set(ltAddress(3), []byte{0})
	small.t.Root()
	recs := small.records(t)
	pageSmall := page(taken, small.page(small.t.NextSlot(), 0, 1, small.proof(0, 1)))
	add(small, ltCase{Name: "kind-1-with-value-00", Verdict: taken,
		Reason: "Slot 3 is an empty account sent as kind 1 with the single byte 00; the other live slots are kind 4.",
		Pages:  []ltPage{pageSmall}, LastTwig: small.chunk(recs)})
	e, ok := small.t.entryAt(2)
	if !ok || !e.active {
		t.Fatal("slot 2 is not live")
	}
	add(small, ltCase{Name: "kind-1-with-another-value", Verdict: refused, RefusedBy: "last twig",
		Reason:  "Slot 2 is sent as kind 1 with the value 0103. The leaf is the right one and everything folds, but kind 1 is allowed only with the value 00.",
		Control: "kind-1-with-value-00", PutRight: "the record of slot 2, as kind 4 with its preimage",
		Pages: []ltPage{pageSmall}, LastTwig: small.chunk([][]byte{recs[0], recs[1], ltLive(e.keyHash, e.value), recs[3]})})

	return ltFile{
		Schema: "n42-state-sync-last-twig-1",
		Rule: []string{
			"N42-SYNC-SPEC 5.3.3 and 5.3.4 with the addenda of 2026-12-24.",
			"A page is refused if a proof node whose whole span lies at or beyond twig_count is not the root of padding leaves (32 zero bytes) of that height.",
			"Only a page that ends at twig_count settles the count. The records of the last twig settle next_slot.",
			"All of it holds before anything is written.",
			"The giver of what was refused is asked last, and the next one begins again from the first page. Nobody is dropped for a difference alone.",
			"A hollow last twig is the exception: an honest server can send it. It is not taken, nobody is charged, and another pivot is asked for.",
		},
		Format: []string{
			"payload is a ManifestPage and last_twig a TwigChunk of the last twig from its first slot, both as in the spec, in hex, before the framing (result code, length, snappy).",
			"pages are all that the giver sends, in the order in which they are asked for; the verdict of a page is for that page alone, against root.",
			"root is the state root from the certified header. slots_written is the true next_slot and is not known to a receiver.",
			"refused_by names the first step that refuses: 'page', 'no page that ends at twig_count', 'last twig' (bits, records with their kinds, leaf root).",
			"control names the case of the same state that is taken, and put_right what differs in it.",
			"joins: givers are cases, the first is asked first; givers are counted from 0. Binding: the verdict, next_slot, and asked_last, the giver that is asked after all the others.",
			"gov5 is not binding: whom this client asks for the manifest (asked), and its order for what comes next (order_after). The spec leaves the order of the others open.",
		},
		Cases: cases,
		Joins: []ltJoin{
			{Name: "first-giver-one-slot-too-high", Verdict: taken, Control: "first-giver-right",
				Reason: "The first giver is refused at the last twig, the second gives everything from the first page on, the first is asked last.",
				Givers: []string{"next-slot-one-too-high", "six-twigs", "six-twigs"}, NextSlot: n6, Last: new(int), Gov5: ltOrder{Asked: []int{0, 1}, OrderAfter: []int{1, 2, 0}}},
			{Name: "first-giver-one-slot-too-low", Verdict: taken, Control: "first-giver-right",
				Reason: "As above, with one slot too few.",
				Givers: []string{"next-slot-one-too-low", "six-twigs", "six-twigs"}, NextSlot: n6, Last: new(int), Gov5: ltOrder{Asked: []int{0, 1}, OrderAfter: []int{1, 2, 0}}},
			{Name: "first-giver-right", Verdict: taken,
				Reason: "Nobody else is asked and the order stays.",
				Givers: []string{"six-twigs", "six-twigs", "six-twigs"}, NextSlot: n6, Gov5: ltOrder{Asked: []int{0}, OrderAfter: []int{0, 1, 2}}},
		},
	}
}

// The file is what the tree gives, byte for byte.
func TestLastTwigVectorsAreTheTrees(t *testing.T) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(lastTwigVectors(t)); err != nil {
		t.Fatal(err)
	}
	if os.Getenv(lastTwigVectorsUpdate) == "1" {
		if err := os.WriteFile(lastTwigVectorsFile, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	have, err := os.ReadFile(lastTwigVectorsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(have, buf.Bytes()) {
		t.Fatalf("%s differs from what the tree gives; %s=1 rewrites it if that is intended", lastTwigVectorsFile, lastTwigVectorsUpdate)
	}
}
