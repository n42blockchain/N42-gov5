// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	gosync "sync"
	"testing"
	"time"

	"github.com/holiman/uint256"
	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// clockChain is a boundChain on a real profile-1 genesis: its vote-time check
// is the engine's own, with a clock that the test sets.
type clockChain struct {
	*boundChain
	cfg     *params.ChainConfig
	genesis *block.Block
	hs      *hotstuff.HotStuff
	cons    *hotstuff.Service
	db      kv.RwDB

	clockMu gosync.Mutex
	now     time.Time
	checked int
}

func (c *clockChain) Config() *params.ChainConfig { return c.cfg }
func (c *clockChain) CurrentBlock() block.IBlock  { return c.genesis }
func (c *clockChain) GenesisBlock() block.IBlock  { return c.genesis }
func (c *clockChain) GetHeaderByHash(h types.Hash) (block.IHeader, error) {
	b, err := c.GetBlockByHash(h)
	if b == nil {
		return nil, err
	}
	return b.Header(), nil
}
func (c *clockChain) GetHeaderByNumber(n *uint256.Int) block.IHeader {
	if n.IsZero() {
		return c.genesis.Header()
	}
	return nil
}
func (c *clockChain) CheckBlockHeader(h block.IHeader) error { return c.hs.VerifyHeader(c, h, true) }

func (c *clockChain) setClock(t time.Time) {
	c.clockMu.Lock()
	c.now = t
	c.clockMu.Unlock()
}

func (c *clockChain) clock() time.Time {
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	return c.now
}

func (c *clockChain) checks() int {
	c.clockMu.Lock()
	defer c.clockMu.Unlock()
	return c.checked
}

func (c *clockChain) CheckDeferredBlock(b block.IBlock) (bool, bool, error) {
	c.clockMu.Lock()
	c.checked++
	now := c.now
	c.clockMu.Unlock()
	return true, false, c.hs.VoteGateHeaderCheck(c, b.Header().(*block.Header), now)
}

// InsertChain executes and stores as the real chain does: the executed notice
// comes before the write.
func (c *clockChain) InsertChain(bs []block.IBlock) (int, error) {
	b := bs[0]
	if !c.HasAppliedBlock(b.Hash(), 0) {
		h := b.Header().(*block.Header)
		c.cons.NotifyBlockExecuted(b.Hash(), b.TxHash(), b.ParentHash(), h.Number.Uint64(), h.Extra)
		if err := c.db.Update(context.Background(), func(tx kv.RwTx) error {
			rawdb.WriteHeader(tx, h)
			return nil
		}); err != nil {
			return 0, err
		}
	}
	return c.boundChain.InsertChain(bs)
}

// clockNet is a member of four with a real sync service, consensus service and
// engine. Member 0 leads views 1 to 7, then 32 to 39.
type clockNet struct {
	*boundNet
	c    *clockChain
	hs   *hotstuff.HotStuff
	cons *hotstuff.Service
	com  *hsCommittee
	id   hotstuff.H2V4ChainIdentity
}

const clockSlot = 8

// silentP2P completes noSubscribeP2P for a consensus service that is not
// started.
type silentP2P struct {
	hotstuff.P2PPublisher
	noSubscribeP2P
}

func (silentP2P) SubscribeToTopic(topic string, _ ...pubsub.SubOpt) (*pubsub.Subscription, error) {
	return noSubscribeP2P{}.SubscribeToTopic(topic)
}

func (silentP2P) Encoding() encoder.NetworkEncoding { return &encoder.SszNetworkEncoder{} }

