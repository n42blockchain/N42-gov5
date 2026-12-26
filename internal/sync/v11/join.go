// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package v11

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// JoinOptions configures FetchBundle.
type JoinOptions struct {
	Config  *params.ChainConfig
	Genesis types.Hash
	// Dir receives the bundle; it must be empty or absent.
	Dir string
	// ManifestPage and TwigBatch size the requests (defaults 4096 and 64);
	// TwigBytes is the per-reply budget (default 5 MiB, which a line of 1 Mbit/s
	// carries within RequestTimeout).
	ManifestPage uint32
	TwigBatch    uint32
	TwigBytes    uint32
	// StatusWait is how long to keep asking for qmdb_status while no peer
	// has a published snapshot yet (a server builds one on first request).
	StatusWait time.Duration
	// RequestTimeout bounds one request (default 60 s).
	RequestTimeout time.Duration
	// Progress is how many new twigs make a round count as progress (default 64).
	Progress int
	// Far is how many blocks below the newest pivot on offer another one is far
	// (default 1024).
	Far uint64
	// SlowAnswer is the time from which an answer is slow (default 20 s).
	SlowAnswer time.Duration
	// Pause is the first pause between two rounds over the peers (default 15 s); it
	// doubles up to 5 minutes while no round makes progress.
	// Rounds is how often the peers are asked for their pivots before the fetch
	// ends with an error; 0 goes on until the context ends.
	Pause  time.Duration
	Rounds int
	Logger log.Logger
}

// ErrJoinRefused marks data that failed verification; the peer that sent it
// is asked last and the next source is tried.
var ErrJoinRefused = errors.New("state sync: refused")

func refused(format string, a ...interface{}) error {
	return fmt.Errorf("%w: %w", ErrJoinRefused, fmt.Errorf(format, a...))
}

// sources are the peers serving one pivot, in the order in which they are asked.
type sources struct {
	ctx     context.Context
	timeout time.Duration // one request
	slow    time.Duration // JoinOptions.SlowAnswer
	until   time.Time     // end of the turn of the source that is asked
	waited  time.Duration // how long the last call waited because the source asked for it
	poor    int           // slow answers with little in them, one after the other
	from    time.Time     // when the bytes of rated began to count
	rated   uint64        // bytes in answers since then
	peers   []*Peer
	faults  map[*Peer]int // failed answers, over all pivots
	kept    *kept
	far     bool // the pivot is far below the newest on offer
	log     log.Logger
}

// turnRequests bounds the turn of one source in a step that takes several requests,
// as a multiple of the time for one.
const turnRequests = 10

func (s *sources) call(f func(ctx context.Context) error) (err error) {
	s.waited, err = request(s.ctx, s.timeout, s.until, f)
	return err
}

// The time a source names with RATE_LIMITED counts within these bounds.
const (
	minRetryAfter = 10 * time.Millisecond
	maxRetryAfter = 10 * time.Second
)

// request makes one request, which ends at until at the latest. A source that answers
// RATE_LIMITED is asked again after the time it names, for as long as one request may
// take. waited is the time before the last attempt.
func request(ctx context.Context, timeout time.Duration, until time.Time, f func(ctx context.Context) error) (waited time.Duration, err error) {
	began := time.Now()
	for {
		end := time.Now().Add(timeout)
		if until.Before(end) {
			end = until
		}
		c, cancel := context.WithDeadline(ctx, end)
		err = f(c)
		cancel()
		if !rateLimited(err) {
			return waited, err
		}
		after := retryAfter(err)
		if again := time.Now().Add(after); again.After(until) || again.After(began.Add(timeout)) {
			return waited, err
		}
		if stopped := sleep(ctx, after); stopped != nil {
			return waited, stopped
		}
		waited = time.Since(began)
	}
}

func rateLimited(err error) bool {
	var code *syncwire.CodeError
	return errors.As(err, &code) && code.Code == syncwire.CodeRateLimited
}

// retryAfter is the time in a RATE_LIMITED answer, which is in decimal milliseconds.
// Without a number it is a second.
func retryAfter(err error) time.Duration {
	var code *syncwire.CodeError
	if !errors.As(err, &code) {
		return 0
	}
	ms, bad := strconv.ParseUint(code.Msg, 10, 32)
	if bad != nil {
		return time.Second
	}
	return min(max(time.Duration(ms)*time.Millisecond, minRetryAfter), maxRetryAfter)
}

// poorAnswers is how many slow answers with little in them end a step.
const poorAnswers = 5

// All sources together have to give rateBytes in every rateTime, which is 0.22 Mbit/s.
// A line of 1 Mbit/s gives four times as much.
const (
	rateTime  = 10 * time.Minute
	rateBytes = 16 << 20
)

