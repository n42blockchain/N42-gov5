//go:build n42el

package spectest

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"

	"github.com/spf13/afero"
	"gopkg.in/yaml.v3"

	"github.com/n42blockchain/N42/internal/cl/beacon/beacon_router_configuration"
	"github.com/n42blockchain/N42/internal/cl/beacon/beaconevents"
	"github.com/n42blockchain/N42/internal/cl/beacon/synced_data"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/persistence/blob_storage"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/fork_graph"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/public_keys_registry"
	"github.com/n42blockchain/N42/internal/cl/pool"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
	"github.com/n42blockchain/N42/internal/cl/validator/validator_params"
)

type step struct {
	Tick               *uint64
	Block, Attestation string
	Slashing           string `yaml:"attester_slashing"`
	Valid              *bool
	Checks             *struct {
		Time    *uint64
		Genesis *uint64 `yaml:"genesis_time"`
		Head    *struct {
			Slot          uint64
			Root          string
			PayloadStatus *cltypes.PayloadStatus `yaml:"payload_status"`
		}
		Justified *checkpoint `yaml:"justified_checkpoint"`
		Finalized *checkpoint `yaml:"finalized_checkpoint"`
		Boost     string      `yaml:"proposer_boost_root"`
	}
}
type checkpoint struct {
	Epoch uint64
	Root  string
}

func (p *checkpoint) matches(got solid.Checkpoint) bool {
	return p == nil || p.Epoch == got.Epoch && common.HexToHash(p.Root) == got.Root
}

func (c vector) forkChoice() (string, string) {
	// Never silently ignore a step requiring a different store or a data provider.
	var steps []step
	dec := yaml.NewDecoder(bytes.NewReader(c.read("steps.yaml")))
	dec.KnownFields(true)
	if err := dec.Decode(&steps); err != nil {
		if e, ok := err.(*yaml.TypeError); ok {
			return "not-run", e.Errors[0]
		}
		return "fail", err.Error()
	}
	if len(steps) == 0 {
		return "fail", "empty steps"
	}
	s := state.New(c.cfg)
	c.decode(s, c.ssz("anchor_state"))
	clock := eth_clock.NewEthereumClock(s.GenesisTime(), s.GenesisValidatorsRoot(), c.cfg)
	events := beaconevents.NewEventEmitter()
	data := synced_data.NewSyncedDataManager(c.cfg, true)
	graph := fork_graph.NewForkGraphDisk(s, data, afero.NewMemMapFs(), beacon_router_configuration.RouterConfiguration{}, events)
	fc := must(forkchoice.NewForkChoiceStore(clock, s, nil, pool.NewOperationsPool(c.cfg), graph, events, data, blob_storage.NoopBlobStore{}, public_keys_registry.NewInMemoryPublicKeysRegistry(), validator_params.NewValidatorParams(), false, nil))
	fc.SetSynced(true)
	for i, x := range steps {
		var err error
		switch {
		case x.Tick != nil:
			if *x.Tick < s.GenesisTime() {
				return "fail", "tick before genesis"
			}
			fc.OnTick(*x.Tick)
		case x.Checks != nil:
			a := x.Checks
			if a.Time != nil && *a.Time != fc.Time() || a.Genesis != nil && *a.Genesis != s.GenesisTime() || !a.Justified.matches(fc.JustifiedCheckpoint()) || !a.Finalized.matches(fc.FinalizedCheckpoint()) || a.Boost != "" && common.HexToHash(a.Boost) != fc.ProposerBoostRoot() {
				return "fail", fmt.Sprintf("store check at step %d", i)
			}
			if a.Head != nil {
				root, slot, e := fc.GetHead(nil)
				if e != nil || root != common.HexToHash(a.Head.Root) || slot != a.Head.Slot || a.Head.PayloadStatus != nil && *a.Head.PayloadStatus != fc.GetHeadPayloadStatus() {
					return "fail", fmt.Sprintf("head at step %d: %v", i, e)
				}
			}
		case x.Block != "":
			b := cltypes.NewSignedBeaconBlock(c.cfg, c.v)
			c.decode(b, c.ssz(filepath.Base(x.Block)))
			err = fc.OnBlock(context.Background(), b, false, true, false)
			if err == nil && (x.Valid == nil || *x.Valid) {
				// A valid block step also delivers its votes and slashings to the store.
				for j := 0; j < b.Block.Body.Attestations.Len(); j++ {
					if err = fc.OnAttestation(b.Block.Body.Attestations.Get(j), true, true); err != nil {
						return "fail", fmt.Sprintf("block attestation at step %d: %v", i, err)
					}
				}
				for j := 0; j < b.Block.Body.AttesterSlashings.Len(); j++ {
					if err = fc.OnAttesterSlashing(b.Block.Body.AttesterSlashings.Get(j), false); err != nil {
						return "fail", fmt.Sprintf("block slashing at step %d: %v", i, err)
					}
				}
			}
		case x.Attestation != "":
			a := new(solid.Attestation)
			c.decode(a, c.ssz(filepath.Base(x.Attestation)))
			err = fc.OnAttestation(a, false, true)
		case x.Slashing != "":
			sl := cltypes.NewAttesterSlashing(c.v)
			c.decode(sl, c.ssz(filepath.Base(x.Slashing)))
			err = fc.OnAttesterSlashing(sl, true)
		default:
			return "not-run", "unsupported step"
		}
		if (err == nil) != (x.Valid == nil || *x.Valid) {
			return "fail", fmt.Sprintf("validity at step %d: %v", i, err)
		}
	}
	return "pass", ""
}
