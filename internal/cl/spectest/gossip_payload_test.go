//go:build n42el

package spectest

import (
	"slices"
	"strings"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/fork"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2"
)

type proposalKey struct {
	slot uint64
	root common.Hash
}
type preferences map[proposalKey]*cltypes.ProposerPreferences

func (c vector) payloadGossip() (string, string) {
	var meta gossipMeta
	c.yaml("meta", &meta)
	g := c.gossipChain(meta)
	prefs := make(preferences)
	bids := bidCache{make(map[bidParent]uint64), make(map[bidBuilder]uint64)}
	envelopes := make(map[proposalKey]bool)
	seen := make(map[[2]uint64]bool)
	if len(meta.Messages) == 0 {
		return "fail", "missing gossip messages"
	}
	for i, msg := range meta.Messages {
		var result string
		switch {
		case strings.HasPrefix(msg.Message, "proposer_preferences_"):
			x := new(cltypes.SignedProposerPreferences)
			c.decode(x, c.ssz(msg.Message))
			result = g.preference(x, msg.CurrentTimeMS, prefs)
		case c.handler == "gossip_execution_payload_bid":
			x := new(cltypes.SignedExecutionPayloadBid)
			c.decode(x, c.ssz(msg.Message))
			result = g.bid(x, msg.CurrentTimeMS, prefs, bids)
		case c.handler == "gossip_execution_payload_envelope":
			x := c.newObject("SignedExecutionPayloadEnvelope").(*cltypes.SignedExecutionPayloadEnvelope)
			c.decode(x, c.ssz(msg.Message))
			result = g.envelope(x, envelopes)
		case c.handler == "gossip_payload_attestation_message":
			x := new(cltypes.PayloadAttestationMessage)
			c.decode(x, c.ssz(msg.Message))
			result = g.ptc(x, msg.CurrentTimeMS, seen)
		default:
			return "fail", "unknown payload message"
		}
		if result != msg.Expected {
			return "fail", gossipResultError(i, msg, result).Error()
		}
	}
	return "pass", ""
}

func (g *gossipChain) ptc(x *cltypes.PayloadAttestationMessage, now uint64, seen map[[2]uint64]bool) string {
	d := x.Data
	cfg := g.head.BeaconConfig()
	if d.Slot/cfg.SlotsPerEpoch < g.gloasEpoch {
		return "reject"
	}
	key := [2]uint64{d.Slot, x.ValidatorIndex}
	if seen[key] || !gossipSlotIsCurrent(g.head, d.Slot, now) {
		return "ignore"
	}
	n, ok := g.nodes[d.BeaconBlockRoot]
	if !ok {
		return "ignore"
	}
	if n.post == nil {
		return "reject"
	}
	if n.block.Slot != d.Slot {
		return "ignore"
	}
	if x.ValidatorIndex >= uint64(n.post.ValidatorLength()) || !slices.Contains(must(n.post.GetPTC(d.Slot)), x.ValidatorIndex) {
		return "reject"
	}
	ok, err := state.IsValidIndexedPayloadAttestation(n.post, &cltypes.IndexedPayloadAttestation{Data: d, Signature: x.Signature, AttestingIndices: solid.NewRawUint64List(1, []uint64{x.ValidatorIndex})})
	if err != nil || !ok {
		return "reject"
	}
	seen[key] = true
	return "valid"
}

func (g *gossipChain) preference(x *cltypes.SignedProposerPreferences, now uint64, prefs preferences) string {
	p := x.Message
	key := proposalKey{p.ProposalSlot, p.DependentRoot}
	cfg := g.head.BeaconConfig()
	epoch := p.ProposalSlot / cfg.SlotsPerEpoch
	if prefs[key] != nil || epoch < g.gloasEpoch {
		return "ignore"
	}
	start := (max(epoch, cfg.MinSeedLookahead) - cfg.MinSeedLookahead) * cfg.SlotsPerEpoch
	latest, _ := gossipCurrentSlot(g.head, now+500)
	if start > latest || now > (g.head.GenesisTime()+p.ProposalSlot*cfg.SecondsPerSlot)*1000+500 {
		return "ignore"
	}
	n := g.nodes[p.DependentRoot]
	if n.post == nil {
		return "ignore"
	}
	dep := max(start, 1) - 1
	if n.block.Slot > dep {
		return "reject"
	}
	possible := n.post == g.head
	for _, child := range g.nodes {
		if child.block.ParentRoot == p.DependentRoot && child.block.Slot > dep {
			possible = true
			break
		}
	}
	if !possible {
		return "ignore"
	}
	s := must(n.post.Copy())
	if s.Slot() < start {
		if err := (&eth2.Impl{}).ProcessSlots(s, start); err != nil {
			panic(err)
		}
	}
	if s.GetProposerLookahead().Get(int(p.ProposalSlot-start)) != p.ValidatorIndex {
		return "reject"
	}
	pub := must(s.ValidatorPublicKey(int(p.ValidatorIndex)))
	root := must(fork.ComputeSigningRoot(p, must(s.GetDomain(cfg.DomainProposerPreferences, epoch))))
	if !gossipSignatureValid(x.Signature[:], root[:], pub[:]) {
		return "reject"
	}
	prefs[key] = p
	return "valid"
}

