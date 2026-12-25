// Command hotstuff-inspect prints the persisted HotStuff consensus record of one
// or more STOPPED nodes, read-only.
//
// It is the read-only counterpart to cmd/hotstuff-reset: that tool deletes the
// record to unwedge a node, this one lets you see what you would be deleting —
// and, more usefully, lets you capture the durable vote commitments across a
// restart. The vote fields (lastVoted / lastCommitVoted) are what HotStuff
// safety rests on: they must be at the chain tip before a stop and must come
// back identical after the restart. A record that shows them at zero, or behind
// the locked QC, means a write regressed them and the node can equivocate on
// its next start.
//
// Given several data dirs it also reports whether they agree, which is the
// normal question when inspecting a validator fleet.
//
// Run with the nodes stopped. A datadir whose node process is alive (found via
// /proc command lines or <datadir>/n42.pid) is refused with a non-zero exit,
// because the record would be a snapshot of the last persist rather than the
// engine's live state; -allow-running overrides that. The database is always
// opened read-only.
//
// Usage:
//
//	hotstuff-inspect E:\qs-node0 E:\qs-node1 ...
//	hotstuff-inspect -datadir E:\qs-node0
//
// A path may point either at the data dir or at the chaindata dir inside it.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
)

type record struct {
	dir     string
	state   *hotstuff.ConsensusState
	journal int
	ev      evidenceCount
	replay  *hotstuff.ReplayHead
}

// evidenceCount counts the raw keys under "equivocation/" in HotStuffState by
// shape. legacy: the canonical "equivocation/<view>/<validator>" (written
// before the kinded format). kinded: the canonical
// "equivocation/<view>/<validator>/<kind>". other: anything else under the
// prefix, which no binary writes but an older binary may load and never
// delete. The count reads keys only, so a malformed key is counted, not
// skipped. Before a downgrade to a binary that predates kinded keys, kinded
// and other must both be 0.
type evidenceCount struct {
	legacy, kinded, other int
}

const evidencePrefix = "equivocation/"

// countEvidence fails on any cursor error: it is a safety gate, so it must
// never report zero keys it could not read.
func countEvidence(tx kv.Tx) (evidenceCount, error) {
	var n evidenceCount
	c, err := tx.Cursor(modules.HotStuffState)
	if err != nil {
		return n, fmt.Errorf("open %s cursor: %w", modules.HotStuffState, err)
	}
	defer c.Close()
	for k, _, err := c.Seek([]byte(evidencePrefix)); k != nil; k, _, err = c.Next() {
		if err != nil {
			return n, err
		}
		key := string(k)
		if !strings.HasPrefix(key, evidencePrefix) {
			break
		}
		n.add(key)
	}
	return n, nil
}

func (n *evidenceCount) add(key string) {
	parts := strings.Split(strings.TrimPrefix(key, evidencePrefix), "/")
	if len(parts) < 2 || len(parts) > 3 {
		n.other++
		return
	}
	v, err1 := strconv.ParseUint(parts[0], 10, 64)
	i, err2 := strconv.ParseUint(parts[1], 10, 32)
	canonical := fmt.Sprintf("%s%d/%d", evidencePrefix, v, i)
	if len(parts) == 3 {
		canonical += "/" + parts[2]
	}
	switch {
	case err1 != nil || err2 != nil || canonical != key:
		n.other++
	case len(parts) == 2:
		n.legacy++
	case parts[2] == "":
		n.other++
	default:
		n.kinded++
	}
}