// pace looks at an answer that was taken, with this many bytes. The source of a short
// or a slow one is asked last from now on, without a fault. With little in the answer
// it is asked after all others, and otherwise only after those that have no more
// faults: a slow line does more than a source that never answers. The step ends with an
// error after several slow ones in a row with little in them, when every source had
// its turn, and when the sources stay below the least rate. What was fetched is kept,
// so little is lost with another pivot.
func (s *sources) pace(took time.Duration, size uint64, short, little bool) error {
	slow, now := took >= s.slow, time.Now()
	if short || slow {
		s.toEnd()
		if !little {
			sort.SliceStable(s.peers, func(i, j int) bool { return s.faults[s.peers[i]] < s.faults[s.peers[j]] })
		}
	}
	if s.from.IsZero() {
		s.from = now.Add(-took)
	}
	s.rated += size
	if d := now.Sub(s.from); d >= rateTime {
		rated := s.rated
		s.from, s.rated = now, 0
		if rated < rateBytes {
			return fmt.Errorf("state sync: only %d bytes in %s", rated, d.Round(time.Second))
		}
	}
	if !slow || !little {
		s.poor = 0
		return nil
	}
	if s.poor++; s.poor < poorAnswers || s.poor < len(s.peers) {
		return nil
	}
	return fmt.Errorf("state sync: %d slow answers in a row with little in them", s.poor)
}

// toEnd moves the first peer behind the others and returns it.
func (s *sources) toEnd() *Peer {
	p := s.peers[0]
	s.peers = append(s.peers[1:len(s.peers):len(s.peers)], p)
	return p
}

// askLast moves the first peer behind the others. A hollow last twig and a missing
// code count against nobody: an honest server can have no records for the one, and
// not have the other or not give it for its size. RATE_LIMITED is no fault either.
func (s *sources) askLast(err error) {
	p := s.toEnd()
	if !errors.Is(err, syncwire.ErrHollowLastTwig) && !errors.Is(err, errCodeMissing) && !rateLimited(err) {
		s.faults[p]++
	}
}

// settled reports whether asking the same peer for the same bytes again is of no
// use: they were refused, or the peer doesn't have them.
func settled(err error) bool {
	var code *syncwire.CodeError
	return errors.Is(err, ErrJoinRefused) || errors.Is(err, ErrTwigsFault) ||
		errors.As(err, &code) && code.Code == syncwire.CodeResourceUnavailable
}

// try asks the sources in turn, each once, until f takes an answer. One that fails
// is asked last. The error is one that isn't settled, if there is any.
func (s *sources) try(what string, f func(p *Peer) error) error {
	var last error
	for n := len(s.peers); n > 0; n-- {
		p := s.peers[0]
		s.until = time.Now().Add(turnRequests * s.timeout)
		err := f(p)
		if err == nil {
			return nil
		}
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		s.log.Warn("state sync: source failed, it is asked last", "peer", p, "step", what, "err", err)
		s.askLast(err)
		if last == nil || !settled(err) {
			last = err
		}
	}
	return fmt.Errorf("state sync: %s: no source left: %w", what, last)
}

// kept holds the verified twigs and codes between two rounds, for the same pivot or
// for another one. A twig is bound to its two roots, not to a pivot, so it is used
// again where the manifest in force has the same roots for it.
type kept struct {
	pivot types.Hash // whose manifest is in force
	twigs []syncwire.ServedTwig
	have  []bool
	n     int // twigs that are there
	got   int // twigs taken from answers so far
	codes map[types.Hash][]byte
	far   bool  // the pivot is far below the newest on offer
	aside *kept // the twigs from before a far pivot
}

// refit goes over to another manifest. Every twig is verified against it again, and
// the others are let go, so that no more than one state is in memory. For a far
// pivot, one much lower than the newest on offer, all twigs that were there are put
// aside instead, until a pivot that isn't far takes over; up to two states are in
// memory then.
func (k *kept) refit(pivot types.Hash, roots []syncwire.TwigRoots, nextSlot uint64, far bool) {
	old := *k
	k.pivot, k.far, k.aside = pivot, far, nil
	k.twigs, k.have, k.n = make([]syncwire.ServedTwig, len(roots)), make([]bool, len(roots)), 0
	if far {
		if k.aside = old.aside; !old.far {
			k.aside = &old
		}
	}
	for _, from := range []*kept{&old, old.aside} {
		if from == nil {
			continue
		}
		for i := range min(len(from.twigs), len(roots)) {
			tw := from.twigs[i]
			if from.have[i] && !k.have[i] && tw.Roots == roots[i] && checkTwig(syncwire.TwigChunk{TwigID: tw.ID, Bits: tw.Bits, Records: tw.Records}, roots[i], nextSlot) == nil {
				k.put(tw)
			}
		}
	}
}

func (k *kept) put(tw syncwire.ServedTwig) {
	if !k.have[tw.ID] {
		k.have[tw.ID] = true
		k.n++
	}
	k.twigs[tw.ID] = tw
}

// missing returns the first run of twigs that are not there, up to most.
func (k *kept) missing(from, most uint64) (first, count uint64) {
	for first = from; first < uint64(len(k.have)) && k.have[first]; first++ {
	}
	for count < most && first+count < uint64(len(k.have)) && !k.have[first+count] {
		count++
	}
	return first, count
}

