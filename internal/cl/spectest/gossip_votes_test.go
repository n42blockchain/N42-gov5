//go:build n42el

package spectest

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/fork"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/network/subnets"
	"github.com/n42blockchain/N42/internal/cl/transition"
	"github.com/n42blockchain/N42/internal/cl/transition/impl/eth2"
	"github.com/n42blockchain/N42/internal/cl/utils"
	"github.com/n42blockchain/N42/internal/cl/utils/bls"
)

type gossipBlock struct {
	Block, Payload        string
	Failed, Pending, Late bool
	Status                string `yaml:"payload_status"`
}
type gossipNode struct {
	gossipBlock
	block *cltypes.BeaconBlock
	post  *state.CachingBeaconState
}
type gossipChain struct {
	gloasEpoch uint64
	payloads   map[common.Hash]*cltypes.ExecutionPayloadEnvelope
	nodes      map[common.Hash]gossipNode
	finalized  solid.Checkpoint
	head       *state.CachingBeaconState
}

func (c vector) gossipChain(meta gossipMeta) *gossipChain {
	base := *c.configure()
	// The anchor already uses the suite fork. Config overrides apply to gossip
	// eligibility, not a second state upgrade while importing fixture blocks.
	gloas := base.GloasForkEpoch
	if c.v == clparams.GloasVersion {
		base.GloasForkEpoch = 0
	}
	cfg := &base
	cfg.InitializeForkSchedule()
	s := state.New(cfg)
	c.decode(s, c.ssz("state"))
	g := &gossipChain{gloasEpoch: gloas, payloads: make(map[common.Hash]*cltypes.ExecutionPayloadEnvelope), nodes: make(map[common.Hash]gossipNode), head: s}
	for i, entry := range meta.Blocks {
		signed := cltypes.NewSignedBeaconBlock(cfg, c.v)
		c.decode(signed, c.ssz(entry.Block))
		b := signed.Block
		root := must(b.HashSSZ())
		n := gossipNode{gossipBlock: entry, block: b}
		if i == 0 {
			n.post = s
			g.finalized = solid.Checkpoint{Epoch: state.Epoch(s), Root: root}
		} else if !entry.Failed && !entry.Pending {
			n.post = must(g.nodes[b.ParentRoot].post.Copy())
			if err := transition.TransitionState(n.post, signed, nil, false); err != nil {
				panic(err)
			}
			if cp := n.post.FinalizedCheckpoint(); cp.Epoch > g.finalized.Epoch {
				g.finalized = cp
			}
			if n.post.Slot() > g.head.Slot() {
				g.head = n.post
			}
		}
		if entry.Payload != "" {
			env := c.newObject("SignedExecutionPayloadEnvelope").(*cltypes.SignedExecutionPayloadEnvelope)
			c.decode(env, c.ssz(entry.Payload))
			g.payloads[root] = env.Message
		}
		g.nodes[root] = n
	}
	return g
}
func (g *gossipChain) ancestor(root common.Hash, slot uint64) common.Hash {
	for {
		n, ok := g.nodes[root]
		if !ok {
			return common.Hash{}
		}
		if n.block.Slot <= slot {
			return root
		}
		root = n.block.ParentRoot
	}
}

type voteKey struct {
	root      common.Hash
	committee uint64
}
type seenVotes map[voteKey][][]byte

