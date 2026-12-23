package qmdb

import (
	"testing"
	"unsafe"
)

// A tree holds one twig per 2,048 slots and allocates them one by one; a byte
// more than 384 moves each into the next allocation class.
func TestTwigFitsItsAllocationClass(t *testing.T) {
	if n := unsafe.Sizeof(twig{}); n > 384 {
		t.Fatalf("a twig takes %d bytes, want at most 384", n)
	}
}