// forgetUnnamed lets go of the twigs with a live record that has no preimage. Those
// are the only ones that can differ between two sources and yet verify. Those put
// aside are looked at too, or they would come back with the next pivot.
func (k *kept) forgetUnnamed() {
	for i := range k.twigs {
		if k.have[i] && slices.ContainsFunc(k.twigs[i].Records, func(r syncwire.Record) bool { return r.Kind == syncwire.KindLive }) {
			k.twigs[i], k.have[i] = syncwire.ServedTwig{}, false
			k.n--
		}
	}
	if k.aside != nil {
		k.aside.forgetUnnamed()
	}
}

// chunkSize is about the length of c on the wire.
func chunkSize(c syncwire.TwigChunk) (n uint64) {
	for _, r := range c.Records {
		n += 33 + uint64(len(r.Preimage)+len(r.Value))
	}
	return n
}

// codeSize is about the length of codes on the wire. A small one counts as 2 KiB:
// with many of those the time goes into the requests, not into the bytes.
func codeSize(codes [][]byte) (n uint64) {
	for _, c := range codes {
		n += max(2048, uint64(len(c)))
	}
	return n
}

// A pivot is held for heldRounds rounds without progress, and for as many in all
// while another one is on offer (JoinOptions.Progress).
const heldRounds = 5

// A far pivot (JoinOptions.Far) is tried only after farRounds rounds in which the
// newest one was given up.
const farRounds = 3

// progress reports whether a round with this many new twigs counts as one.
func (o JoinOptions) progress(got int) bool {
	if o.Progress == 0 {
		return got >= 64
	}
	return got >= o.Progress
}

// hold counts the rounds of one pivot.
type hold struct{ rounds, idle int }

// on counts a round, with progress or without, and reports whether the pivot may be
// held for another one.
func (h *hold) on(more, other bool) bool {
	h.rounds++
	if h.idle++; more {
		h.idle = 0
	}
	return h.idle < heldRounds && (!other || h.rounds < heldRounds)
}

// maxPause bounds the pause between two rounds.
const maxPause = 5 * time.Minute

