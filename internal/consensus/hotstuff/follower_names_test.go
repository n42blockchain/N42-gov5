// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/syncanchor"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

// namesFixture is a follower of the fixture's chain.
func namesFixture(t *testing.T, chain DecideFollowerChain) (*p1Fixture, *DecideFollower) {
	t.Helper()
	p := newP1Fixture(t)
	f, err := NewDecideFollower(p.hs, chain, noopFollowerP2P{}, H2V4ChainIdentity{ChainID: 1144, GenesisHash: p.genesis.Hash()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	return p, f
}

func (f *DecideFollower) expect(t *testing.T, what string, hash types.Hash, named bool, high ViewNumber) {
	t.Helper()
	first, last := f.NearViews()
	wantFirst := high + 1
	if high == 0 {
		wantFirst = 0
	}
	if f.NamedBlock(hash) != named || f.CertifiedBlock(hash) != named || first != wantFirst || last != high {
		t.Fatalf("%s: named %v, views %d..%d; want %v after view %d", what, f.NamedBlock(hash), first, last, named, high)
	}
}

func decideGossip(t *testing.T, id H2V4ChainIdentity, qc *QuorumCertificate) []byte {
	t.Helper()
	data, err := EncodeH2V4Gossip(H2V4Envelope{Identity: id,
		Message: &ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: qc.View, BlockHash: qc.BlockHash, CommitQC: *qc}}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Each way in which a certificate reaches a follower names its block and sets
// the view, and only when the certificate verifies.
func TestFollowerCertificatesNameBlocks(t *testing.T) {
	quorum := []int{0, 1, 2}
	id := func(p *p1Fixture) H2V4ChainIdentity {
		return H2V4ChainIdentity{ChainID: 1144, GenesisHash: p.genesis.Hash()}
	}
	roads := map[string]func(p *p1Fixture, f *DecideFollower, qc *QuorumCertificate){
		"decide": func(p *p1Fixture, f *DecideFollower, qc *QuorumCertificate) {
			_ = f.HandleMessage(decideGossip(t, id(p), qc))
		},
		"tip poll": func(_ *p1Fixture, f *DecideFollower, qc *QuorumCertificate) {
			f.SetTipPoll(func(context.Context) []TipCommitQC { return []TipCommitQC{{QC: qc, Number: 7}} }, nil)
			f.PollTipNow(context.Background())
		},
		"sealed header": func(p *p1Fixture, f *DecideFollower, qc *QuorumCertificate) {
			if err := f.CheckBlockSeal(p.seal(p.child(p.genesis, qc.View+1, qc))); err != nil {
				t.Fatal(err) // the seal is right in every case
			}
		},
		"header far ahead": func(p *p1Fixture, f *DecideFollower, qc *QuorumCertificate) {
			f.UnaskedViewLimit(p.child(p.genesis, qc.View+1, qc))
		},
	}
	hash := repeatedHash(0x42)
	for name, road := range roads {
		t.Run(name, func(t *testing.T) {
			for kind, qc := range map[string]func(p *p1Fixture) *QuorumCertificate{
				"below quorum": func(p *p1Fixture) *QuorumCertificate { return p.commitQC(70, hash, []int{0, 1}, true) },
				"vote domain":  func(p *p1Fixture) *QuorumCertificate { return p.commitQC(70, hash, quorum, false) },
				"other block": func(p *p1Fixture) *QuorumCertificate {
					qc := p.commitQC(70, repeatedHash(0x43), quorum, true)
					qc.BlockHash = hash
					return qc
				},
				"other view": func(p *p1Fixture) *QuorumCertificate {
					qc := p.commitQC(69, hash, quorum, true)
					qc.View = 70
					return qc
				},
			} {
				p, f := namesFixture(t, &followerChain{})
				road(p, f, qc(p))
				f.expect(t, kind, hash, false, 0)
			}
			p, f := namesFixture(t, &followerChain{})
			road(p, f, p.commitQC(70, hash, quorum, true))
			f.expect(t, "good", hash, true, 70)
			// An older one names its block and leaves the view.
			_ = f.HandleMessage(decideGossip(t, id(p), p.commitQC(60, repeatedHash(0x60), quorum, true)))
			f.expect(t, "older", repeatedHash(0x60), true, 70)
		})
	}
}

// The follower gives the verdicts of a service on the certificate of a header,
// each checked once, and names no block by them.
func TestFollowerVerifiesHeaderCertificates(t *testing.T) {
	p, f := namesFixture(t, &followerChain{})
	hash, quorum := repeatedHash(0x42), []int{0, 1, 2}
	other := p.commitQC(70, repeatedHash(0x43), quorum, true)
	other.BlockHash = hash
	foreign := p.commitQC(71, hash, quorum, true)
	foreign.Signers = append(foreign.Signers, false)
	for name, c := range map[string]struct {
		qc   *QuorumCertificate
		want syncanchor.Verdict
	}{
		"commit":            {p.commitQC(70, hash, quorum, true), syncanchor.Verified},
		"vote":              {p.commitQC(70, hash, quorum, false), syncanchor.PrepareDomain},
		"below quorum":      {p.commitQC(70, hash, quorum[:2], true), syncanchor.BadQC},
		"vote below quorum": {p.commitQC(70, hash, quorum[:2], false), syncanchor.BadQC},
		"other block":       {other, syncanchor.BadQC},
		"other set":         {foreign, syncanchor.BadQC},
	} {
		extra, err := BuildHeaderExtra(72, c.qc)
		if err != nil {
			t.Fatal(err)
		}
		if r := f.DecodeHeaderQC(extra); r.Verdict != syncanchor.Unverified || r.BlockHash != hash || r.View != c.qc.View {
			t.Fatalf("%s: decoded %+v", name, r)
		}
		for i, cached := range []bool{false, true} {
			r := f.VerifyHeaderQC(extra)
			if r.Verdict != c.want || r.Cached != cached || r.BlockHash != hash || r.View != c.qc.View || (r.Err == nil) != (c.want == syncanchor.Verified) {
				t.Fatalf("%s, call %d: %+v, want %v", name, i, r, c.want)
			}
		}
	}
	f.expect(t, "no name", hash, false, 0)
	plain, err := BuildHeaderExtra(72, nil)
	if err != nil {
		t.Fatal(err)
	}
	for want, extra := range map[syncanchor.Verdict][]byte{
		syncanchor.NoQC: plain, syncanchor.BadExtra: plain[:6], syncanchor.NonConsensus: []byte("other"),
	} {
		if d, v := f.DecodeHeaderQC(extra), f.VerifyHeaderQC(extra); d.Verdict != want || v.Verdict != want {
			t.Fatalf("%v, %v; want %v", d.Verdict, v.Verdict, want)
		}
	}
	// The roads that name share the verdicts.
	bad := p.child(p.genesis, 72, other)
	n := len(f.checked.order)
	f.UnaskedViewLimit(bad)
	if err := f.CheckBlockSeal(p.seal(bad)); err != nil || len(f.checked.order) != n {
		t.Fatalf("%v, %d verdicts, want %d", err, len(f.checked.order), n)
	}
}

// The verdicts kept are bounded.
func TestFollowerBoundsVerdicts(t *testing.T) {
	var c syncQCCache
	for i := range maxSyncQCCache + 10 {
		c.put(types.Hash{byte(i), byte(i >> 8)}, syncanchor.Result{})
	}
	if len(c.results) != maxSyncQCCache || len(c.order) != maxSyncQCCache {
		t.Fatalf("%d verdicts kept", len(c.results))
	}
}

// The header of a wrong leader or with a wrong seal names nothing, nor does a
// certificate that is not of a view below the header's.
func TestFollowerHeaderNamesOnlyWhenSealed(t *testing.T) {
	p, f := namesFixture(t, &followerChain{})
	hash := repeatedHash(0x42)
	qc := p.commitQC(5, hash, []int{0, 1, 2}, true)
	if f.CheckBlockSeal(p.sealBy(p.child(p.genesis, 6, qc), p.leader(7))) == nil {
		t.Fatal("a seal of another validator passed")
	}
	if f.CheckBlockSeal(&block.Header{}) == nil || f.CheckBlockSeal(nil) == nil {
		t.Fatal("a header without a seal passed")
	}
	if err := f.CheckBlockSeal(p.seal(p.child(p.genesis, 5, qc))); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "no name", hash, false, 0)
}

// The bound of the header view of a block nobody asked for follows the highest
// verified certificate.
func TestFollowerUnaskedViewLimit(t *testing.T) {
	p, f := namesFixture(t, &followerChain{})
	plain := p.child(p.genesis, 300, nil)
	if v, ok := f.HeaderView(plain); !ok || v != 300 {
		t.Fatalf("header view %d %v", v, ok)
	}
	if v, ok := f.HeaderView(&block.Header{}); !ok || v != math.MaxUint64 {
		t.Fatalf("header without a view: %d %v", v, ok)
	}
	if l := f.UnaskedViewLimit(plain); l != unaskedViewWindow {
		t.Fatalf("limit %d before the first certificate", l)
	}
	f.note(p.commitQC(100, repeatedHash(1), []int{0, 1, 2}, true))
	if l := f.UnaskedViewLimit(plain); l != 100+unaskedViewWindow {
		t.Fatalf("limit %d after view 100", l)
	}
	if l := f.UnaskedViewLimit(p.child(p.genesis, 300, p.commitQC(298, repeatedHash(2), []int{0, 1, 2}, true))); l != 299+unaskedViewWindow {
		t.Fatalf("limit %d by the header's certificate", l)
	}
}

func (c *followerChainWithTx) DB() kv.RwDB { return c.db }

// After a restart the recorded certificate names its block and gives the view;
// a record that does not verify gives nothing.
func TestFollowerNamesAfterRestart(t *testing.T) {
	chain := &followerChainWithTx{db: memdb.NewTestDB(t)}
	p, f := namesFixture(t, chain)
	hash := repeatedHash(0x42)
	if err := f.HandleMessage(decideGossip(t, f.identity, p.commitQC(9, hash, []int{0, 1, 2}, true))); err != nil {
		t.Fatal(err)
	}
	_, again := namesFixture(t, chain)
	again.expect(t, "recorded", hash, true, 9)

	bad := &followerChainWithTx{db: memdb.NewTestDB(t)}
	if err := bad.db.Update(context.Background(), func(tx kv.RwTx) error {
		return SaveFollowerCommitQC(tx, p.commitQC(9, hash, []int{0, 1}, true))
	}); err != nil {
		t.Fatal(err)
	}
	_, f = namesFixture(t, bad)
	f.expect(t, "not verified", hash, false, 0)
}

// The watcher hears of a new certificate, and Stop ends it.
func TestFollowerWatchNamedBlocks(t *testing.T) {
	p, f := namesFixture(t, &followerChain{})
	heard := make(chan bool, 100)
	hash := repeatedHash(0x42)
	if !f.WatchNamedBlocks(func() { heard <- f.NamedBlock(hash) }) {
		t.Fatal("no watcher")
	}
	next := func() bool {
		t.Helper()
		select {
		case named := <-heard:
			return named
		case <-time.After(5 * time.Second):
			t.Fatal("no notice")
			return false
		}
	}
	if next() {
		t.Fatal("named before the certificate")
	}
	if err := f.HandleMessage(decideGossip(t, f.identity, p.commitQC(9, hash, []int{0, 1, 2}, true))); err != nil {
		t.Fatal(err)
	}
	if !next() {
		t.Fatal("the notice came before the name")
	}
	f.Stop()
}

// The first request for a certified block whose body is here leaves it time to
// be executed; another block is asked for at once. A commit follows the notice.
func TestFollowerFirstRequestWaits(t *testing.T) {
	hash, away := repeatedHash(0x42), repeatedHash(0x44)
	chain := &followerChain{missing: map[types.Hash]bool{hash: true, away: true}}
	p, f := namesFixture(t, chain)
	asked := make(chan types.Hash, 8)
	f.SetCatchUp(func(h types.Hash) { asked <- h })
	f.SetBodyHere(func(h types.Hash) bool { return h == hash })
	if err := f.HandleMessage(decideGossip(t, f.identity, p.commitQC(9, hash, []int{0, 1, 2}, true))); err != nil {
		t.Fatal(err)
	}
	f.retryPending()
	time.Sleep(20 * time.Millisecond)
	if len(asked) != 0 {
		t.Fatal("asked for a block that has just been certified")
	}
	f.mu.Lock()
	e := f.pending[hash]
	e.asked = e.asked.Add(-decideFollowerFirstAsk)
	f.pending[hash] = e
	f.mu.Unlock()
	f.retryPending()
	select {
	case h := <-asked:
		if h != hash {
			t.Fatalf("asked for %x", h)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not asked for the missing block")
	}
	chain.mu.Lock()
	delete(chain.missing, hash)
	chain.mu.Unlock()
	f.commitApplied(repeatedHash(0x43)) // no certificate waits for this one
	f.commitApplied(hash)
	if err := f.HandleMessage(decideGossip(t, f.identity, p.commitQC(10, away, []int{0, 1, 2}, true))); err != nil {
		t.Fatal(err)
	}
	select {
	case h := <-asked:
		if h != away {
			t.Fatalf("asked for %x", h)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not asked for a block that is not here")
	}
	if f.PendingCount() != 1 || len(chain.committed) != 1 || chain.committed[0] != hash {
		t.Fatalf("pending %d, committed %v", f.PendingCount(), chain.committed)
	}
	for range 200 {
		f.NotifyBlockApplied(hash) // does not block without a reader
	}
}
