package jsonrpc

import "testing"

func TestEarliestTagDistinct(t *testing.T) {
	parse := func(in string) BlockNumber {
		var bn BlockNumber
		if err := bn.UnmarshalJSON([]byte(in)); err != nil {
			t.Fatal(err)
		}
		return bn
	}
	if parse(`"earliest"`) != EarliestBlockNumber {
		t.Fatal("default: earliest must be block 0")
	}
	SetEarliestTagDistinct(true)
	defer SetEarliestTagDistinct(false)
	if got := parse(`"earliest"`); got != EarliestTagBlockNumber {
		t.Fatalf("earliest = %d, want the tag sentinel", got)
	}
	if got := parse(`"0x0"`); got != EarliestBlockNumber {
		t.Fatalf("explicit 0x0 = %d, want 0", got)
	}
}
