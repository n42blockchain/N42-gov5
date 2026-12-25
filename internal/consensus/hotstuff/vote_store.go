package hotstuff

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/c2h5oh/datasize"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

// Once set, this marker makes the separate store mandatory on subsequent
// starts, even if the opt-in environment setting is removed.
var voteStoreKey = []byte("separate_vote_store_v1")

// HasIndependentVoteStore also treats a malformed marker as present, so reset
// tools cannot silently delete the checkpoint and bypass the separate journal.
func HasIndependentVoteStore(tx kv.Tx) (bool, error) {
	return tx.Has(modules.HotStuffState, voteStoreKey)
}

type voteEpochRecord struct {
	Epoch      uint64
	Validators []ValidatorInfo
	F          uint32
	// Activation: Epoch is the epoch the set was activated in (the AM50
	// activation tag on the active record). Meaningless for a staged record,
	// whose Epoch is the epoch it is staged for.
	Activation bool
}
type voteEpochSnapshot struct{ Active, Staged *voteEpochRecord }

func (e *ConsensusEngine) snapshotVoteEpoch() *voteEpochSnapshot {
	snapshot := &voteEpochSnapshot{}
	// AM50 F1: the active record names the epoch the set was ACTIVATED in,
	// never the (possibly carried) current epoch.
	if epoch, vals, f, activation, ok := e.epochManager.ActiveSetInfo(); ok {
		snapshot.Active = &voteEpochRecord{epoch, vals, f, activation}
	}
	if epoch, vals, f, ok := e.epochManager.StagedEpochInfo(); ok {
		snapshot.Staged = &voteEpochRecord{epoch, vals, f, false}
	}
	return snapshot
}

func readVoteEpoch(tx kv.Tx) (*voteEpochSnapshot, error) {
	snapshot := &voteEpochSnapshot{}
	epoch, vals, f, activation, ok, err := LoadActiveEpochRecord(tx)
	if err != nil {
		return nil, err
	}
	if ok {
		snapshot.Active = &voteEpochRecord{epoch, vals, f, activation}
	}
	epoch, vals, f, err = LoadStagedEpoch(tx)
	if err != nil {
		return nil, err
	}
	if len(vals) > 0 {
		snapshot.Staged = &voteEpochRecord{epoch, vals, f, false}
	}
	return snapshot, nil
}

func mergeEpochRecord(a, b *voteEpochRecord) (*voteEpochRecord, error) {
	if a == nil {
		return b, nil
	}
	if b == nil {
		return a, nil
	}
	if a.Epoch > b.Epoch {
		return a, nil
	}
	if b.Epoch > a.Epoch {
		return b, nil
	}
	if a.F != b.F || len(a.Validators) != len(b.Validators) {
		return nil, fmt.Errorf("conflicting validator sets for epoch %d", a.Epoch)
	}
	for i, v := range a.Validators {
		other := b.Validators[i]
		if v.Address != other.Address || !bytes.Equal(v.PublicKey.Marshal(), other.PublicKey.Marshal()) {
			return nil, fmt.Errorf("conflicting validator sets for epoch %d", a.Epoch)
		}
	}
	// The same set at the same epoch: one tagged side is enough, since an
	// untagged record (older writer) does not contradict it.
	merged := *a
	merged.Activation = a.Activation || b.Activation
	return &merged, nil
}

func mergeVoteEpoch(a, b *voteEpochSnapshot) (*voteEpochSnapshot, error) {
	if a == nil {
		a = &voteEpochSnapshot{}
	}
	if b == nil {
		b = &voteEpochSnapshot{}
	}
	active, err := mergeEpochRecord(a.Active, b.Active)
	if err != nil {
		return nil, err
	}
	stagedA, stagedB := a.Staged, b.Staged
	if active != nil {
		if stagedA != nil && stagedA.Epoch <= active.Epoch {
			stagedA = nil
		}
		if stagedB != nil && stagedB.Epoch <= active.Epoch {
			stagedB = nil
		}
	}
	staged, err := mergeEpochRecord(stagedA, stagedB)
	if err != nil {
		return nil, err
	}
	return &voteEpochSnapshot{active, staged}, nil
}