func (g *gossipChain) envelope(x *cltypes.SignedExecutionPayloadEnvelope, seen map[proposalKey]bool) string {
	e := x.Message
	key := proposalKey{e.BuilderIndex, e.BeaconBlockRoot}
	n, ok := g.nodes[e.BeaconBlockRoot]
	if seen[key] || !ok {
		return "ignore"
	}
	s := n.post
	if s == nil {
		return "reject"
	}
	p := e.Payload
	cfg := s.BeaconConfig()
	if p.SlotNumber < g.finalized.Epoch*cfg.SlotsPerEpoch {
		return "ignore"
	}
	if err := cltypes.ValidateExecutionPayloadEnvelopeCommitments(cfg, &cltypes.SignedBeaconBlock{Block: n.block}, x); err != nil {
		return "reject"
	}
	limit := p.GasLimit
	for b := n.block; b != nil; b = g.nodes[b.ParentRoot].block {
		if parent := g.payloads[b.ParentRoot]; parent != nil && parent.Payload.BlockHash == b.Body.GetSignedExecutionPayloadBid().Message.ParentBlockHash {
			gas := parent.Payload.GasLimit
			limit = gas + max(1, gas/1024) - 1
			break
		}
	}
	if uint64(p.Transactions.Len()) > limit/4096 || p.ParentHash != s.GetLatestBlockHash() || p.Time != s.GenesisTime()+n.block.Slot*cfg.SecondsPerSlot {
		return "reject"
	}
	for _, tx := range p.Transactions.UnderlyngReference() {
		if len(tx) == 0 {
			return "reject"
		}
	}
	if must(p.Withdrawals.HashSSZProgressive(nil)) != must(s.GetPayloadExpectedWithdrawals().HashSSZProgressive(nil)) {
		return "reject"
	}
	var pk common.Bytes48
	if e.BuilderIndex == clparams.BuilderIndexSelfBuild {
		pk = must(s.ValidatorPublicKey(int(n.block.ProposerIndex)))
	} else {
		if e.BuilderIndex >= uint64(s.GetBuilders().Len()) {
			return "reject"
		}
		pk = s.GetBuilders().Get(int(e.BuilderIndex)).Pubkey
	}
	root := must(fork.ComputeSigningRoot(e, must(s.GetDomain(cfg.DomainBeaconBuilder, p.SlotNumber/cfg.SlotsPerEpoch))))
	if !gossipSignatureValid(x.Signature[:], root[:], pk[:]) {
		return "reject"
	}
	seen[key] = true
	return "valid"
}

type bidParent struct {
	slot       uint64
	hash, root common.Hash
}
type bidBuilder struct {
	bidParent
	builder uint64
}
type bidCache struct {
	best   map[bidParent]uint64
	counts map[bidBuilder]uint64
}

func (g *gossipChain) compatible(b *cltypes.ExecutionPayloadBid) bool {
	var root common.Hash
	var head gossipNode
	for r, n := range g.nodes {
		if n.post == g.head {
			root, head = r, n
			break
		}
	}
	h := head.block
	bid := h.Body.GetSignedExecutionPayloadBid().Message
	if b.ParentBlockRoot == h.ParentRoot && b.ParentBlockHash == bid.ParentBlockHash {
		if h.Slot+1 != b.Slot {
			return false
		}
		if head.Late {
			return true
		}
		for r, n := range g.nodes {
			if r != root && n.block.Slot == h.Slot && n.block.ProposerIndex == h.ProposerIndex {
				return true
			}
		}
		return false
	}
	if b.ParentBlockRoot != root {
		return false
	}
	if head.Payload != "" {
		return b.ParentBlockHash == bid.BlockHash
	}
	return b.ParentBlockHash == bid.ParentBlockHash
}

