// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package frame

import (
	"bytes"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

func testSenders(n int) []types.Address {
	out := make([]types.Address, n)
	for i := range out {
		out[i][0] = byte(i)
		out[i][19] = byte(i >> 8)
		out[i][10] = 0xAB
	}
	return out
}

// TestSendersRoundTrip: a TxTypeSendersFlag frame keeps its type, its
// entries and its sender list apart; the list is under FrameHash and the
// gateway signature.
func TestSendersRoundTrip(t *testing.T) {
	key, _ := crypto.GenerateKey()
	txs := testTxs(37)
	senders := testSenders(len(txs))
	raw, hash, err := EncodeWithSenders(KeySigner(key), 7, TxTypeEthereum, txs, senders)
	if err != nil {
		t.Fatal(err)
	}
	if raw[1] != TxTypeEthereum|TxTypeSendersFlag {
		t.Fatalf("tx type byte %#x", raw[1])
	}
	f, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !f.HasSenders || f.TxType != TxTypeEthereum || int(f.TxCount) != len(txs) {
		t.Fatalf("header %+v", f.Header)
	}
	if got, err := f.Verify(); err != nil || got != hash {
		t.Fatalf("verify: %v", err)
	}
	out := f.Txs()
	for i := range txs {
		if !bytes.Equal(out[i], txs[i]) {
			t.Fatalf("tx %d differs", i)
		}
	}
	got := f.ClaimedSenders()
	if len(got) != len(senders) {
		t.Fatalf("senders %d", len(got))
	}
	for i := range got {
		if got[i] != senders[i] {
			t.Fatalf("sender %d: %s want %s", i, got[i], senders[i])
		}
	}
	// The header round-trips with the flag.
	var b [HeaderSize]byte
	f.Header.Put(b[:])
	if !bytes.Equal(b[:], raw[:HeaderSize]) {
		t.Fatal("header Put differs from the encoding")
	}
	// A flipped sender byte breaks the signature: the list is signed.
	bad := append([]byte(nil), raw...)
	bad[HeaderSize+int(f.PayloadLen)-1] ^= 1
	bf, err := Decode(bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bf.Verify(); err == nil {
		t.Fatal("tampered sender list verified")
	}
	// Gas walk and decode see the entries only.
	if _, n, err := GasWalk(raw); err != nil || n != len(txs) {
		t.Fatalf("gas walk n=%d err=%v", n, err)
	}
}

// TestNoSendersFlagUnchanged: a frame without the flag encodes to the same
// bytes as before and carries no sender list.
func TestNoSendersFlagUnchanged(t *testing.T) {
	key, _ := crypto.GenerateKey()
	txs := testTxs(5)
	raw, _, err := Encode(key, 1, TxTypeNative, txs)
	if err != nil {
		t.Fatal(err)
	}
	if raw[1] != TxTypeNative {
		t.Fatalf("tx type byte %#x", raw[1])
	}
	f, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if f.HasSenders || f.SendersRaw != nil || f.ClaimedSenders() != nil {
		t.Fatal("unflagged frame has senders")
	}
	payload := 0
	for _, tx := range txs {
		payload += txLenSize + len(tx)
	}
	if int(f.PayloadLen) != payload || len(f.Payload) != payload {
		t.Fatalf("payload %d/%d want %d", f.PayloadLen, len(f.Payload), payload)
	}
}

// TestSendersLayoutErrors: a flagged frame whose payload cannot hold the
// list, a list of the wrong length and a type using the flag bit are refused.
func TestSendersLayoutErrors(t *testing.T) {
	key, _ := crypto.GenerateKey()
	txs := testTxs(3)
	if _, _, err := EncodeWithSenders(KeySigner(key), 1, TxTypeEthereum, txs, testSenders(2)); err == nil {
		t.Fatal("short sender list encoded")
	}
	if _, _, err := Encode(key, 1, TxTypeSendersFlag, txs); err == nil {
		t.Fatal("flag bit as tx type encoded")
	}
	// An unflagged frame with the flag set afterwards: the entries then
	// overrun into the (missing) list and the layout fails.
	raw, _, err := Encode(key, 1, TxTypeEthereum, txs)
	if err != nil {
		t.Fatal(err)
	}
	raw[1] |= TxTypeSendersFlag
	if _, err := Decode(raw); err == nil {
		t.Fatal("flagged frame without a sender list decoded")
	}
	// A header claiming more senders than the payload holds.
	var h [HeaderSize]byte
	(&Header{Version: Version, HasSenders: true, TxCount: 10, PayloadLen: 10 * 3}).Put(h[:])
	if _, err := ParseHeader(h[:]); err != ErrPayloadLayout {
		t.Fatalf("parse: %v", err)
	}
}