func main() {
	dataDir := flag.String("datadir", "", "node data dir (or its chaindata dir); may also be given positionally")
	requireState := flag.Bool("require-state", false, "exit with status 1 when a datadir has no persisted consensus state")
	allowRunning := flag.Bool("allow-running", false, "inspect a datadir even if a node process using it is alive")
	flag.Parse()

	dirs := flag.Args()
	if *dataDir != "" {
		dirs = append([]string{*dataDir}, dirs...)
	}
	if len(dirs) == 0 {
		fmt.Fprintln(os.Stderr, "usage: hotstuff-inspect <datadir> [datadir...]")
		os.Exit(2)
	}

	records := make([]record, 0, len(dirs))
	failed := false
	for _, d := range dirs {
		if !*allowRunning {
			if pid, alive := findLiveNode("/proc", d); alive {
				fmt.Fprintf(os.Stderr, "%s: node process %d is alive; stop it first\n", d, pid)
				failed = true
				continue
			}
		}
		r, err := inspect(d)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", d, err)
			failed = true
			continue
		}
		records = append(records, r)
		printRecord(r)
		if r.state == nil && *requireState {
			failed = true
		}
	}

	if len(records) > 1 {
		printAgreement(records)
	}
	if failed {
		os.Exit(1)
	}
}

// resolveDB accepts either the node data dir or the chaindata dir inside it.
func resolveDB(dir string) string {
	if fi, err := os.Stat(filepath.Join(dir, "chaindata")); err == nil && fi.IsDir() {
		return filepath.Join(dir, "chaindata")
	}
	return dir
}

func inspect(dir string) (record, error) {
	ctx := context.Background()
	db, err := mdbx.NewMDBX(log.New()).Path(resolveDB(dir)).Accede().Readonly().Open(ctx)
	if err != nil {
		return record{}, fmt.Errorf("open: %w", err)
	}
	defer db.Close()

	r := record{dir: dir}
	err = db.View(ctx, func(tx kv.Tx) error {
		st, e := hotstuff.LoadConsensusState(tx)
		if e != nil {
			return e
		}
		r.state = st
		if r.replay, e = hotstuff.LoadReplayHead(tx); e != nil {
			return e
		}
		if r.ev, e = countEvidence(tx); e != nil {
			return e
		}
		// Journal size is reported alongside because a non-empty journal is what
		// the restore path has to survive on the next start.
		c, e := tx.Cursor(modules.TxPoolJournal)
		if e != nil {
			return nil // table absent on this node
		}
		defer c.Close()
		for k, _, e := c.First(); k != nil; k, _, e = c.Next() {
			if e != nil {
				return e
			}
			r.journal++
		}
		return nil
	})
	if err != nil {
		return record{}, fmt.Errorf("read: %w", err)
	}
	return r, nil
}

