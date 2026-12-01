// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"strings"
	"testing"
)

// TestJCCodec: sizes from the draft (n = 4: one view 112 bytes, two views
// 122), the round trip, and the structural refusals the vectors do not
// carry (no group, truncation, trailing bytes, view 0, non-member signer).
func TestJCCodec(t *testing.T) {
	f := loadV14Fixture(t)
	one := f.jc(t, [2]int{3, 41}, [2]int{0, 41})
	two := f.jc(t, [2]int{3, 43}, [2]int{1, 41})
	if len(one) != 112 || len(two) != 122 || JCSize(1, 2) != 112 || JCSize(2, 2) != 122 {
		t.Fatalf("JC sizes %d / %d, want 112 / 122", len(one), len(two))
	}
	for _, b := range [][]byte{one, two} {
		jc, err := DecodeJC(b, 4)
		if err != nil {
			t.Fatal(err)
		}
		if err := VerifyJC(f.id, f.vs, jc); err != nil {
			t.Fatal(err)
		}
		enc, err := EncodeJC(jc)
		if err != nil || !bytes.Equal(enc, b) {
			t.Fatalf("round trip: %v", err)
		}
		if jc.View() != 40 {
			t.Fatalf("JC.view %d, want 40", jc.View())
		}
	}
	agg := one[len(one)-96:]
	for name, c := range map[string]struct {
		b    []byte
		n    int
		want string
	}{
		"no group":    {append([]byte{0, 0}, agg...), 4, "JC: no group"},
		"truncated":   {one[:len(one)-1], 4, "JC: truncated"},
		"short head":  {[]byte{1}, 4, "JC: truncated"},
		"trailing":    {append(append([]byte(nil), one...), 0), 4, "JC: trailing bytes"},
		"view 0":      {v14JCGroups([]v14JCGroup{{0, []uint16{0, 3}}}, agg), 4, "JC: view 0"},
		"non-member":  {v14JCGroups([]v14JCGroup{{41, []uint16{0, 4}}}, agg), 4, "JC: signer not a member"},
		"f+1 at n=7":  {one, 7, "JC: 2 entries, needs f+1 = 3"},
		"f+1 at n=3":  {one, 3, "JC: 2 entries, needs f+1 = 1"},
		"empty group": {v14JCGroups([]v14JCGroup{{41, nil}}, agg), 4, "JC: empty group"},
	} {
		if _, err := DecodeJC(c.b, c.n); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// A JC whose aggregate is not a G2 point refuses at the aggregate.
	bad := append(append([]byte(nil), one[:len(one)-96]...), bytes.Repeat([]byte{0xff}, 96)...)
	jc, err := DecodeJC(bad, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyJC(f.id, f.vs, jc); err == nil || !strings.HasPrefix(err.Error(), "JC aggregate") {
		t.Fatalf("junk aggregate: %v", err)
	}
	// FormJC refuses a repeated signer.
	ts := &TimeoutMessage{View: 41, Sender: 1, Signature: f.sks[1].Sign(H2V4TimeoutSigningMessage(f.id, 41)).Marshal()}
	if _, err := FormJC([]*TimeoutMessage{ts, ts}); err == nil {
		t.Fatal("FormJC accepted a repeated signer")
	}
}
