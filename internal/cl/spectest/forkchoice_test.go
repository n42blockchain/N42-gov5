//go:build n42el

package spectest

import (
	"bytes"
	"context"
	"fmt"
	"github.com/n42blockchain/N42/internal/cl/depshim/hexutil"
	"github.com/n42blockchain/N42/internal/cl/phase1/execution_client"
	"path/filepath"
	"sync/atomic"

	"github.com/spf13/afero"
	"gopkg.in/yaml.v3"

	"github.com/n42blockchain/N42/crypto/kzg"
	"github.com/n42blockchain/N42/internal/cl/beacon/beacon_router_configuration"
	"github.com/n42blockchain/N42/internal/cl/beacon/beaconevents"
	"github.com/n42blockchain/N42/internal/cl/beacon/synced_data"
	"github.com/n42blockchain/N42/internal/cl/clparams"
	"github.com/n42blockchain/N42/internal/cl/cltypes"
	"github.com/n42blockchain/N42/internal/cl/cltypes/solid"
	"github.com/n42blockchain/N42/internal/cl/depshim/common"
	"github.com/n42blockchain/N42/internal/cl/persistence/blob_storage"
	"github.com/n42blockchain/N42/internal/cl/phase1/core/state"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/fork_graph"
	"github.com/n42blockchain/N42/internal/cl/phase1/forkchoice/public_keys_registry"
	"github.com/n42blockchain/N42/internal/cl/pool"
	"github.com/n42blockchain/N42/internal/cl/utils"
	"github.com/n42blockchain/N42/internal/cl/utils/eth_clock"
	"github.com/n42blockchain/N42/internal/cl/validator/validator_params"
)

type ptcVotes struct {
	BlockRoot string `yaml:"block_root"`
	Votes     []*bool
}

func (v *ptcVotes) matches(fc *forkchoice.ForkChoiceStore, cfg *clparams.BeaconChainConfig, availability bool) bool {
	if v == nil {
		return true
	}
	timely, available, tok, aok := fc.PayloadAttestationVotes(common.HexToHash(v.BlockRoot))
	if availability {
		timely, tok = available, aok
	}
	if !tok || len(v.Votes) != int(cfg.PtcSize) || len(v.Votes) > len(timely) {
		return false
	}
	for i, vote := range v.Votes {
		var want int8
		if vote != nil {
			want = -1
			if *vote {
				want = 1
			}
		}
		if timely[i] != want {
			return false
		}
	}
	return true
}

type fixtureEngine struct {
	execution_client.ExecutionEngine
	pending *step
}

func (e *fixtureEngine) NewPayload(_ context.Context, payload *cltypes.Eth1Block, _ *common.Hash, _ []common.Hash, _ []hexutil.Bytes) (execution_client.PayloadStatus, error) {
	x := e.pending
	if x == nil || common.HexToHash(x.BlockHash) != payload.BlockHash {
		panic("unexpected payload hash")
	}
	e.pending = nil
	switch x.PayloadStatus.Status {
	case "VALID":
		return execution_client.PayloadStatusValidated, nil
	case "SYNCING":
		return execution_client.PayloadStatusNotValidated, nil
	case "INVALID":
		return execution_client.PayloadStatusInvalidated, &execution_client.InvalidPayload{LatestValidHash: common.HexToHash(x.PayloadStatus.LatestValidHash)}
	default:
		panic("unknown payload status")
	}
}

