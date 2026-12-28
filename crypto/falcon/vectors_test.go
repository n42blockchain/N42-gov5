package falcon

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// The verdicts all clients must share (standard PQ-1, amendment 3). The file
// is made from the specification alone (make_falcon_vectors.py of the shared
// vectors), without this package's library: among others other lengths than
// 666, a coefficient of 2048 with the norm within the bound, and the norm at
// the bound and one above it.
func TestVerifyVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/verify-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Cases []struct {
			Name, PublicKey, Message, Signature string
			Valid                               bool
		}
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	valid := 0
	for _, c := range v.Cases {
		pk, err := PublicKeyFromBytes(unhex(c.PublicKey))
		got := err == nil && Verify(pk, unhex(c.Message), unhex(c.Signature))
		if got != c.Valid {
			t.Errorf("%s: verdict %v, want %v", c.Name, got, c.Valid)
		}
		if c.Valid {
			valid++
		}
	}
	if valid != 13 || len(v.Cases) != 43 {
		t.Fatalf("%d cases, %d valid", len(v.Cases), valid)
	}
}
