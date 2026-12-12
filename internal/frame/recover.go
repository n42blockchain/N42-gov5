// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

package frame

import (
	"context"
	"os"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/frame/store"
)

// Sender recovery at admission (docs/QS_MULTI_MILLION_DESIGN.md, P2a item
// a). A frame waits in the store for seconds before a block takes it; S90
// measured sender recovery at 344 ms of a 1,082 ms follower import. The
// recoverer moves that work to admission: every frame the store admits
// (FRM1 push, FRQ1 pull, the leader's local frames) is queued, a bounded
// worker pool decodes it and recovers each transaction's sender, and the
// result is cached with the frame (store.SetSenders). Build and import
// attach the cached senders to the decoded transactions (ApplySenders) and
// recover only what is missing. The cache is a per-object memo keyed by the
// signer it was recovered under, so a block whose signer differs simply
// re-derives: nothing here can change an execution verdict.

// EnvRecoverWorkers sizes the admission recovery pool (default 8).
const EnvRecoverWorkers = "N42_FRAME_RECOVER_WORKERS"

// DefaultRecoverWorkers is the default admission recovery pool size.
const DefaultRecoverWorkers = 8

// recoverQueueCap bounds the frames waiting for recovery. A frame that does
// not fit is not recovered here; its block recovers it at import.
const recoverQueueCap = 1 << 16

// RecoverWorkersFromEnv reads N42_FRAME_RECOVER_WORKERS.
func RecoverWorkersFromEnv() int {
	if v, err := strconv.Atoi(os.Getenv(EnvRecoverWorkers)); err == nil && v > 0 {
		return v
	}
	return DefaultRecoverWorkers
}

type recoverJob struct {
	h   types.Hash
	raw []byte
	// local: recover here even when another source (P8b attestations) is
	// expected to answer the frame (HurryLocal).
	local bool
	// aged: queued by a LocalAger (N42_FRAME_LOCAL_AFTER_MS), not counted
	// as a HurryLocal recovery.
	aged bool
}

// SenderRecoverer is the admission recovery pool. It implements
// store.Recoverer.
type SenderRecoverer struct {
	st     *store.Store
	signer func() transaction.Signer
	jobs   chan recoverJob
	// prio is the priority lane (Hurry): frames a block builder is held
	// on, taken by the workers before jobs.
	prio chan recoverJob

	pending                 atomic.Int64
	frames, txs, failed     atomic.Uint64
	dropped, gone, decodeKO atomic.Uint64
	skipped, deferred       atomic.Uint64
	attested, hurried       atomic.Uint64
	hurriedLocal, localRec  atomic.Uint64

	// src (optional) answers frames from another source (P8b: senders a
	// committee attests) and is told every frame recovered here.
	src SenderSource

	// trustedGW (perf/g5-s2): gateways whose frame sender lists are taken
	// as is under N42_PERF_S2_TRUST_SENDERS (see perf_s2.go).
	trustedGW map[types.Address]struct{}
	trusted   atomic.Uint64

	startOnce, stopOnce sync.Once
	cancel              context.CancelFunc
	wg                  sync.WaitGroup
	workers             int
}

// RecoverStats is a snapshot of the recoverer's counters.
type RecoverStats struct {
	Pending int64  // queued or being recovered
	Frames  uint64 // frames recovered and cached
	Txs     uint64 // senders recovered
	Failed  uint64 // transactions whose signature did not recover
	Dropped uint64 // frames not queued (queue full); recovered at import
	Gone    uint64 // frames that left the store before their recovery finished
	Skipped uint64 // frames a block claimed (or already cached) before their turn
	// Deferred: frames left to another source (P8b attestation);
	// Attested: frames whose senders the source had at their turn.
	Deferred, Attested uint64
	// Trusted (perf/g5-s2): frames whose senders came from the frame's own
	// list under N42_PERF_S2_TRUST_SENDERS, with no recovery.
	Trusted uint64
}

