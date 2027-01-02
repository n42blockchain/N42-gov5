//go:build n42el

// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package cl

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/libp2p/go-libp2p"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
)

// fakeImportStore refuses a block whose parent is in needs until that parent's
// envelope came in, as fork choice does from Gloas on.
type fakeImportStore struct {
	needs    map[common.Hash]bool
	payloads map[common.Hash]bool
	calls    []string
	refuse   error
}

func (f *fakeImportStore) VerifyGossipProposer(*cltypes.SignedBeaconBlock) (bool, bool) {
	return true, true
}

func (f *fakeImportStore) VerifyProposer(*cltypes.SignedBeaconBlock) error { return nil }

func (f *fakeImportStore) OnBlock(_ context.Context, b *cltypes.SignedBeaconBlock, _, _, _ bool) error {
	if f.needs[b.Block.ParentRoot] && !f.payloads[b.Block.ParentRoot] {
		f.calls = append(f.calls, "pending")
		return forkchoice.ErrParentEnvelopePending
	}
	f.calls = append(f.calls, "block")
	return nil
}

func (f *fakeImportStore) OnExecutionPayload(_ context.Context, e *cltypes.SignedExecutionPayloadEnvelope, _, validate bool) error {
	if !validate {
		return errors.New("a payload from a peer must be validated")
	}
	f.calls = append(f.calls, "payload")
	if f.refuse != nil {
		return f.refuse
	}
	f.payloads[e.Message.BeaconBlockRoot] = true
	return nil
}

func (f *fakeImportStore) OnAttestation(*solid.Attestation, bool, bool) error { return nil }

func (f *fakeImportStore) OnAttesterSlashing(*cltypes.AttesterSlashing, bool) error { return nil }

func (f *fakeImportStore) GetStateAtBlockRoot(common.Hash, bool) (*state.CachingBeaconState, error) {
	return nil, nil
}

func (f *fakeImportStore) DumpBeaconStateOnDisk(*state.CachingBeaconState) error { return nil }

func (f *fakeImportStore) GetHeader(common.Hash) (*cltypes.BeaconBlockHeader, bool) { return nil, true }

func (f *fakeImportStore) HighestSeen() uint64 { return 0 }

func (f *fakeImportStore) FinalizedCheckpoint() solid.Checkpoint { return solid.Checkpoint{} }

func testGloasBlock(t *testing.T, version clparams.StateVersion, slot uint64, parent common.Hash) (*cltypes.SignedBeaconBlock, common.Hash) {
	t.Helper()
	blk := cltypes.NewSignedBeaconBlock(testBeaconConfig(t), version)
	blk.Block.Slot, blk.Block.ParentRoot = slot, parent
	root, err := blk.Block.HashSSZ()
	if err != nil {
		t.Fatal(err)
	}
	return blk, root
}

func envelopeOf(root common.Hash) *cltypes.SignedExecutionPayloadEnvelope {
	return &cltypes.SignedExecutionPayloadEnvelope{Message: &cltypes.ExecutionPayloadEnvelope{BeaconBlockRoot: root}}
}

func TestImportBlockTakesPayloadAfterBlock(t *testing.T) {
	blk, root := testGloasBlock(t, clparams.GloasVersion, 9, common.Hash{1})
	for _, refuse := range []error{nil, errors.New("invalid")} { // a bad payload does not undo the block
		store := &fakeImportStore{payloads: map[common.Hash]bool{}, refuse: refuse}
		if err := (&blockImporter{slotsPerEpoch: 32, store: store}).importBlock(context.Background(), blk, envelopeMap{root: envelopeOf(root), {7}: envelopeOf(common.Hash{7})}); err != nil {
			t.Fatal(err)
		}
		if want := []string{"block", "payload"}; !reflect.DeepEqual(store.calls, want) {
			t.Fatalf("calls %v, want %v", store.calls, want)
		}
	}
}

