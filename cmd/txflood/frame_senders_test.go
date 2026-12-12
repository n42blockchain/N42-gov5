package main

import (
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/frame"
)

// TestFrameSendersBuild (perf/g5-s2): with -frame-senders every frame
// carries senderAt of each of its transactions, in order, under the
// gateway signature; without it the frame is the plain layout. The flag is
// part of the corpus fingerprint.
func TestFrameSendersBuild(t *testing.T) {
	gw := deriveKey(3)
	sig := signedRawAt()
	at := func(i int64) types.Address { return crypto.PubkeyToAddress(deriveKey(int(i % 64)).PublicKey) }
	const total = 1234
	for _, on := range []bool{false, true} {
		fr := &frameRun{peers: []string{"x"}, key: gw, total: total, rawAt: sig, frameSenders: on, senderAt: at}
		k := int64(1)
		b := fr.buildFrame(k)
		if b.err != nil {
			t.Fatal(b.err)
		}
		f, err := frame.Decode(b.raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Verify(); err != nil {
			t.Fatal(err)
		}
		if f.HasSenders != on || f.TxType != frame.TxTypeEthereum {
			t.Fatalf("on=%v: header %+v", on, f.Header)
		}
		got := f.ClaimedSenders()
		if !on {
			if got != nil {
				t.Fatal("senders without -frame-senders")
			}
			continue
		}
		if len(got) != int(f.TxCount) || len(got) == 0 {
			t.Fatalf("senders %d txs %d", len(got), f.TxCount)
		}
		lo := k * int64(frame.MaxTxs)
		for i, a := range got {
			if a != at(lo+int64(i)) {
				t.Fatalf("sender %d: %s want %s", i, a, at(lo+int64(i)))
			}
		}
	}
	plain := &frameRun{peers: []string{"x"}, key: gw, total: total, rawAt: sig}
	flagged := &frameRun{peers: []string{"x"}, key: gw, total: total, rawAt: sig, frameSenders: true, senderAt: at}
	if plain.corpusFingerprint(nil) == flagged.corpusFingerprint(nil) {
		t.Fatal("-frame-senders not in the fingerprint")
	}
}