func (g *gossipChain) bid(x *cltypes.SignedExecutionPayloadBid, now uint64, prefs preferences, seen bidCache) string {
	b := x.Message
	parent := bidParent{b.Slot, b.ParentBlockHash, b.ParentBlockRoot}
	if best, ok := seen.best[parent]; ok && b.Value <= best {
		return "ignore"
	}
	cfg := g.head.BeaconConfig()
	if b.Slot == 0 || (!gossipSlotIsCurrent(g.head, b.Slot, now) && !gossipSlotIsCurrent(g.head, b.Slot-1, now)) {
		return "ignore"
	}
	// Gloas payload attestation deadline is 7500 basis points into the slot.
	if now < (g.head.GenesisTime()+(b.Slot-1)*cfg.SecondsPerSlot)*1000+cfg.SecondsPerSlot*750 {
		return "ignore"
	}
	epoch := b.Slot / cfg.SlotsPerEpoch
	if b.ExecutionPayment != 0 || b.BlockHash == b.ParentBlockHash || uint64(b.BlobKzgCommitments.Len()) > cfg.GetBlobParameters(epoch).MaxBlobsPerBlock {
		return "reject"
	}
	n, ok := g.nodes[b.ParentBlockRoot]
	if !ok {
		return "ignore"
	}
	if b.Slot <= n.block.Slot {
		return "reject"
	}
	s := n.post
	if s == nil || epoch > state.Epoch(s)+cfg.MinSeedLookahead {
		return "ignore"
	}
	start := (max(epoch, cfg.MinSeedLookahead) - cfg.MinSeedLookahead) * cfg.SlotsPerEpoch
	pref := prefs[proposalKey{b.Slot, g.ancestor(b.ParentBlockRoot, max(1, start)-1)}]
	if pref == nil || b.FeeRecipient != pref.FeeRecipient {
		return "ignore"
	}
	var env *cltypes.ExecutionPayloadEnvelope
	for _, e := range g.payloads {
		if e.Payload.BlockHash == b.ParentBlockHash {
			env = e
			break
		}
	}
	if env == nil {
		return "ignore"
	}
	gas := env.Payload.GasLimit
	delta := max(1, gas/1024) - 1
	if b.GasLimit != max(gas-delta, min(pref.GasLimit, gas+delta)) || !g.compatible(b) {
		return "ignore"
	}
	if b.PrevRandao != s.GetRandaoMixes(state.Epoch(s)) {
		return "reject"
	}
	s = must(s.Copy())
	if err := (&eth2.Impl{}).ProcessSlots(s, b.Slot); err != nil {
		panic(err)
	}
	if b.BuilderIndex >= uint64(s.GetBuilders().Len()) {
		return "reject"
	}
	builder := s.GetBuilders().Get(int(b.BuilderIndex))
	if builder.Version != cfg.PayloadBuilderVersion || !state.IsActiveBuilder(s, b.BuilderIndex) {
		return "reject"
	}
	key := bidBuilder{parent, b.BuilderIndex}
	pending := state.GetPendingBalanceToWithdrawForBuilder(s, b.BuilderIndex)
	if pending >= builder.Balance || seen.counts[key] >= (builder.Balance-pending)/1_000_000_000 || !state.CanBuilderCoverBid(s, b.BuilderIndex, b.Value) {
		return "ignore"
	}
	if b.ParentBlockHash == s.GetLatestExecutionPayloadBid().BlockHash {
		exits := env.ExecutionRequests.BuilderExits
		for i := 0; i < exits.Len(); i++ {
			req := exits.Get(i)
			if req.PubKey == builder.Pubkey && req.SourceAddress == builder.ExecutionAddress {
				return "ignore"
			}
		}
	}
	root := must(fork.ComputeSigningRoot(b, must(s.GetDomain(cfg.DomainBeaconBuilder, epoch))))
	if !gossipSignatureValid(x.Signature[:], root[:], builder.Pubkey[:]) {
		return "reject"
	}
	seen.counts[key]++
	seen.best[parent] = b.Value
	return "valid"
}
