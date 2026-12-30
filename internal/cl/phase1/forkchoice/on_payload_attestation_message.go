//go:build n42el

// Copyright 2024 The Erigon Authors
// This file is part of Erigon.
//
// Erigon is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Erigon is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Erigon. If not, see <http://www.gnu.org/licenses/>.

package forkchoice

import (
	"errors"
	"fmt"

	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
)

// OnPayloadAttestationMessage processes a payload attestation message and updates
// the PTC vote tracking in the store.
// Run upon receiving a new ptc_message from either within a block or directly on the wire.
// Returns ErrIgnore for IGNORE conditions, other errors for REJECT conditions.
// Caller should handle errors appropriately based on isFromBlock context.
// [New in Gloas:EIP7732]
func (f *ForkChoiceStore) OnPayloadAttestationMessage(
	msg *cltypes.PayloadAttestationMessage,
	isFromBlock bool,
) error {
	if msg == nil || msg.Data == nil {
		return errors.New("nil payload attestation data")
	}

	data := msg.Data
	blockRoot := data.BeaconBlockRoot

	// PTC attestation must be for a known block.
	// Use alwaysCopy=true because this function is called from the gossip path
	// without holding f.mu. Without a copy, concurrent OnBlock/TransitionState
	// mutations to currentState would race with our reads (GetPTC, Slot, etc.).
	blockState, err := f.forkGraph.GetState(blockRoot, true)
	if err != nil {
		return err
	}
	if blockState == nil {
		return fmt.Errorf("%w: block state not found for root %v", ErrIgnore, blockRoot)
	}

	// Get the PTC for the attestation slot
	ptc, err := blockState.GetPTC(data.Slot)
	if err != nil {
		return err
	}

	// PTC votes can only change the vote for their assigned beacon block
	if data.Slot != blockState.Slot() {
		return nil
	}

	// [REJECT] Check that the attester is from the PTC
	var ptcIndices []int
	for i, idx := range ptc {
		if idx == msg.ValidatorIndex {
			ptcIndices = append(ptcIndices, i)
		}
	}
	if len(ptcIndices) == 0 {
		return fmt.Errorf("validator %d is not in PTC for slot %d", msg.ValidatorIndex, data.Slot)
	}

	// Verify the signature and check that it's for the current slot if coming from wire
	if !isFromBlock {
		// [REJECT] Verify the signature
		indexedAttestation := &cltypes.IndexedPayloadAttestation{
			AttestingIndices: solid.NewRawUint64List(1, []uint64{msg.ValidatorIndex}),
			Data:             data,
			Signature:        msg.Signature,
		}
		valid, err := state.IsValidIndexedPayloadAttestation(blockState, indexedAttestation)
		if err != nil {
			return err
		}
		if !valid {
			return errors.New("invalid payload attestation signature")
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if !isFromBlock && data.Slot != f.Slot() {
		return fmt.Errorf("%w: attestation slot %d is not current slot %d", ErrIgnore, data.Slot, f.Slot())
	}
	f.applyPayloadAttestationVotes(ptcIndices, data, blockRoot)
	f.headHash = common.Hash{}
	return nil
}
