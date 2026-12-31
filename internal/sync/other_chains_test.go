// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"bytes"
	"context"
	gosync "sync"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/params"
)

// gasLimitChain is a boundChain with profile 1 and the gas limit of the test blocks.
type gasLimitChain struct {
	*boundChain
	gas uint64
}

func (c gasLimitChain) Config() *params.ChainConfig {
	return &params.ChainConfig{N42Profile: params.N42Profile1, HotStuff: &params.HotStuffConfig{GasLimit: c.gas}}
}

// headerNotes notes the headers the engine is told of.
type headerNotes struct {
	*boundNamer
	mu   gosync.Mutex
	told []types.Hash
}

func (n *headerNotes) NotifyBlockHeaderKnown(hash, _ types.Hash, _ uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.told = append(n.told, hash)
}

func (n *headerNotes) headers() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.told)
}

// resetStream counts the resets of a stream.
type resetStream struct {
	*fakeStream
	resets int
}

func (s *resetStream) Reset() error {
	s.resets++
	return s.fakeStream.Reset()
}

// otherNet is a node in view 10, on profile 1 or on another chain, where the peer
// "leader" is a listed member.
func otherNet(t *testing.T, profile1 bool) (*boundNet, *headerNotes, *block.Block) {
	x := newBoundNet(t)
	b := family(1)[0]
	x.view(10, b)
	x.s.cfg.chain = otherProfileChain{x.c}
	if profile1 {
		x.s.cfg.chain = gasLimitChain{x.c, b.GasLimit()}
	}
	x.s.cfg.initialSync = syncUFakeChecker{}
	n := &headerNotes{boundNamer: x.n}
	x.s.SetBlockImportNotifier(n)
	x.s.SetMemberPeers([]peer.ID{"leader"}, nil)
	x.s.gossipSeals.init()
	require.Equal(t, profile1, x.s.UnnamedBlocksBounded())
	return x, n, b
}

// Each bound of profile 1 on what comes in unasked: with all of them reached, and
// with a header that profile 1 refuses, a push is imported on another chain as if
// there were none.
func TestPushBoundsOnProfile1Only(t *testing.T) {
	seals := func(x *boundNet) *gossipSeals { return &x.s.gossipSeals }
	bounds := map[string]func(x *boundNet, b *block.Block){
		"reads": func(x *boundNet, _ *block.Block) {
			for range maxPushReads {
				_, ok := x.s.pushReads.enter("leader", maxPushReads)
				require.True(t, ok)
			}
		},
		"places": func(x *boundNet, _ *block.Block) {
			for ok := true; ok; {
				_, ok = seals(x).enter(laneKey{"leader", lanePush})
			}
		},
		"turn": func(x *boundNet, _ *block.Block) {
			key := laneKey{"leader", lanePush}
			_, _ = seals(x).enter(key) // there may be no place left
			seals(x).peers[key].turn <- struct{}{}
		},
		"seal checks": func(x *boundNet, _ *block.Block) { seals(x).slots[lanePush] <- struct{}{} },
		"decoding":    func(x *boundNet, _ *block.Block) { x.s.bodyWork.runs = make([]bodyTurn, maxBodyWork) },
		"pot": func(x *boundNet, _ *block.Block) {
			for i := range byte(2) {
				c := &bodyCharge{pid: "leader", hash: types.Hash{i}, pot: potMembers}
				x.s.bodies.setLocked(c, x.s.bodies.full()) // the bound of all pots may be reached
			}
		},
		"all pots":  func(x *boundNet, _ *block.Block) { x.s.bodies.total = 1 },
		"seal":      func(x *boundNet, b *block.Block) { x.n.badSeal[b.Hash()] = true },
		"gas limit": nil,
	}
	run := func(t *testing.T, profile1 bool, reach ...string) (*boundNet, *headerNotes, bool) {
		x, n, b := otherNet(t, profile1)
		for _, name := range reach {
			if name == "gas limit" {
				h := block.CopyHeader(b.Header().(*block.Header))
				h.GasLimit++
				b = block.NewBlock(h, nil).(*block.Block)
				x.view(10, b)
			}
		}
		for _, name := range reach {
			if f := bounds[name]; f != nil {
				f(x, b)
			}
		}
		ctx, cancel := context.WithCancel(x.s.ctx)
		defer cancel()
		x.s.ctx = ctx
		from, to := newFakeStreamPair("leader", "me")
		done := make(chan struct{})
		go func() { defer close(done); x.s.blockPushStreamHandler(to) }()
		go func() { _ = WriteBlockChunk(from, x.c, b) }() // fails when the stream is reset
		select {
		case <-done:
		case <-time.After(time.Second): // it waits
		}
		imported := x.has(b)
		_ = from.Close()
		cancel()
		<-done
		return x, n, imported
	}
	_, _, imported := run(t, true)
	require.True(t, imported, "profile 1, nothing reached")
	var all []string
	for name := range bounds {
		_, _, imported := run(t, true, name)
		require.False(t, imported, "profile 1: %s", name)
		all = append(all, name)
	}

	sum := func() (n float64) {
		for _, why := range []string{"no place", "no room", "no turn", "known bad", "stale", "too far ahead", "too early", "again", "view has its blocks"} {
			n += metricValue(pushedBlocksNotTaken.WithLabelValues(why)) + metricValue(gossipBlocksNotTaken.WithLabelValues(why))
		}
		return n + metricValue(memberBlockRejects)
	}
	before := sum()
	x, n, imported := run(t, false, all...)
	require.True(t, imported, "another chain")
	require.Equal(t, 1, n.headers())
	require.Equal(t, before, sum())
	require.True(t, x.s.gaveWay.empty())
	require.Zero(t, x.s.gossipSeals.bad.Len())
	require.Len(t, x.s.bodies.charges, 2)
	require.Equal(t, maxPushReads, x.s.pushReads.by["leader"])
	require.Equal(t, maxGossipSealWaiting, x.s.gossipSeals.peers[laneKey{"leader", lanePush}].waiting)
}

