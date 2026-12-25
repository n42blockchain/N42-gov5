// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The own execution against a committed block, profile 1 only. A block with a verified
// CommitQC that this member's execution refuses shows that its execution or its state is
// not that of the quorum. The chain checks the block again first (OwnExecutionDiffers);
// refused again, it halts the member. Once such a block is known, nothing is signed: the
// engine looks before each signature, and when it finds one it writes a note beside the
// consensus record first. The note stays, over a restart and after the halt too, until the
// member has executed that block itself.

package hotstuff

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
)

// ownExecutionChecker is optionally implemented by the block producer (BlockChain).
type ownExecutionChecker interface {
	// HasRefusedBlocks takes no lock: it is asked before every signature.
	HasRefusedBlocks() bool
	// An error without a block says that it is not known.
	RefusedCommit(commits []types.Hash) (refused, commit types.Hash, err error)
	ExecutedHere(block types.Hash) (bool, error)
	OwnExecutionDiffers(commits []types.Hash) (refused, commit types.Hash, evidence string, err error)
}

var ownExecutionKey = []byte("own_execution_v1")

// ownExecutionPrefix starts the line of the halt file that has the note. If the note did
// not get into the database, the next start takes it from there.
const ownExecutionPrefix = "refused: "

// executionNote names the refused block and the CommitQC that it was committed by.
type executionNote struct {
	Block, Commit types.Hash
	View          ViewNumber
}

func loadExecutionNote(tx kv.Getter) (*executionNote, error) {
	raw, err := tx.GetOne(modules.HotStuffState, ownExecutionKey)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	n := new(executionNote)
	if err := json.Unmarshal(raw, n); err != nil {
		return nil, fmt.Errorf("the note %s in the consensus database is damaged: %w", ownExecutionKey, err)
	}
	return n, nil
}

func (s *Service) writeExecutionNote(n *executionNote) error {
	raw, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return s.db.Update(s.ctx, func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, ownExecutionKey, raw) })
}

// restoreExecutionNote takes up the note of an earlier run, that of the halt file if the
// database has none. Must be called before anything is sent.
func (s *Service) restoreExecutionNote(dataDir string) error {
	if s.db == nil {
		return nil
	}
	var note *executionNote
	if err := s.db.View(s.ctx, func(tx kv.Tx) (err error) {
		note, err = loadExecutionNote(tx)
		return err
	}); err != nil {
		return err
	}
	if note == nil && dataDir != "" {
		body, err := os.ReadFile(SafetyHaltFilePath(dataDir))
		if err != nil {
			return nil // no file, or restoreSafetyHalt has said so
		}
		for _, line := range strings.Split(string(body), "\n") {
			if rest, ok := strings.CutPrefix(line, ownExecutionPrefix); ok {
				note = new(executionNote)
				if err := json.Unmarshal([]byte(rest), note); err != nil {
					return fmt.Errorf("the line %q of the halt file is damaged: %w", ownExecutionPrefix, err)
				}
			}
		}
		if note == nil {
			return nil
		}
		if err := s.writeExecutionNote(note); err != nil {
			return err
		}
	}
	if note != nil {
		s.executionHeld.Store(note)
		log.Warn("hotstuff: this member's execution refused a committed block in an earlier run; it signs nothing until it has executed that block itself",
			"block", note.Block, "commitView", note.View, "commit", note.Commit)
	}
	return nil
}

// executionWithholds is the reason of a refused vote or block.
const executionWithholds = "own_execution_refused_a_commit"

// errExecutionWithholds is returned by signLocked.
var errExecutionWithholds = errors.New("hotstuff: nothing is signed, this member's execution refused a committed block")

// executionGate is what the engine asks before a signature.
type executionGate struct {
	chain ownExecutionChecker
	held  func() bool // a note is there
	hold  func(*executionNote)
}

func (e *ConsensusEngine) setExecutionGate(g executionGate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.execution = g
}

// executionWithholdsLocked reports whether this member signs nothing because its
// execution refused a block that a verified commit names or builds on, by the headers
// known here. That is noted then and stands until the block is executed here. Without a
// refused block it costs two atomic reads. While there is one, nothing is signed either as
// long as it is not known whether it is below a commit. Caller must hold e.mu.
func (e *ConsensusEngine) executionWithholdsLocked() bool {
	g := &e.execution
	if g.held != nil && g.held() {
		return true
	}
	if g.chain == nil || !g.chain.HasRefusedBlocks() || !e.profile1() {
		return false
	}
	e.dropPlacedCommits()
	if qc := e.roundState.LastCommittedQC(); e.commitUnplaced(qc) && qc.View > e.placedCommit && !e.unplaced(qc.BlockHash) && e.verifiedCommitQC(qc) {
		e.addUnplacedCommit(qc) // from the record
	}
	if len(e.unplacedCommits) == 0 {
		return false
	}
	commits := make([]types.Hash, len(e.unplacedCommits))
	for i, c := range e.unplacedCommits {
		commits[i] = c.block
	}
	refused, commit, err := g.chain.RefusedCommit(commits)
	if refused == (types.Hash{}) {
		return err != nil
	}
	if by := slices.Index(commits, commit); g.hold != nil && by >= 0 {
		g.hold(&executionNote{Block: refused, Commit: commit, View: e.unplacedCommits[by].view})
	}
	return true
}