func (v seenVotes) covers(k voteKey, bits []byte) bool {
	for _, prev := range v[k] {
		// The SSZ termination bit encodes length and must match before comparing votes.
		if utils.GetBitlistLength(prev) == utils.GetBitlistLength(bits) && gossipBitsSuperset(prev, bits) {
			return true
		}
	}
	return false
}
func TestGossipStrictSubset(t *testing.T) {
	k := voteKey{committee: 1}
	seen := seenVotes{k: {{0b10111}}}
	if !seen.covers(k, []byte{0b10010}) || seen.covers(k, []byte{0b11000}) || seen.covers(k, []byte{0b00101}) || seen.covers(voteKey{committee: 2}, []byte{0b10010}) {
		t.Fatal("wrong aggregate coverage")
	}
}
func (c vector) attestationGossip() (string, string) {
	var meta gossipMeta
	c.yaml("meta", &meta)
	g := c.gossipChain(meta)
	seen := make(seenVotes)
	senders := make(map[[2]uint64]bool)
	if len(meta.Messages) == 0 {
		return "fail", "missing messages"
	}
	for i, msg := range meta.Messages {
		result := c.checkVote(g, msg, seen, senders)
		if result != msg.Expected {
			return "fail", gossipResultError(i, msg, result).Error()
		}
	}
	return "pass", ""
}
func (c vector) checkVote(g *gossipChain, msg gossipMessage, seen seenVotes, senders map[[2]uint64]bool) string {
	var agg *cltypes.SignedAggregateAndProof
	var single solid.SingleAttestation
	var d *solid.AttestationData
	var index, sender uint64
	var key voteKey
	var bits []byte
	if c.handler == "gossip_beacon_attestation" {
		c.decode(&single, c.ssz(msg.Message))
		d, index, sender = single.Data, single.CommitteeIndex, single.AttesterIndex
	} else {
		agg = new(cltypes.SignedAggregateAndProof)
		c.decode(agg, c.ssz(msg.Message))
		a := agg.Message.Aggregate
		indices := a.CommitteeBits.GetOnIndices()
		if len(indices) != 1 {
			return "reject"
		}
		d, index, sender = a.Data, uint64(indices[0]), agg.Message.AggregatorIndex
		key = voteKey{must(d.HashSSZ()), index}
		bits = a.AggregationBits.Bytes()
	}
	if d.CommitteeIndex > 1 || c.v < clparams.GloasVersion && d.CommitteeIndex != 0 {
		return "reject"
	}
	epoch := d.Target.Epoch
	who := [2]uint64{epoch, sender}
	if seen.covers(key, bits) || senders[who] {
		return "ignore"
	}
	n, ok := g.nodes[d.BeaconBlockRoot]
	if !ok {
		return "ignore"
	}
	s := n.post
	if s == nil {
		return "reject"
	}
	cfg := s.BeaconConfig()
	slots := cfg.SlotsPerEpoch
	if !voteInWindow(s, d.Slot, msg.CurrentTimeMS) {
		return "ignore"
	}
	if epoch != d.Slot/slots {
		return "reject"
	}
	if state.Epoch(s) < epoch {
		s = must(s.Copy())
		if err := (&eth2.Impl{}).ProcessSlots(s, epoch*slots); err != nil {
			panic(err)
		}
	}
	count := s.CommitteeCount(epoch)
	if index >= count {
		return "reject"
	}
	committee := must(s.ComputeCommittee(s.GetActiveValidatorsIndices(epoch), d.Slot, d.Slot%slots*count+index, count*slots))
	if !slices.Contains(committee, sender) {
		return "reject"
	}
	pk := must(s.ValidatorPublicKey(int(sender)))
	root := must(fork.ComputeSigningRoot(d, must(s.GetDomain(cfg.DomainBeaconAttester, epoch))))
	if agg == nil {
		if msg.SubnetID != subnets.ComputeSubnetForAttestation(count, d.Slot, index, slots, 64) || !gossipSignatureValid(single.Signature[:], root[:], pk[:]) {
			return "reject"
		}
	} else {
		m := agg.Message
		a := m.Aggregate
		if a.AggregationBits.Bits() != len(committee) || !state.IsAggregator(cfg, uint64(len(committee)), index, m.SelectionProof) {
			return "reject"
		}
		var slot [32]byte
		binary.LittleEndian.PutUint64(slot[:], d.Slot)
		selection := utils.Sha256(slot[:], must(s.GetDomain(cfg.DomainSelectionProof, epoch)))
		proof := must(fork.ComputeSigningRoot(m, must(s.GetDomain(cfg.DomainAggregateAndProof, epoch))))
		if !gossipSignatureValid(m.SelectionProof[:], selection[:], pk[:]) || !gossipSignatureValid(agg.Signature[:], proof[:], pk[:]) {
			return "reject"
		}
		var keys [][]byte
		for j, id := range committee {
			if a.AggregationBits.GetBitAt(j) {
				p := must(s.ValidatorPublicKey(int(id)))
				keys = append(keys, p[:])
			}
		}
		valid, err := bls.VerifyAggregate(a.Signature[:], root[:], keys)
		if len(keys) == 0 || err != nil || !valid {
			return "reject"
		}
	}
	if g.ancestor(d.BeaconBlockRoot, epoch*slots) != d.Target.Root {
		return "reject"
	}
	if g.ancestor(d.BeaconBlockRoot, g.finalized.Epoch*slots) != g.finalized.Root {
		return "ignore"
	}
	if d.CommitteeIndex == 1 {
		if n.block.Slot == d.Slot {
			return "reject"
		}
		if n.Payload == "" || n.Status == "" || n.Status == "NOT_VALIDATED" {
			return "ignore"
		}
		if n.Status == "INVALIDATED" {
			return "reject"
		}
	}
	senders[who] = true
	if agg != nil {
		seen[key] = append(seen[key], bytes.Clone(bits))
	}
	return "valid"
}

// Both single attestations and aggregates use the same inclusive gossip window.
func voteInWindow(s *state.CachingBeaconState, slot, now uint64) bool {
	latest, ok := gossipCurrentSlot(s, now+500)
	if !ok || slot > latest {
		return false
	}
	cfg := s.BeaconConfig()
	slots := cfg.SlotsPerEpoch
	end := (s.GenesisTime() + (slot/slots+2)*slots*cfg.SecondsPerSlot) * 1000
	return now <= end+500
}

func TestFutureVoteInCurrentEpoch(t *testing.T) {
	cfg := clparams.MainnetBeaconConfig
	s := state.New(&cfg)
	start := 2 * cfg.SecondsPerSlot * 1000
	if voteInWindow(s, 2, start-501) || !voteInWindow(s, 2, start-500) {
		t.Fatal("incorrect slot boundary inside current epoch")
	}
}