// nextPause doubles the pause after a round without progress, and begins again with
// the first one after a round with it.
func nextPause(pause, first time.Duration, more bool) time.Duration {
	if more {
		return first
	}
	return max(first, min(2*pause, maxPause))
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// manifest fetches every twig root and next_slot. The state root settles neither
// alone: the page that ends at the last twig settles the twig count, and the
// records of the last twig settle next_slot. So one peer gives all pages and the
// last twig before the values are used, and the next one begins again.
func (s *sources) manifest(pivot uint64, pivotHash types.Hash, root types.Hash, opts JoinOptions) (nextSlot uint64, roots []syncwire.TwigRoots, err error) {
	err = s.try("manifest", func(p *Peer) (err error) {
		nextSlot, roots, err = manifestFrom(p, s.call, pivot, pivotHash, root, opts)
		return err
	})
	return nextSlot, roots, err
}

func manifestFrom(p *Peer, call func(func(context.Context) error) error, pivot uint64, pivotHash types.Hash, root types.Hash, opts JoinOptions) (nextSlot uint64, roots []syncwire.TwigRoots, err error) {
	var twigCount uint64
	for {
		first := uint64(len(roots))
		var page syncwire.ManifestPage
		req := syncwire.ManifestRequest{PivotHash: pivotHash, FirstTwig: first, Count: opts.ManifestPage}
		if err := call(func(c context.Context) (err error) { page, err = p.Manifest(c, req); return }); err != nil {
			return 0, nil, err
		}
		if page.PivotNumber != pivot || types.Hash(page.PivotHash) != pivotHash || page.FirstTwig != first {
			return 0, nil, refused("manifest page for %d %x from %d", page.PivotNumber, page.PivotHash, page.FirstTwig)
		}
		if err := syncwire.VerifyManifestPage(page, root); err != nil {
			return 0, nil, refused("manifest page from twig %d: %v", first, err)
		}
		if first == 0 {
			nextSlot, twigCount = page.NextSlot, page.TwigCount
		} else if page.NextSlot != nextSlot || page.TwigCount != twigCount {
			return 0, nil, refused("manifest pages disagree on next_slot")
		}
		if twigCount == 0 {
			return nextSlot, nil, nil
		}
		if len(page.Twigs) == 0 {
			return 0, nil, refused("empty manifest page")
		}
		roots = append(roots, page.Twigs...)
		if uint64(len(roots)) >= twigCount {
			break
		}
	}
	last := twigCount - 1
	var chunks []syncwire.TwigChunk
	req := syncwire.TwigsRequest{PivotHash: pivotHash, FirstTwig: last, TwigCount: 1, FromSlot: last * syncwire.TwigSize, MaxBytes: opts.TwigBytes}
	if err := call(func(c context.Context) (err error) { chunks, _, err = p.Twigs(c, req); return }); err != nil {
		return 0, nil, err
	}
	if len(chunks) != 1 {
		return 0, nil, refused("%d chunks for the last twig", len(chunks))
	}
	if err := checkTwig(chunks[0], roots[last], nextSlot); err != nil {
		return 0, nil, err
	}
	return nextSlot, roots, nil
}

// checkTwig is VerifyTwig and the rule for the wire that a live record without its
// preimage is an empty account, with the single byte 00 as its value.
func checkTwig(c syncwire.TwigChunk, want syncwire.TwigRoots, nextSlot uint64) error {
	if err := syncwire.VerifyTwig(c, want, nextSlot); err != nil {
		return refused("twig %d: %w", c.TwigID, err)
	}
	for i, r := range c.Records {
		if r.Kind == syncwire.KindLive && !bytes.Equal(r.Value, []byte{0}) {
			return refused("twig %d: live record %d without preimage is not an empty account", c.TwigID, i)
		}
	}
	return nil
}

// twigs fetches every twig that isn't there yet. The twigs of an answer are taken
// over only when all of them are verified.
func (s *sources) twigs(pivotHash types.Hash, nextSlot uint64, roots []syncwire.TwigRoots, opts JoinOptions) ([]syncwire.ServedTwig, error) {
	k := s.kept
	k.refit(pivotHash, roots, nextSlot, s.far)
	if k.n > 0 {
		s.log.Info("state sync: twigs of an earlier round are used again", "twigs", k.n, "of", len(roots))
	}
	next := uint64(0)
	for {
		first, count := k.missing(next, uint64(opts.TwigBatch))
		if count == 0 {
			return k.twigs, nil
		}
		next = first
		var took time.Duration
		var size uint64
		var short, little bool
		if err := s.try("twigs", func(p *Peer) error {
			var chunks []syncwire.TwigChunk
			var end *syncwire.TwigsEnd
			began := time.Now()
			req := syncwire.TwigsRequest{PivotHash: pivotHash, FirstTwig: first, TwigCount: uint32(count), FromSlot: first * syncwire.TwigSize, MaxBytes: opts.TwigBytes}
			if err := s.call(func(c context.Context) (err error) { chunks, end, err = p.Twigs(c, req); return }); err != nil {
				return err
			}
			took = time.Since(began) - s.waited
			if len(chunks) == 0 { // an END alone says nothing wrong
				return fmt.Errorf("no twig from %d", first)
			}
			for _, c := range chunks {
				if err := checkTwig(c, roots[c.TwigID], nextSlot); err != nil {
					return err
				}
			}
			for _, c := range chunks {
				k.put(syncwire.ServedTwig{ID: c.TwigID, Bits: c.Bits, Records: c.Records, Roots: roots[c.TwigID]})
			}
			k.got += len(chunks)
			size = 0
			for _, c := range chunks {
				size += chunkSize(c)
			}
			part := len(chunks) < int(count) // a complete answer is neither short nor has it little in it
			little = part && size < req.Budget()/2
			short = little || part && (end == nil || end.Reason != syncwire.ReasonByteBudget)
			return nil
		}); err != nil {
			return nil, err
		}
		if err := s.pace(took, size, short, little); err != nil {
			if _, left := k.missing(next, 1); left > 0 { // a step that has everything is done
				return nil, err
			}
		}
		if k.n%4096 < int(opts.TwigBatch) {
			s.log.Info("state sync: twigs", "fetched", k.n, "of", len(roots))
		}
	}
}

// FetchBundle downloads the state of a committed pivot from peers and writes
// it to opts.Dir as a profile-1 snapshot bundle (snapshotjoin layout), which
// snapshotjoin.Import then verifies and installs. Every piece is verified as
// it arrives: the commit QC against the genesis validator set, the header
// chain from the QC's block down to P-255, each manifest page's range proof
// and each twig against header(P+1).Root, the plain-state rows against the
// twig records (LIVE_P preimages) and each bytecode against its hash.
//
// The highest pivot comes first, or the one with the better sources when both were
// given up equally often. One that can't be fetched is given up for the
// next that is on offer; after all of them the peers are asked for their pivots
// again, after a pause that grows. What was verified is kept for the next round.
//
// A pivot with verified twigs is held: when a request fails, but not because the
// answer was refused or the pivot is gone, the next round begins with the same pivot
// and the same peers, within the bounds of hold. One far below the newest on offer
// has to wait (farRounds), and what was fetched before it is put aside. The status names only the newest
// pivot of a peer, which may serve the one before it too.
func FetchBundle(ctx context.Context, peers []*Peer, opts JoinOptions) (*snapshotjoin.Manifest, error) {
	lg := opts.Logger
	if lg == nil {
		lg = log.New()
	}
	if opts.ManifestPage == 0 {
		opts.ManifestPage = 4096
	}
	if opts.TwigBatch == 0 || opts.TwigBatch > syncwire.MaxTwigsPerRequest {
		opts.TwigBatch = 64
	}
	if opts.TwigBytes == 0 {
		opts.TwigBytes = 5 << 20
	}
	if opts.RequestTimeout == 0 {
		opts.RequestTimeout = time.Minute
	}
	if opts.SlowAnswer == 0 {
		opts.SlowAnswer = 20 * time.Second
	}
	if opts.Far == 0 {
		opts.Far = 1024
	}
	if opts.Pause == 0 {
		opts.Pause = 15 * time.Second
	}
	id, err := snapshotjoin.IdentityFor(opts.Config, opts.Genesis)
	if err != nil {
		return nil, err
	}
	if err := emptyDir(opts.Dir); err != nil {
		return nil, err
	}
	started := time.Now()

	// 1. The pivots on offer; the peers advertising one serve it.
	deadline := started.Add(opts.StatusWait)
	faults, givenUp := map[*Peer]int{}, map[pivotID]int{}
	verified, pause, seen := &kept{codes: map[types.Hash][]byte{}}, opts.Pause, false
	var held *offer
	var rounds hold // of the held pivot
	failed := 0     // rounds in which the newest pivot was given up
	for round := 1; ; round++ {
		offers := askPivots(ctx, peers, opts, lg)
		for len(offers) == 0 && !seen && ctx.Err() == nil && time.Now().Before(deadline) {
			if err := sleep(ctx, 2*time.Second); err != nil {
				return nil, err
			}
			offers = askPivots(ctx, peers, opts, lg)
		}
		if len(offers) == 0 && !seen {
			return nil, errors.New("state sync: no peer serves a pivot")
		}
		seen = true
		sort.SliceStable(offers, func(i, j int) bool {
			a, b := offers[i], offers[j]
			if x, y := givenUp[a.pivotID], givenUp[b.pivotID]; x != y {
				return x < y
			}
			if x, y := a.leastFaults(faults), b.leastFaults(faults); x != y {
				return x < y
			}
			return a.number > b.number
		})
		if held != nil {
			offers = held.first(offers)
		}
		var newest uint64
		for _, o := range offers {
			newest = max(newest, o.number)
		}
		far := func(o *offer) bool { return newest-o.number > opts.Far }
		other := len(offers) > 1 // also one that has to wait
		if failed < farRounds {
			offers = slices.DeleteFunc(offers, func(o *offer) bool {
				wait := far(o) && (held == nil || o.pivotID != held.pivotID)
				if wait {
					lg.Info("state sync: pivot far below the newest on offer, it has to wait", "pivot", o.number, "newest", newest)
				}
				return wait
			})
		}
		last, before := errors.New("no peer serves a pivot"), verified.got
		for _, o := range offers {
			sort.SliceStable(o.peers, func(i, j int) bool { return faults[o.peers[i]] < faults[o.peers[j]] })
			src := &sources{ctx: ctx, timeout: opts.RequestTimeout, slow: opts.SlowAnswer, peers: o.peers, faults: faults, kept: verified, far: far(o), log: lg}
			lg.Info("state sync: pivot chosen", "pivot", o.number, "hash", o.hash, "sources", len(o.peers))
			got := verified.got
			st, err := fetchPivot(src, id, o.pivotID, opts)
			if err == nil {
				return st.bundle(opts, id.ChainID, started, lg)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			last = err
			if rounds.on(opts.progress(verified.got-got), other) && !settled(err) && verified.pivot == o.hash && verified.n > 0 {
				held = o
				break
			}
			held, rounds = nil, hold{}
			givenUp[o.pivotID]++
			if o.number == newest {
				failed++
			}
			lg.Warn("state sync: pivot given up", "pivot", o.number, "hash", o.hash, "err", err)
		}
		if opts.Rounds > 0 && round >= opts.Rounds {
			return nil, fmt.Errorf("state sync: no pivot fetched in %d rounds: %w", round, last)
		}
		if more := opts.progress(verified.got - before); round > 1 || more {
			pause = nextPause(pause, opts.Pause, more)
		}
		lg.Warn("state sync: no pivot could be fetched, asking every peer again", "round", round, "in", pause, "keptTwigs", verified.n, "err", last)
		if err := sleep(ctx, pause); err != nil {
			return nil, err
		}
	}
}

type pivotID struct {
	number uint64
	hash   types.Hash
}

// offer is a pivot with the peers that advertise it.
type offer struct {
	pivotID
	peers []*Peer
}

// leastFaults is the number of faults of the best source of o.
func (o *offer) leastFaults(faults map[*Peer]int) int {
	least := faults[o.peers[0]]
	for _, p := range o.peers[1:] {
		least = min(least, faults[p])
	}
	return least
}

// first puts o before the other offers, with the peers that offer it now.
func (o *offer) first(offers []*offer) []*offer {
	out := []*offer{{pivotID: o.pivotID, peers: slices.Clone(o.peers)}}
	for _, other := range offers {
		if other.pivotID != o.pivotID {
			out = append(out, other)
			continue
		}
		for _, p := range other.peers {
			if !slices.Contains(out[0].peers, p) {
				out[0].peers = append(out[0].peers, p)
			}
		}
	}
	return out
}

func askPivots(ctx context.Context, peers []*Peer, opts JoinOptions, lg log.Logger) (offers []*offer) {
	at := map[pivotID]*offer{}
	for _, p := range peers {
		var st syncwire.QMDBStatus
		if _, err := request(ctx, opts.RequestTimeout, time.Now().Add(opts.RequestTimeout), func(c context.Context) (err error) { st, err = p.Status(c); return }); err != nil {
			lg.Warn("state sync: status failed", "peer", p, "err", err)
			continue
		}
		if st.Flags&syncwire.StatusFlagTwigs == 0 || st.PivotHi == 0 {
			lg.Info("state sync: peer has no servable pivot yet", "peer", p)
			continue
		}
		id := pivotID{st.PivotHi, types.Hash(st.PivotHiHash)}
		if at[id] == nil {
			at[id] = &offer{pivotID: id}
			offers = append(offers, at[id])
		}
		at[id].peers = append(at[id].peers, p)
	}
	return offers
}

// pivotState is the verified state of one pivot.
type pivotState struct {
	pivotID
	anchor            *snapshotjoin.Anchor
	pivotHdr, postHdr *block.Header
	blk               *block.Block
	nextSlot          uint64
	twigs             []syncwire.ServedTwig
	rows              []*plainRow
	slots, live       uint64
	codes             map[types.Hash][]byte // may hold more than this state needs
	codeCount         int
}

// fetchPivot fetches and verifies the state of one pivot. It writes nothing.
func fetchPivot(src *sources, id *snapshotjoin.Identity, at pivotID, opts JoinOptions) (*pivotState, error) {
	pivot, pivotHash, call, lg := at.number, at.hash, src.call, src.log

	// 2. The anchor: a commit QC reaching P+1 with its headers, then the
	// headers P..max(P-255, 1) over bodies_by_range/2.
	var anchor *snapshotjoin.Anchor
	var pivotHdr, postHdr *block.Header
	if err := src.try("anchor", func(p *Peer) error {
		var rep *CommitQCReply
		if err := call(func(c context.Context) (err error) {
			rep, err = p.CommitQC(c, syncwire.CommitQCRequest{Number: pivot + 1})
			return
		}); err != nil {
			return err
		}
		if len(rep.Headers) == 0 {
			return refused("the commit QC of block %d is more than %d headers above it", pivot+1, syncwire.MaxCommitQCHeaders)
		}
		if err := id.VerifyQC(rep.QC); err != nil {
			return refused("commit QC (view %d): %v", rep.QC.View, err)
		}
		if low := rep.Headers[len(rep.Headers)-1]; low.ParentHash != pivotHash {
			return refused("block %d does not extend the advertised pivot %x", pivot+1, pivotHash)
		}
		lowest := uint64(1)
		if pivot > snapshotjoin.AncestorHeaders {
			lowest = pivot - snapshotjoin.AncestorHeaders + 1
		}
		var below []*block.Header
		for next := lowest; next <= pivot; {
			var res *RangeV2Result
			req := syncwire.RangeRequest{Start: next, Count: pivot - next + 1, Flags: syncwire.FlagHeadersOnly}
			if err := call(func(c context.Context) (err error) { res, err = p.Range(c, req); return }); err != nil {
				return err
			}
			if len(res.Headers) == 0 {
				return refused("no headers from %d", next)
			}
			if len(below) > 0 && res.Headers[0].ParentHash != below[len(below)-1].Hash() {
				return refused("header %d does not link", next)
			}
			below = append(below, res.Headers...)
			next += uint64(len(res.Headers))
		}
		a := &snapshotjoin.Anchor{QC: rep.QC, Headers: append([]*block.Header(nil), rep.Headers...)}
		for i := len(below) - 1; i >= 0; i-- {
			a.Headers = append(a.Headers, below[i])
		}
		ph, nh, err := id.VerifyAnchor(a, pivot, 1)
		if err != nil {
			return refused("%v", err)
		}
		if ph.Hash() != pivotHash {
			return refused("the certified block %d is %x, not the advertised %x", pivot, ph.Hash(), pivotHash)
		}
		if !opts.Config.IsDeferredExecution(nh.Time) {
			return refused("block %d is not under deferred execution", pivot+1)
		}
		anchor, pivotHdr, postHdr = a, ph, nh
		return nil
	}); err != nil {
		return nil, err
	}
	root := postHdr.Root
	lg.Info("state sync: pivot anchored", "pivot", pivot, "postStateRoot", root, "qcView", anchor.QC.View,
		"qcBlock", anchor.Headers[0].Number.Uint64(), "headers", len(anchor.Headers))

	// 3. Block P.
	var blk *block.Block
	if err := src.try("pivot block", func(p *Peer) error {
		var res *RangeV2Result
		if err := call(func(c context.Context) (err error) {
			res, err = p.Range(c, syncwire.RangeRequest{Start: pivot, Count: 1})
			return
		}); err != nil {
			return err
		}
		if len(res.Blocks) != 1 || res.Blocks[0].Hash() != pivotHash {
			return refused("block %d is not the pivot", pivot)
		}
		b := res.Blocks[0]
		if got := hash.DeriveShaErigon(transaction.EthTransactions(b.Transactions())); got != pivotHdr.TxHash {
			return refused("block %d transactions root %x, header %x", pivot, got, pivotHdr.TxHash)
		}
		blk = b
		return nil
	}); err != nil {
		return nil, err
	}

	// 4. The manifest: every twig root, proven against header(P+1).Root.
	nextSlot, roots, err := src.manifest(pivot, pivotHash, root, opts)
	if err != nil {
		return nil, err
	}

	// 5. The twigs, each verified against its proven roots.
	twigs, err := src.twigs(pivotHash, nextSlot, roots, opts)
	if err != nil {
		return nil, err
	}

	// 6. Plain state from the LIVE_P records, code by hash.
	rows, slots, live, err := plainRows(twigs)
	if err != nil {
		src.askLast(err)
		src.kept.forgetUnnamed()
		return nil, err
	}
	need := map[types.Hash]bool{}
	for _, r := range rows {
		if !r.acct.IsEmptyCodeHash() {
			need[r.acct.CodeHash] = true
		}
	}
	codes := src.kept.codes
	if err := src.fetchCodes(need); err != nil {
		return nil, err
	}

	return &pivotState{pivotID: at, anchor: anchor, pivotHdr: pivotHdr, postHdr: postHdr, blk: blk, nextSlot: nextSlot,
		twigs: twigs, rows: rows, slots: slots, live: live, codes: codes, codeCount: len(need)}, nil
}

// errCodeMissing is the answer of a source that doesn't have a code, or one it can't
// give for its size.
var errCodeMissing = errors.New("code missing")

// fetchCodes puts the codes of need that aren't there yet into kept.codes. Where an
// answer ends early, the rest is asked for again.
func (s *sources) fetchCodes(need map[types.Hash]bool) error {
	codes := s.kept.codes
	var want []syncwire.Hash
	for h := range need {
		if codes[h] == nil {
			want = append(want, syncwire.Hash(h))
		}
	}
	sort.Slice(want, func(i, j int) bool { return bytes.Compare(want[i][:], want[j][:]) < 0 })
	for len(want) > 0 {
		batch := want[:min(len(want), syncwire.MaxCodeHashes)]
		var took time.Duration
		var size uint64
		var n int
		if err := s.try("code", func(p *Peer) error {
			var got [][]byte
			began := time.Now()
			if err := s.call(func(c context.Context) (err error) { got, err = p.Code(c, batch); return }); err != nil {
				return err
			}
			for i, code := range got {
				h := batch[i]
				if code == nil {
					return fmt.Errorf("%w: %x", errCodeMissing, h)
				}
				if crypto.Keccak256Hash(code) != types.Hash(h) {
					return refused("code %x does not hash to its key", h)
				}
				codes[types.Hash(h)] = code
			}
			took, size, n = time.Since(began)-s.waited, codeSize(got), len(got)
			return nil
		}); err != nil {
			return err
		}
		if err := s.pace(took, size, n < len(batch), false); err != nil && n < len(want) {
			return err
		}
		want = want[n:]
	}
	return nil
}

// bundle writes the state to opts.Dir.
func (st *pivotState) bundle(opts JoinOptions, chainID uint64, started time.Time, lg log.Logger) (*snapshotjoin.Manifest, error) {
	root := st.postHdr.Root
	qmdbBin, err := syncwire.AssemblePortable(syncwire.PortableHeader{
		ChainID: chainID, GenesisHash: opts.Genesis, BlockNumber: st.number, BlockHash: st.hash, Root: root, NextSlot: st.nextSlot,
	}, st.twigs)
	if err != nil {
		return nil, err
	}
	m, err := writeBundle(opts, chainID, st.anchor, st.pivotHdr, st.postHdr, st.blk, qmdbBin, st.rows, st.codes, root)
	if err != nil {
		return nil, err
	}
	m.StorageSlots, m.LiveLeaves, m.NextSlot = st.slots, st.live, st.nextSlot
	if err := writeManifest(opts.Dir, m); err != nil {
		return nil, err
	}
	lg.Info("state sync: bundle fetched", "pivot", st.number, "root", root, "twigs", len(st.twigs), "accounts", len(st.rows),
		"storageSlots", st.slots, "codes", st.codeCount, "elapsed", time.Since(started).Round(time.Millisecond))
	return m, nil
}

type plainRow struct {
	addr    types.Address
	acct    account.StateAccount
	storage map[types.Hash]types.Hash
}

// plainRows turns the live records into accounts with storage. A LIVE
// record without a preimage is a retained empty account (checkTwig), which the
// plain state does not list.
func plainRows(twigs []syncwire.ServedTwig) ([]*plainRow, uint64, uint64, error) {
	byAddr := map[types.Address]*plainRow{}
	type slot struct {
		addr       types.Address
		key, value types.Hash
	}
	var storage []slot
	var live uint64
	for i := range twigs {
		for _, r := range twigs[i].Records {
			switch r.Kind {
			case syncwire.KindLive:
				live++
			case syncwire.KindLiveP:
				live++
				switch len(r.Preimage) {
				case types.AddressLength:
					addr := types.BytesToAddress(r.Preimage)
					row := &plainRow{addr: addr, storage: map[types.Hash]types.Hash{}}
					if err := commitment.DecodeAccountValue(r.Value, &row.acct); err != nil {
						return nil, 0, 0, refused("account %s: %v", addr, err)
					}
					if !bytes.Equal(commitment.EncodeAccountValue(&row.acct), r.Value) {
						return nil, 0, 0, refused("account %s: non-canonical value", addr)
					}
					if _, dup := byAddr[addr]; dup {
						return nil, 0, 0, refused("account %s twice", addr)
					}
					byAddr[addr] = row
				case types.AddressLength + types.HashLength:
					if len(r.Value) != types.HashLength {
						return nil, 0, 0, refused("storage value of %d bytes", len(r.Value))
					}
					storage = append(storage, slot{types.BytesToAddress(r.Preimage[:20]), types.BytesToHash(r.Preimage[20:]), types.BytesToHash(r.Value)})
				}
			}
		}
	}
	for _, s := range storage {
		row, ok := byAddr[s.addr]
		if !ok {
			return nil, 0, 0, refused("storage of %s, which has no account", s.addr)
		}
		row.storage[s.key] = s.value
	}
	rows := make([]*plainRow, 0, len(byAddr))
	for _, r := range byAddr {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return bytes.Compare(rows[i].addr[:], rows[j].addr[:]) < 0 })
	return rows, uint64(len(storage)), live, nil
}

func emptyDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return os.MkdirAll(dir, 0o755)
	}
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("state sync: %s is not empty", dir)
	}
	return nil
}