// On another chain the engine is told of a pushed header when the whole block was
// read and before it is decoded, and a block that doesn't decode closes the stream.
func TestPushOrderOnOtherChains(t *testing.T) {
	for _, profile1 := range []bool{true, false} {
		x, n, b := otherNet(t, profile1)
		data, err := rlp.EncodeToBytes([]interface{}{b.Header(), [][]byte{{0xff}}, []*block.Verify{}, []*block.Reward{}})
		require.NoError(t, err)
		var wire bytes.Buffer
		require.NoError(t, writeEncodedBlockChunk(&wire, types.Hash{}, b, data))
		from, to := newFakeStreamPair("leader", "me")
		stream := &resetStream{fakeStream: to}
		done := make(chan struct{})
		go func() { defer close(done); x.s.blockPushStreamHandler(stream) }()
		_, err = from.Write(wire.Bytes()[:wire.Len()-1])
		require.NoError(t, err)
		settle()
		require.Zero(t, n.headers(), "before the last byte")
		_, _ = from.Write(wire.Bytes()[wire.Len()-1:])
		<-done
		require.False(t, x.has(b))
		if profile1 {
			require.Zero(t, n.headers())
			require.Equal(t, 1, stream.resets)
			continue
		}
		require.Equal(t, 1, n.headers())
		require.Zero(t, stream.resets)
	}
}

// On another chain the topic's validator is the old one: a block that doesn't decode
// is refused also from a listed member, and none of the bounds is asked.
func TestTopicOnOtherChains(t *testing.T) {
	for _, profile1 := range []bool{true, false} {
		x, _, b := otherNet(t, profile1)
		g := &gossipGate{t: t, s: x.s, names: x.n}
		wrong, err := rlp.EncodeToBytes([]interface{}{b.Header(), [][]byte{{0xff}}, []*block.Verify{}, []*block.Reward{}})
		require.NoError(t, err)
		right, err := rlp.EncodeToBytes(b)
		require.NoError(t, err)
		want := map[bool]pubsub.ValidationResult{true: pubsub.ValidationIgnore, false: pubsub.ValidationReject}[profile1]
		require.Equal(t, want, g.sendRaw("leader", wrong), "profile 1: %v", profile1)

		x.s.bodies.total, x.n.badSeal[b.Hash()] = 1, true
		for range maxGossipSealWaiting {
			_, ok := x.s.gossipSeals.enter(laneKey{"leader", laneTopic})
			require.True(t, ok)
		}
		want = map[bool]pubsub.ValidationResult{true: pubsub.ValidationIgnore, false: pubsub.ValidationAccept}[profile1]
		require.Equal(t, want, g.sendRaw("leader", right), "profile 1: %v", profile1)
		if !profile1 {
			require.Empty(t, x.s.bodies.charges)
			require.True(t, x.s.gaveWay.empty())
		}
	}
}
