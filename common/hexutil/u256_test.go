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

type hexViewSample struct {
	Name    string        `json:"name"`
	Value   *uint256.Int  `json:"value,omitempty"`
	Fixed   uint256.Int   `json:"fixed"`
	Stack   []uint256.Int `json:"stack"`
	Untag   *uint256.Int
	Skip    *uint256.Int `json:"-"`
	Nil     *uint256.Int `json:"nil"`
	private int
}

func TestMarshalJSONHexU256(t *testing.T) {
	s := hexViewSample{Name: "x", Value: uint256.NewInt(16), Fixed: *uint256.NewInt(1),
		Stack: []uint256.Int{*uint256.NewInt(2), *uint256.NewInt(255)}, Untag: uint256.NewInt(10), Skip: uint256.NewInt(3), private: 1}
	enc, err := MarshalJSONHexU256(s)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"name":"x","value":"0x10","fixed":"0x1","stack":["0x2","0xff"],"Untag":"0xa","nil":null}`
	if string(enc) != want {
		t.Fatalf("got  %s\nwant %s", enc, want)
	}
	if enc2, _ := MarshalJSONHexU256(&s); string(enc2) != want {
		t.Fatalf("pointer form differs: %s", enc2)
	}
	if enc3, _ := MarshalJSONHexU256(hexViewSample{}); string(enc3) != `{"name":"","fixed":"0x0","stack":null,"Untag":null,"nil":null}` {
		t.Fatalf("zero value: %s", enc3)
	}
	if _, err := MarshalJSONHexU256(struct{ hexViewSample }{}); err == nil {
		t.Fatal("embedded field accepted")
	}
}
