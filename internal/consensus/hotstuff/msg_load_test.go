package hotstuff

import (
	"context"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
)

// loadNode is a member whose topic validator and far loop run as on a node.
type loadNode struct {
	*repeatNode
	validate func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult
}

func newLoadNode(t *testing.T, setup *testSetup, configured ...peer.ID) *loadNode {
	t.Helper()
	n := newRepeatNode(t, setup, 0, "n")
	now := time.Now()
	n.s.checkCost, n.s.far = newCheckBudget(configured, now), newFarMessages(configured)
	late := make(chan lateGossip, lateGossipQueue)
	n.s.wg.Add(1)
	go n.s.lateGossipLoop(late)
	t.Cleanup(func() { n.s.cancel(); n.s.wg.Wait() })
	return &loadNode{n, n.s.consensusTopicValidator(&encoder.SszNetworkEncoder{}, late)}
}

// parallel runs f(0..n-1) on workers goroutines.
func parallel(n, workers int, f func(int)) {
	var wg sync.WaitGroup
	next := make(chan int)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				f(i)
			}
		}()
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}

// flood delivers the messages as the router does, many at once, each accepted
// one going on to the engine, evenly over the given time (0: at once), and meanwhile gives the engine its own import
// notices. It returns how long those took, sorted, and the verdicts.
func (n *loadNode) flood(t *testing.T, from func(int) peer.ID, wires [][]byte, over time.Duration) (own []time.Duration, verdicts map[pubsub.ValidationResult]int) {
	t.Helper()
	verdicts = map[pubsub.ValidationResult]int{}
	begin := time.Now()
	var mu sync.Mutex
	toEngine := make(chan *decodedGossip, len(wires))
	done := make(chan struct{})
	go func() {
		defer close(done)
		parallel(len(wires), runtime.GOMAXPROCS(0), func(i int) {
			time.Sleep(time.Until(begin.Add(over * time.Duration(i) / time.Duration(len(wires)))))
			m := &pubsub.Message{Message: &pb.Message{Data: wires[i]}, ReceivedFrom: from(i)}
			r := n.validate(context.Background(), from(i), m)
			if d, ok := m.ValidatorData.(*decodedGossip); ok && r == pubsub.ValidationAccept && !d.deliveredByRPC {
				toEngine <- d
			}
			mu.Lock()
			verdicts[r]++
			mu.Unlock()
		})
		close(toEngine)
	}()
	engineDone := make(chan struct{})
	go func() { // the one reader of the subscription
		defer close(engineDone)
		for d := range toEngine {
			_ = n.s.processConsensusMsg(d.msg, "x", time.Time{}, time.Time{}, "gossip")
		}
	}()
	for i := 0; ; i++ {
		start := time.Now()
		if err := n.e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: types.Hash{0xee, byte(i), byte(i >> 8), byte(i >> 16)}}); err != nil {
			t.Fatal(err)
		}
		own = append(own, time.Since(start))
		select {
		case <-engineDone:
			<-done
			slices.Sort(own)
			return own, verdicts
		case <-time.After(time.Millisecond):
		}
	}
}

func p99(d []time.Duration) time.Duration { return d[len(d)*99/100] }

