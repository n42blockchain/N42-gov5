// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package frame

import (
	"os"
	"strconv"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/frame/store"
	"github.com/n42blockchain/N42/log"
)

// perf/g5-s2 (RULE-BREAKING, perf branches only).
//
// EnvPerfS2TrustSenders is N42_PERF_S2_TRUST_SENDERS: with "1", admission
// recovery takes the senders of a TxTypeSendersFlag frame from the list the
// frame carries instead of recovering them from the transaction signatures,
// when the frame's gateway is in the node's explicit N42_FRAME_GATEWAYS
// allowlist (SenderRecoverer.SetTrustedGateways). The gateway signature
// over the frame, list included, was checked when the store admitted the
// frame (FRM1 and FRQ1 admission both verify it); nothing checks that the
// listed senders signed the transactions, so sender correctness rests on
// the gateway alone. Off (the default), the list is never read. The node
// refuses the switch on a Profile-1 genesis or chain id 94
// (internal.checkPerfS2Config).
const EnvPerfS2TrustSenders = "N42_PERF_S2_TRUST_SENDERS"

// EnvPerfS2Audit is N42_PERF_S2_AUDIT: under N42_PERF_S2_TRUST_SENDERS one
// trusted frame in N (default 64, 0 = off) is also recovered from the
// signatures and compared; mismatches are counted and logged.
const EnvPerfS2Audit = "N42_PERF_S2_AUDIT"

var (
	perfS2Trust      atomic.Bool
	perfS2AuditEvery atomic.Int64

	perfS2Trusted, perfS2Audited, perfS2Mismatch atomic.Uint64
	perfS2AuditSeq                               atomic.Uint64
)

func init() {
	perfS2Trust.Store(os.Getenv(EnvPerfS2TrustSenders) == "1")
	every := int64(64)
	if v, err := strconv.Atoi(os.Getenv(EnvPerfS2Audit)); err == nil && v >= 0 {
		every = int64(v)
	}
	perfS2AuditEvery.Store(every)
}

// PerfS2TrustSenders reports N42_PERF_S2_TRUST_SENDERS.
func PerfS2TrustSenders() bool { return perfS2Trust.Load() }

// PerfS2AuditEvery returns N42_PERF_S2_AUDIT (0 = no audit).
func PerfS2AuditEvery() int64 { return perfS2AuditEvery.Load() }

// SetPerfS2ForTest switches N42_PERF_S2_TRUST_SENDERS and the audit period
// and returns the restore.
func SetPerfS2ForTest(on bool, auditEvery int64) func() {
	prevOn, prevEvery := perfS2Trust.Swap(on), perfS2AuditEvery.Swap(auditEvery)
	return func() {
		perfS2Trust.Store(prevOn)
		perfS2AuditEvery.Store(prevEvery)
	}
}

// PerfS2Stats is a snapshot of the trusted-sender counters.
type PerfS2Stats struct {
	Trusted  uint64 // frames whose senders were taken from the frame
	Audited  uint64 // trusted frames also recovered for the audit
	Mismatch uint64 // audited frames whose recovered senders differ
}

// PerfS2StatsNow returns the trusted-sender counters.
func PerfS2StatsNow() PerfS2Stats {
	return PerfS2Stats{Trusted: perfS2Trusted.Load(), Audited: perfS2Audited.Load(), Mismatch: perfS2Mismatch.Load()}
}

// SetTrustedGateways sets the gateways whose sender lists are trusted under
// N42_PERF_S2_TRUST_SENDERS (before Start). Only the explicit gateway
// allowlist belongs here, never the validator set.
func (r *SenderRecoverer) SetTrustedGateways(gws []types.Address) {
	m := make(map[types.Address]struct{}, len(gws))
	for _, g := range gws {
		m[g] = struct{}{}
	}
	r.trustedGW = m
}

// trustedSenders returns the senders frame raw carries when the switch is
// on, the frame has TxTypeSendersFlag and its gateway is trusted; nil
// otherwise (the caller recovers as usual). Addrs has one entry per frame
// entry: when DecodeTxs drops an entry the lengths differ and ApplySenders
// attaches nothing, so the import recovers that frame itself.
func (r *SenderRecoverer) trustedSenders(raw []byte) []types.Address {
	if !PerfS2TrustSenders() || len(r.trustedGW) == 0 {
		return nil
	}
	var f Frame
	if err := decodeEnvelope(raw, &f); err != nil || !f.HasSenders {
		return nil
	}
	if _, ok := r.trustedGW[f.Gateway]; !ok {
		return nil
	}
	return f.ClaimedSenders()
}

// auditTrusted recovers every PerfS2AuditEvery-th trusted frame from its
// signatures and counts a mismatch with the frame's list.
func auditTrusted(signer transaction.Signer, h types.Hash, raw []byte, claimed []types.Address) {
	every := PerfS2AuditEvery()
	if every <= 0 || perfS2AuditSeq.Add(1)%uint64(every) != 0 {
		return
	}
	got, _, err := RecoverSenders(signer, raw)
	perfS2Audited.Add(1)
	if err == nil && sendersEqual(got, claimed) {
		return
	}
	n := perfS2Mismatch.Add(1)
	if n == 1 || n%1024 == 0 {
		log.Warn("PERF S2 audit: frame senders differ from the signatures", "frame", h, "mismatches", n, "err", err)
	}
}

func sendersEqual(got *store.Senders, claimed []types.Address) bool {
	if got == nil || len(got.Addrs) != len(claimed) {
		return false
	}
	for i := range claimed {
		if got.Addrs[i] != claimed[i] {
			return false
		}
	}
	return true
}
