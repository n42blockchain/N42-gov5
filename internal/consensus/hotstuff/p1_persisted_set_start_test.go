package hotstuff

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/crypto/bls/blst"
	"github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// p1StartHotStuff builds the engine the way node.go does on a profile-1
// chain: New(config, chainConfig), Authorize(signer, key),
// InitEngineFromConfig. signer is the given key's address unless observer,
// in which case it is an address outside the genesis set.
func p1StartHotStuff(t *testing.T, setup *testSetup, observer bool) *HotStuff {
	t.Helper()
	cfg := &params.HotStuffConfig{BaseTimeout: 1000, MaxTimeout: 10000, EpochLength: 100}
	for _, v := range setup.validators {
		cfg.Validators = append(cfg.Validators, params.HotStuffValidatorConfig{
			Address: v.Address.Hex(),
			BLSKey:  "0x" + hex.EncodeToString(v.PublicKey.Marshal()),
		})
	}
	chain := &params.ChainConfig{ChainID: big.NewInt(1), N42Profile: params.N42Profile1}
	h := New(cfg, chain)
	signer := setup.validators[0].Address
	key := setup.keys[0]
	if observer {
		signer = types.Address{0xab}
		sk, err := bls.RandKey()
		if err != nil {
			t.Fatal(err)
		}
		key = sk
	}
	h.Authorize(signer, key)
	if err := h.InitEngineFromConfig(); err != nil {
		t.Fatalf("InitEngineFromConfig: %v", err)
	}
	t.Cleanup(h.cancel)
	return h
}

// p1StartService runs NewService + Start, as node.go does, on db.
func p1StartService(t *testing.T, h *HotStuff, db kv.RwDB) error {
	t.Helper()
	p0, _ := hsTMocknetPair(t)
	s := NewService(h, p0, db, "/n42/test/hotstuff_consensus", "/n42/test/hotstuff_rpc")
	err := s.Start()
	t.Cleanup(s.Stop)
	return err
}

// TestProfile1StartRefusesDifferingActiveRecord: through the node's start
// path (InitEngineFromConfig, NewService, Start) a planted active record
// that differs from the genesis set refuses start-up, for a validator and
// for an observer signer outside the set; an identical record starts.
func TestProfile1StartRefusesDifferingActiveRecord(t *testing.T) {
	for _, observer := range []bool{false, true} {
		name := "validator"
		if observer {
			name = "observer"
		}
		t.Run(name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			h := p1StartHotStuff(t, setup, observer)
			if h.Engine().profile1SetSafe() == nil {
				t.Fatal("InitEngineFromConfig left p1Set nil on a profile-1 chain")
			}
			db := memdb.NewTestDB(t)
			bad := cloneValidators(setup.validators)
			bad[1].Address[19] = 0x77
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				return SaveActiveEpoch(tx, 5, bad, setup.f)
			}); err != nil {
				t.Fatal(err)
			}
			err := p1StartService(t, h, db)
			if !errors.Is(err, ErrProfile1PersistedSet) || !strings.Contains(err.Error(), "validator 1 address") {
				t.Fatalf("Start = %v, want ErrProfile1PersistedSet at validator 1", err)
			}
			if h.Engine().voteJournal != nil {
				t.Fatal("start enabled voting after the refusal")
			}
		})
	}
	t.Run("identical", func(t *testing.T) {
		setup := newTestSetup(t, 4)
		h := p1StartHotStuff(t, setup, false)
		db := memdb.NewTestDB(t)
		if err := db.Update(context.Background(), func(tx kv.RwTx) error {
			return SaveActiveEpoch(tx, 5, cloneValidators(setup.validators), setup.f)
		}); err != nil {
			t.Fatal(err)
		}
		if err := p1StartService(t, h, db); err != nil {
			t.Fatalf("identical record refused: %v", err)
		}
	})
}

// TestProfile1StartRefusesMissingGenesisSet: a profile-1 chain config whose
// engine never got SetProfile1 fails start-up instead of skipping the check,
// with or without a persisted record; a non-profile-1 chain skips as before.
func TestProfile1StartRefusesMissingGenesisSet(t *testing.T) {
	setup := newTestSetup(t, 4)
	for _, withRecord := range []bool{false, true} {
		e, _ := newTestEngine(t, setup, 0)
		db := memdb.NewTestDB(t)
		if withRecord {
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				return SaveActiveEpoch(tx, 1, setup.validators, setup.f)
			}); err != nil {
				t.Fatal(err)
			}
		}
		h := &HotStuff{chainConfig: vtfProfile1Config(), engine: e}
		s := NewService(h, nil, db, "test", "test")
		err := s.Start()
		s.cancel()
		if !errors.Is(err, ErrProfile1SetMissing) {
			t.Fatalf("record=%v: Start = %v, want ErrProfile1SetMissing", withRecord, err)
		}
	}

	e, _ := newTestEngine(t, setup, 0)
	s := &Service{engine: &HotStuff{engine: e}, db: memdb.NewTestDB(t), ctx: context.Background()}
	if err := s.recoverEpochState(); err != nil {
		t.Fatalf("non-profile-1 chain: %v", err)
	}
}

