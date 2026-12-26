package block

import (
	"reflect"
	"sync"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// fullHeader has a value of its own in every exported field.
func fullHeader(t *testing.T) *Header {
	t.Helper()
	h := &Header{}
	v := reflect.ValueOf(h).Elem()
	for i := 0; i < v.NumField(); i++ {
		if !v.Type().Field(i).IsExported() {
			continue
		}
		n := byte(i + 1)
		switch f := v.Field(i).Addr().Interface().(type) {
		case *types.Hash:
			*f = types.Hash{n}
		case *types.Address:
			*f = types.Address{n}
		case *Bloom:
			*f = Bloom{n}
		case *BlockNonce:
			*f = BlockNonce{n}
		case *uint64:
			*f = uint64(n)
		case *[]byte:
			*f = []byte{n}
		case **uint256.Int:
			*f = uint256.NewInt(uint64(n))
		case **types.Hash:
			*f = &types.Hash{n}
		case **uint64:
			x := uint64(n)
			*f = &x
		default:
			t.Fatalf("field %s has a type this test does not know", v.Type().Field(i).Name)
		}
	}
	return h
}

// A field that CopyHeader forgets would change the hash of the copy.
func TestCopyHeaderTakesEveryField(t *testing.T) {
	h := fullHeader(t)
	c := CopyHeader(h)
	a, b := reflect.ValueOf(h).Elem(), reflect.ValueOf(c).Elem()
	for i := 0; i < a.NumField(); i++ {
		f := a.Type().Field(i)
		if !f.IsExported() {
			continue
		}
		if !reflect.DeepEqual(a.Field(i).Interface(), b.Field(i).Interface()) {
			t.Errorf("%s: the copy has %v, want %v", f.Name, b.Field(i), a.Field(i))
		}
		if k := f.Type.Kind(); (k == reflect.Pointer || k == reflect.Slice) && a.Field(i).Pointer() == b.Field(i).Pointer() {
			t.Errorf("%s is shared with the copy", f.Name)
		}
	}
	if c.Hash() != h.Hash() {
		t.Fatal("the copy has another hash")
	}
}

// The copy starts without the hash its source remembers.
func TestCopyHeaderForgetsTheHash(t *testing.T) {
	h := fullHeader(t)
	h.SetHash(types.Hash{0xff})
	if CopyHeader(h).Hash() == (types.Hash{0xff}) {
		t.Fatal("the copy kept the remembered hash")
	}
}

// Under the race detector: copies are made while the hash is first computed.
func TestCopyHeaderBesideHash(t *testing.T) {
	for range 50 {
		h := fullHeader(t)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); h.Hash() }()
		go func() { defer wg.Done(); CopyHeader(h) }()
		wg.Wait()
	}
}