// guardExecution connects the engine with the chain. Must be called before the engine
// starts processing events.
func (s *Service) guardExecution(ce *ConsensusEngine) {
	s.executionAsked = make(chan struct{}, 1)
	c, _ := s.blockProducer.(ownExecutionChecker)
	ce.setExecutionGate(executionGate{
		chain: c,
		held:  func() bool { return s.executionHeld.Load() != nil },
		hold:  s.holdForExecution,
	})
}

// holdForExecution takes the note into memory and to disk, and has the block judged at
// once. The timer tries again if the note could not be written.
func (s *Service) holdForExecution(note *executionNote) {
	s.executionMu.Lock()
	defer s.executionMu.Unlock()
	if s.executionHeld.Load() != nil {
		return
	}
	s.executionHeld.Store(note)
	err := s.writeExecutionNote(note)
	s.executionUnwritten = err != nil
	log.Error("hotstuff: this member's execution refused a committed block; it signs nothing until it has executed that block itself. It is checked again now",
		"block", note.Block, "commitView", note.View, "commit", note.Commit, "err", err)
	select {
	case s.executionAsked <- struct{}{}:
	default:
	}
}

// silenced reports whether the member is halted, or waits for a committed block that its
// execution refused.
func (s *Service) silenced() bool {
	return s.safetyHalted.Load() || s.executionHeld.Load() != nil
}

// endExecutionHold ends the wait of holdForExecution and restoreExecutionNote once this
// node has executed the block. State that came with a snapshot above the block says
// nothing about that. Until then it says so each undecidedCommitAlarm.
func (s *Service) endExecutionHold(w *undecidedCommitWatch, now time.Time) {
	s.executionMu.Lock()
	defer s.executionMu.Unlock()
	note := s.executionHeld.Load()
	c, ok := s.blockProducer.(ownExecutionChecker)
	if note == nil || !ok {
		return
	}
	if here, err := c.ExecutedHere(note.Block); err != nil || !here {
		if s.executionUnwritten {
			werr := s.writeExecutionNote(note)
			s.executionUnwritten = werr != nil
			err = errors.Join(err, werr)
		}
		if now.Sub(w.heldLogged) >= undecidedCommitAlarm {
			w.heldLogged = now
			onChain := false
			if lc, ok := s.blockProducer.(CommitLineageChecker); ok {
				var lerr error
				onChain, lerr = lc.CommitLineage(note.Block)
				err = errors.Join(err, lerr)
			}
			log.Warn("hotstuff: a committed block that the own execution refused is not executed here; that it is on the own chain is not enough, this member goes on signing nothing",
				"block", note.Block, "onChain", onChain, "err", err)
		}
		return
	}
	if err := s.db.Update(s.ctx, func(tx kv.RwTx) error { return tx.Delete(modules.HotStuffState, ownExecutionKey) }); err != nil {
		log.Error("hotstuff: the note of the refused block is still in the database, this member goes on sending nothing", "err", err)
		return
	}
	s.executionHeld.Store(nil)
	s.executionUnwritten = false
	log.Warn("hotstuff: the block that the own execution refused before is executed here now, this member takes part again", "block", note.Block)
}

// maxUnplacedCommits bounds unplacedCommits: a committed block can be refused some time
// after its certificate, when later commits have come.
const maxUnplacedCommits = 1024

type commitName struct {
	block types.Hash
	view  ViewNumber
}

// noteUnplacedCommit keeps the name of a verified commit until it or a later one is on the
// own chain. Later commits do not lead to a refused block while the headers between
// are not known here, so each one is asked for, this one at once. Caller must hold e.mu.
func (e *ConsensusEngine) noteUnplacedCommit(qc *QuorumCertificate) {
	if !e.profile1() {
		return
	}
	e.dropPlacedCommits()
	if !e.commitUnplaced(qc) {
		e.placeCommits(qc.View)
	}
	if qc.View > e.placedCommit && !e.unplaced(qc.BlockHash) {
		e.addUnplacedCommit(qc)
		e.executionWithholdsLocked()
	}
}

// dropPlacedCommits looks which of the commits are on the own chain by now. Caller must
// hold e.mu.
func (e *ConsensusEngine) dropPlacedCommits() {
	view := ViewNumber(0)
	if last := e.roundState.LastCommittedQC(); !e.commitUnplaced(last) {
		view = last.View
	}
	for _, c := range e.unplacedCommits {
		if c.view > view && !e.commitUnplaced(&QuorumCertificate{View: c.view, BlockHash: c.block}) {
			view = c.view
		}
	}
	e.placeCommits(view)
}

