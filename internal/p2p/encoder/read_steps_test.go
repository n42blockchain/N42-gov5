// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package encoder

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/golang/snappy"
)

// countingReader gives data and records the longest buffer it was handed.
type countingReader struct {
	data    []byte
	longest int
}

func (r *countingReader) Read(p []byte) (int, error) {
	r.longest = max(r.longest, len(p))
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// The buffer of an announced length grows with the data that came.
func TestReadInSteps(t *testing.T) {
	r := &countingReader{data: make([]byte, 10)}
	if _, err := ReadInSteps(r, 64<<20); !errors.Is(err, io.ErrUnexpectedEOF) || r.longest > readFirstStep {
		t.Fatalf("10 bytes of 64 MiB: %v, a buffer of %d", err, r.longest)
	}
	r = &countingReader{data: make([]byte, readFirstStep+10)}
	if _, err := ReadInSteps(r, 64<<20); !errors.Is(err, io.ErrUnexpectedEOF) || r.longest > readFirstStep*readStep {
		t.Fatalf("a little over the first step: %v, a buffer of %d", err, r.longest)
	}
	for _, n := range []int{0, 1, readFirstStep - 1, readFirstStep, readFirstStep + 1, readFirstStep * readStep, readFirstStep*readStep + 7} {
		in := make([]byte, n)
		for i := range in {
			in[i] = byte(i * 7)
		}
		got, err := ReadInSteps(bytes.NewReader(append(bytes.Clone(in), 1)), uint64(n))
		if err != nil || !bytes.Equal(got, in) {
			t.Fatalf("%d bytes: %d read, %v", n, len(got), err)
		}
	}
}

// Data that ends exactly with a step is cut short like any other; only a read that
// got nothing at all ends with io.EOF.
func TestReadInStepsCutAtAStep(t *testing.T) {
	const n = 64 << 20
	for _, cut := range []int{readFirstStep, 512 << 10, 4 << 20, 32 << 20} {
		if _, err := ReadInSteps(bytes.NewReader(make([]byte, cut)), n); err != io.ErrUnexpectedEOF {
			t.Errorf("cut after %d bytes: %v", cut, err)
		}
	}
	if _, err := ReadInSteps(bytes.NewReader(nil), n); err != io.EOF {
		t.Errorf("no data: %v", err)
	}
}

// DecodeWithHead shows the start of a payload before it reads the rest, and ends
// with the error of its callback.
func TestDecodeWithHead(t *testing.T) {
	payload := make([]byte, 3<<20)
	for i := range payload {
		payload[i] = byte(i ^ i>>8)
	}
	var wire bytes.Buffer
	if _, err := EncodeWithMaxLengthLimit(&wire, &rawTestBytes{data: payload}, MaxBlockChunkSize); err != nil {
		t.Fatal(err)
	}
	calls := 0
	dst := &rawTestBytes{}
	err := DecodeWithHead(bytes.NewReader(wire.Bytes()), dst, MaxBlockChunkSize, func(head []byte, total uint64) error {
		calls++
		if total != uint64(len(payload)) || len(head) != readFirstStep || !bytes.Equal(head, payload[:len(head)]) {
			t.Errorf("head of %d bytes, total %d", len(head), total)
		}
		return nil
	})
	if err != nil || calls != 1 || !bytes.Equal(dst.data, payload) {
		t.Fatalf("%d calls, %d bytes, %v", calls, len(dst.data), err)
	}
	stop := errors.New("stop")
	in := bytes.NewReader(wire.Bytes())
	if err := DecodeWithHead(in, dst, MaxBlockChunkSize, func([]byte, uint64) error { return stop }); err != stop {
		t.Fatalf("error %v", err)
	}
	if read := wire.Len() - in.Len(); read > 256<<10 {
		t.Fatalf("%d bytes read after the callback's error", read)
	}
}

// A message that is too short for the size it announces is corrupt before the size
// is reserved. The densest message there is decodes.
func TestDecodeSnappyAnnouncedSize(t *testing.T) {
	short := append(binary.AppendUvarint(nil, 64<<20), 0, 1, 2)
	if n := testing.AllocsPerRun(1, func() {
		if _, err := DecodeSnappy(short, 64<<20); !errors.Is(err, snappy.ErrCorrupt) {
			t.Fatalf("error %v", err)
		}
	}); n > 20 {
		t.Fatalf("%v allocations", n)
	}
	if res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			_, _ = DecodeSnappy(short, 64<<20)
		}
	}); res.AllocedBytesPerOp() > 4096 {
		t.Fatalf("%d bytes reserved", res.AllocedBytesPerOp())
	}
	// One literal, then copies of 64 bytes in 3 bytes each.
	const copies = 1000
	dense := append(binary.AppendUvarint(nil, 1+64*copies), 0, 'x')
	for range copies {
		dense = append(dense, 63<<2|2, 1, 0)
	}
	out, err := DecodeSnappy(dense, 64<<20)
	if err != nil || len(out) != 1+64*copies {
		t.Fatalf("%d bytes, %v", len(out), err)
	}
	if out, err = DecodeSnappy(snappy.Encode(nil, nil), 1); err != nil || len(out) != 0 {
		t.Fatalf("empty message: %d bytes, %v", len(out), err)
	}
}

// The head of a message is the start of what the whole message decodes to, for
// every kind of element.
func TestDecodeSnappyHead(t *testing.T) {
	mixed := make([]byte, 300_000)
	for i := range mixed {
		mixed[i] = byte(i * i >> 7)
		if i%5000 > 2500 {
			mixed[i] = mixed[i-2500]
		}
	}
	// A literal of 5, a copy with an offset of 1 byte, one of 2 and one of 4.
	hand := []byte{5 + 4 + 10 + 12, 4 << 2, 'a', 'b', 'c', 'd', 'e', 1, 5, 9<<2 | 2, 3, 0, 11<<2 | 3, 7, 0, 0, 0}
	for name, msg := range map[string][]byte{
		"empty": snappy.Encode(nil, nil), "short": snappy.Encode(nil, []byte("abc")),
		"mixed": snappy.Encode(nil, mixed), "long literal": snappy.Encode(nil, mixed[:2000]), "by hand": hand,
	} {
		whole, err := DecodeSnappy(msg, 1<<20)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, n := range []int{0, 1, 4, 7, 12, 30, 61, 70, 300, 5000, 70_000, 1 << 20} {
			head, total, err := DecodeSnappyHead(msg, 1<<20, n)
			if err != nil || total != uint64(len(whole)) || !bytes.Equal(head, whole[:min(n, len(whole))]) {
				t.Fatalf("%s: head of %d: %d bytes of %d, %v", name, n, len(head), total, err)
			}
		}
	}
	for name, msg := range map[string][]byte{
		"no size": nil, "cut": hand[:4], "cut in a copy": hand[:8], "no element": {5},
		"offset 0": {5, 0, 'a', 0<<2 | 2, 0, 0}, "offset before the start": {5, 0, 'a', 1, 2},
		"cut length": {60, 61 << 2, 1}, "too large": snappy.Encode(nil, make([]byte, 2<<20)),
		"announces too much": append(binary.AppendUvarint(nil, 1<<20), 0, 1, 2),
	} {
		if _, _, err := DecodeSnappyHead(msg, 1<<20, 50); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
