//go:build n42el

package cl

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
)

func TestOwnAnchorSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	c, fc, _ := openVectorCase(t, "votes", t.TempDir())
	st, err := fc.GetStateAtBlockRoot(fc.AnchorRoot(), true)
	if err != nil {
		t.Fatal(err)
	}
	want, err := st.HashSSZ()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeOwnAnchor(dir, st); err != nil {
		t.Fatal(err)
	}
	genesis := time.Unix(int64(st.GenesisTime()), 0)
	// A write that was cut short leaves a second file, which nobody reads.
	if err := os.WriteFile(ownAnchorPath(dir)+".tmp", []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readOwnAnchor(dir, c.cfg, genesis)
	if err != nil {
		t.Fatal(err)
	}
	if root, err := got.HashSSZ(); err != nil || root != want {
		t.Fatalf("state root %x, want %x: %v", root, want, err)
	}

	epoch := time.Duration(c.cfg.SecondsPerSlot*c.cfg.SlotsPerEpoch) * time.Second
	last := genesis.Add(epoch * time.Duration(st.Slot()/c.cfg.SlotsPerEpoch+weakSubjectivityPeriod(st)))
	if _, err := readOwnAnchor(dir, c.cfg, last); err != nil {
		t.Fatalf("refused in the last epoch allowed: %v", err)
	}
	if _, err := readOwnAnchor(dir, c.cfg, last.Add(epoch)); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Fatalf("an old state was taken: %v", err)
	}
	other := *c.cfg
	other.FuluForkVersion++
	if _, err := readOwnAnchor(dir, &other, genesis); err == nil || !strings.Contains(err.Error(), "another network") {
		t.Fatalf("a state of another network was taken: %v", err)
	}

	whole, err := os.ReadFile(ownAnchorPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []int{0, len(whole) / 2, len(whole) - 1} {
		bad := append([]byte(nil), whole...)
		bad[at] ^= 1
		if err := os.WriteFile(ownAnchorPath(dir), bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readOwnAnchor(dir, c.cfg, genesis); err == nil || !strings.Contains(err.Error(), "damaged") {
			t.Fatalf("a flipped bit in byte %d was not noticed: %v", at, err)
		}
	}

	// A state that can't be used sends the start to the endpoint, if one is given.
	s := &Service{ctx: context.Background()}
	s.cfg.DataDir = dir
	asked := 0
	remote := func(context.Context) (*state.CachingBeaconState, error) { asked++; return st, nil }
	if _, err := s.anchorState(c.cfg, remote); err == nil || asked != 0 {
		t.Fatalf("started without a state or an endpoint, asked %d times", asked)
	}
	s.cfg.CheckpointSyncURL = "http://127.0.0.1"
	if got, err := s.anchorState(c.cfg, remote); err != nil || got != st || asked != 1 {
		t.Fatalf("asked %d times: %v", asked, err)
	}
	if _, err := readOwnAnchor(t.TempDir(), c.cfg, genesis); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("no file: %v", err)
	}
}

type movingFinality struct {
	st   *state.CachingBeaconState
	root common.Hash
	seen []common.Hash
}

func (m *movingFinality) AnchorRoot() common.Hash { return common.Hash{1} }

func (m *movingFinality) FinalizedCheckpoint() solid.Checkpoint {
	return solid.Checkpoint{Root: m.root}
}

func (m *movingFinality) GetStateAtBlockRoot(root common.Hash, _ bool) (*state.CachingBeaconState, error) {
	m.seen = append(m.seen, root)
	return m.st, nil
}

func TestOwnAnchorIsWrittenAtMostOnceAnInterval(t *testing.T) {
	_, fc, _ := openVectorCase(t, "votes", t.TempDir())
	st, err := fc.GetStateAtBlockRoot(fc.AnchorRoot(), true)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		m := &movingFinality{st: st, root: common.Hash{1}}
		s := &Service{ctx: ctx}
		s.cfg.DataDir = dir
		go s.ownAnchorLoop(m)
		step := func(d time.Duration, want int) {
			t.Helper()
			time.Sleep(d)
			synctest.Wait()
			if len(m.seen) != want {
				t.Fatalf("%d states written, want %d", len(m.seen), want)
			}
		}
		step(time.Second, 1)
		m.root = common.Hash{2}
		step(time.Minute, 2) // the first finality after the anchor is written at once
		m.root = common.Hash{3}
		step(ownAnchorInterval/2, 2)
		step(ownAnchorInterval, 3)
		step(2*ownAnchorInterval, 3) // the same finality isn't written twice
		if m.seen[2] != m.root {
			t.Fatalf("wrote %v, not the finalized %v", m.seen[2], m.root)
		}
	})
}