// placeCommits takes note that a commit of view is on the own chain. No commit at or below
// that view is asked about any more, whether or not its header is here: it is of a block
// below the placed one, and none of those is refused. The view is enough for that. If such
// a commit is on another chain, two chains are committed, and that is for the search for a
// fork to find (undecided_commit.go, waiting_commits.go), which keeps its own names; what
// the own execution says about the other chain does not matter then. A commit that is only
// the last one known, and not placed, sets no bound: the refused block can be below it.
// Caller must hold e.mu.
func (e *ConsensusEngine) placeCommits(view ViewNumber) {
	if view <= e.placedCommit {
		return
	}
	e.placedCommit = view
	e.unplacedCommits = slices.DeleteFunc(e.unplacedCommits, func(c commitName) bool { return c.view <= view })
}

func (e *ConsensusEngine) unplaced(block types.Hash) bool {
	return slices.ContainsFunc(e.unplacedCommits, func(c commitName) bool { return c.block == block })
}

// addUnplacedCommit drops the lowest name at the bound: the higher commits build on it.
func (e *ConsensusEngine) addUnplacedCommit(qc *QuorumCertificate) {
	if len(e.unplacedCommits) >= maxUnplacedCommits {
		lowest := 0
		for i, c := range e.unplacedCommits {
			if c.view < e.unplacedCommits[lowest].view {
				lowest = i
			}
		}
		e.unplacedCommits = slices.Delete(e.unplacedCommits, lowest, lowest+1)
	}
	e.unplacedCommits = append(e.unplacedCommits, commitName{qc.BlockHash, qc.View})
}

// commitNames returns the commits to ask the chain about, qc last if it verifies.
func (e *ConsensusEngine) commitNames(qc *QuorumCertificate) []commitName {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.profile1() {
		return nil
	}
	names := slices.DeleteFunc(slices.Clone(e.unplacedCommits), func(c commitName) bool { return c.block == qc.BlockHash })
	if len(names) < len(e.unplacedCommits) || e.verifiedCommitQC(qc) {
		names = append(names, commitName{qc.BlockHash, qc.View})
	}
	return names
}

// checkOwnExecution asks the chain whether its execution refused the undecided commit qc,
// one before it, or a block below them, and reports whether the member is halted for it.
// Until that is judged the member signs nothing and says so each undecidedCommitAlarm.
func (s *Service) checkOwnExecution(w *undecidedCommitWatch, ce *ConsensusEngine, qc QuorumCertificate, now time.Time) bool {
	c, ok := s.blockProducer.(ownExecutionChecker)
	if !ok || now.Before(w.executionAgain) {
		return false
	}
	names := ce.commitNames(&qc)
	held := s.executionHeld.Load()
	if held != nil { // no commit known now needs to lead to it
		names = append([]commitName{{held.Block, held.View}}, names...)
	}
	if len(names) == 0 {
		return false
	}
	commits := make([]types.Hash, len(names))
	for i, n := range names {
		commits[i] = n.block
	}
	refused, commit, evidence, err := c.OwnExecutionDiffers(commits)
	by := names[max(0, slices.Index(commits, commit))]
	if held != nil && refused == held.Block {
		by.block = held.Commit
	}
	if err != nil {
		if refused == (types.Hash{}) {
			if now.Sub(w.unknownLogged) >= undecidedCommitAlarm {
				w.unknownLogged = now
				log.Warn("hotstuff: the blocks that this member's execution refused could not be compared with the committed ones; it signs nothing until they can", "commitView", qc.View, "err", err)
			}
			return false
		}
		w.executionAgain = now.Add(undecidedCommitAlarm)
		log.Warn("hotstuff: this member's execution refused a committed block, and that could not be checked again yet; it signs nothing until then",
			"block", refused, "commitView", by.view, "commit", by.block, "err", err)
		return false
	}
	if evidence == "" {
		s.endExecutionHold(w, now)
		return false
	}
	s.haltOnOwnExecution(s.engine.DataDir(), &executionNote{Block: refused, Commit: by.block, View: by.view}, evidence)
	return true
}

// haltOnOwnExecution halts at once in memory, then on disk.
func (s *Service) haltOnOwnExecution(dataDir string, note *executionNote, evidence string) {
	s.executionMu.Lock()
	defer s.executionMu.Unlock()
	s.executionHeld.Store(note)
	s.safetyHalted.Store(true)
	metricSafetyHalted.Set(1)
	evidence = fmt.Sprintf("committed: view %d block %s\n%s", uint64(note.View), note.Commit.Hex(), evidence)
	raw, err := json.Marshal(note)
	if err == nil {
		evidence += "\n" + ownExecutionPrefix + string(raw)
	}
	if err = errors.Join(err, s.writeExecutionNote(note)); err != nil {
		log.Error("hotstuff: the refused block is not noted in the database, the halt file names it", "err", err)
	}
	s.recordHalt(kindHalt{dataDir, evidence, ownExecutionMeaning})
	log.Error("hotstuff: HALTED -- this member's own execution refused a committed block, also when it was checked again. "+
		"It neither votes nor produces, also after a restart. Leave the file and the datadir as they are and report it.",
		"file", SafetyHaltFilePath(dataDir), "evidence", evidence)
}

// commitsPlaced is called when the last committed block is on the own chain, and with it
// all before.
func (e *ConsensusEngine) commitsPlaced(last *QuorumCertificate) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.placeCommits(last.View)
}
