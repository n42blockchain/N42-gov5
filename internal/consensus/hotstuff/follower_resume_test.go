// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// resumeFixture is a follower with the blocks 1 to applied executed and
// committed ones up to committed. extra gives the certificate in a header.
func resumeFixture(t *testing.T, committed, applied int, cert func(p *p1Fixture, n int, below []*block.Header) *QuorumCertificate) (*DecideFollower, *followerChainWithTx, []*block.Header) {
	t.Helper()
	modules.N42Init()
	prev := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prev })
	chain := &followerChainWithTx{db: memdb.NewTestDB(t)}
	p, f := namesFixture(t, chain)
	hs := []*block.Header{p.genesis}
	for n := 1; n <= applied; n++ {
		hs = append(hs, p.child(hs[n-1], ViewNumber(n), cert(p, n, hs)))
	}
	if err := chain.db.Update(context.Background(), func(tx kv.RwTx) error {
		for _, h := range hs {
			rawdb.WriteHeader(tx, h)
		}
		rawdb.WriteHeadBlockHash(tx, hs[committed].Hash())
		return rawdb.WriteQMDBApplied(tx, uint64(applied), hs[applied].Hash())
	}); err != nil {
		t.Fatal(err)
	}
	return f, chain, hs
}

func certAt(at, of int, signers []int, commit bool) func(*p1Fixture, int, []*block.Header) *QuorumCertificate {
	return func(p *p1Fixture, n int, below []*block.Header) *QuorumCertificate {
		if n != at {
			return nil
		}
		return p.commitQC(ViewNumber(of), below[of].Hash(), signers, commit)
	}
}

// At its start a follower commits the blocks executed far above its last
// commit, up to the highest that a certificate in a header names.
func TestFollowerCommitsExecutedBlocksAtStart(t *testing.T) {
	quorum := []int{0, 1, 2}
	for name, c := range map[string]struct {
		committed, applied int
		cert               func(*p1Fixture, int, []*block.Header) *QuorumCertificate
		want               int // 0: no commit
		done               bool
	}{
		"in the window":      {20, 275, certAt(275, 274, quorum, true), 0, true},
		"above the window":   {20, 276, certAt(276, 275, quorum, true), 275, true},
		"far down":           {20, 400, certAt(300, 290, quorum, true), 290, true},
		"below the walk":     {20, 400, certAt(140, 139, quorum, true), 0, false},
		"no quorum":          {20, 400, certAt(400, 399, []int{0, 1}, true), 0, false},
		"a vote certificate": {20, 400, certAt(400, 399, quorum, false), 0, false},
		"names another branch": {20, 400, func(p *p1Fixture, n int, _ []*block.Header) *QuorumCertificate {
			return p.commitQC(ViewNumber(n), types.Hash{9}, quorum, true)
		}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			f, chain, hs := resumeFixture(t, c.committed, c.applied, c.cert)
			_ = f.Start() // ends at the subscription: no network here
			var want []types.Hash
			if c.want != 0 {
				want = []types.Hash{hs[c.want].Hash()}
			}
			if !slices.Equal(chain.committed, want) || f.resumed != c.done {
				t.Fatalf("commits %x, done %v; want %x, %v", chain.committed, f.resumed, want, c.done)
			}
			qc := (*QuorumCertificate)(nil)
			_ = chain.db.View(context.Background(), func(tx kv.Tx) (err error) { qc, err = LoadFollowerCommitQC(tx); return err })
			if qc != nil {
				t.Fatal("a certificate was recorded")
			}
		})
	}
}

