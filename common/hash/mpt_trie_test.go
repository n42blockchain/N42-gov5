package hash

import (
	"bytes"
	"testing"
)

type orderedValues [][]byte

func (v orderedValues) Len() int                           { return len(v) }
func (v orderedValues) EncodeIndex(i int, b *bytes.Buffer) { b.Write(v[i]) }

func TestDeriveShaETHRetainsDistinctValues(t *testing.T) {
	values := orderedValues{{1, 2}, {3, 4}}
	want := NewMPTTrie()
	want.Update([]byte{0x80}, values[0])
	want.Update([]byte{1}, values[1])
	if got := DeriveShaETH(values); got != want.Hash() {
		t.Fatalf("got %x, want %x", got, want.Hash())
	}
}