type step struct {
	BlockHash     string `yaml:"block_hash"`
	PayloadStatus *struct {
		Status          string
		LatestValidHash string `yaml:"latest_valid_hash"`
		ValidationError string `yaml:"validation_error"`
	} `yaml:"payload_status"`
	Envelope           string `yaml:"execution_payload"`
	Message            string `yaml:"payload_attestation_message"`
	Tick               *uint64
	Block, Attestation string
	Columns            []string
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
		ProposerHead string    `yaml:"get_proposer_head"`
		Timeliness   *ptcVotes `yaml:"payload_timeliness_vote"`
		Availability *ptcVotes `yaml:"payload_data_availability_vote"`
		Viable       []struct {
			PayloadStatus *cltypes.PayloadStatus `yaml:"payload_status"`
			Root          string
			Weight        uint64
		} `yaml:"viable_for_head_roots_and_weights"`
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

type vectorClock struct {
	eth_clock.EthereumClock
	slot atomic.Uint64
}

func (c *vectorClock) GetCurrentSlot() uint64 { return c.slot.Load() }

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
	clock := &vectorClock{EthereumClock: eth_clock.NewEthereumClock(s.GenesisTime(), s.GenesisValidatorsRoot(), c.cfg)}
	clock.slot.Store(s.Slot())
	events := beaconevents.NewEventEmitter()
	data := synced_data.NewSyncedDataManager(c.cfg, true)
	graph := fork_graph.NewForkGraphDisk(s, data, afero.NewMemMapFs(), beacon_router_configuration.RouterConfiguration{}, events)
	var engine execution_client.ExecutionEngine
	var fixture fixtureEngine
	if c.runner == "sync" {
		engine = &fixture
	}
	fc := must(forkchoice.NewForkChoiceStore(clock, s, engine, pool.NewOperationsPool(c.cfg), graph, events, data, blob_storage.NoopBlobStore{}, public_keys_registry.NewInMemoryPublicKeysRegistry(), validator_params.NewValidatorParams(), false, nil))
	fc.SetSynced(true)
	proposerUnchecked := false
	for i, x := range steps {
		var err error
		switch {
		case x.PayloadStatus != nil:
			if engine == nil || fixture.pending != nil || x.BlockHash == "" {
				return "fail", "unpaired engine response"
			}
			fixture.pending = &x
		case x.Tick != nil:
			if *x.Tick < s.GenesisTime() {
				return "fail", "tick before genesis"
			}
			clock.slot.Store((*x.Tick - s.GenesisTime()) / c.cfg.SecondsPerSlot)
			fc.OnTick(*x.Tick)
		case x.Checks != nil:
			a := x.Checks
			if a.Time != nil && *a.Time != fc.Time() || a.Genesis != nil && *a.Genesis != s.GenesisTime() || !a.Justified.matches(fc.JustifiedCheckpoint()) || !a.Finalized.matches(fc.FinalizedCheckpoint()) || a.Boost != "" && common.HexToHash(a.Boost) != fc.ProposerBoostRoot() {
				return "fail", fmt.Sprintf("store check at step %d", i)
			}
			if !a.Timeliness.matches(fc, c.cfg, false) || !a.Availability.matches(fc, c.cfg, true) {
				return "fail", fmt.Sprintf("payload votes at step %d", i)
			}
			if a.ProposerHead != "" {
				proposerUnchecked = true
			}
			if a.Viable != nil {
				tips := make(map[forkchoice.ForkChoiceNode]uint64)
				if c.v >= clparams.GloasVersion {
					tips = fc.ViableNodeWeights()
				} else {
					for root, weight := range fc.ViableLeafWeights() {
						tips[forkchoice.ForkChoiceNode{Root: root}] = weight
					}
				}
				for _, want := range a.Viable {
					node := forkchoice.ForkChoiceNode{Root: common.HexToHash(want.Root)}
					if want.PayloadStatus != nil {
						node.PayloadStatus = *want.PayloadStatus
					}
					if got, ok := tips[node]; !ok || got != want.Weight {
						return "fail", fmt.Sprintf("leaf %s at step %d: present=%t weight=%d want=%d", want.Root, i, ok, got, want.Weight)
					}
					delete(tips, node)
				}
				if len(tips) != 0 {
					return "fail", fmt.Sprintf("unexpected viable leaves at step %d", i)
				}
			}
			if a.Head != nil {
				root, slot, e := fc.GetHead(nil)
				if e != nil || root != common.HexToHash(a.Head.Root) || slot != a.Head.Slot || a.Head.PayloadStatus != nil && *a.Head.PayloadStatus != fc.GetHeadPayloadStatus() {
					return "fail", fmt.Sprintf("head at step %d: got %v/%d status %d, want %s/%d: %v", i, root, slot, fc.GetHeadPayloadStatus(), a.Head.Root, a.Head.Slot, e)
				}
			}
		case x.Block != "":
			b := cltypes.NewSignedBeaconBlock(c.cfg, c.v)
			c.decode(b, c.ssz(filepath.Base(x.Block)))
			if x.Columns != nil {
				if c.v != clparams.FuluVersion {
					return "not-run", "non-Fulu columns"
				}
				err = c.checkColumns(b.Block, x.Columns)
			}
			if err == nil {
				err = fc.OnBlock(context.Background(), b, engine != nil || c.v >= clparams.GloasVersion, true, false)
				if fixture.pending != nil {
					return "fail", fmt.Sprintf("engine not called at step %d: %v", i, err)
				}
			}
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
		case x.Envelope != "":
			envelope := &cltypes.SignedExecutionPayloadEnvelope{Message: cltypes.NewExecutionPayloadEnvelope(c.cfg)}
			c.decode(envelope, c.ssz(filepath.Base(x.Envelope)))
			err = fc.OnExecutionPayload(context.Background(), envelope, false, true)
		case x.Message != "":
			msg := new(cltypes.PayloadAttestationMessage)
			c.decode(msg, c.ssz(filepath.Base(x.Message)))
			err = fc.OnPayloadAttestationMessage(msg, false)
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
	if fixture.pending != nil {
		return "fail", "unused engine response"
	}
	if proposerUnchecked {
		return "not-run", "get_proposer_head unchecked (follower only), all other steps passed"
	}
	return "pass", ""
}

// checkColumns supplies the offline data-availability check for Fulu block steps.
func (c vector) checkColumns(block *cltypes.BeaconBlock, names []string) error {
	if len(names) == 0 && block.Body.BlobKzgCommitments.Len() != 0 {
		return fmt.Errorf("missing columns")
	}
	root := must(block.HashSSZ())
	limit := c.cfg.GetBlobParameters(block.Slot / c.cfg.SlotsPerEpoch).MaxBlobsPerBlock
	var commitments []kzg.Commitment
	var indices []uint64
	var cells []*kzg.Cell
	var proofs []kzg.Proof
	for _, name := range names {
		side := cltypes.NewDataColumnSidecarWithVersion(c.v)
		c.decode(side, c.ssz(filepath.Base(name)))
		header := side.SignedBlockHeader.Header
		n := side.KzgCommitments.Len()
		if must(header.HashSSZ()) != root || side.Index >= c.cfg.NumberOfColumns || n == 0 || uint64(n) > limit || side.Column.Len() != n || side.KzgProofs.Len() != n {
			return fmt.Errorf("invalid column %d", side.Index)
		}
		branch := make([]common.Hash, cltypes.KzgCommitmentsInclusionProofDepth)
		for i := range branch {
			branch[i] = side.KzgCommitmentsInclusionProof.Get(i)
		}
		// blob_kzg_commitments is field 11 of Fulu BeaconBlockBody.
		if !utils.IsValidMerkleBranch(must(side.KzgCommitments.HashSSZ()), branch, uint64(len(branch)), 11, header.BodyRoot) {
			return fmt.Errorf("invalid column inclusion proof")
		}
		for i := 0; i < n; i++ {
			commitments = append(commitments, kzg.Commitment(*side.KzgCommitments.Get(i)))
			indices = append(indices, side.Index)
			cells = append(cells, (*kzg.Cell)(side.Column.Get(i)))
			proofs = append(proofs, kzg.Proof(*side.KzgProofs.Get(i)))
		}
	}
	if len(cells) == 0 {
		return nil
	}
	return must(kzg.GetPeerDASContext()).VerifyCellKZGProofBatch(commitments, indices, cells, proofs)
}
