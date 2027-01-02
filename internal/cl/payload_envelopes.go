//go:build n42el

// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package cl

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/utils"
	"github.com/n42blockchain/N42/log"
)

// envelopeMap holds payload envelopes by the root of their beacon block.
type envelopeMap map[common.Hash]*cltypes.SignedExecutionPayloadEnvelope

// importStore is the part of ForkChoiceStore that takes in blocks and, from
// Gloas on, the payload envelopes that travel apart from them.
type importStore interface {
	VerifyGossipProposer(*cltypes.SignedBeaconBlock) (valid, available bool)
	VerifyProposer(*cltypes.SignedBeaconBlock) error
	OnBlock(ctx context.Context, block *cltypes.SignedBeaconBlock, newPayload, fullValidation, checkDataAvailability bool) error
	OnExecutionPayload(ctx context.Context, envelope *cltypes.SignedExecutionPayloadEnvelope, checkBlobData, validatePayload bool) error
	OnAttestation(attestation *solid.Attestation, fromBlock, insert bool) error
	OnAttesterSlashing(slashing *cltypes.AttesterSlashing, test bool) error
	GetStateAtBlockRoot(root common.Hash, alwaysCopy bool) (*state.CachingBeaconState, error)
	DumpBeaconStateOnDisk(state *state.CachingBeaconState) error
	GetHeader(root common.Hash) (*cltypes.BeaconBlockHeader, bool)
	HighestSeen() uint64
	FinalizedCheckpoint() solid.Checkpoint
}

const (
	// maxWalkBack and maxWalkBackBytes bound the blocks held while walking back to
	// a known parent: no signature has been checked yet. A branch that is longer,
	// which takes a long time without finality, is not reached.
	maxWalkBack      = 256
	maxWalkBackBytes = 256 << 20
	// walkBackTries is how often one block is asked for, each time from any peer.
	walkBackTries = 3
	// walkBackPause is the time between a walk that failed and the next one.
	walkBackPause = blockSyncInterval
)

// blockImporter feeds blocks and their envelopes into fork choice.
type blockImporter struct {
	store  importStore
	byRoot func(ctx context.Context, root common.Hash) ([]*cltypes.SignedExecutionPayloadEnvelope, error)

	// blocksByRoot asks a peer for the block of the root.
	blocksByRoot func(ctx context.Context, root common.Hash) ([]*cltypes.SignedBeaconBlock, error)

	slotsPerEpoch uint64
	maxBytes      int // of the blocks held in a walk back

	mu        sync.Mutex // one block at a time, as keepState needs the state of the block just taken
	keptEpoch uint64     // the last epoch with a state on disk

	walkMu   sync.Mutex // one walk back at a time
	nextWalk time.Time  // not before this, after a walk that failed
}

// importBranch takes in blk and before it, if its parent is unknown, the blocks
// that lead there from a known one. Range sync only goes forward, so a branch that
// begins below its next slot is reached in this way only.
func (b *blockImporter) importBranch(ctx context.Context, blk *cltypes.SignedBeaconBlock, envelopes envelopeMap) error {
	missing, err := b.missingParents(ctx, blk)
	if err != nil {
		return err
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if err := b.importBlock(ctx, missing[i], envelopes); err != nil {
			return fmt.Errorf("walk back, slot %d: %w", missing[i].Block.Slot, err)
		}
	}
	return b.importBlock(ctx, blk, envelopes)
}

