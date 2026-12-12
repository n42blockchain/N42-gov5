// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package ingest

import (
	"net"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/internal/frame/store"
)

// TestFrameIngestSendersFrame (perf/g5-s2): a frame carrying a sender list
// is admitted like any frame (its gas and tx count are the entries'), and
// a sender list altered after signing fails the gateway signature.
func TestFrameIngestSendersFrame(t *testing.T) {
	gw, _ := crypto.GenerateKey()
	txs, _ := signedTxs(t, 4, 5)
	senders := make([]types.Address, len(txs))
	for i := range senders {
		senders[i][0] = byte(i + 1)
	}
	srv := startFrameServer(t, nil, FrameConfig{
		Gateways: []types.Address{crypto.PubkeyToAddress(gw.PublicKey)},
		Store:    store.New(1 << 20),
	})
	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	raw, want, err := frame.EncodeWithSenders(frame.KeySigner(gw), 0, frame.TxTypeEthereum, txs, senders)
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), raw...)
	bad[len(bad)-frame.SigSize-1] ^= 0xff // last byte of the sender list
	if status, _ := sendFrame(t, conn, bad); status != FrameBadSignature {
		t.Fatalf("tampered sender list: status %d", status)
	}
	status, h := sendFrame(t, conn, raw)
	if status != FrameAccepted || h != want {
		t.Fatalf("status %d hash %s want %s", status, h, want)
	}
	e, ok := srv.FrameStore().GetEntry(h)
	if !ok || e.Txs != len(txs) || e.Gas != uint64(len(txs))*21000 {
		t.Fatalf("store entry %v txs %d gas %d", ok, e.Txs, e.Gas)
	}
	if st := srv.FrameStats(); st.BadSig != 1 || st.Accepted != 1 {
		t.Fatalf("stats %+v", st)
	}
}
