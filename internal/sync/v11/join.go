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
	"sort"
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
	// TwigBytes is the per-reply budget (0 = server default).
	ManifestPage uint32
	TwigBatch    uint32
	TwigBytes    uint32
	// StatusWait is how long to keep asking for qmdb_status while no peer
	// has a published snapshot yet (a server builds one on first request).
	StatusWait time.Duration
	// RequestTimeout bounds one request (default 60 s).
	RequestTimeout time.Duration
	// Pause is the least time between two rounds over the peers (default 15 s).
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

// stepRounds is how often the sources of an anchored pivot are asked for one
// piece before the pivot, with all that was fetched for it, is given up.
const stepRounds = 10

// sources are the peers serving one pivot, in the order in which they are asked.
type sources struct {
	ctx     context.Context
	timeout time.Duration // one request
	pause   time.Duration // between two rounds
	peers   []*Peer
	faults  map[*Peer]int // failed answers, over all pivots
	log     log.Logger
}

func (s *sources) call(f func(ctx context.Context) error) error {
	c, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	return f(c)
}

// askLast moves the first peer behind the others. A hollow last twig counts
// against nobody: an honest server can have no records for it.
func (s *sources) askLast(err error) {
	p := s.peers[0]
	s.peers = append(s.peers[1:len(s.peers):len(s.peers)], p)
	if !errors.Is(err, syncwire.ErrHollowLastTwig) {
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

// try asks the sources in turn until f takes an answer. One that fails is asked
// last. After a full round it begins again, for at most this many rounds with a
// pause between them, unless no other answer is to be expected.
func (s *sources) try(what string, rounds int, f func(p *Peer) error) error {
	last := errors.New("no peers")
	for round := 1; ; round++ {
		again := false
		for n := len(s.peers); n > 0; n-- {
			p := s.peers[0]
			err := f(p)
			if err == nil {
				return nil
			}
			if s.ctx.Err() != nil {
				return s.ctx.Err()
			}
			s.log.Warn("state sync: source failed, it is asked last", "peer", p, "step", what, "err", err)
			s.askLast(err)
			last, again = err, again || !settled(err)
		}
		if !again || round >= rounds {
			return fmt.Errorf("state sync: %s: no source left: %w", what, last)
		}
		s.log.Warn("state sync: every source failed, asking them again", "step", what, "round", round, "of", rounds, "in", s.pause)
		if err := sleep(s.ctx, s.pause); err != nil {
			return err
		}
	}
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
// last twig before the values are used, and the next one begins again. One round:
// little is lost with the pivot so far, and another one may be on offer.
func (s *sources) manifest(pivot uint64, pivotHash types.Hash, root types.Hash, opts JoinOptions) (nextSlot uint64, roots []syncwire.TwigRoots, err error) {
	err = s.try("manifest", 1, func(p *Peer) (err error) {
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

// twigs fetches every twig. The twigs of an answer are taken over only when all
// of them are verified.
func (s *sources) twigs(pivotHash types.Hash, nextSlot uint64, roots []syncwire.TwigRoots, opts JoinOptions) ([]syncwire.ServedTwig, error) {
	twigCount := uint64(len(roots))
	twigs := make([]syncwire.ServedTwig, 0, twigCount)
	for uint64(len(twigs)) < twigCount {
		next := uint64(len(twigs))
		count := min(uint64(opts.TwigBatch), twigCount-next)
		if err := s.try("twigs", stepRounds, func(p *Peer) error {
			var chunks []syncwire.TwigChunk
			req := syncwire.TwigsRequest{PivotHash: pivotHash, FirstTwig: next, TwigCount: uint32(count), FromSlot: next * syncwire.TwigSize, MaxBytes: opts.TwigBytes}
			if err := s.call(func(c context.Context) (err error) { chunks, _, err = p.Twigs(c, req); return }); err != nil {
				return err
			}
			if len(chunks) == 0 { // an END alone says nothing wrong
				return fmt.Errorf("no twig from %d", next)
			}
			got := make([]syncwire.ServedTwig, 0, len(chunks))
			for _, c := range chunks {
				if err := checkTwig(c, roots[c.TwigID], nextSlot); err != nil {
					return err
				}
				got = append(got, syncwire.ServedTwig{ID: c.TwigID, Bits: c.Bits, Records: c.Records, Roots: roots[c.TwigID]})
			}
			twigs = append(twigs, got...)
			return nil
		}); err != nil {
			return nil, err
		}
		if len(twigs)%4096 < int(opts.TwigBatch) {
			s.log.Info("state sync: twigs", "fetched", len(twigs), "of", twigCount)
		}
	}
	return twigs, nil
}

// FetchBundle downloads the state of a committed pivot from peers and writes
// it to opts.Dir as a profile-1 snapshot bundle (snapshotjoin layout), which
// snapshotjoin.Import then verifies and installs. Every piece is verified as
// it arrives: the commit QC against the genesis validator set, the header
// chain from the QC's block down to P-255, each manifest page's range proof
// and each twig against header(P+1).Root, the plain-state rows against the
// twig records (LIVE_P preimages) and each bytecode against its hash.
//
// The highest pivot comes first. One that can't be fetched is given up for the
// next that is on offer; after all of them the peers are asked for their pivots
// again, opts.Pause later.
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
	if opts.RequestTimeout == 0 {
		opts.RequestTimeout = time.Minute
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
	seen := false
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
			a, b := offers[i].pivotID, offers[j].pivotID
			if givenUp[a] != givenUp[b] {
				return givenUp[a] < givenUp[b]
			}
			return a.number > b.number
		})
		last := errors.New("no peer serves a pivot")
		for _, o := range offers {
			sort.SliceStable(o.peers, func(i, j int) bool { return faults[o.peers[i]] < faults[o.peers[j]] })
			src := &sources{ctx: ctx, timeout: opts.RequestTimeout, pause: opts.Pause, peers: o.peers, faults: faults, log: lg}
			lg.Info("state sync: pivot chosen", "pivot", o.number, "hash", o.hash, "sources", len(o.peers))
			st, err := fetchPivot(src, id, o.pivotID, opts)
			if err == nil {
				return st.bundle(opts, id.ChainID, started, lg)
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			givenUp[o.pivotID]++
			last = err
			lg.Warn("state sync: pivot given up", "pivot", o.number, "hash", o.hash, "err", err)
		}
		if opts.Rounds > 0 && round >= opts.Rounds {
			return nil, fmt.Errorf("state sync: no pivot fetched in %d rounds: %w", round, last)
		}
		lg.Warn("state sync: no pivot could be fetched, asking every peer again", "round", round, "in", opts.Pause, "err", last)
		if err := sleep(ctx, opts.Pause); err != nil {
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

func askPivots(ctx context.Context, peers []*Peer, opts JoinOptions, lg log.Logger) (offers []*offer) {
	at := map[pivotID]*offer{}
	for _, p := range peers {
		c, cancel := context.WithTimeout(ctx, opts.RequestTimeout)
		st, err := p.Status(c)
		cancel()
		if err != nil {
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
	codes             map[types.Hash][]byte
}

// fetchPivot fetches and verifies the state of one pivot. It writes nothing.
func fetchPivot(src *sources, id *snapshotjoin.Identity, at pivotID, opts JoinOptions) (*pivotState, error) {
	pivot, pivotHash, call, lg := at.number, at.hash, src.call, src.log

	// 2. The anchor: a commit QC reaching P+1 with its headers, then the
	// headers P..max(P-255, 1) over bodies_by_range/2.
	var anchor *snapshotjoin.Anchor
	var pivotHdr, postHdr *block.Header
	if err := src.try("anchor", 1, func(p *Peer) error {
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
	if err := src.try("pivot block", stepRounds, func(p *Peer) error {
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
		return nil, err
	}
	need := map[types.Hash]bool{}
	for _, r := range rows {
		if !r.acct.IsEmptyCodeHash() {
			need[r.acct.CodeHash] = true
		}
	}
	codes := map[types.Hash][]byte{}
	var want []syncwire.Hash
	for h := range need {
		want = append(want, syncwire.Hash(h))
	}
	sort.Slice(want, func(i, j int) bool { return bytes.Compare(want[i][:], want[j][:]) < 0 })
	for len(want) > 0 {
		n := len(want)
		if n > syncwire.MaxCodeHashes {
			n = syncwire.MaxCodeHashes
		}
		batch := want[:n]
		if err := src.try("code", stepRounds, func(p *Peer) error {
			var got [][]byte
			if err := call(func(c context.Context) (err error) { got, err = p.Code(c, batch); return }); err != nil {
				return err
			}
			for i, h := range batch {
				if got[i] == nil {
					return fmt.Errorf("code %x missing", h)
				}
				if crypto.Keccak256Hash(got[i]) != types.Hash(h) {
					return refused("code %x does not hash to its key", h)
				}
				codes[types.Hash(h)] = got[i]
			}
			return nil
		}); err != nil {
			return nil, err
		}
		want = want[n:]
	}

	return &pivotState{pivotID: at, anchor: anchor, pivotHdr: pivotHdr, postHdr: postHdr, blk: blk, nextSlot: nextSlot,
		twigs: twigs, rows: rows, slots: slots, live: live, codes: codes}, nil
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
		"storageSlots", st.slots, "codes", len(st.codes), "elapsed", time.Since(started).Round(time.Millisecond))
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
		Format: snapshotjoin.ManifestFormat, ChainID: chainID, GenesisHash: opts.Genesis.Hex(),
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