// missingParents returns the unknown blocks below blk, the highest first. It goes
// no lower than the final block and doesn't start for a block far above all that
// was seen: then range sync is still on its way.
func (b *blockImporter) missingParents(ctx context.Context, blk *cltypes.SignedBeaconBlock) (missing []*cltypes.SignedBeaconBlock, err error) {
	known := func(root common.Hash) bool { _, ok := b.store.GetHeader(root); return ok }
	if known(blk.Block.ParentRoot) {
		return nil, nil
	}
	if blk.Block.Slot > b.store.HighestSeen()+b.slotsPerEpoch {
		return nil, errors.New("parent unknown, far above the blocks seen")
	}
	if !b.walkMu.TryLock() {
		return nil, errors.New("parent unknown, another walk back runs")
	}
	defer b.walkMu.Unlock()
	if time.Now().Before(b.nextWalk) {
		return nil, errors.New("parent unknown, the last walk back failed just now")
	}
	defer func() {
		if err != nil {
			b.nextWalk = time.Now().Add(walkBackPause)
		}
	}()
	size := 0
	final := b.store.FinalizedCheckpoint().Epoch * b.slotsPerEpoch
	for child := blk; !known(child.Block.ParentRoot); {
		if len(missing) == maxWalkBack {
			return nil, errors.New("walk back: too deep")
		}
		parent, err := b.fetchBlock(ctx, child.Block.ParentRoot)
		if err != nil {
			return nil, err
		}
		if parent.Block.Slot >= child.Block.Slot || parent.Block.Slot <= final {
			return nil, fmt.Errorf("walk back: slot %d below slot %d, final %d", parent.Block.Slot, child.Block.Slot, final)
		}
		if size += parent.EncodingSizeSSZ(); size > b.maxBytes {
			return nil, errors.New("walk back: too many bytes")
		}
		missing = append(missing, parent)
		child = parent
	}
	return missing, nil
}

// fetchBlock asks peers for the block of the root.
func (b *blockImporter) fetchBlock(ctx context.Context, root common.Hash) (*cltypes.SignedBeaconBlock, error) {
	last := errors.New("no peer has it")
	for range walkBackTries {
		blocks, err := b.blocksByRoot(ctx, root)
		if err != nil {
			last = err
		}
		for _, blk := range blocks {
			if blk == nil {
				continue
			}
			if got, err := blk.Block.HashSSZ(); err == nil && got == root {
				return blk, nil
			}
		}
	}
	return nil, fmt.Errorf("walk back, block %x: %w", root, last)
}

// importBlock takes in blk, its votes and, if envelopes has it, its payload. A block built
// on a payload that is not here yet waits for that one, asked for by root.
func (b *blockImporter) importBlock(ctx context.Context, blk *cltypes.SignedBeaconBlock, envelopes envelopeMap) error {
	err := b.takeBlock(ctx, blk)
	if errors.Is(err, forkchoice.ErrParentEnvelopePending) {
		if perr := b.fetchEnvelope(ctx, blk.Block.ParentRoot); perr != nil {
			return fmt.Errorf("%w: %w", err, perr)
		}
		err = b.takeBlock(ctx, blk)
	}
	if err != nil {
		return err
	}
	if len(envelopes) == 0 {
		return nil
	}
	root, err := blk.Block.HashSSZ()
	if err != nil {
		return err
	}
	if env := envelopes[root]; env != nil {
		// The block stands without its payload; a child that needs it asks again.
		if err := b.store.OnExecutionPayload(ctx, env, false, true); err != nil {
			log.Debug("Caplin independent fork choice: payload envelope rejected", "slot", blk.Block.Slot, "err", err)
		}
	}
	return nil
}