func TestImportBlockFetchesMissingParentPayload(t *testing.T) {
	parent, other := common.Hash{1}, common.Hash{2}
	blk, _ := testGloasBlock(t, clparams.GloasVersion, 9, parent)
	offline := errors.New("offline")
	for name, c := range map[string]struct {
		answer []*cltypes.SignedExecutionPayloadEnvelope
		err    error
		refuse error
		calls  []string
		ok     bool
	}{
		"answered":     {answer: []*cltypes.SignedExecutionPayloadEnvelope{nil, {}, envelopeOf(other), envelopeOf(parent)}, calls: []string{"pending", "payload", "block"}, ok: true},
		"other root":   {answer: []*cltypes.SignedExecutionPayloadEnvelope{envelopeOf(other)}, calls: []string{"pending"}},
		"no answer":    {err: offline, calls: []string{"pending"}},
		"bad envelope": {answer: []*cltypes.SignedExecutionPayloadEnvelope{envelopeOf(parent)}, refuse: errors.New("bad signature"), calls: []string{"pending", "payload"}},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeImportStore{needs: map[common.Hash]bool{parent: true}, payloads: map[common.Hash]bool{}, refuse: c.refuse}
			var asked []common.Hash
			b := &blockImporter{slotsPerEpoch: 32, store: store, byRoot: func(_ context.Context, root common.Hash) ([]*cltypes.SignedExecutionPayloadEnvelope, error) {
				asked = append(asked, root)
				return c.answer, c.err
			}}
			err := b.importBlock(context.Background(), blk, nil)
			if (err == nil) != c.ok || !c.ok && !errors.Is(err, forkchoice.ErrParentEnvelopePending) {
				t.Fatalf("err %v", err)
			}
			if !reflect.DeepEqual(asked, []common.Hash{parent}) || !reflect.DeepEqual(store.calls, c.calls) {
				t.Fatalf("asked %v, calls %v, want %v", asked, store.calls, c.calls)
			}
		})
	}
}

func TestRangeEnvelopesOnlyFromGloas(t *testing.T) {
	fulu, _ := testGloasBlock(t, clparams.FuluVersion, 8, common.Hash{})
	gloas, root := testGloasBlock(t, clparams.GloasVersion, 9, common.Hash{1})
	asked := 0
	request := func() ([]*cltypes.SignedExecutionPayloadEnvelope, error) {
		asked++
		return []*cltypes.SignedExecutionPayloadEnvelope{nil, {}, envelopeOf(root)}, nil
	}
	if got := rangeEnvelopes([]*cltypes.SignedBeaconBlock{nil, fulu}, request); got != nil || asked != 0 {
		t.Fatalf("asked %d times before Gloas, got %v", asked, got)
	}
	if got := rangeEnvelopes([]*cltypes.SignedBeaconBlock{fulu, gloas}, request); asked != 1 || len(got) != 1 || got[root] == nil {
		t.Fatalf("asked %d times, got %v", asked, got)
	}
}

type fakeEnvelopeStore struct {
	mu    sync.Mutex
	known map[common.Hash]bool
	err   error
}

func (f *fakeEnvelopeStore) HasEnvelope(root common.Hash) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.known[root]
}

func (f *fakeEnvelopeStore) OnExecutionPayload(_ context.Context, e *cltypes.SignedExecutionPayloadEnvelope, _, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.known[e.Message.BeaconBlockRoot] = true
	}
	return f.err
}

func gossipEnvelope(t *testing.T, cfg *clparams.BeaconChainConfig, root common.Hash) []byte {
	t.Helper()
	env := &cltypes.SignedExecutionPayloadEnvelope{Message: cltypes.NewExecutionPayloadEnvelope(cfg)}
	env.Message.BeaconBlockRoot = root
	raw, err := env.EncodeSSZ(nil)
	if err != nil {
		t.Fatal(err)
	}
	return snappy.Encode(nil, raw)
}

