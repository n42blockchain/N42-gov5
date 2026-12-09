// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
)

// One envelope crosses a live connected pair over /rpc/consensus_msg/1 and
// the server's answer byte comes back; an envelope over the bound is
// refused by the sender; a peer without the server fails negotiation.
func TestHotstuffAdapterConsensusMsgLive(t *testing.T) {
	a, b := hotstuffAdapterLiveServices(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Before b serves: no protocol, an error.
	if _, err := a.SendConsensusMsg(ctx, b.Host().ID(), []byte("x"), 2*time.Second); err == nil {
		t.Fatal("send to a peer without the protocol succeeded")
	} else if !errors.Is(err, hotstuff.ErrConsensusMsgUnsupported) {
		t.Fatalf("negotiation failure not marked unsupported: %v", err)
	}

	got := make(chan []byte, 1)
	from := make(chan peer.ID, 1)
	b.ServeConsensusMsgs(func(env []byte, p peer.ID) byte {
		got <- env
		from <- p
		return 2
	})
	env := bytes.Repeat([]byte{0xab}, 260)
	res, err := a.SendConsensusMsg(ctx, b.Host().ID(), env, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res != 2 {
		t.Fatalf("answer %d, want the server's 2", res)
	}
	if e := <-got; !bytes.Equal(e, env) {
		t.Fatalf("server got %d bytes, want the 260 sent", len(e))
	}
	if p := <-from; p != a.Host().ID() {
		t.Fatalf("server saw peer %s, want %s", p, a.Host().ID())
	}
	if _, err := a.SendConsensusMsg(ctx, b.Host().ID(), make([]byte, hotstuff.ConsensusMsgMaxEnvelope+1), 2*time.Second); err == nil {
		t.Fatal("an envelope over the bound was sent")
	}
	if peers := a.ConsensusMsgPeers(); len(peers) != 1 || peers[0] != b.Host().ID() {
		t.Fatalf("peers %v", peers)
	}
}