func saveVoteEpoch(tx kv.RwTx, snapshot *voteEpochSnapshot) error {
	if snapshot == nil || snapshot.Active == nil {
		return fmt.Errorf("vote snapshot has no active validator set")
	}
	old, err := readVoteEpoch(tx)
	if err != nil {
		return err
	}
	snapshot, err = mergeVoteEpoch(snapshot, old)
	if err != nil {
		return err
	}
	if err = SaveActiveEpochRecord(tx, snapshot.Active.Epoch, snapshot.Active.Validators, snapshot.Active.F, snapshot.Active.Activation); err != nil {
		return err
	}
	if snapshot.Staged == nil {
		return ClearStagedEpoch(tx)
	}
	return SaveStagedEpoch(tx, snapshot.Staged.Epoch, snapshot.Staged.Validators, snapshot.Staged.F)
}

// ConfigureVoteStore must run before Start. Disabling requested cannot bypass
// a marker left by an earlier run. The directory belongs to this node's datadir.
func (s *Service) ConfigureVoteStore(path string, genesis types.Hash, requested bool) error {
	ce := s.engine.Engine()
	if ce == nil {
		return fmt.Errorf("vote store: engine not initialized")
	}
	chainID := ""
	if s.engine.chainConfig != nil && s.engine.chainConfig.ChainID != nil {
		chainID = s.engine.chainConfig.ChainID.String()
	}
	binding, err := json.Marshal(struct {
		Version   int
		Genesis   types.Hash
		ChainID   string
		PublicKey []byte
	}{1, genesis, chainID, ce.secretKey.PublicKey().Marshal()})
	if err != nil {
		return err
	}
	s.voteStorePath, s.voteStoreBinding, s.voteStoreRequested = path, binding, requested
	return nil
}

// validRecoveryState used to refuse a record whose lock or committed QC
// is above its view. Since AM48 1.5b such a record is repaired at restore
// (Service.recoverState re-checks the QC against its exact validator set,
// refuses one that fails, and keeps one it cannot check marked, AM50), so
// nothing is refused here any more.
func validRecoveryState(*ConsensusState) error {
	return nil
}