// Without a certificate in the headers peers are asked, for the executed head
// first and then for blocks below it.
func TestFollowerAsksPeersForExecutedBlocks(t *testing.T) {
	f, chain, hs := resumeFixture(t, 20, 400, certAt(0, 0, nil, false))
	var asked []uint64
	certified := uint64(0)
	f.SetCertifiedSource(func(_ context.Context, n uint64, h types.Hash) (int, bool) {
		if h != hs[n].Hash() {
			t.Fatalf("asked for %d with another hash", n)
		}
		asked = append(asked, n)
		return 1, n <= certified
	})
	if f.resume(context.Background(), false) || len(asked) != 0 {
		t.Fatalf("asked for %v without leave", asked)
	}
	if f.resume(context.Background(), true) || !slices.Equal(asked, []uint64{400, 399, 397, 393, 385, 369, 337, 273, 145}) || len(chain.committed) != 0 {
		t.Fatalf("asked for %v, commits %x", asked, chain.committed)
	}
	certified = 390
	if !f.resume(context.Background(), true) || !slices.Equal(chain.committed, []types.Hash{hs[385].Hash()}) {
		t.Fatalf("commits %x, want 385", chain.committed)
	}
}

// A long run is committed in steps, the lowest first.
func TestFollowerCommitsLongRunInSteps(t *testing.T) {
	f, chain, hs := resumeFixture(t, 10, 2500, certAt(2500, 2499, []int{0, 1, 2}, true))
	if !f.resume(context.Background(), false) {
		t.Fatal("not done")
	}
	if want := []types.Hash{hs[1034].Hash(), hs[2058].Hash(), hs[2499].Hash()}; !slices.Equal(chain.committed, want) {
		t.Fatalf("%d commits: %x", len(chain.committed), chain.committed)
	}
}

// The run must lead down to the block of the last commit, not only to its
// height. Else nothing of it is committed.
func TestFollowerRunMissesTheLastCommit(t *testing.T) {
	for _, marker := range []bool{false, true} {
		f, chain, hs := resumeFixture(t, 20, 400, certAt(400, 399, []int{0, 1, 2}, true))
		other := block.CopyHeader(hs[20])
		other.Root = types.Hash{0xff}
		if err := chain.db.Update(context.Background(), func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, other)
			if marker {
				return rawdb.WriteHotStuffCommittedHead(tx, other.Hash())
			}
			rawdb.WriteHeadBlockHash(tx, other.Hash())
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for i, want := range []int{1, 0} {
			lines := testlog.Lines(t, "ollower", func() {
				if f.resume(context.Background(), false) || len(chain.committed) != 0 {
					t.Errorf("marker %v: %d commits", marker, len(chain.committed))
				}
			})
			if len(lines) != want || want == 1 && (!strings.Contains(lines[0], "CONFLICTING COMMIT on a follower") || !strings.Contains(lines[0], "level=error")) {
				t.Fatalf("marker %v, attempt %d: %q", marker, i+1, lines)
			}
		}
	}
}

// A gap for which the least number of commits would take steps of more than
// 4096 blocks: the steps stay at that, and the last commit is still compared.
func TestFollowerCommitsVeryLongRun(t *testing.T) {
	const top = 270_000
	for _, onChain := range []bool{true, false} {
		f, chain, _ := resumeFixture(t, 0, 0, nil)
		h := &block.Header{Number: uint256.NewInt(0), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0)}
		r := &executedRun{applied: top}
		number := map[types.Hash]uint64{}
		if err := chain.db.Update(context.Background(), func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, h)
			if r.committedHash = h.Hash(); !onChain {
				r.committedHash = types.Hash{0xff}
			}
			for n := uint64(1); n <= top; n++ {
				h = &block.Header{ParentHash: h.Hash(), Number: uint256.NewInt(n), Difficulty: uint256.NewInt(0), BaseFee: uint256.NewInt(0)}
				rawdb.WriteHeader(tx, h)
				number[h.Hash()] = n
			}
			r.top = []types.Hash{h.Hash()}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.commitRun(context.Background(), chain.db, r, 0); (err == nil) != onChain {
			t.Fatalf("on the chain %v: %v", onChain, err)
		}
		if !onChain {
			if len(chain.committed) != 0 {
				t.Fatalf("%d commits beside the last one", len(chain.committed))
			}
			continue
		}
		last := uint64(0)
		for _, c := range chain.committed {
			if n := number[c]; n <= last || n-last > 4096 {
				t.Fatalf("a commit from %d to %d", last, n)
			}
			last = number[c]
		}
		if last != top {
			t.Fatalf("committed %d, want %d", last, top)
		}
	}
}

