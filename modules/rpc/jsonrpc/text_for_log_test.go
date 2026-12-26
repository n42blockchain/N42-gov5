package jsonrpc

import (
	"strings"
	"testing"
)

// A log line takes a short text whole and of a long one only the beginning and the length.
func TestTextForLog(t *testing.T) {
	short := strings.Repeat("a", maxTextForLog)
	if got := textForLog(short); got != short {
		t.Errorf("a text of %d bytes became %d", len(short), len(got))
	}
	long := strings.Repeat("b", 3_000_000)
	got := textForLog([]byte(long))
	if len(got) > maxTextForLog+40 || !strings.HasPrefix(got, "bbb") || !strings.HasSuffix(got, "(3000000 bytes)") {
		t.Errorf("a text of %d bytes became %d: ...%s", len(long), len(got), got[len(got)-30:])
	}
}