func printRecord(r record) {
	if r.state == nil {
		fmt.Printf("%s: no persisted consensus state (journal=%d)\n", r.dir, r.journal)
		printEvidence(r.ev)
		fmt.Println("MAXVIEW=none")
		return
	}
	s := r.state
	fmt.Printf("%s\n", r.dir)
	fmt.Printf("  view=%d timeouts=%d journal=%d\n", s.View, s.ConsecutiveTimeouts, r.journal)
	fmt.Printf("  lockedQC=%d/%x  committedQC=%d/%x\n",
		s.LockedQC.View, s.LockedQC.BlockHash[:6], s.LastCommittedQC.View, s.LastCommittedQC.BlockHash[:6])
	fmt.Printf("  lastVoted=%s  lastCommitVoted=%s\n",
		voteString(s.LastVotedView, s.LastVotedHash[:6]),
		voteString(s.LastCommitVotedView, s.LastCommitVotedHash[:6]))
	fmt.Printf("  highestTimeout=%d  sealReserved=%s\n",
		s.HighestTimeoutView, voteString(s.SealReservedView, s.SealReservedHash[:6]))
	if qc := s.EntryQC; qc != nil {
		fmt.Printf("  entryCertificate=QC of view %d\n", qc.View)
	}
	if tc := s.EntryTC; tc != nil {
		fmt.Printf("  entryCertificate=TC of view %d, its highQC of view %d\n", tc.View, tc.HighQC.View)
	}
	if jc := s.EntryJC; jc != nil {
		fmt.Printf("  entryCertificate=JC of view %d\n", jc.View())
	}
	if qc := s.UndecidedCommit; qc != nil {
		fmt.Printf("  undecidedCommit=%d/%x: a CommitQC for a block that is not known to be on this node's chain (normal if the member was stopped while catching up); compare the committed heads of the members before a restart\n",
			qc.View, qc.BlockHash[:6])
	}
	fmt.Printf("  voteFloor=%d\n", s.VoteFloor)
	if s.VoteFloorZero {
		fmt.Printf("  startedWithFloorZero=true\n")
	}
	if s.VoteFloorPending {
		fmt.Println("  voteFloorPending=true: not a vote journal, the views above do not show what the key signed; a vote floor has to be above every view it signed (docs/CHAIN94_OPERATOR_HANDOFF.md, \"A floor for a lost record\")")
		if s.LeastVoteFloor > 0 {
			fmt.Printf("  leastVoteFloor=%d givenByOperator=%v barredByALoss=%v\n", s.LeastVoteFloor, s.VoteFloorGiven, s.VoteFloorBarred)
		}
	}
	if s.MovedUnsigned() {
		fmt.Println("  noSignature=true: the record shows no signature of the member's key; a profile-1 validator abstains on it at its next start, unless its separate vote store shows one")
	}
	if h := r.replay; h != nil {
		use := "used by a member since, no start from it (--consensus.first-start-head) any more"
		if h.Unused(s) {
			use = "all members of a chain can start from it once (--consensus.first-start-head)"
		}
		fmt.Printf("  replayHead=%d/%x: written by a replay, %s\n", h.Number, h.QC.BlockHash, use)
	}
	// A vote behind the lock is the shape a regressed write leaves behind: the
	// node would consider itself free to vote again in a view it already
	// committed to.
	if s.LastVotedView != 0 && s.LastVotedView < s.LockedQC.View {
		fmt.Printf("  WARNING: lastVoted (%d) is behind lockedQC (%d) — the vote record may have regressed\n",
			s.LastVotedView, s.LockedQC.View)
	}
	printEvidence(r.ev)
	fmt.Printf("MAXVIEW=%d\n", maxView(s))
}

// printEvidence prints the equivocation evidence key counts on one line. Before
// a downgrade to a binary that predates kinded keys (cfc8d4750), kinded and
// other must be 0 (runbook "Equivocation evidence keys and downgrade").
func printEvidence(n evidenceCount) {
	fmt.Printf("EVIDENCE legacy=%d kinded=%d other=%d\n", n.legacy, n.kinded, n.other)
}

// maxView returns the highest view the record shows this node may have signed
// or entered, across every view-bearing field.
func maxView(s *hotstuff.ConsensusState) uint64 {
	m := uint64(0)
	for _, v := range []uint64{
		s.View, s.LastVotedView, s.LastCommitVotedView, s.HighestTimeoutView,
		s.SealReservedView, s.LockedQC.View, s.LastCommittedQC.View,
	} {
		if v > m {
			m = v
		}
	}
	return m
}

func voteString(view hotstuff.ViewNumber, hash []byte) string {
	if view == 0 {
		return "never"
	}
	return fmt.Sprintf("%d/%x", view, hash)
}

// printAgreement summarises whether a set of nodes hold the same record, which
// is the question worth asking of a validator fleet.
func printAgreement(rs []record) {
	views := map[hotstuff.ViewNumber]int{}
	votes := map[string]int{}
	for _, r := range rs {
		if r.state == nil {
			views[0]++
			votes["<none>"]++
			continue
		}
		views[r.state.View]++
		votes[fmt.Sprintf("%d/%x", r.state.LastVotedView, r.state.LastVotedHash)]++
	}
	fmt.Printf("\n%d nodes: %d distinct view(s), %d distinct lastVoted record(s)\n",
		len(rs), len(views), len(votes))
	if len(views) > 1 || len(votes) > 1 {
		fmt.Println("  nodes disagree — expected during live operation, but after a clean fleet-wide stop they should match")
	}
}
