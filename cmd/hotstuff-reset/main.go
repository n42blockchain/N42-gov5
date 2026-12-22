// Command hotstuff-reset performs an emergency removal of a node's persisted
// HotStuff round/vote journal. Deleting this record removes the crash-time
// no-equivocation guard required by SR9, so it is only safe during a coordinated
// stop after an operator has verified the applied chain and consensus state.
//
// The chain data and epoch records are untouched. Applying requires an
// exclusive, fsynced byte-for-byte backup. Run it with the node STOPPED.
//
// -print is read-only and prints one line for a runner's pre-reset check:
//
//	datadir=<dir> committed_height=<n> committed_hash=<0x..> canonical_height=<n> canonical_hash=<0x..> hs_committed_qc_view=<v> hs_committed_qc_hash=<0x..>
//
// committed_* is the QC-backed HotStuffCommittedHead marker, canonical_* the
// head block pointer, hs_committed_qc_* the persisted HotStuff
// LastCommittedQC; an unknown height prints as "-".
//
// The separate vote journal of a perf-only node needs no reset of its own:
// without a record in the chain database it is discarded at the next start.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/offlineguard"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

var stateKey = []byte("state")

func validateApplyFlags(apply, force bool, backup string) error {
	if !apply {
		return nil
	}
	if !force {
		return errors.New("-apply requires -force")
	}
	if backup == "" {
		return errors.New("-apply requires -backup <new-file>")
	}
	return nil
}

func writeExclusiveBackup(path string, data []byte) (retErr error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err := f.Close(); retErr == nil && err != nil {
			retErr = err
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return nil
}

// guardApply is the AM41 check: deleting the journal of a Profile-1 validator
// (AM35 vote/lock journal, AM38-9 restart state, E7a timed-out view) risks a
// double vote, so -apply is refused there. The read-only dry run stays allowed.
func guardApply(datadir string, apply bool) error {
	if !apply {
		return nil
	}
	return offlineguard.RefuseOnProfile1Validator(datadir, "hotstuff-reset")
}

// chainPoint is a block height and hash; known is false when the height
// could not be resolved.
type chainPoint struct {
	number uint64
	hash   types.Hash
	known  bool
}

func (p chainPoint) height() string {
	if !p.known {
		return "-"
	}
	return fmt.Sprintf("%d", p.number)
}

func readPoint(tx kv.Tx, hash types.Hash) chainPoint {
	p := chainPoint{hash: hash}
	if hash == (types.Hash{}) {
		return p
	}
	if n := rawdb.ReadHeaderNumber(tx, hash); n != nil {
		p.number, p.known = *n, true
	}
	return p
}

// printLine formats the -print output (see the package comment).
func printLine(dataDir string, committed, canonical chainPoint, state *hotstuff.ConsensusState) string {
	var qcView uint64
	var qcHash types.Hash
	if state != nil {
		qcView, qcHash = uint64(state.LastCommittedQC.View), state.LastCommittedQC.BlockHash
	}
	return fmt.Sprintf("datadir=%s committed_height=%s committed_hash=%s canonical_height=%s canonical_hash=%s hs_committed_qc_view=%d hs_committed_qc_hash=%s",
		dataDir, committed.height(), committed.hash.Hex(), canonical.height(), canonical.hash.Hex(), qcView, qcHash.Hex())
}

// readPrintLine reads the -print line in one read transaction.
func readPrintLine(ctx context.Context, db kv.RoDB, dataDir string) (line string, err error) {
	err = db.View(ctx, func(tx kv.Tx) error {
		state, err := hotstuff.LoadConsensusState(tx)
		if err != nil {
			return err
		}
		line = printLine(dataDir, readPoint(tx, rawdb.ReadHotStuffCommittedHead(tx)),
			readPoint(tx, rawdb.ReadHeadBlockHash(tx)), state)
		return nil
	})
	return line, err
}

func main() {
	dataDir := flag.String("datadir", "", "node data dir (the one holding chaindata)")
	apply := flag.Bool("apply", false, "delete the journal after all safety checks")
	force := flag.Bool("force", false, "acknowledge loss of the crash-equivocation guard")
	backup := flag.String("backup", "", "new file for the exact journal bytes (required with -apply)")
	printOnly := flag.Bool("print", false, "read-only: print the committed and canonical heads as one line")
	flag.Parse()
	if *dataDir == "" {
		fmt.Fprintln(os.Stderr, "-datadir is required")
		os.Exit(2)
	}
	if *printOnly && *apply {
		fmt.Fprintln(os.Stderr, "-print is read-only and cannot be combined with -apply")
		os.Exit(2)
	}
	if err := validateApplyFlags(*apply, *force, *backup); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	if err := guardApply(*dataDir, *apply); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	ctx := context.Background()
	logger := log.New()
	db, err := mdbx.NewMDBX(logger).Path(*dataDir).Accede().Open(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open %s: %v\n", *dataDir, err)
		os.Exit(1)
	}
	defer db.Close()

	if *printOnly {
		line, err := readPrintLine(ctx, db, *dataDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read/decode: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(line)
		return
	}

	var (
		raw   []byte
		state *hotstuff.ConsensusState
	)
	if err := db.View(ctx, func(tx kv.Tx) error {
		v, err := tx.GetOne(modules.HotStuffState, stateKey)
		if err != nil {
			return err
		}
		raw = append(raw[:0], v...)
		if len(raw) == 0 {
			return nil
		}
		state, err = hotstuff.LoadConsensusState(tx)
		return err
	}); err != nil {
		fmt.Fprintf(os.Stderr, "read/decode: %v\n", err)
		os.Exit(1)
	}

	if len(raw) == 0 {
		fmt.Printf("%s: no persisted hotstuff state\n", *dataDir)
		return
	}
	fmt.Printf("%s: hotstuff journal present (%d bytes)\n", *dataDir, len(raw))
	if state != nil {
		fmt.Printf("view=%d lockedQC=%d committedQC=%d prepareVote=%d commitVote=%d\n",
			state.View, state.LockedQC.View, state.LastCommittedQC.View,
			state.LastVotedView, state.LastCommitVotedView)
	}
	if !*apply {
		fmt.Println("dry-run only; emergency apply requires -apply -force -backup <new-file>")
		return
	}
	if err := writeExclusiveBackup(*backup, raw); err != nil {
		fmt.Fprintf(os.Stderr, "backup: %v\n", err)
		os.Exit(1)
	}
	if err := db.Update(ctx, func(tx kv.RwTx) error {
		if marked, err := hotstuff.HasIndependentVoteStore(tx); err != nil {
			return err
		} else if marked {
			return errors.New("independent vote store enabled: refusing a reset of only the main checkpoint")
		}
		return tx.Delete(modules.HotStuffState, stateKey)
	}); err != nil {
		fmt.Fprintf(os.Stderr, "delete (backup retained at %s): %v\n", *backup, err)
		os.Exit(1)
	}
	if _, err := io.WriteString(os.Stdout,
		fmt.Sprintf("%s: cleared hotstuff journal; exact backup saved at %s\n", *dataDir, *backup)); err != nil {
		fmt.Fprintf(os.Stderr, "report result: %v\n", err)
	}
}
