package main

import (
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

func TestStripRemovesOnlySystemLogs(t *testing.T) {
	a := types.HexToAddress("0x01")
	ls := []*block.Log{{Address: sysAddr}, {Address: a, Data: []byte{1}}, {Address: sysAddr}}
	got := strip(ls)
	if len(got) != 1 || got[0].Address != a {
		t.Fatalf("strip = %v", got)
	}
	if strip(nil) != nil {
		t.Fatal("strip(nil) must be nil")
	}
}

func TestLogsEq(t *testing.T) {
	a, b := types.HexToAddress("0x01"), types.HexToAddress("0x02")
	t1, t2 := types.HexToHash("0x11"), types.HexToHash("0x22")
	base := []*block.Log{{Address: a, Topics: []types.Hash{t1}, Data: []byte{1, 2}}}
	cases := map[string]struct {
		other []*block.Log
		want  bool
	}{
		"equal":       {[]*block.Log{{Address: a, Topics: []types.Hash{t1}, Data: []byte{1, 2}}}, true},
		"address":     {[]*block.Log{{Address: b, Topics: []types.Hash{t1}, Data: []byte{1, 2}}}, false},
		"topic":       {[]*block.Log{{Address: a, Topics: []types.Hash{t2}, Data: []byte{1, 2}}}, false},
		"topic count": {[]*block.Log{{Address: a, Topics: []types.Hash{t1, t2}, Data: []byte{1, 2}}}, false},
		"data":        {[]*block.Log{{Address: a, Topics: []types.Hash{t1}, Data: []byte{1}}}, false},
		"count":       {nil, false},
	}
	for name, c := range cases {
		if got := logsEq(base, c.other); got != c.want {
			t.Errorf("%s: logsEq = %v, want %v", name, got, c.want)
		}
	}
	if !logsEq(nil, []*block.Log{}) {
		t.Error("empty log lists must be equal")
	}
}

func TestPrefixAndMinNZ(t *testing.T) {
	p := prefix([]uint32{0, 3, 0, 2})
	want := []uint64{0, 0, 3, 3, 5}
	for i := range want {
		if p[i] != want[i] {
			t.Fatalf("prefix = %v, want %v", p, want)
		}
	}
	var m uint64
	for _, v := range []uint64{9, 4, 7} {
		minNZ(&m, v)
	}
	if m != 4 {
		t.Fatalf("minNZ = %d, want 4", m)
	}
}
