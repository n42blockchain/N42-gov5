// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package frame_test

import (
	"context"
	"crypto/ecdsa"
	"testing"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/frame"
	"github.com/n42blockchain/N42/internal/frame/frametest"
	"github.com/n42blockchain/N42/internal/frame/store"
)

// s2Frame packs txs into a TxTypeSendersFlag frame signed by gw that claims
// claimed as their senders.
func s2Frame(t *testing.T, gw *ecdsa.PrivateKey, seq uint64, txs []*transaction.Transaction, claimed []types.Address) ([]byte, types.Hash) {
	t.Helper()
	enc := make([][]byte, len(txs))
	for i, tx := range txs {
		e, err := tx.EthEncoded()
		if err != nil {
			t.Fatal(err)
		}
		enc[i] = e
	}
	raw, h, err := frame.EncodeWithSenders(frame.KeySigner(gw), seq, frame.TxTypeEthereum, enc, claimed)
	if err != nil {
		t.Fatal(err)
	}
	return raw, h
}

type s2Fixture struct {
	gw, other *ecdsa.PrivateKey
	signer    transaction.Signer
	fb        *frametest.Builder
}

func newS2Fixture(t *testing.T) *s2Fixture {
	keys := frametest.Keys(t, 6, 23)
	return &s2Fixture{gw: keys[0], other: keys[1], signer: transaction.LatestSignerForChainID(recoverChainID),
		fb: frametest.NewBuilder(keys[0], recoverChainID, keys[2:])}
}

// txs signs n transfers and returns them with their true senders.
func (fx *s2Fixture) txs(t *testing.T, n int) ([]*transaction.Transaction, []types.Address) {
	txs := make([]*transaction.Transaction, n)
	truth := make([]types.Address, n)
	for i := range txs {
		txs[i] = fx.fb.Tx(t, 0)
		a, err := fx.signer.Sender(txs[i])
		if err != nil {
			t.Fatal(err)
		}
		truth[i] = a
	}
	return txs, truth
}

// wrong returns a sender list that differs from truth in every entry.
func wrong(truth []types.Address) []types.Address {
	out := make([]types.Address, len(truth))
	for i := range out {
		out[i] = types.HexToAddress("0x00000000000000000000000000000000000000bb")
		out[i][0] = byte(i + 1)
	}
	return out
}

// recoverOnce admits raw into a fresh store under a recoverer trusting
// trusted and returns the cached senders and the recoverer's stats.
func (fx *s2Fixture) recoverOnce(t *testing.T, raw []byte, h types.Hash, trusted []types.Address) (*store.Senders, frame.RecoverStats) {
	t.Helper()
	st := store.New(1 << 24)
	rec := frame.NewSenderRecoverer(st, func() transaction.Signer { return fx.signer }, 2)
	rec.SetTrustedGateways(trusted)
	rec.Start(context.Background())
	defer rec.Stop()
	if st.Admit(h, store.Entry{Raw: raw}, false) != store.Stored {
		t.Fatal("frame not stored")
	}
	waitFor(t, "senders", func() bool { return st.Senders(h) != nil })
	return st.Senders(h), rec.Stats()
}

func assertSenders(t *testing.T, ss *store.Senders, want []types.Address) {
	t.Helper()
	if ss == nil || len(ss.Addrs) != len(want) {
		t.Fatalf("senders %+v, want %d", ss, len(want))
	}
	for i := range want {
		if ss.Addrs[i] != want[i] {
			t.Fatalf("sender %d: %s want %s", i, ss.Addrs[i], want[i])
		}
	}
}