// One member signs true Timeouts for 10,000 views ahead. The node's own
// notices go on within 50 ms, nothing is refused (the peer that relays them is
// honest), and a certificate 1,000 views up still brings the node there.
func TestTenThousandViewsAhead(t *testing.T) {
	if testing.Short() {
		t.Skip("signs 10,000 messages")
	}
	setup := newTestSetup(t, 4)
	n := newLoadNode(t, setup, "relay")
	const count = 10000
	wires := make([][]byte, count)
	parallel(count, runtime.GOMAXPROCS(0), func(i int) {
		view := repeatView + FutureViewWindow + 1 + ViewNumber(i)
		wires[i] = vtfGossip(t, &ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(n.e, setup, view, 1, 1)})
	})
	start := time.Now()
	own, verdicts := n.flood(t, func(int) peer.ID { return "relay" }, wires, 3*time.Second)
	t.Logf("%d messages in %v, own notices %d: p99 %v, longest %v, verdicts %v", count, time.Since(start), len(own), p99(own), own[len(own)-1], verdicts)
	if p99(own) > 50*time.Millisecond {
		t.Errorf("own notices: p99 %v, want at most 50 ms", p99(own))
	}
	if verdicts[pubsub.ValidationReject] != 0 || verdicts[pubsub.ValidationAccept] != 0 {
		t.Errorf("verdicts %v: a true message far ahead is neither refused nor passed on", verdicts)
	}
	if v := n.e.CurrentView(); v != repeatView {
		t.Fatalf("view %d without any certificate, want %d", v, repeatView)
	}

	// The same member, now with a good certificate of a view far ahead.
	target := repeatView + 1000
	timeout := signedTimeout(n.e, setup, target+20001, 1, 1)
	timeout.HighQC = p1VoteQC(t, setup, p1TestIdentity, target, types.Hash{0x77})
	timeout.Signature = setup.keys[1].Sign(n.e.timeoutSigningMessage(timeout.View)).Marshal()
	m := &pubsub.Message{Message: &pb.Message{Data: vtfGossip(t, &ConsensusMsg{Type: MsgTimeout, Payload: timeout})}, ReceivedFrom: "relay"}
	if r := n.validate(context.Background(), "relay", m); r != pubsub.ValidationIgnore {
		t.Fatalf("verdict %v, want ignored: not passed on", r)
	}
	for end := time.Now().Add(10 * time.Second); n.e.CurrentView() <= target; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("still at view %d, want above %d", n.e.CurrentView(), target)
		}
	}
}

// The node's own durable notice behind 1,000 TRUE
// messages of the others.
func TestOwnNoticeBehindTrueMessages(t *testing.T) {
	setup := newTestSetup(t, 8)
	peers := make([]peer.ID, 8)
	for i := range peers {
		peers[i] = peer.ID(rune('a' + i))
	}
	n := newLoadNode(t, setup, peers[1:]...)
	type job struct {
		signer int
		view   ViewNumber
		kind   ConsensusMsgType
	}
	var jobs []job
	for v := repeatView; v < repeatView+FutureViewWindow; v++ {
		for s := 1; s < 8; s++ {
			for _, k := range []ConsensusMsgType{MsgVote, MsgCommitVote, MsgTimeout} {
				jobs = append(jobs, job{s, v, k})
			}
		}
	}
	wires := make([][]byte, len(jobs))
	parallel(len(jobs), runtime.GOMAXPROCS(0), func(i int) {
		j, hash := jobs[i], types.Hash{0x31, byte(jobs[i].view)}
		msg := vtfVote(setup, n.e, j.view, ValidatorIndex(j.signer), hash)
		switch j.kind {
		case MsgCommitVote:
			sig := setup.keys[j.signer].Sign(H2V4CommitSigningMessage(p1TestIdentity, j.view, hash, types.Hash{})).Marshal()
			msg = &ConsensusMsg{Type: MsgCommitVote, Payload: &CommitVote{View: j.view, BlockHash: hash, Voter: ValidatorIndex(j.signer), Signature: sig}}
		case MsgTimeout:
			msg = &ConsensusMsg{Type: MsgTimeout, Payload: signedTimeout(n.e, setup, j.view, j.signer, j.signer)}
		}
		wires[i] = vtfGossip(t, msg)
	})
	start := time.Now()
	own, verdicts := n.flood(t, func(i int) peer.ID { return peers[jobs[i].signer] }, wires, 0)
	t.Logf("%d messages in %v, own notices %d: p99 %v, longest %v, verdicts %v, view now %d", len(jobs), time.Since(start), len(own), p99(own), own[len(own)-1], verdicts, n.e.CurrentView())
	if verdicts[pubsub.ValidationReject] != 0 {
		t.Errorf("verdicts %v: a true message was refused", verdicts)
	}
	if p99(own) > 50*time.Millisecond {
		t.Errorf("own notices: p99 %v, want at most 50 ms", p99(own))
	}
}
