// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
)

// firstSendP2P calls onFirst before the first outbound message of any kind
// (gossip publish or direct stream) is handed to the transport.
type firstSendP2P struct {
	*hsTP2P
	once    sync.Once
	onFirst func(topic string, data []byte)
}

func (p *firstSendP2P) PublishToTopic(ctx context.Context, topic string, data []byte, opts ...pubsub.PubOpt) error {
	p.once.Do(func() { p.onFirst(topic, data) })
	return p.hsTP2P.PublishToTopic(ctx, topic, data, opts...)
}

func (p *firstSendP2P) SendRawBytes(ctx context.Context, data []byte, topic string, pid peer.ID) error {
	p.once.Do(func() { p.onFirst(topic, data) })
	return p.hsTP2P.SendRawBytes(ctx, data, topic, pid)
}

// TestAM43OperatorFloorDurableBeforeFirstMessage: the record already holds
// this node's Timeout for the current view, so after the restart the view
// timer only re-sends that Timeout, which writes no record. The operator
// floor must be in the main record when the first message leaves, and a
// restart without the flag must still have it.
//
// Real Service (Start and its goroutines) over a mocknet gossipsub host.
func TestAM43OperatorFloorDurableBeforeFirstMessage(t *testing.T) {
	const (
		v = ViewNumber(5)
		f = ViewNumber(50)
	)
	setup := newTestSetup(t, 4)
	db := memdb.NewTestDB(t)
	seed := &ConsensusState{View: v, HighestTimeoutView: v, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}
	saveState(t, db, seed)

	type sent struct {
		topic     string
		data, rec []byte
	}
	first := make(chan sent, 1)
	p0, _ := hsTMocknetPair(t)
	p := &firstSendP2P{hsTP2P: p0}
	p.onFirst = func(topic string, data []byte) {
		// Not the test goroutine: hand everything over, judge it there.
		var rec []byte
		_ = db.View(context.Background(), func(tx kv.Tx) error {
			raw, err := tx.GetOne(modules.HotStuffState, hotstuffStateKey)
			rec = bytes.Clone(raw)
			return err
		})
		first <- sent{topic, bytes.Clone(data), rec}
	}

	s := hsTNewWiredService(t, setup, 0, p, "/n42/hotstuff/gossip", "/n42/hotstuff/rpc")
	s.db = db
	if err := s.SetOperatorVoteFloor(uint64(f)); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var got sent
	select {
	case got = <-first:
	case <-time.After(10 * time.Second):
		s.cancel()
		s.wg.Wait()
		t.Fatal("no outbound message")
	}
	// Crash: drop the service without Stop, which would write a final record.
	s.cancel()
	s.wg.Wait()

	msg, _, err := s.decodeConsensusWire(p.Encoding(), got.data)
	if err != nil {
		t.Fatalf("first message on %s: %v", got.topic, err)
	}
	if tm, ok := msg.Payload.(*TimeoutMessage); !ok || tm.View != v {
		t.Fatalf("first message is type %v, want the re-sent Timeout of view %d", msg.Type, v)
	}
	if st := journalDecode(t, got.rec); st.VoteFloor != f || st.VoteFloorPending {
		t.Errorf("the first message left with floor %d pending %v in the main record, want %d", st.VoteFloor, st.VoteFloorPending, f)
	}
	// The scenario itself: the run wrote no consensus record of its own.
	if !bytes.Equal(floorRaw(t, db), got.rec) {
		t.Error("the re-sent Timeout wrote a record; the test no longer covers the shape")
	}
	want := *seed
	want.VoteFloor = f
	if !bytes.Equal(got.rec, journalRaw(t, &want)) {
		t.Error("the record is not the seed with the operator floor")
	}

	base, _ := newTestServiceWithDB(t, setup)
	base.db = db
	e, _ := am43Start(t, setup, base, -1)
	if floor, pending := e.VoteFloor(); floor != f || pending {
		t.Errorf("restart without the flag: floor %d pending %v, want %d", floor, pending, f)
	}
}