// TestPerfS2OffIgnoresClaimedSenders: with N42_PERF_S2_TRUST_SENDERS off a
// frame's sender list is never read: a wrong claim from a trusted gateway
// still ends with the senders recovered from the signatures.
func TestPerfS2OffIgnoresClaimedSenders(t *testing.T) {
	defer frame.SetPerfS2ForTest(false, 0)()
	fx := newS2Fixture(t)
	txs, truth := fx.txs(t, 12)
	raw, h := s2Frame(t, fx.gw, 1, txs, wrong(truth))
	ss, stats := fx.recoverOnce(t, raw, h, []types.Address{crypto.PubkeyToAddress(fx.gw.PublicKey)})
	assertSenders(t, ss, truth)
	if stats.Trusted != 0 || stats.Frames != 1 {
		t.Fatalf("stats %+v", stats)
	}
	// The block path attaches what was recovered, so execution sees the
	// true sender.
	dec, _, err := frame.DecodeTxs(raw)
	if err != nil {
		t.Fatal(err)
	}
	if n := frame.ApplySenders(dec, ss); n != len(dec) {
		t.Fatalf("applied %d", n)
	}
	for i, tx := range dec {
		if a, _ := fx.signer.Sender(tx); a != truth[i] {
			t.Fatalf("tx %d executes as %s want %s", i, a, truth[i])
		}
	}
}

// TestPerfS2OnTrustsClaimedSenders: with the switch on, a flagged frame from
// a trusted gateway gets its list as is, with no recovery. The claim here
// is deliberately wrong, which proves nothing recovered it; the audit
// (every frame) counts the mismatch.
func TestPerfS2OnTrustsClaimedSenders(t *testing.T) {
	defer frame.SetPerfS2ForTest(true, 1)()
	before := frame.PerfS2StatsNow()
	fx := newS2Fixture(t)
	txs, truth := fx.txs(t, 12)
	claim := wrong(truth)
	raw, h := s2Frame(t, fx.gw, 1, txs, claim)
	ss, stats := fx.recoverOnce(t, raw, h, []types.Address{crypto.PubkeyToAddress(fx.gw.PublicKey)})
	assertSenders(t, ss, claim)
	if stats.Trusted != 1 || stats.Frames != 0 || stats.Txs != 0 {
		t.Fatalf("stats %+v", stats)
	}
	after := frame.PerfS2StatsNow()
	if after.Trusted-before.Trusted != 1 || after.Audited-before.Audited != 1 || after.Mismatch-before.Mismatch != 1 {
		t.Fatalf("s2 stats before %+v after %+v", before, after)
	}
	// An honest list audits clean.
	txs2, truth2 := fx.txs(t, 7)
	raw2, h2 := s2Frame(t, fx.gw, 2, txs2, truth2)
	ss2, _ := fx.recoverOnce(t, raw2, h2, []types.Address{crypto.PubkeyToAddress(fx.gw.PublicKey)})
	assertSenders(t, ss2, truth2)
	if m := frame.PerfS2StatsNow().Mismatch; m != after.Mismatch {
		t.Fatalf("honest list counted as mismatch (%d -> %d)", after.Mismatch, m)
	}
}

// TestPerfS2OnFallsBack: with the switch on, a frame without the flag, or a
// flagged frame from a gateway outside the trusted set, is recovered from
// the signatures as before.
func TestPerfS2OnFallsBack(t *testing.T) {
	defer frame.SetPerfS2ForTest(true, 0)()
	fx := newS2Fixture(t)
	trusted := []types.Address{crypto.PubkeyToAddress(fx.gw.PublicKey)}

	txs, truth := fx.txs(t, 9)
	raw, h := fx.fb.Frame(t, txs)
	ss, stats := fx.recoverOnce(t, raw, h, trusted)
	assertSenders(t, ss, truth)
	if stats.Trusted != 0 || stats.Frames != 1 {
		t.Fatalf("unflagged: stats %+v", stats)
	}

	txs, truth = fx.txs(t, 9)
	raw, h = s2Frame(t, fx.other, 1, txs, wrong(truth))
	ss, stats = fx.recoverOnce(t, raw, h, trusted)
	assertSenders(t, ss, truth)
	if stats.Trusted != 0 || stats.Frames != 1 {
		t.Fatalf("untrusted gateway: stats %+v", stats)
	}

	// No trusted gateway configured at all: nothing is trusted.
	txs, truth = fx.txs(t, 9)
	raw, h = s2Frame(t, fx.gw, 3, txs, wrong(truth))
	ss, stats = fx.recoverOnce(t, raw, h, nil)
	assertSenders(t, ss, truth)
	if stats.Trusted != 0 {
		t.Fatalf("empty trusted set: stats %+v", stats)
	}
}