// panicNilKey is a key type whose Marshal panics on a nil receiver.
type panicNilKey struct{ b []byte }

func (k *panicNilKey) Marshal() []byte { return k.b }

// TestProfile1PersistedSetNilKey: a record entry with a nil key (nil
// interface, typed nil blst key, typed nil whose Marshal panics) gives a
// clean ErrProfile1PersistedSet, never a panic.
func TestProfile1PersistedSetNilKey(t *testing.T) {
	setup := newTestSetup(t, 4)
	e, _ := newTestEngine(t, setup, 0)
	e.SetProfile1(setup.vs)
	var typedNil *blst.PublicKey
	keys := map[string]common.PublicKey{
		"nil interface": nil,
		"typed nil":     typedNil,
	}
	for name, pk := range keys {
		vals := cloneValidators(setup.validators)
		vals[2].PublicKey = pk
		err := e.profile1PersistedSetError("active", 1, vals, setup.f)
		if !errors.Is(err, ErrProfile1PersistedSet) || !strings.Contains(err.Error(), "validator 2 BLS key") {
			t.Fatalf("%s: %v, want ErrProfile1PersistedSet at validator 2", name, err)
		}
	}
	var panicky *panicNilKey
	if got := publicKeyBytes(panicky); got != nil {
		t.Fatalf("publicKeyBytes(typed nil, panicking Marshal) = %x, want nil", got)
	}
}

// TestProfile1StartMalformedKeyRecord: a planted active record whose key
// bytes are empty or not a BLS key is refused by the loader, so start-up
// fails closed (no panic) before the set comparison.
func TestProfile1StartMalformedKeyRecord(t *testing.T) {
	for name, key := range map[string][]byte{
		"empty":     {},
		"malformed": make([]byte, 48),
		"short":     {1, 2, 3},
	} {
		t.Run(name, func(t *testing.T) {
			setup := newTestSetup(t, 4)
			h := p1StartHotStuff(t, setup, false)
			db := memdb.NewTestDB(t)
			rec := make([]byte, 16)
			binary.LittleEndian.PutUint64(rec[0:8], 1)
			binary.LittleEndian.PutUint32(rec[8:12], setup.f)
			binary.LittleEndian.PutUint32(rec[12:16], uint32(len(setup.validators)))
			for i, v := range setup.validators {
				pk := v.PublicKey.Marshal()
				if i == 2 {
					pk = key
				}
				rec = append(rec, v.Address[:]...)
				rec = binary.LittleEndian.AppendUint32(rec, uint32(len(pk)))
				rec = append(rec, pk...)
			}
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				return tx.Put(modules.HotStuffState, activeEpochKey, rec)
			}); err != nil {
				t.Fatal(err)
			}
			err := p1StartService(t, h, db)
			if err == nil || !strings.Contains(err.Error(), "load persisted epoch state") || !strings.Contains(err.Error(), "validator 2 BLS key") {
				t.Fatalf("Start = %v, want the loader to refuse validator 2's key", err)
			}
		})
	}
}

// TestProfile1PersistedSetNilKeyBothSides: a missing key on the genesis
// side, or on both sides, is a difference, never nil == nil.
func TestProfile1PersistedSetNilKeyBothSides(t *testing.T) {
	setup := newTestSetup(t, 4)
	genesis := cloneValidators(setup.validators)
	genesis[1].PublicKey = nil
	set := NewValidatorSet(genesis, setup.f)
	var typedNil *blst.PublicKey
	for name, pk := range map[string]common.PublicKey{
		"record ok":        setup.validators[1].PublicKey,
		"record nil":       nil,
		"record typed nil": typedNil,
	} {
		vals := cloneValidators(setup.validators)
		vals[1].PublicKey = pk
		if diff := validatorSetDiff(set, vals, setup.f); !strings.Contains(diff, "validator 1 BLS key") {
			t.Fatalf("%s: diff %q, want a key difference at validator 1", name, diff)
		}
	}
}