// takeBlock hands blk and then its votes to fork choice.
func (b *blockImporter) takeBlock(ctx context.Context, blk *cltypes.SignedBeaconBlock) error {
	// Only the stateful import needs serialization. Sampling can wait on peers.
	if gate, ok := b.store.(*columnGate); ok {
		if err := gate.checkBlock(ctx, blk); err != nil {
			return err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.store.OnBlock(ctx, blk, true, true, false); err != nil {
		return err
	}
	if err := b.keepState(blk); err != nil {
		log.Warn("Caplin independent fork choice: state not kept", "slot", blk.Block.Slot, "err", err)
	}
	b.importVotes(blk)
	return nil
}

// keepState writes one state per epoch to disk. The state of any other block,
// such as the target of a vote, is rebuilt from the nearest one below it, and
// old blocks can only be dropped below one. Without them all would start at the
// anchor. The store takes states of every 4th slot only.
func (b *blockImporter) keepState(blk *cltypes.SignedBeaconBlock) error {
	epoch := blk.Block.Slot / b.slotsPerEpoch
	if epoch <= b.keptEpoch || blk.Block.Slot%4 != 0 {
		return nil
	}
	root, err := blk.Block.HashSSZ()
	if err != nil {
		return err
	}
	st, err := b.store.GetStateAtBlockRoot(root, false)
	if err != nil || st == nil {
		return err
	}
	if err := b.store.DumpBeaconStateOnDisk(st); err != nil {
		return err
	}
	b.keptEpoch = epoch
	return nil
}

// importVotes hands the votes and attester slashings of a taken block to fork
// choice. Without them the head would not follow the votes at all. A vote that
// fork choice can't place, such as one for a block before the anchor, is left out.
func (b *blockImporter) importVotes(blk *cltypes.SignedBeaconBlock) {
	body := blk.Block.Body
	for i := range body.Attestations.Len() {
		if err := b.store.OnAttestation(body.Attestations.Get(i), true, true); err != nil {
			log.Trace("Caplin independent fork choice: block vote left out", "slot", blk.Block.Slot, "err", err)
		}
	}
	for i := range body.AttesterSlashings.Len() {
		if err := b.store.OnAttesterSlashing(body.AttesterSlashings.Get(i), false); err != nil {
			log.Debug("Caplin independent fork choice: block slashing left out", "slot", blk.Block.Slot, "err", err)
		}
	}
}

// fetchEnvelope asks a peer for the envelope of the block root and takes it in.
func (b *blockImporter) fetchEnvelope(ctx context.Context, root common.Hash) error {
	envs, err := b.byRoot(ctx, root)
	if err != nil {
		return err
	}
	for _, env := range envs {
		if env != nil && env.Message != nil && env.Message.BeaconBlockRoot == root {
			return b.store.OnExecutionPayload(ctx, env, false, true)
		}
	}
	return errors.New("no peer answer with the envelope")
}

// envelopeStore is the part of ForkChoiceStore the gossip validator needs.
type envelopeStore interface {
	HasEnvelope(root common.Hash) bool
	OnExecutionPayload(ctx context.Context, envelope *cltypes.SignedExecutionPayloadEnvelope, checkBlobData, validatePayload bool) error
}

// envelopeValidator takes an envelope into fork choice and lets it be passed on
// only if that took it. Unknown blocks are ignored.
func envelopeValidator(store envelopeStore, cfg *clparams.BeaconChainConfig, version clparams.StateVersion) pubsub.ValidatorEx {
	return func(ctx context.Context, _ peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
		decoded, err := utils.DecompressSnappy(msg.Data, true)
		if err != nil {
			return pubsub.ValidationReject
		}
		env := &cltypes.SignedExecutionPayloadEnvelope{Message: cltypes.NewExecutionPayloadEnvelopeWithVersion(cfg, version)}
		if err := env.DecodeSSZStrict(decoded, int(version)); err != nil {
			return pubsub.ValidationReject
		}
		// Known already: fork choice would not look at this one's signature again.
		if store.HasEnvelope(env.Message.BeaconBlockRoot) {
			return pubsub.ValidationIgnore
		}
		if err := store.OnExecutionPayload(ctx, env, false, true); err != nil {
			log.Trace("Caplin independent fork choice: gossip envelope not taken", "root", env.Message.BeaconBlockRoot, "err", err)
			return pubsub.ValidationIgnore
		}
		return pubsub.ValidationAccept
	}
}

// rangeEnvelopes asks for the envelopes of the range the blocks came from. Before
// Gloas there are none. What is missing is asked for by root when a child needs it.
func rangeEnvelopes(blocks []*cltypes.SignedBeaconBlock, request func() ([]*cltypes.SignedExecutionPayloadEnvelope, error)) envelopeMap {
	gloas := false
	for _, blk := range blocks {
		gloas = gloas || blk != nil && blk.Version() >= clparams.GloasVersion
	}
	if !gloas {
		return nil
	}
	envs, err := request()
	if err != nil {
		log.Trace("Caplin independent fork choice: envelope range req failed", "err", err)
		return nil
	}
	out := make(envelopeMap, len(envs))
	for _, env := range envs {
		if env != nil && env.Message != nil {
			out[env.Message.BeaconBlockRoot] = env
		}
	}
	return out
}
