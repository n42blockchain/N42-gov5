package log

import (
	"bytes"
	"strings"
	"testing"

	"github.com/holiman/uint256"
	"github.com/sirupsen/logrus"

	prefixed "github.com/n42blockchain/N42/log/logrus-prefixed-formatter"
)

// TestUint256FieldsKeepV12Output pins how a uint256 log field renders. The
// literals were measured against holiman/uint256 v1.2.3 and v1.3.2: the
// JSON formatter printed the quoted 0x hex string under v1.2.3 (v1.3
// MarshalJSON is decimal), while the text formatters (%v -> Format) print
// decimal under both. A nil pointer is JSON null and a uint256.Int by value is
// its word array, in both versions.
func TestUint256FieldsKeepV12Output(t *testing.T) {
	oldOut, oldFmt, oldLvl := terminal.Out, terminal.Formatter, terminal.Level
	t.Cleanup(func() {
		terminal.SetOutput(oldOut)
		terminal.SetFormatter(oldFmt)
		terminal.SetLevel(oldLvl)
	})
	terminal.SetLevel(logrus.TraceLevel)

	var nilp *uint256.Int
	max := new(uint256.Int).SetAllOne()
	const maxHex = "0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	const maxDec = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	cases := []struct {
		name       string
		v          interface{}
		json, text string
	}{
		{"zero", uint256.NewInt(0), `"k":"0x0"`, "k=0"},
		{"42", uint256.NewInt(42), `"k":"0x2a"`, "k=42"},
		{"max", max, `"k":"` + maxHex + `"`, "k=" + maxDec},
		{"value", *uint256.NewInt(42), `"k":[42,0,0,0]`, "k=[42 0 0 0]"},
		{"nil", nilp, `"k":null`, "k=<nil>"},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		terminal.SetOutput(&buf)
		terminal.SetFormatter(&logrus.JSONFormatter{DisableTimestamp: true})
		Info("m", "k", c.v)
		wantJSON := `{` + c.json + `,"level":"info","msg":"m","prefix":"log"}` + "\n"
		if got := buf.String(); !strings.HasPrefix(got, `{`+c.json+`,"level":"info","msg":"m"`) {
			t.Errorf("%s json:\n got %q\nwant prefix %q", c.name, got, wantJSON)
		}

		buf.Reset()
		terminal.SetFormatter(&prefixed.TextFormatter{DisableColors: true, DisableTimestamp: true})
		Info("m", "k", c.v)
		if got := buf.String(); !strings.Contains(got, " "+c.text+"\n") && !strings.Contains(got, " "+c.text+" ") {
			t.Errorf("%s text: %q lacks %q", c.name, got, c.text)
		}

		buf.Reset()
		pf := NewPrettyFormatter()
		pf.ForceColors = false
		terminal.SetFormatter(pf)
		Info("m", "k", c.v)
		if got := buf.String(); !strings.Contains(got, c.text) {
			t.Errorf("%s pretty: %q lacks %q", c.name, got, c.text)
		}
	}
}
