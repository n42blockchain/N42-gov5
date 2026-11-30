// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// Package offlineguard implements the AM41 offline-rollback rule for the
// offline database tools: a tool that cannot roll back QMDB together with the
// block DB must refuse on a Profile-1 datadir, and a tool that deletes or
// rewinds the consensus journal (AM35 vote/lock journal, AM38-9 restart state,
// E7a timed-out view) must refuse on a Profile-1 validator datadir, because
// doing so risks a double vote.
package offlineguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

var hotStuffStateKey = []byte("state")

// Info is what the guard learned about a datadir.
type Info struct {
	// Exists is false when no chaindata env was found (a fresh target).
	Exists bool
	// IsProfile1 is true when the stored genesis chain config is Profile 1.
	IsProfile1 bool
	// HasConsensusJournal is true when the HotStuffState "state" key exists or
	// a <datadir>/hotstuff-votes vote store exists.
	HasConsensusJournal bool
}

// chaindataDir resolves the MDBX directory for a path that is either the
// node datadir (<datadir>/chaindata) or the chaindata env itself.
func chaindataDir(datadir string) (dir string, ok bool) {
	for _, c := range []string{filepath.Join(datadir, "chaindata"), datadir} {
		if st, err := os.Stat(filepath.Join(c, "mdbx.dat")); err == nil && !st.IsDir() {
			return c, true
		}
	}
	return "", false
}

func voteStoreExists(datadir string) bool {
	cands := []string{filepath.Join(datadir, "hotstuff-votes")}
	if filepath.Base(filepath.Clean(datadir)) == "chaindata" {
		cands = append(cands, filepath.Join(filepath.Dir(filepath.Clean(datadir)), "hotstuff-votes"))
	}
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			return true
		}
	}
	return false
}

// Inspect opens the datadir's chaindata read-only and reports its profile and
// consensus journal. A missing env is not an error (Exists=false). A present
// but unreadable env, or an undecodable stored chain config, is an error so
// callers fail closed.
func Inspect(datadir string) (Info, error) {
	info := Info{HasConsensusJournal: voteStoreExists(datadir)}
	dir, ok := chaindataDir(datadir)
	if !ok {
		// Fail closed: only a missing or empty datadir is "not Profile 1".
		// Any other layout (layered DB, other DB files) cannot be read here.
		entries, err := os.ReadDir(datadir)
		if errors.Is(err, os.ErrNotExist) || (err == nil && len(entries) == 0) {
			return info, nil
		}
		return info, fmt.Errorf("cannot determine profile of %s; refusing (AM41)", datadir)
	}
	info.Exists = true
	db, err := mdbx.NewMDBX(log.New()).Path(dir).Label(kv.ChainDB).
		PageSize(4096).MapSize(4 * datasize.TB).Readonly().Accede().
		Open(context.Background())
	if err != nil {
		return info, fmt.Errorf("offlineguard: open %s read-only: %w", dir, err)
	}
	defer db.Close()
	err = db.View(context.Background(), func(tx kv.Tx) error {
		if has, err := tx.Has(modules.HotStuffState, hotStuffStateKey); err == nil && has {
			info.HasConsensusJournal = true
		}
		genesis, err := rawdb.ReadCanonicalHash(tx, 0)
		if err != nil || genesis == ([32]byte{}) {
			return nil // no genesis stored: not a configured chain
		}
		data, err := tx.GetOne(modules.ChainConfig, modules.ConfigKey(genesis))
		if err != nil || len(data) == 0 {
			return nil
		}
		var cfg params.ChainConfig
		if err := json.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("invalid stored chain config: %w", err)
		}
		info.IsProfile1 = params.NormalizeConsensus(&cfg).IsProfile1()
		return nil
	})
	if err != nil {
		return info, fmt.Errorf("offlineguard: inspect %s: %w", dir, err)
	}
	return info, nil
}

// ErrRefused marks every refusal returned by this package.
var ErrRefused = errors.New("refused")

// RefuseOnProfile1 refuses when datadir is a Profile-1 datadir. Call it before
// any write.
func RefuseOnProfile1(datadir, tool string) error {
	info, err := Inspect(datadir)
	if err != nil {
		return fmt.Errorf("%s: %w", tool, err)
	}
	if info.IsProfile1 {
		return fmt.Errorf("%s: refused on a Profile-1 datadir: cannot roll back QMDB together with the block DB (AM41): %w", tool, ErrRefused)
	}
	return nil
}

// RefuseOnProfile1Validator refuses when datadir is a Profile-1 datadir that
// holds a consensus journal or vote store (a validator).
func RefuseOnProfile1Validator(datadir, tool string) error {
	info, err := Inspect(datadir)
	if err != nil {
		return fmt.Errorf("%s: %w", tool, err)
	}
	if info.IsProfile1 && info.HasConsensusJournal {
		return fmt.Errorf("%s: refused on a Profile-1 datadir: cannot roll back QMDB together with the block DB (AM41); the datadir holds a consensus journal (validator); deleting or rewinding it risks a double vote (AM35/E7a): %w", tool, ErrRefused)
	}
	return nil
}

// ProtectedTable reports whether clearing the table wipes consensus or
// commitment state that cannot be rolled back together with the block DB.
func ProtectedTable(name string) bool {
	l := strings.ToLower(name)
	return l == strings.ToLower(modules.HotStuffState) ||
		strings.HasPrefix(l, "commitment") || strings.HasPrefix(l, "qmdb") ||
		l == "statecommitment"
}