// NewSenderRecoverer returns a pool of workers (<= 0 selects the default)
// recovering senders under signer() (called per frame; nil result skips the
// frame) into st.
func NewSenderRecoverer(st *store.Store, signer func() transaction.Signer, workers int) *SenderRecoverer {
	if workers <= 0 {
		workers = DefaultRecoverWorkers
	}
	return &SenderRecoverer{st: st, signer: signer, jobs: make(chan recoverJob, recoverQueueCap),
		prio: make(chan recoverJob, recoverPrioCap), workers: workers}
}

// recoverPrioCap bounds the priority lane; a hurried frame that does not fit
// keeps its place in the ordinary queue.
const recoverPrioCap = 1 << 10

// SenderSource supplies frame senders from somewhere other than a local
// recovery (P8b attestations). Safe for concurrent use.
type SenderSource interface {
	// Senders returns frame h's senders when attested (n < 0: any count).
	Senders(h types.Hash, n int) []types.Address
	// Pending reports that h's senders are expected from the source: this
	// node does not recover h at admission.
	Pending(h types.Hash) bool
	// Recovered is told every frame this node recovered itself.
	Recovered(h types.Hash, ss *store.Senders)
}

// SetSource attaches the sender source (before Start).
func (r *SenderRecoverer) SetSource(src SenderSource) { r.src = src }

// Start launches the workers and attaches the recoverer to the store.
func (r *SenderRecoverer) Start(ctx context.Context) {
	r.startOnce.Do(func() {
		ctx, r.cancel = context.WithCancel(ctx)
		for i := 0; i < r.workers; i++ {
			r.wg.Add(1)
			go r.run(ctx)
		}
		r.st.SetRecoverer(r)
	})
}

// Stop detaches the recoverer and waits for the workers.
func (r *SenderRecoverer) Stop() {
	r.stopOnce.Do(func() {
		r.st.SetRecoverer(nil)
		if r.cancel != nil {
			r.cancel()
		}
		r.wg.Wait()
	})
}

// Submit queues frame h for recovery. It never blocks.
func (r *SenderRecoverer) Submit(h types.Hash, raw []byte) {
	r.pending.Add(1)
	select {
	case r.jobs <- recoverJob{h: h, raw: raw}:
	default:
		r.pending.Add(-1)
		r.dropped.Add(1)
	}
}

// Hurry queues frame h on the priority lane, ahead of the ordinary queue
// (store.Hurrier). It never blocks and reports whether h was queued. The
// frame's ordinary job, still queued, is skipped when its turn comes
// (BeginRecover finds the senders cached or the recovery running).
func (r *SenderRecoverer) Hurry(h types.Hash, raw []byte) bool {
	r.pending.Add(1)
	select {
	case r.prio <- recoverJob{h: h, raw: raw}:
		r.hurried.Add(1)
		return true
	default:
		r.pending.Add(-1)
		return false
	}
}

// HurryLocal is Hurry for a frame a block builder is held on
// (store.LocalHurrier, N42_FRAME_HELD_WAIT_MS): the frame is recovered here
// even when attestations are expected for it, unless they have arrived by
// its turn. It never blocks and reports whether h was queued.
func (r *SenderRecoverer) HurryLocal(h types.Hash, raw []byte) bool {
	r.pending.Add(1)
	select {
	case r.prio <- recoverJob{h: h, raw: raw, local: true}:
		r.hurriedLocal.Add(1)
		return true
	default:
		r.pending.Add(-1)
		return false
	}
}

// HurriedLocal returns the frames queued by HurryLocal since start and how
// many of them this node recovered instead of waiting for attestations.
func (r *SenderRecoverer) HurriedLocal() (queued, recovered uint64) {
	return r.hurriedLocal.Load(), r.localRec.Load()
}

// Hurried returns the frames queued on the priority lane since start.
func (r *SenderRecoverer) Hurried() uint64 { return r.hurried.Load() }

// Pending returns the frames queued or being recovered.
func (r *SenderRecoverer) Pending() int64 { return r.pending.Load() }

// Recovered returns the frames recovered and cached since start.
func (r *SenderRecoverer) Recovered() uint64 { return r.frames.Load() }

// Stats returns a snapshot of the counters.
func (r *SenderRecoverer) Stats() RecoverStats {
	return RecoverStats{Pending: r.pending.Load(), Frames: r.frames.Load(), Txs: r.txs.Load(),
		Failed: r.failed.Load(), Dropped: r.dropped.Load(), Gone: r.gone.Load(), Skipped: r.skipped.Load(), Deferred: r.deferred.Load(), Attested: r.attested.Load(), Trusted: r.trusted.Load()}
}

