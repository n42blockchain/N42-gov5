package hotstuff

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/lib/kv"
)

// newProfile1RecoveryService is newTestServiceWithDB with the engine put in
// profile-1 mode the way InitEngine does it (fixed set, then SetProfile1).
func newProfile1RecoveryService(t *testing.T, setup *testSetup) (*Service, *HotStuff) {
	t.Helper()
	s, h := newTestServiceWithDB(t, setup)
	h.epochManager.SetFixedSet()
	h.Engine().SetProfile1(setup.vs)
	return s, h
}

func seedEpochRecords(t *testing.T, s *Service, active, staged []ValidatorInfo, activeF, stagedF uint32) {
	t.Helper()
	if err := s.db.Update(context.Background(), func(tx kv.RwTx) error {
		if active != nil {
			if err := SaveActiveEpoch(tx, 2, active, activeF); err != nil {
				return err
			}
		}
		if staged != nil {
			return SaveStagedEpoch(tx, 3, staged, stagedF)
		}
		return nil
	}); err != nil {
		t.Fatalf("seed epoch records: %v", err)
	}
}

func cloneValidators(vals []ValidatorInfo) []ValidatorInfo {
	return append([]ValidatorInfo(nil), vals...)
}

// TestProfile1PersistedActiveSetMismatchRefused: a persisted active record
// that differs from the genesis set in one key, one address, the order, the
// length or f fails start-up, names the first difference, and leaves both
// the record and the engine's set untouched.
func TestProfile1PersistedActiveSetMismatchRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	otherKey, err := bls.RandKey()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		vals func() []ValidatorInfo
		f    uint32
		want string
	}{
		{"key", func() []ValidatorInfo {
			v := cloneValidators(setup.validators)
			v[2].PublicKey = otherKey.PublicKey()
			return v
		}, setup.f, "validator 2 BLS key"},
		{"address", func() []ValidatorInfo {
			v := cloneValidators(setup.validators)
			v[1].Address[19] = 0xee
			return v
		}, setup.f, "validator 1 address"},
		{"order", func() []ValidatorInfo {
			v := cloneValidators(setup.validators)
			v[0], v[3] = v[3], v[0]
			return v
		}, setup.f, "validator 0 address"},
		{"length", func() []ValidatorInfo {
			return cloneValidators(setup.validators[:3])
		}, 0, "3 validators, genesis has 4"},
		{"f", func() []ValidatorInfo {
			return cloneValidators(setup.validators)
		}, setup.f + 1, "f 2, genesis has 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, h := newProfile1RecoveryService(t, setup)
			seedEpochRecords(t, s, tc.vals(), nil, tc.f, 0)
			err := s.recoverEpochState()
			if !errors.Is(err, ErrProfile1PersistedSet) {
				t.Fatalf("recoverEpochState = %v, want ErrProfile1PersistedSet", err)
			}
			if !strings.Contains(err.Error(), "active epoch 2 record: "+tc.want) {
				t.Fatalf("error %q does not name %q", err, tc.want)
			}
			// The whole start path refuses too.
			if err := s.recoverState(); !errors.Is(err, ErrProfile1PersistedSet) {
				t.Fatalf("recoverState = %v, want ErrProfile1PersistedSet", err)
			}
			if err := profile1AssertGenesisSet(h, setup); err != "" {
				t.Fatal(err)
			}
			// Fail closed, not repaired: the record is still there.
			if err := s.db.View(context.Background(), func(tx kv.Tx) error {
				_, vals, _, ok, err := LoadActiveEpoch(tx)
				if err != nil {
					return err
				}
				if !ok || len(vals) != len(tc.vals()) {
					t.Fatalf("persisted record changed: ok=%v n=%d", ok, len(vals))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// profile1AssertGenesisSet reports a non-empty message when the engine's
// current set or own index is no longer the genesis one.
func profile1AssertGenesisSet(h *HotStuff, _ *testSetup) string {
	ce := h.Engine()
	if err := ce.profile1PersistedSetError("current", 0, validatorsOf(ce.CurrentValidatorSet()), ce.CurrentValidatorSet().FaultTolerance()); err != nil {
		return "engine validator set differs from genesis: " + err.Error()
	}
	if ce.myIndex != 0 || ce.removed {
		return "own index changed"
	}
	return ""
}

func validatorsOf(vs *ValidatorSet) []ValidatorInfo {
	out := make([]ValidatorInfo, vs.Len())
	for i := range out {
		out[i].Address, _ = vs.GetAddress(ValidatorIndex(i))
		out[i].PublicKey, _ = vs.GetPublicKey(ValidatorIndex(i))
	}
	return out
}

// TestProfile1PersistedIdenticalSetAccepted: the record a profile-1 node
// writes itself (the genesis set, via the vote store) is accepted, active
// and staged.
func TestProfile1PersistedIdenticalSetAccepted(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, h := newProfile1RecoveryService(t, setup)
	seedEpochRecords(t, s, cloneValidators(setup.validators), cloneValidators(setup.validators), setup.f, setup.f)
	if err := s.recoverEpochState(); err != nil {
		t.Fatalf("identical record refused: %v", err)
	}
	if msg := profile1AssertGenesisSet(h, setup); msg != "" {
		t.Fatal(msg)
	}
	// The record's epoch is not taken over: on profile 1 the epoch comes
	// only from the recovered view (SeedCurrentEpoch).
	epoch, _, _, _ := h.Engine().CurrentEpochInfoSafe()
	if epoch != 0 {
		t.Fatalf("active epoch = %d, want 0 (record epoch 2 not trusted)", epoch)
	}
	// The fixed set still refuses to stage, even the identical set.
	if _, _, _, staged := h.Engine().StagedEpochInfoSafe(); staged {
		t.Fatal("profile 1 staged a validator set")
	}
}

// TestProfile1PersistedStagedSetMismatchRefused: a staged record that is not
// the genesis set fails start-up even when the active record matches.
func TestProfile1PersistedStagedSetMismatchRefused(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, h := newProfile1RecoveryService(t, setup)
	staged := cloneValidators(setup.validators)
	staged[3].Address[19] = 0x42
	seedEpochRecords(t, s, cloneValidators(setup.validators), staged, setup.f, setup.f)
	err := s.recoverEpochState()
	if !errors.Is(err, ErrProfile1PersistedSet) || !strings.Contains(err.Error(), "staged epoch 3 record: validator 3 address") {
		t.Fatalf("recoverEpochState = %v, want staged mismatch at validator 3", err)
	}
	if msg := profile1AssertGenesisSet(h, setup); msg != "" {
		t.Fatal(msg)
	}

	// A staged record alone (no active record) is checked as well.
	s2, _ := newProfile1RecoveryService(t, setup)
	seedEpochRecords(t, s2, nil, cloneValidators(setup.validators[:2]), 0, 0)
	if err := s2.recoverEpochState(); !errors.Is(err, ErrProfile1PersistedSet) {
		t.Fatalf("staged-only mismatch: %v, want ErrProfile1PersistedSet", err)
	}
}

// TestNonProfile1PersistedSetRestoredAsBefore: without profile 1 a differing
// record is restored as today (active replaces the set, staged is staged).
func TestNonProfile1PersistedSetRestoredAsBefore(t *testing.T) {
	setup := newTestSetup(t, 4)
	s, h := newTestServiceWithDB(t, setup)
	active := cloneValidators(setup.validators[:3])
	seedEpochRecords(t, s, active, cloneValidators(setup.validators[:2]), 0, 0)
	if err := s.recoverEpochState(); err != nil {
		t.Fatalf("recoverEpochState: %v", err)
	}
	epoch, vals, f, ok := h.Engine().CurrentEpochInfoSafe()
	if !ok || epoch != 2 || len(vals) != 3 || f != 0 {
		t.Fatalf("active not restored: ok=%v epoch=%d n=%d f=%d", ok, epoch, len(vals), f)
	}
	if _, staged, _, ok := h.Engine().StagedEpochInfoSafe(); !ok || len(staged) != 2 {
		t.Fatalf("staged not restored: ok=%v n=%d", ok, len(staged))
	}
}
