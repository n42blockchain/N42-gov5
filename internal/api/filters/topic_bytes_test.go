package filters

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"
)

func TestFilterCriteriaPreservesEncodedTopic(t *testing.T) {
	// The RPC caller already supplied the event signature digest.
	const sig = "e83fa448b7cc3db5d6f3eb8e5cd6feea06b9eae1ac883596ee5c39929f0c8faf"
	want, err := hex.DecodeString(sig)
	if err != nil {
		t.Fatal(err)
	}
	input := []byte(`{"topics":["0x` + sig + `",null,["0x` + sig + `","0x0000000000000000000000000000000000000000000000000000000000000001"]]}`)
	var f FilterCriteria
	if err := json.Unmarshal(input, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Topics) != 3 || len(f.Topics[0]) != 1 || len(f.Topics[1]) != 0 || len(f.Topics[2]) != 2 {
		t.Fatalf("topic positions: %v", f.Topics)
	}
	if !bytes.Equal(f.Topics[0][0][:], want) || !bytes.Equal(f.Topics[2][0][:], want) || f.Topics[2][1][31] != 1 {
		t.Fatalf("topic bytes changed: got %x, want %x", f.Topics[0][0][:], want)
	}
	if json.Unmarshal([]byte(`{"topics":["0x01"]}`), &f) == nil {
		t.Fatal("accepted short topic")
	}
}