func (r *SenderRecoverer) run(ctx context.Context) {
	defer r.wg.Done()
	for {
		j, ok := r.next(ctx)
		if !ok {
			return
		}
		r.recoverOne(j)
		r.pending.Add(-1)
	}
}

// next returns the next frame to recover: the priority lane first, then
// the ordinary queue. It reports false once ctx is done.
func (r *SenderRecoverer) next(ctx context.Context) (recoverJob, bool) {
	select {
	case j := <-r.prio:
		return j, true
	default:
	}
	select {
	case <-ctx.Done():
		return recoverJob{}, false
	case j := <-r.prio:
		return j, true
	case j := <-r.jobs:
		return j, true
	}
}

// Outcomes of recoverOne.
const (
	outcomeNone     = iota // gone, skipped, deferred, no signer or undecodable
	outcomeAttested        // the source's senders were taken
	outcomeLocal           // recovered here
	outcomeTrusted         // perf/g5-s2: taken from the frame's sender list
)

func (r *SenderRecoverer) recoverOne(j recoverJob) (outcome int) {
	batch := store.StoreBatchOn()
	// perf/g5-s2: a frame whose senders are trusted from its own list is
	// never left to another source; it costs no recovery here.
	claimed := r.trustedSenders(j.raw)
	if claimed == nil && batch && r.src != nil && !j.local && r.src.Senders(j.h, -1) == nil && r.src.Pending(j.h) {
		// N42_FRAME_STORE_BATCH: another source answers for this frame and
		// has not yet. The serial path claims it, finds the same and
		// releases the claim, leaving the store as it was; this leaves the
		// store alone (two write locks per frame on every node outside the
		// frame's committee). Frames gone or cached count as deferred here.
		r.deferred.Add(1)
		return outcomeNone
	}
	// A block already resolved it (its import's sender job recovers it),
	// its senders are cached, or another path is recovering it right now:
	// recovering it here would be the same work twice (P7, P8a). The claim
	// is atomic with the store, so exactly one path recovers each frame.
	var t store.RecoverTicket
	if batch {
		t = r.st.BeginRecoverCombined(j.h, true)
	} else {
		t = r.st.BeginRecover(j.h, true)
	}
	if !t.Stored {
		r.gone.Add(1)
		return outcomeNone
	}
	if !t.Own {
		r.skipped.Add(1)
		return outcomeNone
	}
	var ss *store.Senders
	// A bad frame costs its own recovery, never the worker; the claim is
	// released either way so a block recovers what this did not.
	defer func() {
		if recover() != nil {
			outcome = outcomeNone
		}
		if batch {
			r.st.FinishRecoverAsync(t, ss)
		} else {
			r.st.FinishRecover(t, ss)
		}
	}()
	signer := r.signer()
	if signer == nil {
		return outcomeNone
	}
	if claimed != nil {
		// RULE-BREAKING (N42_PERF_S2_TRUST_SENDERS): no signature recovery;
		// the gateway's list is cached as this node's senders.
		ss = &store.Senders{Signer: signer, Addrs: claimed}
		r.trusted.Add(1)
		perfS2Trusted.Add(1)
		auditTrusted(signer, j.h, j.raw, claimed)
		return outcomeTrusted
	}
	if r.src != nil {
		if addrs := r.src.Senders(j.h, -1); addrs != nil {
			ss = &store.Senders{Signer: signer, Addrs: addrs}
			r.attested.Add(1)
			return outcomeAttested
		}
		if j.local {
			// A held builder needs it now (or it is late): recover it here.
			if !j.aged {
				r.localRec.Add(1)
			}
		} else if r.src.Pending(j.h) {
			// Another source answers for this frame: leave it.
			r.deferred.Add(1)
			return outcomeNone
		}
	}
	got, failed, err := RecoverSenders(signer, j.raw)
	if err != nil {
		r.decodeKO.Add(1)
		return outcomeNone
	}
	ss = got
	r.failed.Add(uint64(failed))
	r.frames.Add(1)
	r.txs.Add(uint64(len(got.Addrs) - failed))
	if r.src != nil {
		r.src.Recovered(j.h, got)
	}
	return outcomeLocal
}

