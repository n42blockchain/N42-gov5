package log

import (
	"testing"
	"time"

	"github.com/holiman/uint256"
)

// TestUint256FieldsKeepV12Text pins the text of a *uint256.Int log field in
// every formatter. The literals were measured against holiman/uint256 v1.2.3
// (where String() was 0x hex); v1.3 String() is decimal, so the formatter
// converts the value explicitly. A nil pointer renders "nil"; a uint256.Int
// by value is not a Stringer and prints as its word array under both versions.
func TestUint256FieldsKeepV12Text(t *testing.T) {
	var nilp *uint256.Int
	max := new(uint256.Int).SetAllOne()
	const maxHex = "0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	cases := []struct {
		name                string
		v                   interface{}
		term, logfmt, jsonS string
	}{
		{"zero", uint256.NewInt(0),
			"[INFO] [01-01|00:00:00.000] m                                        k=0x0\n",
			"=1970-01-01T00:00:00+0000 =info =m k=0x0\n",
			`{"":"m","k":"0x0"}`},
		{"42", uint256.NewInt(42),
			"[INFO] [01-01|00:00:00.000] m                                        k=0x2a\n",
			"=1970-01-01T00:00:00+0000 =info =m k=0x2a\n",
			`{"":"m","k":"0x2a"}`},
		{"max", max,
			"[INFO] [01-01|00:00:00.000] m                                        k=" + maxHex + "\n",
			"=1970-01-01T00:00:00+0000 =info =m k=" + maxHex + "\n",
			`{"":"m","k":"` + maxHex + `"}`},
		{"value", *uint256.NewInt(42),
			"[INFO] [01-01|00:00:00.000] m                                        k=\"[42 0 0 0]\"\n",
			"=1970-01-01T00:00:00+0000 =info =m k=\"[42 0 0 0]\"\n",
			`{"":"m","k":"[42 0 0 0]"}`},
		{"nil", nilp,
			"[INFO] [01-01|00:00:00.000] m                                        k=nil\n",
			"=1970-01-01T00:00:00+0000 =info =m k=nil\n",
			`{"":"m","k":"nil"}`},
	}
	for _, c := range cases {
		rec := &Record{Time: time.Unix(0, 0).UTC(), Lvl: LvlInfo, Msg: "m", Ctx: []interface{}{"k", c.v}}
		if got := string(TerminalFormatNoColor().Format(rec)); got != c.term {
			t.Errorf("%s terminal:\n got %q\nwant %q", c.name, got, c.term)
		}
		if got := string(LogfmtFormat().Format(rec)); got != c.logfmt {
			t.Errorf("%s logfmt:\n got %q\nwant %q", c.name, got, c.logfmt)
		}
		if got := string(JsonFormatEx(false, false).Format(rec)); got != c.jsonS {
			t.Errorf("%s json:\n got %q\nwant %q", c.name, got, c.jsonS)
		}
	}
}
