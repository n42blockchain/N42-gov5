package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/cmd/utils"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	internalcore "github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

var (
	initCommand = &cli.Command{
		Name:      "init",
		Usage:     "Bootstrap and initialize a new genesis block",
		ArgsUsage: "<genesisPath>",
		Action:    initGenesis,
		Flags: []cli.Flag{
			DataDirFlag,
			ChainFlag,
			ProfileFlag,
		},
		Description: `
The init command initializes a new genesis block and definition for the network.
This is a destructive action and changes the network in which you will be
participating.

It expects the genesis file as argument.`,
	}
)

// initGenesis will initialise the given JSON format genesis file and writes it as
// the zero'd block (i.e. genesis) or will fail hard if it can't succeed.
func initGenesis(cliCtx *cli.Context) error {
	var (
		err          error
		genesisBlock *block.Block
	)
	genesis, preset := prepareInitGenesis(cliCtx)

	chaindb, err := node.OpenDatabase(cliCtx.Context, &DefaultConfig, nil, kv.ChainDB.String())
	if err != nil {
		utils.Fatalf("Failed to open database: %v", err)
	}
	defer chaindb.Close()

	if err := chaindb.Update(context.Background(), func(tx kv.RwTx) error {
		storedHash, err := rawdb.ReadCanonicalHash(tx, 0)
		if err != nil {
			return err
		}

		if storedHash != (types.Hash{}) {
			return fmt.Errorf("genesis state already exists")

		}
		genesisBlock, err = node.WriteGenesisBlock(tx, genesis)
		if err != nil {
			return err
		}
		if err := node.WriteChainConfig(tx, genesisBlock.Hash(), genesis); err != nil {
			return err
		}
		return nil
	}); err != nil {
		utils.Fatalf("Failed to write genesis state to database: %v", err)
	}
	if err := node.PersistDataDirNetworkBinding(&DefaultConfig, genesis.Config, genesisBlock.Hash()); err != nil {
		utils.Fatalf("Failed to persist datadir network binding: %v", err)
	}
	if preset.Profile.IsEthereumEL() {
		ethGenesisHash, err := internalcore.EthereumCompatibleGenesisHash(genesis)
		if err != nil {
			utils.Fatalf("Failed to compute Ethereum-compatible genesis hash: %v", err)
		}
		if err := node.PersistEthereumGenesisHash(DefaultConfig.NodeCfg.DataDir, ethGenesisHash); err != nil {
			utils.Fatalf("Failed to persist Ethereum-compatible genesis hash: %v", err)
		}
	}
	log.Info("Successfully wrote genesis state", "hash", genesisBlock.Hash())
	return nil
}

// prepareInitGenesis reads and validates the genesis file named by the first
// argument, applies the network preset to DefaultConfig and checks the
// datadir binding: the common front half of init and init-snapshot.
func prepareInitGenesis(cliCtx *cli.Context) (*conf.Genesis, params.NetworkPreset) {
	if err := refuseVoteFloorAtInit(&DefaultConfig.NodeCfg); err != nil {
		utils.Fatalf("%v", err)
	}

	// Make sure we have a valid genesis JSON
	genesisPath := cliCtx.Args().First()
	if len(genesisPath) == 0 {
		utils.Fatalf("Must supply path to genesis JSON file")
	}

	genesis, err := readInitGenesisFile(genesisPath)
	if err != nil {
		utils.Fatalf("%v", err)
	}
	if genesis.Config.IsProfile1() {
		if err := refuseProfile1ForbiddenEnv(os.Environ()); err != nil {
			utils.Fatalf("%v", err)
		}
		// Profile 1: the genesis file is the only source (P3). Report every
		// HIVE_* input that would rewrite it instead of applying any.
		var set []string
		conf.ApplyHiveGenesisEnv(genesis, func(key string) (string, bool) {
			if _, ok := os.LookupEnv(key); ok {
				set = append(set, key)
			}
			return "", false
		})
		if len(set) > 0 {
			utils.Fatalf("profile-1 genesis: environment overrides of the genesis are refused (P3); unset: %s", strings.Join(set, ", "))
		}
	} else {
		conf.ApplyHiveGenesisEnv(genesis, os.LookupEnv)
	}
	if genesis.Config == nil {
		utils.Fatalf("invalid genesis file: missing chain config")
	}
	genesis.Config = params.NormalizeConsensus(genesis.Config)

	preset, err := resolveInitNetworkPreset(cliCtx, genesis.Config)
	if err != nil {
		utils.Fatalf("invalid init network selection: %v", err)
	}
	if preset.Profile.IsEthereumEL() {
		if err := params.AdoptAmsterdamTime(genesis.Config); err != nil {
			utils.Fatalf("invalid genesis file: %v", err)
		}
	}
	DefaultConfig.NodeCfg.Chain = preset.Chain
	DefaultConfig.NodeCfg.Profile = preset.Profile.String()
	DefaultConfig.NodeCfg.JMTCommitment = preset.Commitment == params.StateCommitmentPresetJMT
	params.ApplyStateCommitmentPreset(genesis.Config, preset.Commitment)
	DefaultConfig.ChainCfg = genesis.Config

	if err := node.ValidateDataDirNetworkBinding(&DefaultConfig, genesis.Config, nil); err != nil {
		utils.Fatalf("Failed to validate datadir network binding: %v", err)
	}
	return genesis, preset
}