// Rounds of asking that find nothing come at intervals up to 64 seconds.
func TestFollowerAsksAgainEverMoreRarely(t *testing.T) {
	f, _, _ := resumeFixture(t, 20, 400, certAt(0, 0, nil, false))
	rounds := 0
	f.SetCertifiedSource(func(_ context.Context, n uint64, _ types.Hash) (int, bool) {
		if n == 400 {
			rounds++
		}
		return 1, false
	})
	now := time.Now()
	for i, wait := range []time.Duration{8, 16, 32, 64, 64} {
		f.resumeAgain(now)
		f.resumeAgain(f.resumeDue.Add(-time.Second)) // too early
		if rounds != i+1 || f.resumed || f.resumeWait != wait*time.Second {
			t.Fatalf("round %d: %d rounds, wait %v", i+1, rounds, f.resumeWait)
		}
		now = f.resumeDue
	}
}

// Peers that do not answer hold up a round for its limit only, and the next
// round goes on below the blocks asked for.
func TestFollowerRoundOfAskingEnds(t *testing.T) {
	old := resumeRoundLimit
	resumeRoundLimit = 50 * time.Millisecond
	t.Cleanup(func() { resumeRoundLimit = old })
	f, chain, hs := resumeFixture(t, 20, 400, certAt(0, 0, nil, false))
	var asked []uint64
	f.SetCertifiedSource(func(ctx context.Context, n uint64, _ types.Hash) (int, bool) {
		if asked = append(asked, n); n == 397 {
			return 1, true
		}
		<-ctx.Done()
		return 0, false
	})
	start := time.Now()
	for i := 1; i <= 2; i++ {
		if f.resume(context.Background(), true) || len(asked) != i {
			t.Fatalf("round %d asked for %v", i, asked)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("two rounds took %v", d)
	}
	if !f.resume(context.Background(), true) || !slices.Equal(asked, []uint64{400, 399, 397}) ||
		!slices.Equal(chain.committed, []types.Hash{hs[397].Hash()}) {
		t.Fatalf("asked for %v, %d commits", asked, len(chain.committed))
	}
}

// Rounds that no peer answers do not count: the line then says that there is no peer
// to ask. The ERROR comes after ten minutes of answers and gives their number.
func TestFollowerCountsAnsweredRounds(t *testing.T) {
	f, _, _ := resumeFixture(t, 20, 400, certAt(0, 0, nil, false))
	answers := 0
	f.SetCertifiedSource(func(context.Context, uint64, types.Hash) (int, bool) { return answers, false })
	round := func(text string) int {
		return len(testlog.Lines(t, text, func() { f.resume(context.Background(), true) }))
	}
	if n := round("no peer to ask"); n != 1 {
		t.Fatalf("%d lines in the first round", n)
	}
	for range 5 {
		if n := round("ollower"); n != 0 || f.askedInVain != 0 {
			t.Fatalf("%d lines, %d rounds counted", n, f.askedInVain)
		}
	}
	answers = 2
	for i := range 4 { // peers that are behind themselves answer so too
		if n := round("must be synced again"); n != 0 {
			t.Fatalf("round %d with answers: %d lines", i+1, n)
		}
	}
	f.answeredSince = f.answeredSince.Add(-resumeAlarmAfter)
	if n := round("must be synced again"); n != 1 {
		t.Fatalf("%d lines after %v of answers", n, resumeAlarmAfter)
	}
	if n := round("must be synced again"); n != 0 {
		t.Fatalf("%d lines in the next round", n)
	}
	f.rare = consensus.RareLog{}
	if n := round("answers=126 "); n != 1 { // 7 rounds of 9 blocks, 2 answers each
		t.Fatalf("the number of answers is not in the line, have %d", f.answersInVain)
	}
}

// farRoads are the ways a follower commits a certified block outside its start.
func farRoads(p *p1Fixture, f *DecideFollower) map[string]func(h types.Hash) {
	return map[string]func(h types.Hash){
		"decide":   func(h types.Hash) { qc := p.commitQC(7, h, []int{0, 1, 2}, true); f.commit(7, h, qc) },
		"catch-up": func(h types.Hash) { _ = f.CommitExecuted(h) },
	}
}

// A commit more than the window above the last one goes in steps, on every road, and
// ends the wait for a certificate of the start.
func TestFollowerCommitsFarBlocksInSteps(t *testing.T) {
	for _, road := range []string{"decide", "catch-up"} {
		for top, steps := range map[int][]int{276: nil, 277: {277}, 2500: {1044, 2068, 2500}} {
			f, chain, hs := resumeFixture(t, 20, 2500, certAt(0, 0, nil, false))
			p := newP1Fixture(t)
			var want []types.Hash
			for _, n := range steps {
				want = append(want, hs[n].Hash())
			}
			want = append(want, hs[top].Hash()) // the commit itself, with its certificate
			farRoads(p, f)[road](hs[top].Hash())
			if !slices.Equal(chain.committed, want) || f.PendingCount() != 0 {
				t.Fatalf("%s of %d: %d commits, want %d", road, top, len(chain.committed), len(want))
			}
			if err := chain.db.Update(context.Background(), func(tx kv.RwTx) error {
				return rawdb.WriteHotStuffCommittedHead(tx, hs[top].Hash())
			}); err != nil {
				t.Fatal(err)
			}
			if done := f.resume(context.Background(), false); done != (top == 2500) {
				t.Fatalf("%s of %d: nothing left to commit %v", road, top, done)
			}
		}
	}
}

// Such a commit beside the last one changes nothing, is dropped and is one ERROR
// line. With a header missing on the way it is kept, tried again after a pause, and
// goes through when the header is here. Before its block is executed it only waits.
func TestFollowerRefusesFarBlocksBesideTheLastCommit(t *testing.T) {
	for _, road := range []string{"decide", "catch-up"} {
		f, chain, hs := resumeFixture(t, 20, 700, certAt(0, 0, nil, false))
		p := newP1Fixture(t)
		commit := farRoads(p, f)[road]
		update := func(fn func(tx kv.RwTx) error) {
			t.Helper()
			if err := chain.db.Update(context.Background(), fn); err != nil {
				t.Fatal(err)
			}
		}
		wait := func(what string, want, lines int) {
			t.Helper()
			got := testlog.Lines(t, "level=error", func() { commit(hs[700].Hash()) })
			pending := 0
			if road == "decide" {
				pending = want
			}
			if len(chain.committed) != 0 || f.PendingCount() != pending || len(got) != lines {
				t.Fatalf("%s, %s: %d commits, %d wait, lines %q", road, what, len(chain.committed), f.PendingCount(), got)
			}
		}
		update(func(tx kv.RwTx) error { return rawdb.WriteQMDBApplied(tx, 699, hs[699].Hash()) })
		wait("not executed", 1, 0)
		if !f.runDue.IsZero() {
			t.Fatal("a block that is not executed took a turn")
		}
		update(func(tx kv.RwTx) error {
			if err := tx.Delete(modules.Headers, modules.HeaderKey(300, hs[300].Hash())); err != nil {
				return err
			}
			return rawdb.WriteQMDBApplied(tx, 700, hs[700].Hash())
		})
		wait("a header missing", 1, 1)
		f.runDue = time.Time{}
		wait("a header missing again", 1, 0)
		update(func(tx kv.RwTx) error { rawdb.WriteHeader(tx, hs[300]); return nil })
		wait("in the pause", 1, 0)

		other := block.CopyHeader(hs[20])
		other.Root = types.Hash{0xff}
		update(func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, other)
			return rawdb.WriteHotStuffCommittedHead(tx, other.Hash())
		})
		f.runDue = time.Time{}
		wait("beside", 0, 1)
		f.runDue = time.Time{}
		wait("beside again", 0, 0)

		update(func(tx kv.RwTx) error { return rawdb.WriteHotStuffCommittedHead(tx, hs[20].Hash()) })
		f.runDue = time.Time{}
		f.runMu.Lock()
		wait("beside another run", 1, 0)
		f.runMu.Unlock()
		commit(hs[700].Hash())
		if n := len(chain.committed); n != 2 || f.PendingCount() != 0 {
			t.Fatalf("%s: %d commits, %d wait", road, n, f.PendingCount())
		}
	}
}
