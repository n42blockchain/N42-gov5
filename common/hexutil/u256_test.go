package hexutil

import (
	"encoding/json"
	"testing"

	"github.com/holiman/uint256"
)

func TestU256JSON(t *testing.T) {
	v := struct {
		A *U256  `json:"a"`
		B U256   `json:"b"`
		C []U256 `json:"c"`
		D *U256  `json:"d"`
	}{A: U256Ptr(uint256.NewInt(16)), B: U256(*uint256.NewInt(0)), C: U256Slice([]uint256.Int{*uint256.NewInt(255)})}
	enc, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"a":"0x10","b":"0x0","c":["0xff"],"d":null}`; string(enc) != want {
		t.Fatalf("got %s want %s", enc, want)
	}
	var back U256
	if err := json.Unmarshal([]byte(`"0xff"`), &back); err != nil || (*uint256.Int)(&back).Uint64() != 255 {
		t.Fatalf("decode: %v %v", back, err)
	}
	for _, bad := range []string{`255`, `"255"`, `"0x"`, `"0x01"`, `"0xg"`} {
		if err := json.Unmarshal([]byte(bad), &back); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