// RecoverSenders decodes one frame and recovers its transactions' senders
// under signer, aligned with DecodeTxs. It returns how many did not recover
// (zero address in the result).
//
// The decoded transactions die here (only their senders are kept), so
// under N42_TX_DECODE_POOL their storage is pooled across frames.
func RecoverSenders(signer transaction.Signer, raw []byte) (*store.Senders, int, error) {
	var f Frame
	if err := decodeEnvelope(raw, &f); err != nil {
		return nil, 0, err
	}
	var rd *recoverDecode
	var txs []*transaction.Transaction
	var err error
	if f.TxType == TxTypeEthereum && TxDecodePoolEnabled() {
		rd = recoverDecodePool.Get().(*recoverDecode)
		rd.dec.Reset(int(f.TxCount))
		txs, _, err = decodeFrameInto(&f, &rd.dec, rd.txs[:0])
		if err != nil {
			// The partial decode is discarded with the pooled state.
			clear(rd.txs[:cap(rd.txs)])
			rd.txs = rd.txs[:0]
			recoverDecodePool.Put(rd)
			return nil, 0, err
		}
	} else {
		txs, _, err = decodeFrameInto(&f, nil, make([]*transaction.Transaction, 0, f.TxCount))
		if err != nil {
			return nil, 0, err
		}
	}
	ss := &store.Senders{Signer: signer, Addrs: make([]types.Address, len(txs))}
	failed := 0
	// SendersBatch is signer.Sender per transaction, its Keccak steps four
	// at a time; chunks keep the error slots on the stack.
	const chunk = 64
	var errs [chunk]error
	for lo := 0; lo < len(txs); lo += chunk {
		hi := min(lo+chunk, len(txs))
		clear(errs[:])
		part := txs[lo:hi]
		transaction.SendersBatch(signer, part, ss.Addrs[lo:hi], errs[:len(part)])
		for j, tx := range part {
			if tx == nil || errs[j] != nil {
				ss.Addrs[lo+j] = types.Address{}
				failed++
			}
		}
	}
	if rd != nil {
		// Nothing below holds a transaction: Sender returned and only the
		// addresses were kept. Transactions the general decoder made (not
		// from the slab) are dropped with the slice's contents.
		clear(txs)
		rd.txs = txs[:0]
		recoverDecodePool.Put(rd)
	}
	return ss, failed, nil
}

// recoverDecode is admission recovery's reusable decode state.
type recoverDecode struct {
	dec transaction.EthBatchDecoder
	txs []*transaction.Transaction
}

var recoverDecodePool = sync.Pool{New: func() any { return new(recoverDecode) }}

// ApplySenders attaches cached senders to a frame's decoded transactions
// (txs must be that frame's DecodeTxs output) and returns how many it
// attached. A nil or misaligned cache attaches nothing.
func ApplySenders(txs []*transaction.Transaction, ss *store.Senders) int {
	n, _ := ApplySendersDeclared(txs, ss)
	return n
}

// ApplySendersDeclared is ApplySenders that also reports whether any of
// txs declares a sender of its own (a From field in its encoding), which
// the import's sender gate must then check against the signature.
func ApplySendersDeclared(txs []*transaction.Transaction, ss *store.Senders) (int, bool) {
	if ss == nil || ss.Signer == nil || len(ss.Addrs) != len(txs) {
		return 0, true
	}
	n := 0
	declared := false
	for i, tx := range txs {
		if tx == nil {
			continue
		}
		if tx.From() != nil {
			declared = true
		}
		if ss.Addrs[i] == (types.Address{}) {
			continue
		}
		// Block resolution and the block's sender job both apply a frame's
		// senders; the second store would only box the same sigCache again
		// (1.5 GB of 47 allocated per 20 s in S101).
		if tx.HasSenderMemo(ss.Signer) {
			n++
			continue
		}
		tx.SetSenderMemo(ss.Signer, ss.Addrs[i])
		n++
	}
	return n, declared
}