// refuseVoteFloorAtInit refuses --consensus.vote-floor and
// --consensus.first-start-head on init and
// init-snapshot: they do not store it, and an operator who believes the
// datadir now carries the floor would start the validator without one.
func refuseVoteFloorAtInit(nodeCfg *conf.NodeConfig) error {
	if nodeCfg.ConsensusFirstStartHead != "" {
		return fmt.Errorf("--consensus.first-start-head refused: init does not store it; give it to the validator start together with --engine.miner")
	}
	if nodeCfg.ConsensusVoidViews != "" {
		return fmt.Errorf("--consensus.void-views refused: init does not store it; give it to the first start")
	}
	if nodeCfg.ConsensusVoteFloor == nil {
		return nil
	}
	return fmt.Errorf("--consensus.vote-floor %d refused: init does not store a vote floor; give it to the validator start together with --engine.miner",
		*nodeCfg.ConsensusVoteFloor)
}

// readInitGenesisFile reads and parses the genesis file of init. A Profile-1
// genesis whose extraData is not the configDigest of its config is refused
// here, before any datadir is opened (AM39).
func readInitGenesisFile(path string) (*conf.Genesis, error) {
	file, err := os.Open(path) // #nosec G304 -- operator-supplied genesis path
	if err != nil {
		return nil, fmt.Errorf("failed to read genesis file: %w", err)
	}
	defer file.Close()

	genesis := new(conf.Genesis)
	if err := json.NewDecoder(file).Decode(genesis); err != nil {
		return nil, fmt.Errorf("invalid genesis file: %w", err)
	}
	if err := genesis.CheckProfile1ConfigDigest(); err != nil {
		return nil, fmt.Errorf("profile-1 genesis refused: %w", err)
	}
	return genesis, nil
}

func resolveInitNetworkPreset(cliCtx *cli.Context, chainCfg *params.ChainConfig) (params.NetworkPreset, error) {
	explicitChain := ""
	if cliCtx.IsSet(ChainFlag.Name) {
		explicitChain = cliCtx.String(ChainFlag.Name)
	}
	explicitProfile := ""
	if cliCtx.IsSet(ProfileFlag.Name) {
		explicitProfile = cliCtx.String(ProfileFlag.Name)
	}

	if inferred, ok := params.InferNetworkPresetFromChainConfig(chainCfg); ok {
		if explicitChain == "" {
			explicitChain = inferred.Chain
		}
		if explicitProfile == "" {
			explicitProfile = inferred.Profile.String()
		}
	}
	if explicitChain == "" {
		explicitChain = "private"
	}

	preset, err := params.ResolveNetworkPreset(explicitChain, explicitProfile)
	if err != nil {
		return params.NetworkPreset{}, err
	}
	if err := validateGenesisMatchesPreset(chainCfg, preset); err != nil {
		return params.NetworkPreset{}, err
	}
	return preset, nil
}

func validateGenesisMatchesPreset(chainCfg *params.ChainConfig, preset params.NetworkPreset) error {
	if chainCfg == nil {
		return errors.New("missing genesis chain config")
	}
	if !preset.Profile.SupportsConsensus(chainCfg.Consensus) {
		return fmt.Errorf("genesis consensus %q is incompatible with profile %q", chainCfg.Consensus, preset.Profile.String())
	}
	if preset.Chain == "private" {
		return nil
	}
	expected := params.ChainConfigByChainName(preset.Chain)
	if expected == nil {
		return fmt.Errorf("unknown preset chain config %q", preset.Chain)
	}
	if !chainConfigsMatch(expected, chainCfg) {
		return fmt.Errorf("genesis chain config does not match preset %q", preset.Chain)
	}
	return nil
}

func chainConfigsMatch(expected, actual *params.ChainConfig) bool {
	if expected == nil || actual == nil {
		return expected == actual
	}
	expectedCopy := *expected
	actualCopy := *actual
	expectedCopy.ChainName = ""
	actualCopy.ChainName = ""
	return reflect.DeepEqual(&expectedCopy, &actualCopy)
}
