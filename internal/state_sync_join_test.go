// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
	v11 "github.com/n42blockchain/N42/internal/sync/v11"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// stateSyncServerNode joins a node from the fixture's bundle (pivot 6),
// runs it to an applied head of 8, snapshots it, then imports blocks 9..11
// and commits 7..10 so that P+1 = 9 is committed and the canonical block 10
// carries its commit QC. It returns a Responder serving pivot 8.
func stateSyncServerNode(t *testing.T, f *p1Fixture) (*v11.Responder, *p1Node) {
	t.Helper()
	db := openP1DB(t, filepath.Join(t.TempDir(), "server"))
	if _, err := f.importInto(t, db, f.bundle, nil); err != nil {
		t.Fatal(err)
	}
	n := startP1Node(t, db, f.genesis, f.cfg, f.b.hs)
	commit := func(i int) {
		if err := n.bc.CommitToCanonical(f.blocks[i].Hash()); err != nil {
			t.Fatalf("commit %d: %v", i+1, err)
		}
	}
	n.insert(t, f.blocks[6])
	n.insert(t, f.blocks[7])
	commit(6)
	snap, err := v11.BuildSnapshot(context.Background(), db, f.cfg.ChainID.Uint64(), f.genesis.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Pivot != 8 {
		t.Fatalf("snapshot pivot %d", snap.Pivot)
	}
	srv := v11.NewServer(db, f.cfg, f.genesis.Hash())
	if srv == nil {
		t.Fatal("no state-sync server on a profile-1 QMDB chain")
	}
	if ok, err := v11.Publishable(context.Background(), db, f.cfg, f.genesis.Hash(), snap); ok || err != nil {
		t.Fatalf("publishable before P+1 is committed: %v %v", ok, err)
	}
	n.insert(t, f.blocks[8])
	n.insert(t, f.blocks[9])
	n.insert(t, f.blocks[10])
	commit(7)
	commit(8)
	commit(9)
	if ok, err := v11.Publishable(context.Background(), db, f.cfg, f.genesis.Hash(), snap); !ok || err != nil {
		t.Fatalf("not publishable: %v %v", ok, err)
	}
	srv.Publish(snap)
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tx.Rollback)
	rs := v11.TxRangeSource{Tx: tx, Genesis: f.genesis.Hash()}
	return &v11.Responder{
		Range:    rs,
		CommitQC: func() v11.CommitQCSource { return v11.TxCommitQCSource{Tx: tx, Head: rs.CommittedHead()} },
		State:    srv,
		CodeOf: func(h syncwire.Hash) []byte {
			v, _ := tx.GetOne(modules.Code, h[:])
			return v
		},
	}, n
}

// StateSyncGiver is stateSyncServerNode for the tests outside of this package.
func StateSyncGiver(t *testing.T) (*v11.Responder, *params.ChainConfig, types.Hash) {
	f := buildSnapshotJoinFixture(t)
	resp, _ := stateSyncServerNode(t, f)
	return resp, f.cfg, f.genesis.Hash()
}

