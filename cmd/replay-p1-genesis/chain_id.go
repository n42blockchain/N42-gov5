package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/n42blockchain/N42/params"
)

// liveSecretsDir is the directory that holds the key material of the live
// chain, and nothing else.
const liveSecretsDir = ".n42-secrets"

// checkKeyFiles keeps the keys of the live chain and those of throwaway
// chains apart: a key that signs on two chains, or a throwaway key in the
// live genesis, cannot be taken back. files maps a flag to its path; unset
// flags are skipped. Paths are resolved, so a link does not hide the origin.
func checkKeyFiles(chainID uint64, files map[string]string) error {
	if chainID == 0 {
		return fmt.Errorf("--chain-id 0")
	}
	live := chainID == params.MainnetQMDBStaggeredChainConfig.ChainID.Uint64()
	for name, path := range files {
		if path == "" {
			if !live {
				return fmt.Errorf("--chain-id %d needs --%s: the built-in values are public", chainID, name)
			}
			continue
		}
		p, err := filepath.Abs(path)
		if err == nil {
			p, err = filepath.EvalSymlinks(p)
		}
		if err != nil {
			return fmt.Errorf("--%s: %w", name, err)
		}
		inLive := strings.Contains(p, "/"+liveSecretsDir+"/")
		if live && !inLive {
			return fmt.Errorf("--%s: chain %d takes keys from the %s directory only", name, chainID, liveSecretsDir)
		}
		if !live && inLive {
			return fmt.Errorf("--%s: a key of the live chain must not be used on chain %d", name, chainID)
		}
	}
	return nil
}
