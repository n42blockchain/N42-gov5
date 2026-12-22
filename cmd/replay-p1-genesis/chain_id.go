package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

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
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path := files[name]
		if path == "" {
			if !live {
				return fmt.Errorf("--chain-id %d needs --%s: the built-in values are public", chainID, name)
			}
			continue
		}
		p, err := physicalPath(path)
		if err != nil {
			return fmt.Errorf("--%s: %w", name, err)
		}
		inLive := isLiveSecret(p)
		if live && !inLive {
			return fmt.Errorf("--%s: chain %d takes keys from the %s directory only", name, chainID, liveSecretsDir)
		}
		if !live && inLive {
			return fmt.Errorf("--%s: a key of the live chain must not be used on chain %d", name, chainID)
		}
	}
	return nil
}

// checkOutFiles keeps a throwaway run from writing into the live chain's
// secrets, for example over its genesis. files maps a flag to its path.
func checkOutFiles(chainID uint64, files map[string]string) error {
	if chainID == params.MainnetQMDBStaggeredChainConfig.ChainID.Uint64() {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path := files[name]
		if path == "" {
			continue
		}
		p, err := physicalPath(path)
		if errors.Is(err, os.ErrNotExist) {
			if _, lerr := os.Lstat(path); lerr == nil {
				return fmt.Errorf("--%s: %s is a link to a missing file", name, path)
			}
			dir, base := filepath.Split(path)
			if dir == "" {
				dir = "."
			}
			if p, err = physicalPath(dir); err == nil {
				p = filepath.Join(p, base)
			}
		}
		if err != nil {
			return fmt.Errorf("--%s: %w", name, err)
		}
		if isLiveSecret(p) {
			return fmt.Errorf("--%s: chain %d must not write to the live chain's %s directory", name, chainID, liveSecretsDir)
		}
	}
	return nil
}

func isLiveSecret(p string) bool { return strings.Contains(p, "/"+liveSecretsDir+"/") }

// physicalPath is the file the kernel opens for path. The links are resolved
// before any "..": cleaning "link/../k" first names another file than the
// one read, and so does a working directory taken from $PWD.
func physicalPath(path string) (string, error) {
	p, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.IsAbs(p) {
		return p, err
	}
	wd, err := syscall.Getwd()
	return filepath.Join(wd, p), err
}
