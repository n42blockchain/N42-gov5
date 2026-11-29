package sync

import (
	"testing"
	"time"

	"github.com/n42blockchain/N42/lib/rlp"
)

func TestCaptureArrivalTimeMetricTolerance(t *testing.T) {
	now := time.Unix(1_700_000_000, 600_000_000)
	floor := uint64(now.Unix())
	const skew = 2
	cases := []struct {
		name    string
		hdr     uint64
		tol     uint64
		wantErr bool
	}{
		{"past", floor - 5, skew, false},
		{"now", floor, skew, false},
		{"plus2 accepted", floor + 2, skew, false},
		{"plus3 ignored", floor + 3, skew, true},
		{"non-p1 plus1 ignored", floor + 1, 0, true},
		{"non-p1 now accepted", floor, 0, false},
		{"non-p1 past accepted", floor - 5, 0, false},
	}
	for _, c := range cases {
		if err := captureArrivalTimeMetric(c.hdr, now, c.tol); (err != nil) != c.wantErr {
			t.Errorf("%s: err=%v wantErr=%v", c.name, err, c.wantErr)
		}
	}
}

func TestPeekBlockHeaderDecodesHeaderOnly(t *testing.T) {
	blk := syncTSmallBlock(9)
	raw, err := rlp.EncodeToBytes(blk)
	if err != nil {
		t.Fatalf("rlp encode: %v", err)
	}
	h, err := peekBlockHeader(raw)
	if err != nil {
		t.Fatalf("peekBlockHeader: %v", err)
	}
	if h.Number64().Uint64() != 9 {
		t.Fatalf("peeked header number = %d, want 9", h.Number64().Uint64())
	}
}

func TestPeekBlockHeaderRejectsGarbage(t *testing.T) {
	if _, err := peekBlockHeader([]byte{0xFF, 0xFF, 0xFF}); err == nil {
		t.Fatal("expected error decoding garbage bytes as a header")
	}
}
