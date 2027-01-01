// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"strconv"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
)

// writeDeadlines notes the write deadlines that are set.
type writeDeadlines struct {
	*fakeStream
	set chan time.Duration
}

func (s *writeDeadlines) SetWriteDeadline(at time.Time) error {
	s.set <- time.Until(at)
	return s.fakeStream.SetWriteDeadline(at)
}

// Answers by hash have places by peer: an unlisted peer that doesn't read keeps two, all
// of them together eight, and each ends when its peer doesn't read on. A listed member has
// its own, a block that isn't here takes none, and other chains have a wider bound of their own
// and the same time.
func TestAnswersByHashHavePlaces(t *testing.T) {
	ask := func(x *boundNet, pid peer.ID, hash types.Hash) (*fakeStream, *writeDeadlines, chan struct{}) {
		from, to := newFakeStreamPair(pid, "me")
		st, done := &writeDeadlines{to, make(chan time.Duration, 100)}, make(chan struct{})
		go func() { defer close(done); x.s.blockByHashStreamHandler(st) }()
		_, err := from.Write(hash[:])
		require.NoError(t, err)
		return from, st, done
	}
	code := func(st *fakeStream) byte {
		var c [1]byte
		_, err := st.Read(c[:])
		require.NoError(t, err)
		return c[0]
	}
	x, _, b := otherNet(t, true) // "leader" is a member
	x.c.stored[b.Hash()] = b
	var open []*fakeStream
	var ends []chan struct{}
	for i := range maxHashAnswers {
		from, st, done := ask(x, []peer.ID{"a", "b", "c", "d"}[i/maxHashAnswersPerPeer], b.Hash())
		open, ends = append(open, from), append(ends, done)
		<-st.set
		require.InDelta(t, hashAnswerStall, <-st.set, float64(time.Second)) // of the first piece
	}
	for _, pid := range []peer.ID{"a", "e"} {
		start := time.Now()
		from, _, _ := ask(x, pid, types.Hash{1})
		require.Equal(t, blockByHashMissCode(), code(from))
		require.Less(t, time.Since(start), hashAnswerWait/2, "it isn't here")
		_ = from.Close()
		start = time.Now()
		from, _, _ = ask(x, pid, b.Hash())
		require.Equal(t, responseCodeServerError, code(from), "peer %s", pid)
		require.GreaterOrEqual(t, time.Since(start), hashAnswerWait)
		_ = from.Close()
	}
	from, _, _ := ask(x, "leader", b.Hash())
	require.Zero(t, code(from))
	_ = from.Close()
	_ = open[0].Close()
	<-ends[0]
	from, _, _ = ask(x, "e", b.Hash())
	require.Zero(t, code(from))
	_ = from.Close()

	y, _, _ := otherNet(t, false)
	y.c.stored[b.Hash()] = b
	from, st, _ := ask(y, "a", b.Hash())
	require.Zero(t, code(from))
	<-st.set
	require.InDelta(t, hashAnswerStall, <-st.set, float64(time.Second))
	for _, s := range append(open, from) {
		_ = s.Close()
	}
}

// The bodies of the answers are counted in full blocks until their length is known.
func TestAnswersByHashAreCounted(t *testing.T) {
	const full = 1000
	var a hashAnswers
	enter := func(pid peer.ID, member bool, size uint64) *hashAnswer {
		r := a.enter(pid, member, full)
		if r != nil {
			require.Equal(t, uint64(full), r.size)
			a.set(r, size)
		}
		return r
	}
	first := enter("a", false, full)
	require.NotNil(t, first)
	require.NotNil(t, enter("a", false, full))
	require.NotNil(t, enter("b", false, full))
	require.Nil(t, enter("b", false, full), "a second one leaves room for the first ones of others")
	last := enter("c", false, full)
	require.NotNil(t, last, "two peers don't have all")
	require.Nil(t, enter("d", false, 1), "half of the bytes")
	a.set(last, 10)
	require.Nil(t, enter("d", false, 1), "a full block has no room")
	a.leave(first)
	require.NotNil(t, enter("d", false, 1))

	require.NotNil(t, enter("m1", true, full))
	require.NotNil(t, enter("m1", true, 10))
	require.Nil(t, enter("m1", true, 10), "two full blocks to one peer")
	require.NotNil(t, enter("m2", true, 2*full))
	require.NotNil(t, enter("m3", true, 2*full))
	require.Nil(t, enter("m1", true, 10))
	m4 := enter("m4", true, 1)
	require.NotNil(t, m4, "each member has one")
	require.Nil(t, enter("m4", true, 1), "the bytes of all")
	for r := range a.runs {
		if r != m4 {
			a.leave(r)
		}
	}
	for range maxHashAnswersPerMember - 1 {
		require.NotNil(t, enter("m4", true, 1))
	}
	require.Nil(t, enter("m4", true, 1))

	// Short answers have a number too.
	var short []*hashAnswer
	for i := range maxHashAnswers {
		pid := peer.ID(strconv.Itoa(i / maxHashAnswersPerPeer))
		r := enter(pid, false, 1)
		require.NotNil(t, r)
		if i%maxHashAnswersPerPeer == maxHashAnswersPerPeer-1 {
			require.Nil(t, enter(pid, false, 1), "of one peer")
		}
		short = append(short, r)
	}
	require.Nil(t, enter("another", false, 1), "of all peers that aren't listed")
	a.leave(short[0])
	require.NotNil(t, enter("another", false, 1))
}

// An answer has the time of its length, however its peer reads on.
func TestAnswerEnds(t *testing.T) {
	from, to := newFakeStreamPair("a", "me")
	defer func() { _ = from.Close() }()
	st := &writeDeadlines{to, make(chan time.Duration, 1)}
	_, err := readOnWriter{st, time.Now().Add(20 * time.Millisecond)}.Write([]byte{1})
	require.Error(t, err)
	require.LessOrEqual(t, <-st.set, 20*time.Millisecond)
}