func TestEnvelopeValidatorPassesOnOnlyWhatForkChoiceTook(t *testing.T) {
	cfg := testBeaconConfig(t)
	good := gossipEnvelope(t, cfg, common.Hash{1})
	for name, c := range map[string]struct {
		data []byte
		err  error
		seen bool
		want pubsub.ValidationResult
	}{
		"taken":           {data: good, want: pubsub.ValidationAccept},
		"known already":   {data: good, seen: true, want: pubsub.ValidationIgnore},
		"block missing":   {data: good, err: forkchoice.ErrIgnore, want: pubsub.ValidationIgnore},
		"refused":         {data: good, err: errors.New("invalid builder signature"), want: pubsub.ValidationIgnore},
		"not snappy":      {data: []byte{0xff, 0xff, 0xff}, want: pubsub.ValidationReject},
		"not an envelope": {data: snappy.Encode(nil, []byte{1, 2, 3}), want: pubsub.ValidationReject},
	} {
		store := &fakeEnvelopeStore{known: map[common.Hash]bool{{1}: c.seen}, err: c.err}
		got := envelopeValidator(store, cfg, clparams.GloasVersion)(context.Background(), "", &pubsub.Message{Message: &pb.Message{Data: c.data}})
		if got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// TestGossipLoopFollowsTheForkChange sends to a follower over loopback: blocks
// under the digest of Fulu, then block and envelope under that of Gloas.
func TestGossipLoopFollowsTheForkChange(t *testing.T) {
	cfg := *testBeaconConfig(t)
	cfg.SecondsPerSlot, cfg.SlotsPerEpoch = 1, 6
	cfg.AltairForkEpoch, cfg.BellatrixForkEpoch, cfg.CapellaForkEpoch, cfg.DenebForkEpoch, cfg.ElectraForkEpoch, cfg.FuluForkEpoch = 0, 0, 0, 0, 0, 0
	cfg.GloasForkEpoch = 1
	cfg.InitializeForkSchedule()
	clock := eth_clock.NewEthereumClock(uint64(time.Now().Unix()), common.Hash{9}, &cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node := func() (*pubsub.PubSub, peer.AddrInfo, func(peer.AddrInfo) error) {
		h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = h.Close() })
		ps, err := pubsub.NewGossipSub(ctx, h)
		if err != nil {
			t.Fatal(err)
		}
		return ps, peer.AddrInfo{ID: h.ID(), Addrs: h.Addrs()}, func(to peer.AddrInfo) error { return h.Connect(ctx, to) }
	}
	follower, addr, _ := node()
	sender, _, connect := node()
	if err := connect(addr); err != nil {
		t.Fatal(err)
	}

	changed := make(chan struct{}, 1)
	blocks := &fakeImportStore{payloads: map[common.Hash]bool{}}
	envelopes := &fakeEnvelopeStore{known: map[common.Hash]bool{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&Service{ctx: ctx}).gossipLoop(follower, envelopes, &blockImporter{slotsPerEpoch: 32, store: blocks}, clock, &cfg, changed)
	}()

	send := func(version clparams.StateVersion, epoch uint64, name string, data []byte) {
		t.Helper()
		digest, err := clock.ComputeForkDigest(epoch)
		if err != nil {
			t.Fatal(err)
		}
		topic, err := sender.Join(fmt.Sprintf("/eth2/%x/%s/ssz_snappy", digest, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := topic.Subscribe(); err != nil { // a publisher is in the mesh only as a subscriber
			t.Fatal(err)
		}
		wait, stop := context.WithTimeout(ctx, 20*time.Second)
		defer stop()
		if err := topic.Publish(wait, data, pubsub.WithReadiness(pubsub.MinTopicSize(1))); err != nil {
			t.Fatalf("%s %s: %v", version, name, err)
		}
	}
	for epoch, version := range []clparams.StateVersion{clparams.FuluVersion, clparams.GloasVersion} {
		blk := cltypes.NewSignedBeaconBlock(&cfg, version)
		raw, err := blk.EncodeSSZ(nil)
		if err != nil {
			t.Fatal(err)
		}
		send(version, uint64(epoch), "beacon_block", snappy.Encode(nil, raw))
	}
	send(clparams.GloasVersion, 1, "execution_payload", gossipEnvelope(t, &cfg, common.Hash{5}))
	for deadline := time.Now().Add(5 * time.Second); !envelopes.HasEnvelope(common.Hash{5}); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the envelope did not arrive")
		}
	}
	time.Sleep(200 * time.Millisecond)
	cancel()
	<-done
	if len(changed) != 1 {
		t.Error("no head update after gossip")
	}
	if want := []string{"block", "block"}; !reflect.DeepEqual(blocks.calls, want) {
		t.Fatalf("calls %v, want %v", blocks.calls, want)
	}
}

func TestGossipProposer(t *testing.T) {
	c, fc, steps := openVectorCase(t, "votes", t.TempDir())
	clock := eth_clock.NewEthereumClock(0, common.Hash{}, c.cfg)
	for _, step := range steps {
		if step.Block == "" {
			continue
		}
		blk := c.block(step.Block)
		validate := blockValidator(clock, c.cfg, clparams.FuluVersion, fc)
		check := func(want pubsub.ValidationResult) {
			t.Helper()
			raw, err := blk.EncodeSSZ(nil)
			if err != nil {
				t.Fatal(err)
			}
			msg := &pubsub.Message{Message: &pb.Message{Data: snappy.Encode(nil, raw)}}
			if got := validate(context.Background(), "", msg); got != want || (msg.ValidatorData != nil) != (want == pubsub.ValidationAccept) {
				t.Errorf("slot %d: got %v, want %v", blk.Block.Slot, got, want)
			}
		}
		blk.Signature[0] ^= 1
		check(pubsub.ValidationReject)
		blk.Signature[0] ^= 1
		check(pubsub.ValidationAccept)
		blk.Block.ProposerIndex++
		check(pubsub.ValidationReject)
		return
	}
	t.Fatal("missing block")
}

func TestGossipCompetingProposer(t *testing.T) {
	c, fc, steps := openVectorCase(t, "slashing", t.TempDir())
	fc.OnTick(*steps[0].Tick)
	importer := &blockImporter{store: fc, slotsPerEpoch: c.cfg.SlotsPerEpoch}
	if err := importer.importBlock(context.Background(), c.block(steps[2].Block), nil); err != nil {
		t.Fatal(err)
	}
	other := c.block(steps[4].Block)
	root, _, err := fc.GetHead(nil)
	if err != nil || root == other.Block.ParentRoot {
		t.Fatal("expected competing branches", err)
	}
	head, err := fc.GetStateAtBlockRoot(root, false)
	if err != nil {
		t.Fatal(err)
	}
	// Model a different shuffle on the head only. Keep the competing block
	// and its own parent state from the official case intact.
	lookahead := head.GetProposerLookahead()
	pos := int(other.Block.Slot % c.cfg.SlotsPerEpoch)
	original := lookahead.Get(pos)
	lookahead.Set(pos, (other.Block.ProposerIndex+1)%uint64(head.ValidatorLength()))
	clock := eth_clock.NewEthereumClock(0, common.Hash{}, c.cfg)
	validate := blockValidator(clock, c.cfg, clparams.FuluVersion, fc)
	for _, want := range []pubsub.ValidationResult{pubsub.ValidationIgnore, pubsub.ValidationReject} {
		raw, err := other.EncodeSSZ(nil)
		if err != nil {
			t.Fatal(err)
		}
		msg := &pubsub.Message{Message: &pb.Message{Data: snappy.Encode(nil, raw)}}
		if got := validate(context.Background(), "", msg); got != want || msg.ValidatorData != nil {
			t.Errorf("got %v, want %v", got, want)
		}
		other.Signature[0] ^= 1
	}
	lookahead.Set(pos, original)
	if err := importer.importBranch(context.Background(), other, nil); err != nil {
		t.Fatal(err)
	}
}