// openVoteStore reconciles the durable journal into the main checkpoint before
// normal recovery. No engine events or votes may run during this operation.
func (s *Service) openVoteStore() (retErr error) {
	if s.db == nil {
		return nil
	}
	var marker []byte
	var marked bool
	if err := s.db.View(s.ctx, func(tx kv.Tx) error {
		var err error
		marked, err = HasIndependentVoteStore(tx)
		if err != nil {
			return err
		}
		v, e := tx.GetOne(modules.HotStuffState, voteStoreKey)
		marker = bytes.Clone(v)
		return e
	}); err != nil {
		return err
	}
	// AM43 rule 5: a partial consensus store refuses to start; only an absent
	// store counts as "no journal". A vote store left in the datadir while
	// chaindata has no marker (chaindata wiped or replaced) is the journal of
	// this key, not something to ignore.
	present := false
	if s.voteStorePath != "" {
		if _, err := os.Stat(s.voteStorePath); err == nil {
			present = true
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("independent vote store %s unreadable: %w", s.voteStorePath, err)
		}
	}
	if !marked && !s.voteStoreRequested {
		if present {
			return fmt.Errorf("independent vote store %s exists but chaindata does not reference it: "+
				"refusing to start without the journal (set N42_SEPARATE_VOTE_DB=1 to reconcile it, AM43 rule 5)", s.voteStorePath)
		}
		return s.cleanRecordsAtStart(nil)
	}
	if s.voteStorePath == "" || len(s.voteStoreBinding) == 0 {
		return fmt.Errorf("independent vote store is required but not configured")
	}
	if marked && !bytes.Equal(marker, s.voteStoreBinding) {
		return fmt.Errorf("vote store marker identity mismatch")
	}
	if marked && !present {
		// Opening would create an empty store and hide the loss.
		return fmt.Errorf("chaindata references independent vote store %s but it is missing: "+
			"refusing to start (AM43 rule 5)", s.voteStorePath)
	}
	db, err := mdbx.NewMDBX(log.New()).Path(s.voteStorePath).MapSize(64 * datasize.MB).GrowthStep(4 * datasize.MB).
		WithTableCfg(func(kv.TableCfg) kv.TableCfg { return kv.TableCfg{modules.HotStuffState: kv.TableCfgItem{}} }).Open(s.ctx)
	if err != nil {
		return fmt.Errorf("open independent vote store: %w", err)
	}
	defer func() {
		if retErr != nil {
			db.Close()
		}
	}()
	var journal *ConsensusState
	var epochs *voteEpochSnapshot
	var binding []byte
	var bindingPresent bool
	err = db.View(s.ctx, func(tx kv.Tx) error {
		var err error
		bindingPresent, err = HasIndependentVoteStore(tx)
		if err != nil {
			return err
		}
		v, e := tx.GetOne(modules.HotStuffState, voteStoreKey)
		if e != nil {
			return e
		}
		binding = bytes.Clone(v)
		journal, e = LoadConsensusState(tx)
		if e != nil {
			return e
		}
		if e = validRecoveryState(journal); e != nil {
			return e
		}
		if _, e = loadOwnHeard(tx); e != nil { // before anything is written
			return e
		}
		epochs, e = readVoteEpoch(tx)
		return e
	})
	if err != nil {
		return fmt.Errorf("read independent vote store: %w", err)
	}
	// Profile 1: the vote store's records are checked against the genesis
	// set before anything is merged into chaindata, so a refused start
	// leaves both stores as they were.
	if err = db.View(s.ctx, func(tx kv.Tx) error { return s.profile1CheckStoredEpochs("vote store", tx) }); err != nil {
		return err
	}
	// AM50 item 7 / review F7: likewise a profile-1 restore mark in either
	// record refuses the start before the merge writes chaindata.
	if err = s.profile1CheckRestoreMarks("vote store", journal); err != nil {
		return err
	}
	if err = s.db.View(s.ctx, func(tx kv.Tx) error {
		main, e := LoadConsensusState(tx)
		if e != nil {
			return e
		}
		return s.profile1CheckRestoreMarks("chaindata", main)
	}); err != nil {
		return err
	}
	if len(binding) == 0 {
		if marked || bindingPresent || journal != nil || epochs.Active != nil || epochs.Staged != nil {
			return fmt.Errorf("independent vote store identity missing")
		}
	} else if !bytes.Equal(binding, s.voteStoreBinding) {
		return fmt.Errorf("independent vote store identity mismatch")
	}
	if marked && journal == nil {
		return fmt.Errorf("independent vote store lost its consensus record")
	}
	// Before the merge: it would take a certificate of another chain over into chaindata.
	if err = s.cleanRecordsAtStart(db); err != nil {
		return fmt.Errorf("put the consensus records right: %w", err)
	}
	if journal != nil {
		if epochs.Active == nil {
			return fmt.Errorf("independent vote store lost its active epoch")
		}
		if err = db.View(s.ctx, func(tx kv.Tx) error {
			note, e := loadOwnHeard(tx)
			if e != nil {
				return e
			}
			if journal, e = LoadConsensusState(tx); e == nil && journal != nil {
				journal.ownHeard = note // merged into chaindata below, the later note wins
			}
			return e
		}); err != nil {
			return fmt.Errorf("read independent vote store: %w", err)
		}
		// A vote store never ends the abstention that chaindata records: it can
		// be an older one that was put back, and neither its floor nor its view
		// says so (rule 5e). JournalVote writes the end to chaindata first, and
		// so does the start with the mark of a given floor. The record keeps the
		// dropped floor as the least value of an operator floor.
		reopened := false
		err = s.db.Update(s.ctx, func(tx kv.RwTx) error {
			main, e := LoadConsensusState(tx)
			if e != nil {
				return e
			}
			if e = validRecoveryState(main); e != nil {
				return e
			}
			// The chaindata records too: a newer vote-store epoch would
			// otherwise overwrite a differing one before recoverEpochState
			// sees it.
			if e = s.profile1CheckStoredEpochs("chaindata", tx); e != nil {
				return e
			}
			if main != nil && main.VoteFloorPending && !journal.VoteFloorPending {
				log.Warn("hotstuff: the vote store has a floor, but the member abstains by its chaindata; the floor is kept only as the least value of an operator floor",
					"floor", journal.VoteFloor, "storeView", journal.View, "view", main.View)
				journal.LeastVoteFloor = max(journal.LeastVoteFloor, journal.VoteFloor)
				journal.VoteFloor, journal.VoteFloorPending, reopened = 0, true, true
			}
			if reopened && main.VoteFloorGiven {
				// The store shows an end that chaindata does not know of, so the
				// floor given before it may be too low.
				main.VoteFloorGiven = false
				if e = writeConsensusState(tx, main); e != nil {
					return e
				}
			}
			if main != nil && main.VoteFloorPending && !main.VoteFloorGiven && journal.VoteFloorGiven {
				journal.VoteFloorGiven, reopened = false, true
			}
			if main != nil && !main.VoteFloorZero && journal.VoteFloorZero {
				journal.VoteFloorZero, reopened = false, true // chaindata decides this, too
			}
			if main != nil && !main.VoteFloorLocked && journal.VoteFloorLocked {
				journal.VoteFloorLocked, reopened = false, true // and this
			}
			// Review finding E: of two copies of the same committed QC,
			// the one that verifies wins, whichever store holds it.
			var check committedQCCheck
			if ce := s.engine.Engine(); ce != nil {
				check = ce.committedQCMergeCheck
			}
			if e = saveConsensusStateChecked(tx, journal, check); e != nil {
				return e
			}
			return saveVoteEpoch(tx, epochs)
		})
		if err != nil {
			return fmt.Errorf("merge independent vote store: %w", err)
		}
		if reopened {
			if err = db.Update(s.ctx, func(tx kv.RwTx) error { return writeConsensusState(tx, journal) }); err != nil {
				return fmt.Errorf("drop the floor of the independent vote store: %w", err)
			}
		}
	}
	s.voteDB = db
	return nil
}

