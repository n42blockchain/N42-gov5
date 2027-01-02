//go:build n42el

package cl

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	common "github.com/n42blockchain/N42/internal/cl/depshim/common"
	state2 "github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/utils"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
	"github.com/n42blockchain/N42/log"
)

// ownAnchorInterval is the chain time between two stored finalized states: a state
// of mainnet has well over 100 MB.
const ownAnchorInterval = time.Hour

func ownAnchorPath(dir string) string { return filepath.Join(dir, clparams.LatestStateFileName) }

// writeOwnAnchor replaces the stored finalized state. The file is the SHA-256 of
// the rest, then the state in SSZ under snappy. A crash leaves the old file or
// the new one, never a part.
func writeOwnAnchor(dir string, s *state2.CachingBeaconState) error {
	ssz, err := s.EncodeSSZ(nil)
	if err != nil {
		return err
	}
	packed := utils.CompressSnappy(ssz)
	sum := sha256.Sum256(packed)
	path := ownAnchorPath(dir)
	f, err := os.Create(path + ".tmp")
	if err != nil {
		return err
	}
	_, err = f.Write(sum[:])
	if err == nil {
		_, err = f.Write(packed)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// readOwnAnchor returns the stored state if the protocol lets a node start from
// it now. Without a file the error is fs.ErrNotExist.
func readOwnAnchor(dir string, cfg *clparams.BeaconChainConfig, now time.Time) (*state2.CachingBeaconState, error) {
	data, err := os.ReadFile(ownAnchorPath(dir))
	if err != nil {
		return nil, err
	}
	if len(data) < sha256.Size || sha256.Sum256(data[sha256.Size:]) != [sha256.Size]byte(data) {
		return nil, errors.New("the file is damaged")
	}
	ssz, err := utils.DecompressSnappy(data[sha256.Size:], false)
	if err != nil {
		return nil, err
	}
	slot, err := utils.ExtractSlotFromSerializedBeaconState(ssz)
	if err != nil {
		return nil, err
	}
	epoch := slot / cfg.SlotsPerEpoch
	version := cfg.GetCurrentStateVersion(epoch)
	s := state2.New(cfg)
	if err := s.DecodeSSZ(ssz, int(version)); err != nil {
		return nil, fmt.Errorf("another network or a changed fork schedule: %w", err)
	}
	if got, want := s.Fork().CurrentVersion, utils.Uint32ToBytes4(cfg.GetForkVersionByVersion(version)); got != want {
		return nil, fmt.Errorf("another network: fork version %x, want %x", got, want)
	}
	current := eth_clock.NewEthereumClock(s.GenesisTime(), s.GenesisValidatorsRoot(), cfg).GetSlotByTime(now) / cfg.SlotsPerEpoch
	if last := epoch + weakSubjectivityPeriod(s); current > last {
		return nil, fmt.Errorf("too old: epoch %d could be used until epoch %d, now it is %d", epoch, last, current)
	}
	return s, nil
}

// weakSubjectivityPeriod is compute_weak_subjectivity_period with a safety decay
// of 10 percent, in epochs.
func weakSubjectivityPeriod(s *state2.CachingBeaconState) uint64 {
	const safetyDecay = 10
	delta := state2.GetBalanceChurnLimit(s)
	if s.Version() >= clparams.GloasVersion {
		delta = 2*state2.GetExitChurnLimit(s)/3 + state2.GetActivationChurnLimit(s)/3 + state2.GetConsolidationChurnLimit(s)
	}
	return s.BeaconConfig().MinValidatorWithdrawabilityDelay + safetyDecay*s.GetTotalActiveBalance()/(2*delta*100)
}

// anchorState returns the state to start from: the node's own last finalized
// state, else the one of the checkpoint endpoint.
func (s *Service) anchorState(cfg *clparams.BeaconChainConfig, remote func(context.Context) (*state2.CachingBeaconState, error)) (*state2.CachingBeaconState, error) {
	own, err := readOwnAnchor(s.cfg.DataDir, cfg, time.Now())
	if err == nil {
		log.Info("Caplin independent fork choice: starting from the node's own finalized state", "slot", own.Slot())
		return own, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		log.Error("Caplin independent fork choice: own finalized state not used",
			"file", ownAnchorPath(s.cfg.DataDir), "reason", err, "askingInstead", s.cfg.CheckpointSyncURL)
	}
	if s.cfg.CheckpointSyncURL == "" {
		return nil, errors.New("no usable state of its own and no checkpoint endpoint given")
	}
	return remote(s.ctx)
}

type finalizedStates interface {
	FinalizedCheckpoint() solid.Checkpoint
	GetStateAtBlockRoot(common.Hash, bool) (*state2.CachingBeaconState, error)
}

// ownAnchorLoop stores the anchor, then the finalized state whenever it is an
// interval ahead of the stored one, so that the next start needs no other node's
// endpoint. The chain's time counts, not the clock, which begins anew at a restart.
func (s *Service) ownAnchorLoop(fc finalizedStates) {
	ticker := time.NewTicker(blockSyncInterval)
	defer ticker.Stop()
	var next uint64
	for {
		if cp := fc.FinalizedCheckpoint(); cp.Epoch >= next {
			st, err := fc.GetStateAtBlockRoot(cp.Root, true)
			if err == nil && st == nil {
				err = errors.New("state not held")
			}
			if err == nil {
				err = writeOwnAnchor(s.cfg.DataDir, st)
			}
			if err != nil {
				log.Warn("Caplin independent fork choice: finalized state not stored", "root", cp.Root, "err", err)
			} else {
				cfg := st.BeaconConfig()
				next = cp.Epoch + max(1, uint64(ownAnchorInterval/time.Second)/(cfg.SecondsPerSlot*cfg.SlotsPerEpoch))
				log.Info("Caplin independent fork choice: finalized state stored", "root", cp.Root, "slot", st.Slot())
			}
		}
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