func newClockNet(t *testing.T) *clockNet {
	t.Helper()
	const gasLimit = 480_000_000
	com := newHSCommittee(t, 4)
	cfg := &params.ChainConfig{
		ChainID: big.NewInt(1144), N42Profile: params.N42Profile1, Consensus: params.HotStuffConsensus, LondonBlock: big.NewInt(0),
		ShanghaiTime: big.NewInt(0), CancunTime: big.NewInt(0), PragueTime: big.NewInt(0), AmsterdamTime: big.NewInt(0),
		HotStuff: &params.HotStuffConfig{LeaderTenure: 8, BaseTimeoutMs: 24000, MaxTimeoutMs: 96000,
			BlockIntervalMs: clockSlot * 1000, EpochLength: 10800, DeferredExecutionDepth: 1, GasLimit: gasLimit, MaxBlockBytes: 64 << 20},
	}
	for _, v := range com.vals {
		cfg.HotStuff.Validators = append(cfg.HotStuff.Validators, params.HotStuffValidatorConfig{
			Address: v.Address.Hex(), BLSKey: hex.EncodeToString(v.PublicKey.Marshal()),
		})
	}
	var zero uint64
	rewards, requests := hash.EmptyRootHash, hotstuff.Profile1RequestsHash
	g := block.NewBlock(&block.Header{
		Difficulty: uint256.NewInt(0), Number: uint256.NewInt(0), GasLimit: gasLimit,
		Time: uint64(time.Now().Unix()) - 800, BaseFee: uint256.NewInt(params.InitialBaseFee),
		TxHash: hash.EmptyRootHash, ReceiptHash: hash.EmptyRootHash, WithdrawalsHash: &rewards,
		BlobGasUsed: &zero, ExcessBlobGas: &zero, ParentBeaconRoot: new(types.Hash), RequestsHash: &requests,
		SlotNumber: &zero, MobileRegistryRoot: new(types.Hash),
	}, nil).(*block.Block)

	x := &clockNet{boundNet: newBoundNet(t), com: com, hs: hotstuff.New(cfg.HotStuff, cfg),
		id: hotstuff.H2V4ChainIdentity{ChainID: 1144, GenesisHash: g.Hash()}}
	x.hs.Authorize(com.vals[1].Address, com.keys[1])
	if err := x.hs.InitEngine(com.vals, 1); err != nil {
		t.Fatal(err)
	}
	if err := x.hs.EnableH2V4(x.id); err != nil {
		t.Fatal(err)
	}
	db := memdb.NewTestDB(t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		rawdb.WriteHeader(tx, g.Header().(*block.Header))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	x.cons = hotstuff.NewService(x.hs, silentP2P{}, db, "gossip", "rpc")
	t.Cleanup(x.cons.Stop)
	x.c = &clockChain{boundChain: newBoundChain(g), cfg: cfg, genesis: g, hs: x.hs, cons: x.cons, db: db}
	x.boundNet.c = x.c.boundChain
	x.s.cfg.chain = x.c
	x.s.p1Verdicts.clock = x.c.clock
	x.s.SetBlockImportNotifier(x.cons)
	return x
}

// block is member 0's block of view v on genesis, slots slots after the first.
func (x *clockNet) block(v uint64, slots ...uint64) *block.Block {
	x.t.Helper()
	extra, err := hotstuff.BuildHeaderExtra(v, nil)
	if err != nil {
		x.t.Fatal(err)
	}
	p := x.c.genesis.Header().(*block.Header)
	var zero uint64
	slot, requests, rewards := uint64(1), hotstuff.Profile1RequestsHash, hash.EmptyRootHash
	baseFee, _ := uint256.FromBig(misc.CalcBaseFee(x.c.cfg, p))
	h := &block.Header{
		ParentHash: p.Hash(), Coinbase: x.com.vals[0].Address, Root: p.Root, TxHash: hash.EmptyRootHash, ReceiptHash: p.ReceiptHash,
		Difficulty: uint256.NewInt(0), Number: uint256.NewInt(1), GasLimit: p.GasLimit, Time: p.Time + 100*clockSlot,
		Extra: extra, BaseFee: baseFee, WithdrawalsHash: &rewards, BlobGasUsed: &zero, ExcessBlobGas: &zero,
		ParentBeaconRoot: new(types.Hash), RequestsHash: &requests, SlotNumber: &slot, MobileRegistryRoot: new(types.Hash),
	}
	for _, n := range slots {
		h.Time += n * clockSlot
	}
	digest := x.hs.SealHash(h)
	copy(h.Extra[len(h.Extra)-96:], x.com.keys[0].Sign(digest[:]).Marshal())
	h.ResetHashCache()
	return block.NewBlock(h, nil).(*block.Block)
}

func (x *clockNet) deliver(typ hotstuff.ConsensusMsgType, payload any) {
	x.t.Helper()
	if err := x.hs.Engine().ProcessEvent(hotstuff.ConsensusEvent{Type: hotstuff.EventMessage,
		Msg: hotstuff.ConsensusMsg{Type: typ, Payload: payload}}); err != nil {
		x.t.Fatal(err)
	}
}

// propose is member 0's proposal of b in view v; what the engine asks for is
// fetched as the consensus service does it.
func (x *clockNet) propose(v uint64, b *block.Block) {
	x.t.Helper()
	x.deliver(hotstuff.MsgProposal, &hotstuff.Proposal{View: v, BlockHash: b.Hash(), JustifyQC: hotstuff.GenesisQC(),
		Signature: x.com.keys[0].Sign(hotstuff.H2V4ProposalSigningMessage(x.id, v, b.Hash(), types.Hash{})).Marshal()})
}

// turn lets every view time out until member 0 leads again: a timeout ends the
// leader's tenure. It returns that view.
func (x *clockNet) turn() uint64 {
	x.t.Helper()
	for {
		v := x.hs.Engine().CurrentView()
		msg := hotstuff.H2V4TimeoutSigningMessage(x.id, v)
		for _, i := range []int{0, 2, 3} {
			x.deliver(hotstuff.MsgTimeout, &hotstuff.TimeoutMessage{View: v, HighQC: hotstuff.GenesisQC(),
				Sender: hotstuff.ValidatorIndex(i), Signature: x.com.keys[i].Sign(msg).Marshal()})
		}
		next := x.hs.Engine().CurrentView()
		if next <= v {
			x.t.Fatalf("view %d did not end", v)
		}
		if next/8%4 == 0 {
			return next
		}
	}
}

// votes serves the engine's requests for blocks and returns the Round-1 votes
// sent within d; it returns at the first one.
func (x *clockNet) votes(d time.Duration, fetch bool) (out []*hotstuff.Vote) {
	end := time.After(d)
	for {
		select {
		case o := <-x.hs.OutputCh():
			switch {
			case o.Type == hotstuff.OutputExecuteBlock && fetch:
				x.s.FetchProposedBlock(o.Hash, uint64(o.View))
			case o.Type == hotstuff.OutputSendToValidator && o.Message.Type == hotstuff.MsgVote:
				return append(out, o.Message.Payload.(*hotstuff.Vote))
			}
		case <-end:
			return out
		}
	}
}

// arrive brings b by one of the roads. A fetch runs when votes serves it.
func (x *clockNet) arrive(road string, b *block.Block) {
	switch road {
	case "push":
		x.pushStream(b)
	case "gossip":
		x.gossip(b)
	case "fetch":
		x.serve(b)
	}
}

// refusedFirst has member 0 propose b in view 1 while this member's clock is
// early behind the block's time. The block is stored and gets no vote.
func (x *clockNet) refusedFirst(b *block.Block, road string, early time.Duration) {
	x.t.Helper()
	x.c.setClock(time.Unix(int64(b.Time()), 0).Add(-early))
	x.propose(1, b)
	x.arrive(road, b)
	if v := x.votes(300*time.Millisecond, road == "fetch"); len(v) != 0 {
		x.t.Fatal("voted for a block ahead of the clock")
	}
	if !x.has(b) || x.c.checks() != 1 {
		x.t.Fatalf("test premise: stored %v, %d checks", x.has(b), x.c.checks())
	}
}

// unwind reverts b, as another leader's block on the same parent does.
func (x *clockNet) unwind(b *block.Block) {
	x.c.mu.Lock()
	x.c.idle[b.Hash()] = true
	x.c.mu.Unlock()
	x.cons.NotifyBlocksUnwound([]types.Hash{b.Hash()})
}

// A block refused only because its slot lay ahead of this member's clock is
// voted for when the leader proposes it again in a later view and the clock is
// right, by whatever road it comes, and also after another block took its place
// in between. On the road "proposal" the proposal alone brings it: the block is
// stored here already.
func TestProfile1TooEarlyBlockIsVotedLater(t *testing.T) {
	for _, first := range []string{"push", "gossip", "fetch"} {
		for _, again := range []string{"proposal", "push", "gossip", "proposal after an unwind"} {
			t.Run(first+", then "+again, func(t *testing.T) {
				x := newClockNet(t)
				b := x.block(1)
				x.refusedFirst(b, first, time.Minute)
				if again == "proposal after an unwind" {
					x.unwind(b)
				}
				x.c.setClock(time.Unix(int64(b.Time()), 0).Add(20 * time.Second))
				view := x.turn()
				x.propose(view, b)
				x.arrive(again, b)
				v := x.votes(time.Second, again != "push" && again != "gossip")
				if len(v) != 1 || v[0].View != view || v[0].BlockHash != b.Hash() {
					t.Fatalf("votes %+v, want one for the block in view %d", v, view)
				}
			})
		}
	}
}

// A block that came a little too early is checked once more by itself when its
// time has come, and the vote goes out in the same view. While it is too early
// further copies cost no check.
func TestProfile1TooEarlyBlockIsVotedWhenDue(t *testing.T) {
	x := newClockNet(t)
	b := x.block(1)
	start := time.Now()
	slot := time.Unix(int64(b.Time()), 0)
	x.c.setClock(slot.Add(-4 * time.Second)) // due in 2 s
	x.propose(1, b)
	x.pushStream(b)
	x.pushStream(b)
	x.gossip(b)
	if n := x.c.checks(); n != 1 {
		t.Fatalf("%d checks while the block is too early, want 1", n)
	}
	x.c.setClock(slot.Add(-2 * time.Second))
	v := x.votes(10*time.Second, false)
	if len(v) != 1 || v[0].View != 1 || v[0].BlockHash != b.Hash() {
		t.Fatalf("votes %+v, want one for the block in view 1", v)
	}
	if d := time.Since(start); d < 2*time.Second {
		t.Fatalf("voted after %v, want 2 s", d)
	}
	if n := x.c.checks(); n != 2 {
		t.Fatalf("%d checks, want 2", n)
	}
}

// A member that executed the leader's first block on a parent and voted for it
// votes minutes later for the leader's new block on the same parent, by
// whatever road that one comes.
func TestProfile1NewSiblingOfAVotedBlockIsVoted(t *testing.T) {
	for _, road := range []string{"push", "gossip", "fetch"} {
		t.Run(road, func(t *testing.T) {
			x := newClockNet(t)
			first := x.block(1)
			x.c.setClock(time.Unix(int64(first.Time()), 0))
			x.propose(1, first)
			x.pushStream(first)
			if v := x.votes(time.Second, true); len(v) != 1 || v[0].BlockHash != first.Hash() {
				t.Fatalf("votes %+v for the first block", v)
			}
			view := x.turn()
			second := x.block(view, 40)
			x.c.setClock(time.Unix(int64(second.Time()), 0))
			x.unwind(first) // what the import of the second one does
			x.propose(view, second)
			x.arrive(road, second)
			if v := x.votes(time.Second, true); len(v) != 1 || v[0].View != view || v[0].BlockHash != second.Hash() {
				t.Fatalf("votes %+v, want one for the new block in view %d", v, view)
			}
		})
	}
}

// The bound itself stays: whole seconds, two of them.
func TestProfile1TooEarlyBound(t *testing.T) {
	for early, votes := range map[time.Duration]int{2 * time.Second: 1, 2*time.Second + time.Millisecond: 0} {
		x := newClockNet(t)
		b := x.block(1)
		x.c.setClock(time.Unix(int64(b.Time()), 0).Add(-early))
		x.propose(1, b)
		x.pushStream(b)
		if v := x.votes(300*time.Millisecond, false); len(v) != votes {
			t.Fatalf("%v early: %d votes, want %d", early, len(v), votes)
		}
	}
}

// Only a block that was too early gets no verdict, and it does not replace one.
func TestProfile1TooEarlyKeepsVerdicts(t *testing.T) {
	early := deferredResult{checked: true, err: fmt.Errorf("refused: %w", hotstuff.ErrProfile1TimeFuture)}
	refused := deferredResult{checked: true, err: errors.New("deferred execution: refused")}
	for _, c := range []struct {
		name    string
		results []deferredResult
		passed  bool
		calls   int
	}{
		{"refused, then early", []deferredResult{refused, early, {checked: true}}, false, 2},
		{"passed, then early", []deferredResult{{checked: true}, early, refused}, true, 2},
		{"early, then refused", []deferredResult{early, refused, {checked: true}}, false, 2},
	} {
		svc, chain := newP1CheckService(p1Config, c.results, &recordingNotifier{})
		blk := testBlock(26, types.Hash{0xA9})
		svc.deferredCheck(blk)
		svc.deferredCheck(blk)
		svc.profile1CheckImported(blk)
		if passed, known := svc.p1Verdicts.get(blk.Hash()); !known || passed != c.passed || chain.callCount() != c.calls {
			t.Errorf("%s: passed=%v known=%v after %d checks", c.name, passed, known, chain.callCount())
		}
	}
}