// profile1CheckRestoreMarks refuses a profile-1 record that carries an AM50
// unverified-at-restore mark (planRestartLocked's guard, run before any
// store is written). nil on other chains and for a missing record.
func (s *Service) profile1CheckRestoreMarks(store string, st *ConsensusState) error {
	ce := s.engine.Engine()
	if ce == nil || st == nil || ce.profile1SetSafe() == nil {
		return nil
	}
	if st.UnverifiedLockView != 0 || st.UnverifiedCommitView != 0 {
		return fmt.Errorf("%w: %s record, lock mark view %d, committed mark view %d",
			ErrProfile1UnverifiedMark, store, st.UnverifiedLockView, st.UnverifiedCommitView)
	}
	return nil
}

// profile1CheckStoredEpochs compares the raw active and staged records
// in tx (read from store) with the profile-1 genesis set. A present record
// is checked even with zero validators (readVoteEpoch would drop an empty
// staged record and the merge would then delete it), so an empty record is
// a difference. nil on other chains; ErrProfile1SetMissing when the chain
// config is profile 1 but the engine holds no genesis set.
func (s *Service) profile1CheckStoredEpochs(store string, tx kv.Tx) error {
	ce := s.engine.Engine()
	if ce == nil {
		return nil
	}
	if s.engine.chainConfig.IsProfile1() && ce.profile1SetSafe() == nil {
		return ErrProfile1SetMissing
	}
	if ce.profile1SetSafe() == nil {
		return nil
	}
	epoch, vals, f, ok, err := LoadActiveEpoch(tx)
	if err != nil {
		return err
	}
	if ok {
		if err := ce.profile1PersistedSetError(store+" active", epoch, vals, f); err != nil {
			return err
		}
	}
	epoch, vals, f, err = LoadStagedEpoch(tx)
	if err != nil {
		return err
	}
	if vals != nil { // present, possibly empty
		if err := ce.profile1PersistedSetError(store+" staged", epoch, vals, f); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) seedVoteStore() error {
	if s.voteDB == nil {
		return nil
	}
	ce := s.engine.Engine()
	ce.mu.Lock()
	ce.captureVoteEpoch = true
	state := ce.snapshotState()
	ce.mu.Unlock()
	if err := s.voteDB.Update(s.ctx, func(tx kv.RwTx) error {
		if err := SaveConsensusState(tx, state); err != nil {
			return err
		}
		if err := saveVoteEpoch(tx, state.VoteEpoch); err != nil {
			return err
		}
		return tx.Put(modules.HotStuffState, voteStoreKey, s.voteStoreBinding)
	}); err != nil {
		return fmt.Errorf("seed independent vote store: %w", err)
	}
	// Make the new database's directory entries durable before the main store
	// publishes the marker that requires them on recovery.
	for _, path := range []string{s.voteStorePath, filepath.Dir(s.voteStorePath)} {
		dir, err := os.Open(path)
		if err != nil {
			return err
		}
		err = dir.Sync()
		closeErr := dir.Close()
		if err != nil {
			return fmt.Errorf("sync vote store directory: %w", err)
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return s.db.Update(s.ctx, func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, voteStoreKey, s.voteStoreBinding) })
}

type stoppedVoteJournal struct{}

func (stoppedVoteJournal) JournalVote(*ConsensusState) error { return context.Canceled }
func (s *Service) closeVoteStore() {
	if s.voteDB == nil {
		return
	}
	// Serializes with an in-flight vote and keeps late execution notifications
	// from publishing votes after the durable journal has closed.
	s.voteStoreClose.Do(func() {
		s.engine.Engine().SetVoteJournal(stoppedVoteJournal{})
		s.voteDB.Close()
	})
	// Keep the pointer immutable for event goroutines; stoppedVoteJournal prevents
	// future calls. Start is not reusable after Stop.
}