// rewriteChunk applies edit to the payload of the index-th chunk of a reply
// without context bytes.
func rewriteChunk(t *testing.T, reply []byte, index int, edit func([]byte) []byte) []byte {
	t.Helper()
	r := bytes.NewReader(reply)
	var out []byte
	for i := 0; r.Len() > 0; i++ {
		c, err := syncwire.ReadChunk(r, false, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		p := c.Payload
		if i == index {
			p = edit(append([]byte(nil), p...))
		}
		out = syncwire.AppendChunk(out, c.Code, nil, p)
	}
	return out
}

func TestStateSyncJoinFromPeers(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	resp, _ := stateSyncServerNode(t, f)

	fetch := func(peers ...*v11.Peer) (string, error) {
		dir := filepath.Join(t.TempDir(), "fetched")
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_, err := v11.FetchBundle(ctx, peers, v11.JoinOptions{Config: f.cfg, Genesis: f.genesis.Hash(), Dir: dir, TwigBatch: 1, ManifestPage: 1, Pause: time.Millisecond, Rounds: 1})
		return dir, err
	}
	honest := v11.LoopbackPeer("honest", resp, nil)
	dir, err := fetch(honest)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	// The fetched bundle installs and the joiner continues from block 9.
	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	res, err := f.importInto(t, db, dir, nil)
	if err != nil {
		t.Fatalf("import of the fetched bundle: %v", err)
	}
	if res.Pivot != 8 || res.Root != f.results[7].Root {
		t.Fatalf("import result %+v", res)
	}
	node := startP1Node(t, db, f.genesis, f.cfg, f.b.hs)
	for i := 8; i < len(f.blocks); i++ {
		if got := node.insert(t, f.blocks[i]); got != f.results[i] {
			t.Fatalf("block %d executed to %+v on the joiner, %+v on the source", i+1, got, f.results[i])
		}
	}
	if err := f.src.db.View(context.Background(), func(stx kv.Tx) error {
		return db.View(context.Background(), func(jtx kv.Tx) error {
			for _, table := range []string{modules.Account, modules.Storage, modules.Code} {
				if a, b := tableDigest(t, stx, table), tableDigest(t, jtx, table); a != b {
					t.Fatalf("table %s differs between the source and the joiner", table)
				}
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}

	// Adversarial sources: each lie is refused; with an honest peer behind
	// it the fetch completes from that peer.
	flip := func(off int) func([]byte) []byte {
		return func(p []byte) []byte {
			if off < 0 {
				off += len(p)
			}
			p[off] ^= 0x01
			return p
		}
	}
	lies := map[string]func(proto string, req, reply []byte) []byte{
		"bad QC signature": func(proto string, _, reply []byte) []byte {
			if proto != syncwire.ProtocolCommitQC {
				return reply
			}
			// qc_len u32 ‖ QC: the aggregate signature sits inside the QC.
			return rewriteChunk(t, reply, 0, flip(60))
		},
		"bad manifest proof": func(proto string, _, reply []byte) []byte {
			if proto != syncwire.ProtocolQMDBManifest {
				return reply
			}
			return rewriteChunk(t, reply, 0, flip(-1))
		},
		"wrong twig value": func(proto string, req, reply []byte) []byte {
			if proto != syncwire.ProtocolQMDBTwigs {
				return reply
			}
			return rewriteChunk(t, reply, 0, flip(-1))
		},
		// The manifest names one slot more, and its record is DEAD with a zero leaf:
		// the root and the leaf root stay the same.
		"next_slot one too high": func(proto string, _, reply []byte) []byte {
			switch proto {
			case syncwire.ProtocolQMDBManifest:
				return rewriteChunk(t, reply, 0, func(p []byte) []byte {
					binary.LittleEndian.PutUint64(p[72:], binary.LittleEndian.Uint64(p[72:])+1)
					return p
				})
			case syncwire.ProtocolQMDBTwigs:
				return rewriteChunk(t, reply, 0, func(p []byte) []byte {
					const count = 8 + syncwire.TwigBitsLen
					binary.LittleEndian.PutUint32(p[count:], binary.LittleEndian.Uint32(p[count:])+1)
					return append(append(p, syncwire.KindDead), make([]byte, 32)...)
				})
			}
			return reply
		},
		// Everything folds, but the record of a live slot has lost its preimage.
		"kind 1 with another value": func(proto string, _, reply []byte) []byte {
			if proto != syncwire.ProtocolQMDBTwigs {
				return reply
			}
			return rewriteChunk(t, reply, 0, func(p []byte) []byte {
				c, err := syncwire.DecodeTwigChunk(p)
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(c.Records, func(r syncwire.Record) bool { return r.Kind == syncwire.KindLiveP })
				c.Records[i].Kind = syncwire.KindLive
				out, err := c.Encode()
				if err != nil {
					t.Fatal(err)
				}
				return out
			})
		},
		"wrong pivot block": func(proto string, req, reply []byte) []byte {
			if proto != syncwire.ProtocolBodiesByRangeV2 {
				return reply
			}
			r, _ := syncwire.DecodeRangeRequest(req)
			var digest [4]byte
			copy(digest[:], f.genesis.Hash().Bytes())
			if r.HeadersOnly() {
				return reply
			}
			return syncwire.AppendChunk(syncwire.AppendChunk(nil, 0, &digest, mustEncode(t, f.blocks[6])),
				syncwire.CodeEnd, nil, syncwire.RangeEnd{Next: r.Start + 1, ServedBytes: uint64(len(mustEncode(t, f.blocks[6]))), Reason: 0}.Encode())
		},
		"poisoned code": func(proto string, _, reply []byte) []byte {
			if proto != syncwire.ProtocolCodeByHash {
				return reply
			}
			return rewriteChunk(t, reply, 0, flip(0))
		},
	}
	for name, lie := range lies {
		liar := v11.LoopbackPeer("liar", resp, lie)
		if _, err := fetch(liar); err == nil {
			t.Fatalf("%s: fetch succeeded from a lying peer", name)
		} else if !errors.Is(err, v11.ErrJoinRefused) && !strings.Contains(err.Error(), "fault") {
			t.Logf("%s: refused with %v", name, err)
		}
		if _, err := fetch(liar, v11.LoopbackPeer("honest", resp, nil)); err != nil {
			t.Fatalf("%s: fetch with an honest fallback failed: %v", name, err)
		}
	}
}

// noWait is a request timeout below the time that the busy peers of these tests name
// with RATE_LIMITED, so that the join gives them up at once.
const noWait = 5 * time.Second

// A pivot that can't be fetched is not the end of the join: the next one on offer
// is taken, and after all of them the peers are asked again.
func TestStateSyncJoinGoesOnToAnotherPivot(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	resp, _ := stateSyncServerNode(t, f)
	fetch := func(rounds int, peers ...*v11.Peer) error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		m, err := v11.FetchBundle(ctx, peers, v11.JoinOptions{Config: f.cfg, Genesis: f.genesis.Hash(),
			Dir: filepath.Join(t.TempDir(), "fetched"), Pause: time.Millisecond, Rounds: rounds, RequestTimeout: noWait})
		if err == nil && m.PivotNumber != 8 {
			t.Errorf("pivot %d", m.PivotNumber)
		}
		return err
	}
	honest := v11.LoopbackPeer("honest", resp, nil)

	// A higher pivot that only one peer names.
	named := func(number uint64) *v11.Peer {
		return v11.LoopbackPeer("higher", resp, func(proto string, _, reply []byte) []byte {
			if proto != syncwire.ProtocolQMDBStatus {
				return reply
			}
			return rewriteChunk(t, reply, 0, func(p []byte) []byte {
				st, err := syncwire.DecodeQMDBStatus(p)
				if err != nil {
					t.Fatal(err)
				}
				st.PivotLo, st.PivotHi, st.PivotHiHash = number, number, syncwire.Hash{5}
				return st.Encode()
			})
		})
	}
	higher := named(5000)
	if err := fetch(1, higher); err == nil {
		t.Error("a pivot without an anchor was taken")
	}
	// It is far above the other one, which has to wait for three rounds.
	if err := fetch(3, higher, honest); err == nil {
		t.Error("a pivot far below the newest on offer was taken in three rounds")
	}
	if err := fetch(4, higher, honest); err != nil {
		t.Errorf("the next pivot was not taken: %v", err)
	}
	higher = named(1032)
	if err := fetch(1, higher, honest); err != nil {
		t.Errorf("a pivot that isn't far had to wait: %v", err)
	}

	// The only peer has no usable answer in the first two rounds.
	for name, bad := range map[string]func(proto string, reply []byte) []byte{
		"rate limited": func(proto string, reply []byte) []byte {
			if proto == syncwire.ProtocolQMDBManifest {
				return syncwire.AppendError(nil, syncwire.CodeRateLimited, "10000")
			}
			return reply
		},
		"hollow last twig": func(proto string, reply []byte) []byte {
			switch proto {
			case syncwire.ProtocolQMDBManifest:
				return rewriteChunk(t, reply, 0, func(p []byte) []byte {
					binary.LittleEndian.PutUint64(p[72:], syncwire.TwigSize)
					return p
				})
			case syncwire.ProtocolQMDBTwigs:
				return rewriteChunk(t, reply, 0, func(p []byte) []byte {
					c, err := syncwire.DecodeTwigChunk(p)
					if err != nil {
						t.Fatal(err)
					}
					c.Records = []syncwire.Record{{Kind: syncwire.KindHollow}}
					out, err := c.Encode()
					if err != nil {
						t.Fatal(err)
					}
					return out
				})
			}
			return reply
		},
	} {
		peer := func() *v11.Peer {
			round := 0
			return v11.LoopbackPeer(name, resp, func(proto string, _, reply []byte) []byte {
				if proto == syncwire.ProtocolQMDBStatus {
					round++
				}
				if round > 2 {
					return reply
				}
				return bad(proto, reply)
			})
		}
		if err := fetch(2, peer()); err == nil {
			t.Errorf("%s: fetched in two rounds", name)
		} else if name == "hollow last twig" && !errors.Is(err, syncwire.ErrHollowLastTwig) {
			t.Errorf("%s: %v", name, err)
		}
		if err := fetch(0, peer()); err != nil {
			t.Errorf("%s: the join ended after two rounds: %v", name, err)
		}
	}
}

// An answer with twigs is no longer than a line of 1 Mbit/s carries in the time for
// one request.
func TestStateSyncJoinAsksForShortAnswers(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	resp, _ := stateSyncServerNode(t, f)
	asked := 0
	peer := v11.LoopbackPeer("a", resp, func(proto string, raw, reply []byte) []byte {
		if proto == syncwire.ProtocolQMDBTwigs {
			asked++
			req, err := syncwire.DecodeTwigsRequest(raw)
			if err != nil {
				t.Fatal(err)
			}
			if took := time.Duration(req.Budget()) * time.Second / 125000; took > 50*time.Second {
				t.Errorf("an answer of %d bytes takes %s", req.Budget(), took)
			}
		}
		return reply
	})
	if _, err := v11.FetchBundle(context.Background(), []*v11.Peer{peer}, v11.JoinOptions{Config: f.cfg, Genesis: f.genesis.Hash(),
		Dir: filepath.Join(t.TempDir(), "fetched"), Rounds: 1}); err != nil || asked == 0 {
		t.Errorf("%d requests for twigs: %v", asked, err)
	}
}

// A pivot with verified twigs is held after a failed request, though the peer names
// another one by then; not when the peer no longer has it, and not for ever.
func TestStateSyncJoinHoldsItsPivot(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	resp, _ := stateSyncServerNode(t, f)
	for _, tc := range []struct {
		name   string
		fails  int    // failed code requests
		gone   bool   // after the first of them
		asked  int    // code requests in all
		later  int    // manifest requests after the first of them
		other  uint64 // the peer names this pivot by then
		enough int    // JoinOptions.Progress; -1 takes every round for progress
		ok     bool
	}{
		{"busy twice", 2, false, 3, 2, 5000, 0, true},
		{"gone", 1, true, 1, 1, 5000, 0, false},
		{"always busy", 100, false, 5, 4, 5000, 0, false},
		{"always busy, with progress", 100, false, 8, 7, 0, -1, false}, // all rounds
		{"always busy, with progress and another pivot", 100, false, 5, 4, 5000, -1, false},
		{"always busy, with progress and a pivot that has to wait", 100, false, 5, 4, 1, -1, false},
	} {
		asked, later := 0, 0
		peer := v11.LoopbackPeer(tc.name, resp, func(proto string, _, reply []byte) []byte {
			switch {
			case proto == syncwire.ProtocolCodeByHash:
				if asked++; asked <= tc.fails {
					return syncwire.AppendError(nil, syncwire.CodeRateLimited, "10000")
				}
			case proto == syncwire.ProtocolQMDBManifest && asked > 0:
				if later++; tc.gone {
					return syncwire.AppendError(nil, syncwire.CodeResourceUnavailable, "pivot not servable")
				}
			case proto == syncwire.ProtocolQMDBStatus && asked > 0 && tc.other != 0:
				return rewriteChunk(t, reply, 0, func(p []byte) []byte {
					st, err := syncwire.DecodeQMDBStatus(p)
					if err != nil {
						t.Fatal(err)
					}
					st.PivotLo, st.PivotHi, st.PivotHiHash = tc.other, tc.other, syncwire.Hash{5}
					return st.Encode()
				})
			}
			return reply
		})
		m, err := v11.FetchBundle(context.Background(), []*v11.Peer{peer}, v11.JoinOptions{Config: f.cfg, Genesis: f.genesis.Hash(),
			Dir: filepath.Join(t.TempDir(), "fetched"), Pause: time.Millisecond, Rounds: 8, Progress: tc.enough, Far: 4, RequestTimeout: noWait})
		if (err == nil) != tc.ok || asked != tc.asked || later != tc.later || tc.ok && m.PivotNumber != 8 {
			t.Errorf("%s: %d code requests, want %d; %d manifests later, want %d: %v", tc.name, asked, tc.asked, later, tc.later, err)
		}
	}
}

// Of two pivots that were given up equally often, the one whose source has fewer
// faults comes first, not the higher one.
func TestStateSyncJoinPrefersBetterSources(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	resp, _ := stateSyncServerNode(t, f)
	var order []string
	named := func(name string, number uint64, from byte) *v11.Peer {
		round := byte(0)
		return v11.LoopbackPeer(name, resp, func(proto string, _, reply []byte) []byte {
			switch proto {
			case syncwire.ProtocolQMDBStatus:
				round++
				return rewriteChunk(t, reply, 0, func(p []byte) []byte {
					st, err := syncwire.DecodeQMDBStatus(p)
					if err != nil {
						t.Fatal(err)
					}
					if round < from {
						return syncwire.QMDBStatus{}.Encode()
					}
					// Another pivot each round, which nobody can prove.
					st.PivotLo, st.PivotHi, st.PivotHiHash = number, number, syncwire.Hash{byte(number), round}
					return st.Encode()
				})
			case syncwire.ProtocolCommitQC:
				order = append(order, name)
			}
			return reply
		})
	}
	_, err := v11.FetchBundle(context.Background(), []*v11.Peer{named("failed before", 200, 1), named("new", 100, 2)},
		v11.JoinOptions{Config: f.cfg, Genesis: f.genesis.Hash(), Dir: filepath.Join(t.TempDir(), "fetched"), Pause: time.Millisecond, Rounds: 2})
	if want := []string{"failed before", "new", "failed before"}; err == nil || !slices.Equal(order, want) {
		t.Errorf("asked in the order %q, want %q: %v", order, want, err)
	}
}

// The pause between two rounds grows, and the end of the context ends the join.
func TestStateSyncJoinPausesGrow(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	resp, _ := stateSyncServerNode(t, f)
	var at []time.Time
	busy := v11.LoopbackPeer("busy", resp, func(proto string, _, reply []byte) []byte {
		switch proto {
		case syncwire.ProtocolQMDBStatus:
			at = append(at, time.Now())
		case syncwire.ProtocolQMDBManifest:
			return syncwire.AppendError(nil, syncwire.CodeRateLimited, "10000")
		}
		return reply
	})
	fetch := func(ctx context.Context, pause time.Duration, rounds int) error {
		_, err := v11.FetchBundle(ctx, []*v11.Peer{busy}, v11.JoinOptions{Config: f.cfg, Genesis: f.genesis.Hash(),
			Dir: filepath.Join(t.TempDir(), "fetched"), Pause: pause, Rounds: rounds, RequestTimeout: noWait})
		return err
	}
	const pause = 20 * time.Millisecond
	if err := fetch(context.Background(), pause, 4); err == nil || len(at) != 4 {
		t.Fatalf("%d rounds: %v", len(at), err)
	}
	for i, want := 1, pause; i < len(at); i, want = i+1, 2*want {
		if got := at[i].Sub(at[i-1]); got < want {
			t.Errorf("round %d came %s after the one before, want at least %s", i+1, got, want)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := fetch(ctx, time.Hour, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("after the end of the context: %v", err)
	}
}

func mustEncode(t *testing.T, b *block.Block) []byte {
	t.Helper()
	enc, err := v11.EncodeBlockPayload(b)
	if err != nil {
		t.Fatal(err)
	}
	return enc
}
