package v11

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/n42blockchain/N42/internal/sync/syncwire"
)

// restingPeer answers as p does, and after each answer refuses with RATE_LIMITED for
// rest, or always if rest is negative.
func restingPeer(p *Peer, rest time.Duration, msg string, refused *int) *Peer {
	var until time.Time
	return &Peer{Name: p.Name, Open: func(ctx context.Context, proto string, req []byte) (io.ReadCloser, error) {
		if left := time.Until(until); left > 0 || rest < 0 {
			*refused++
			m := msg
			if m == "" {
				m = fmt.Sprint(left.Milliseconds() + 1)
			}
			return io.NopCloser(bytes.NewReader(syncwire.AppendError(nil, syncwire.CodeRateLimited, m))), nil
		}
		defer func() { until = time.Now().Add(rest) }()
		return p.Open(ctx, proto, req)
	}}
}

// A giver that rests after each answer gives the manifest and all twigs in one turn,
// without a fault. The rest doesn't make its answers slow.
func TestGiverThatRests(t *testing.T) {
	snap := testSnapshot(t, 9*syncwire.TwigSize+5, false)
	var refused int
	giver := restingPeer(snapPeer("resting", snap), 300*time.Millisecond, "", &refused)
	other, asked := snapPeer("other", snap), 0
	src := testSources(giver, restingPeer(other, -1, "0", &asked))
	src.slow = 250 * time.Millisecond
	opts := JoinOptions{ManifestPage: 4, TwigBatch: 3}
	next, roots, err := src.manifest(snap.Pivot, snap.PivotHash, snap.Root, opts)
	if err != nil {
		t.Fatal(err)
	}
	twigs, err := src.twigs(snap.PivotHash, next, roots, opts)
	if err != nil || len(twigs) != 10 {
		t.Fatalf("%d twigs, %v", len(twigs), err)
	}
	if refused < 6 || src.faults[giver] != 0 || asked != 0 {
		t.Errorf("%d refusals, %d faults, the other giver was asked %d times", refused, src.faults[giver], asked)
	}
}

// A giver that never stops refusing holds a step no longer than one request may take,
// and the next giver has its turn. It gets no fault.
func TestGiverThatOnlyRefuses(t *testing.T) {
	snap := testSnapshot(t, 2*syncwire.TwigSize, false)
	for _, msg := range []string{"0", "20", "100000000", "no number", ""} {
		t.Run(msg, func(t *testing.T) {
			var refused int
			never := restingPeer(snapPeer("never", snap), -1, msg, &refused)
			src := testSources(never, snapPeer("gives", snap))
			src.timeout = 200 * time.Millisecond
			began := time.Now()
			if _, _, err := src.manifest(snap.Pivot, snap.PivotHash, snap.Root, JoinOptions{ManifestPage: 4}); err != nil {
				t.Fatal(err)
			}
			if took := time.Since(began); took > 5*time.Second || refused == 0 || refused > 25 || src.faults[never] != 0 {
				t.Errorf("%v, %d refusals, %d faults", took, refused, src.faults[never])
			}
		})
	}
}

func TestRequestEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	began := time.Now()
	_, err := request(ctx, time.Minute, began.Add(time.Minute), func(context.Context) error {
		return &syncwire.CodeError{Code: syncwire.CodeRateLimited, Msg: "9000"}
	})
	if !errors.Is(err, context.Canceled) || time.Since(began) > 5*time.Second {
		t.Fatalf("%v after %v", err, time.Since(began))
	}
}
