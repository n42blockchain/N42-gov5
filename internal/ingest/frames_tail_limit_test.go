// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package ingest

import (
	"crypto/ecdsa"
	"testing"

	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/internal/frame/store"
	"github.com/n42blockchain/N42/internal/txtailcap"
)

// TestFrameIngestTailLimited: while the txindex tail limit is on, a new frame
// is answered Busy and not stored, a held one is still a duplicate, and the
// refused frame is accepted when resent after the limit lifts -- on the serial
// and the combined admission path.
func TestFrameIngestTailLimited(t *testing.T) {
	txs, _ := signedTxs(t, 2, 1)
	for _, combine := range []bool{false, true} {
		restore := store.SetAdmitCombineForTest(combine)
		gw, _ := crypto.GenerateKey()
		st := store.New(1 << 20)
		srv := newFrameSrv(t, []*ecdsa.PrivateKey{gw}, st)
		var frames [][]byte
		for seq := uint64(1); seq <= 2; seq++ {
			raw, _, err := frame.Encode(gw, seq, frame.TxTypeEthereum, txs)
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, raw)
		}
		if got := replyOf(t, srv, frames[0]); got != FrameAccepted {
			t.Fatalf("combine %v: first frame %d", combine, got)
		}
		lift := txtailcap.SetLimitedForTest(true)
		if got := replyOf(t, srv, frames[1]); got != FrameBusy {
			t.Fatalf("combine %v: limited: %d", combine, got)
		}
		if got := replyOf(t, srv, frames[0]); got != FrameDuplicate {
			t.Fatalf("combine %v: limited resend of a held frame: %d", combine, got)
		}
		if st.Len() != 1 {
			t.Fatalf("combine %v: %d frames stored while limited", combine, st.Len())
		}
		lift()
		if got := replyOf(t, srv, frames[1]); got != FrameAccepted {
			t.Fatalf("combine %v: after the limit: %d", combine, got)
		}
		if s := srv.FrameStats(); s.Busy != 1 || s.Accepted != 2 || srv.frames.tailBusy.Load() != 1 {
			t.Fatalf("combine %v: stats %+v", combine, s)
		}
		restore()
	}
}