func writeBundle(opts JoinOptions, chainID uint64, anchor *snapshotjoin.Anchor, pivotHdr, postHdr *block.Header, blk *block.Block,
	qmdbBin []byte, rows []*plainRow, codes map[types.Hash][]byte, root types.Hash) (*snapshotjoin.Manifest, error) {
	m := &snapshotjoin.Manifest{
		Format: snapshotjoin.ManifestFormat1, ChainID: chainID, GenesisHash: opts.Genesis.Hex(),
		PivotNumber: pivotHdr.Number.Uint64(), PivotHash: pivotHdr.Hash().Hex(), PostStateRoot: root.Hex(), DeferredDepth: 1,
		RootLabel:    "post_state_root is the state after executing pivot_number; it equals header(pivot_number+1).Root (deferred depth 1)",
		AnchorQCView: uint64(anchor.QC.View), AnchorNumber: anchor.Headers[0].Number.Uint64(), AnchorHash: anchor.Headers[0].Hash().Hex(),
		AnchorDomain: "H2-v4 commit, fetched over commit_qc/1", AnchorLow: anchor.Headers[len(anchor.Headers)-1].Number.Uint64(),
		Accounts: uint64(len(rows)), Files: map[string]string{},
	}
	put := func(name string, data []byte) error {
		if err := os.WriteFile(filepath.Join(opts.Dir, name), data, 0o644); err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		m.Files[name] = hex.EncodeToString(sum[:])
		return nil
	}
	enc := func(v interface{}) []byte { b, _ := rlp.EncodeToBytes(v); return b }
	anchorBin, err := snapshotjoin.EncodeAnchor(anchor)
	if err != nil {
		return nil, err
	}
	var state bytes.Buffer
	je := json.NewEncoder(&state)
	if err := je.Encode(map[string]string{"root": root.Hex()}); err != nil {
		return nil, err
	}
	for _, r := range rows {
		item := snapshotjoin.DumpAccount{
			Address: "0x" + hex.EncodeToString(r.addr[:]), Balance: snapshotjoin.Quantity(r.acct.Balance.Bytes()), Nonce: fmt.Sprintf("0x%x", r.acct.Nonce),
		}
		if !r.acct.IsEmptyCodeHash() {
			item.Code = "0x" + hex.EncodeToString(codes[r.acct.CodeHash])
		}
		if len(r.storage) > 0 {
			item.Storage = map[string]string{}
			for k, v := range r.storage {
				item.Storage[k.Hex()] = v.Hex()
			}
		}
		if err := je.Encode(&item); err != nil {
			return nil, err
		}
	}
	for _, f := range []struct {
		name string
		data []byte
	}{
		{snapshotjoin.FileHeader, enc(pivotHdr)}, {snapshotjoin.FileNextHeader, enc(postHdr)}, {snapshotjoin.FileBlock, enc(blk)},
		{snapshotjoin.FileAnchor, anchorBin}, {snapshotjoin.FileQMDB, qmdbBin}, {snapshotjoin.FileState, state.Bytes()},
	} {
		if err := put(f.name, f.data); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func writeManifest(dir string, m *snapshotjoin.Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, snapshotjoin.FileManifest), data, 0o644)
}