// TestFixedSetRestoreActiveSetRefusesDifferingSet: with the set pinned
// (profile 1) RestoreActiveSet and RestoreValidatorSet refuse a differing
// set with ErrProfile1PersistedSet and change nothing; an identical set
// changes nothing either, not even the epoch.
func TestFixedSetRestoreActiveSetRefusesDifferingSet(t *testing.T) {
	setup := newTestSetup(t, 4)
	em := NewEpochManagerWithLength(setup.vs, 10)
	em.SetFixedSet()
	bad := cloneValidators(setup.validators)
	bad[0], bad[1] = bad[1], bad[0]
	if err := em.RestoreActiveSet(7, bad, setup.f); !errors.Is(err, ErrProfile1PersistedSet) {
		t.Fatalf("differing set: %v, want ErrProfile1PersistedSet", err)
	}
	if err := em.RestoreActiveSet(7, cloneValidators(setup.validators[:3]), 0); !errors.Is(err, ErrProfile1PersistedSet) {
		t.Fatalf("shorter set: %v, want ErrProfile1PersistedSet", err)
	}
	if em.CurrentValidatorSet() != setup.vs || em.CurrentEpoch() != 0 || em.prevSet != nil {
		t.Fatal("a refused restore changed the epoch manager")
	}
	if err := em.RestoreActiveSet(1<<40, cloneValidators(setup.validators), setup.f); err != nil {
		t.Fatalf("identical set: %v", err)
	}
	if em.CurrentValidatorSet() != setup.vs || em.CurrentEpoch() != 0 {
		t.Fatal("an identical restore changed the pinned set or the epoch")
	}

	e, _ := newTestEngine(t, setup, 0)
	e.SetSelfAddress(setup.validators[0].Address)
	e.epochManager.SetFixedSet()
	if err := e.RestoreValidatorSet(3, bad, setup.f); !errors.Is(err, ErrProfile1PersistedSet) {
		t.Fatalf("engine restore: %v, want ErrProfile1PersistedSet", err)
	}
	if e.myIndex != 0 || e.removed || e.validatorSet() != setup.vs {
		t.Fatal("a refused engine restore changed the own index or the set")
	}

	// Without the pin the restore replaces the set as before.
	free := NewEpochManagerWithLength(setup.vs, 10)
	if err := free.RestoreActiveSet(7, bad, setup.f); err != nil || free.CurrentEpoch() != 7 {
		t.Fatalf("unpinned restore: err %v epoch %d", err, free.CurrentEpoch())
	}
}

// p1PlantJournal writes a consensus journal at view and an active epoch
// record with the genesis set at epoch into db.
func p1PlantJournal(t *testing.T, db kv.RwDB, setup *testSetup, view ViewNumber, epoch uint64) {
	t.Helper()
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if err := SaveConsensusState(tx, &ConsensusState{View: view, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()}); err != nil {
			return err
		}
		return SaveActiveEpoch(tx, epoch, cloneValidators(setup.validators), setup.f)
	}); err != nil {
		t.Fatal(err)
	}
}

// TestProfile1StartIgnoresIdenticalRecordEpoch: an identical genesis set
// recorded at epoch 2^40 starts, but the view and the epoch are the
// journal's, not the record's (no boundary bump to 2^40 * length + 1).
func TestProfile1StartIgnoresIdenticalRecordEpoch(t *testing.T) {
	setup := newTestSetup(t, 4)
	h := p1StartHotStuff(t, setup, false)
	db := memdb.NewTestDB(t)
	p1PlantJournal(t, db, setup, 250, 1<<40)
	if err := p1StartService(t, h, db); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := h.Engine()
	e.mu.Lock()
	view, epoch := e.roundState.CurrentView(), e.epochManager.CurrentEpoch()
	e.mu.Unlock()
	if view != 250 || epoch != 2 {
		t.Fatalf("view %d epoch %d, want the journal's 250 / 2", view, epoch)
	}
	if msg := profile1AssertGenesisSet(h, setup); msg != "" {
		t.Fatal(msg)
	}
}

// TestProfile1StartLegitRecordKeepsEpoch: a legitimate restart (journal at
// view 250, record of the genesis set at its epoch 2, as the vote store
// writes it) keeps epoch 2 and view 250, as before the record was ignored.
func TestProfile1StartLegitRecordKeepsEpoch(t *testing.T) {
	setup := newTestSetup(t, 4)
	h := p1StartHotStuff(t, setup, false)
	db := memdb.NewTestDB(t)
	p1PlantJournal(t, db, setup, 250, 2)
	if err := p1StartService(t, h, db); err != nil {
		t.Fatalf("Start: %v", err)
	}
	e := h.Engine()
	e.mu.Lock()
	view, epoch := e.roundState.CurrentView(), e.epochManager.CurrentEpoch()
	e.mu.Unlock()
	if view != 250 || epoch != 2 {
		t.Fatalf("view %d epoch %d, want 250 / 2", view, epoch)
	}
}
