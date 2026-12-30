//go:build n42el

// Copyright 2026 The N42 Authors
// This file is part of the N42 library.

package cl

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
)

// fakeImportStore refuses a block whose parent is in needs until that parent's
// envelope came in, as fork choice does from Gloas on.
type fakeImportStore struct {
	needs    map[common.Hash]bool
	payloads map[common.Hash]bool
	calls    []string
	refuse   error
}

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
		if err := (&blockImporter{store: store}).importBlock(context.Background(), blk, envelopeMap{root: envelopeOf(root), {7}: envelopeOf(common.Hash{7})}); err != nil {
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
			b := &blockImporter{store: store, byRoot: func(_ context.Context, root common.Hash) ([]*cltypes.SignedExecutionPayloadEnvelope, error) {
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
