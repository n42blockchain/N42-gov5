// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// AM50-1c (i): the exact validator-set lookup behind every authoritative
// restore check. Fixed, staged, or derived from a held committed change;
// never a set carried forward across an epoch boundary.

package hotstuff

import "testing"

func TestAM50ExactSetLookup(t *testing.T) {
	setup := newTestSetup(t, 4)
	other := newTestSetup(t, 7)

	t.Run("epochs disabled", func(t *testing.T) {
		em := NewEpochManager(setup.vs)
		for _, v := range []uint64{1, 1000, 1 << 40} {
			if vs, ok := em.ExactValidatorSetForView(v); !ok || vs != setup.vs {
				t.Fatalf("view %d: (%v, %v)", v, vs, ok)
			}
		}
	})
	t.Run("fixed set, any view", func(t *testing.T) {
		em := NewEpochManagerWithLength(setup.vs, 10)
		em.SetFixedSet()
		em.SeedCurrentEpoch(55)
		for _, v := range []uint64{1, 9, 11, 55, 101, 1 << 40} {
			if vs, ok := em.ExactValidatorSetForView(v); !ok || vs != setup.vs {
				t.Fatalf("view %d: (%v, %v)", v, vs, ok)
			}
		}
	})
	t.Run("genesis epoch, carried epochs, staged epoch", func(t *testing.T) {
		em := NewEpochManagerWithLength(setup.vs, 10)
		if _, ok := em.ExactValidatorSetForView(5); !ok {
			t.Fatal("genesis set not exact in epoch 0")
		}
		if _, ok := em.ExactValidatorSetForView(15); ok {
			t.Fatal("epoch 1 with nothing staged is exact")
		}
		em.AdvanceEpoch(11) // nothing staged: the set is carried into epoch 1
		if _, ok := em.ExactValidatorSetForView(15); ok {
			t.Fatal("a carried-forward set is exact")
		}
		em.StageNextEpoch(other.validators, other.f)
		if vs, ok := em.ExactValidatorSetForView(25); !ok || vs.Len() != 7 {
			t.Fatalf("staged next epoch: (%v, %v)", vs, ok)
		}
		if _, ok := em.ExactValidatorSetForView(35); ok {
			t.Fatal("two epochs ahead is exact")
		}
		em.AdvanceEpoch(21) // activates the staged set in epoch 2
		if vs, ok := em.ExactValidatorSetForView(25); !ok || vs.Len() != 7 {
			t.Fatalf("activated set: (%v, %v)", vs, ok)
		}
		if _, ok := em.ExactValidatorSetForView(5); ok {
			t.Fatal("an older epoch is exact")
		}
	})
	t.Run("restored active record", func(t *testing.T) {
		em := NewEpochManagerWithLength(setup.vs, 10)
		if err := em.RestoreActiveSet(3, other.validators, other.f); err != nil {
			t.Fatal(err)
		}
		if vs, ok := em.ExactValidatorSetForView(35); !ok || vs.Len() != 7 {
			t.Fatalf("restored epoch: (%v, %v)", vs, ok)
		}
		em.SeedCurrentEpoch(55) // a restart into epoch 5: epochs 4 and 5 are carried
		if _, ok := em.ExactValidatorSetForView(45); ok {
			t.Fatal("a carried epoch after a restored record is exact")
		}
		if _, ok := em.ExactValidatorSetForView(35); !ok {
			t.Fatal("the restored record's own epoch is no longer exact")
		}
	})
}
