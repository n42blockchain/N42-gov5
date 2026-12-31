package jsonrpc

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/n42blockchain/N42/log"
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

type countingLog struct {
	log.Logger
	warned [][]interface{}
	debug  int
}

func (c *countingLog) Warn(_ string, ctx ...interface{}) { c.warned = append(c.warned, ctx) }
func (c *countingLog) Debug(string, ...interface{})      { c.debug++ }

// A transaction sent again is no warning; of other refusals one a second is, and it
// says how many were not shown.
func TestRefusedCallsDoNotFillTheLog(t *testing.T) {
	refusedWarn = rate.Sometimes{Interval: 50 * time.Millisecond}
	refusedHidden.Store(0)
	defer func() { refusedWarn = rate.Sometimes{Interval: time.Second} }()
	l := &countingLog{}
	for range 100 {
		logRefused(l, "already known", "Served", nil)
	}
	if len(l.warned) != 0 || l.debug != 100 {
		t.Fatalf("known transactions: %d warnings, %d debug lines", len(l.warned), l.debug)
	}
	start := time.Now()
	for range 100 {
		logRefused(l, "nonce too low", "Served", nil)
	}
	if time.Since(start) < 50*time.Millisecond && (len(l.warned) != 1 || l.debug != 199) {
		t.Fatalf("a burst: %d warnings, %d debug lines", len(l.warned), l.debug)
	}
	hidden, n := refusedHidden.Load(), len(l.warned)
	time.Sleep(60 * time.Millisecond)
	logRefused(l, "nonce too low", "Served", nil)
	if len(l.warned) != n+1 || l.warned[n][1] != hidden || refusedHidden.Load() != 0 {
		t.Fatalf("the next warning: %v, hidden before it %d", l.warned[n:], hidden)
	}
}
