// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The durable side of the safety halt (safety_halt.go). A restart does not
// reliably meet the conflicting commit again, so without a record it would
// bring a halted node back into the vote. The file is the halt: a node that
// finds it starts halted. For a found fork on profile 1 the evidence in the
// stores is one too (fork_evidence.go), and it is written first. The file names both
// certificates itself, has the whole evidence on one line, and says as long as that is not in
// the stores. Whatever its text is, the file halts.

package hotstuff

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
)

// SafetyHaltFileName is the halt file's name in the node's datadir.
const SafetyHaltFileName = "hotstuff-safety-halt"

// maxHaltFileLogged bounds what a start logs of the file: it can have many links.
const maxHaltFileLogged = 4096

// SafetyHaltAction is what is done on a safety halt.
const SafetyHaltAction = "Report this halt. Leave the halt file and the data directory as they are, and start nothing else with this key: " +
	"the owner of the chain decides which chain is correct and what happens to this node and its record. " +
	"The member stays halted; keep the directory and the evidence file as they are and wait for the owner's written word."

var (
	errNoHaltDataDir = errors.New("no datadir configured for the safety halt file")
	errHaltFileCut   = errors.New("the text of the halt file may be cut off")
	errHaltFileText  = errors.New("the text of the halt file is not put right")
)

// haltFileRetry is the pause between attempts to write the halt file.
var haltFileRetry = 10 * time.Second

// haltFileWait is how long the halt file waits for the evidence, whose write may have to wait
// for another one.
var haltFileWait = 5 * time.Second

// SafetyHaltFilePath is the halt file's path in dataDir.
func SafetyHaltFilePath(dataDir string) string {
	return filepath.Join(dataDir, SafetyHaltFileName)
}

// The text of a halt names its kind and says what the member does.
const (
	// forkHaltMark is in every halt file for commits on two chains, also in one that an
	// earlier version wrote.
	forkHaltMark = "A verified CommitQC named a block that does not extend this node's committed chain.\n"
	// haltKind begins the line that names the kind.
	haltKind    = "Kind of halt: "
	haltedMeans = "The node starts halted while this file exists: it neither votes nor produces, and it answers no view report\n" +
		"request. Leave this file and the datadir as they are, start nothing else with this member's key, and report it.\n"
	secondSignerMeaning = haltKind + "SECOND SIGNER.\n" +
		"For the second time a message with this member's signature is not in its record: another process or a copied\n" +
		"directory signs with the same key.\n" + haltedMeans +
		"The other signer has to be found first. After the halt the member does not sign at once: it waits for a new\n" +
		"commit above every view heard, also those heard while it was halted.\n"
	doubleSignatureMeaning = haltKind + "OWN DOUBLE SIGNATURE.\n" +
		"This member's key signed two different blocks for one view.\n" + haltedMeans +
		"The consensus database holds the evidence too (key own_heard_v1): without this file the next start halts again\n" +
		"and writes it anew. What becomes of the key is decided by the chain's owner.\n"
	ownExecutionMeaning = haltKind + "OWN EXECUTION DIFFERS.\n" +
		"A committed block was refused by this node's own execution, also when it was checked again.\n" + haltedMeans +
		"The cause has to be found first. The usual way on is a new data directory. The consensus database names the\n" +
		"block too (key own_execution_v1): without this file the member sends nothing until its execution has taken\n" +
		"that block, and halts again if it refuses it again.\n"
)

// haltFileMu is held while a halt file is read and written: halts of two kinds share it.
var haltFileMu sync.Mutex

// writeHaltFile records a halt in dataDir and makes it durable: the file is synced, then the
// directory entry. The presence of the file is the halt, and what it says stays: the first
// evidence of a kind is kept, and a halt whose mark is not in the file is added. To a text
// that names no kind the halt for a found fork adds nothing: its evidence is in the stores. The
// file is synced in any case, since the write that made it may have failed half way.
func writeHaltFile(dataDir, text, mark string) error {
	if dataDir == "" {
		return errNoHaltDataDir
	}
	path := SafetyHaltFilePath(dataDir)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return errors.Join(err, syncHaltDir(dataDir)) // no text to add to
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !bytes.Contains(body, []byte(mark)) && (mark != forkHaltMark || bytes.Contains(body, []byte(haltKind))) {
			return replaceHaltFile(dataDir, slices.Concat(body, []byte("\n"+text)))
		}
		if f, err = os.Open(path); err != nil {
			return err
		}
		return errors.Join(f.Sync(), f.Close(), syncHaltDir(dataDir))
	}
	if err != nil {
		return err
	}
	_, werr := f.WriteString(text)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("%w: %w", errHaltFileCut, err)
	}
	return syncHaltDir(dataDir)
}

// haltFileText is the text of the halt file. links are the lines for the next start
// (halt_links.go, fork_evidence.go).
func haltFileText(evidence, links string) string {
	return fmt.Sprintf("time: %s\n%s\n"+
		haltKind+"COMMITS ON TWO CHAINS.\n"+forkHaltMark+
		"The node starts halted while this file exists: it neither votes nor produces,\n"+
		"and it answers no view report request, so a member that lost its record gets no vote floor from it.\n"+
		SafetyHaltAction+"\n%s",
		time.Now().UTC().Format(time.RFC3339), evidence, links)
}

// putHaltFileRight brings the halt file in line with the stores. Once they have the evidence
// haltPending goes out of it; before that, a file without the line of the evidence gets it. A
// line with one certificate gives way to one that has both. All the rest stays as it is, a
// damaged line too.
func (r *haltRecord) putHaltFileRight() error {
	dataDir := r.dataDir
	if dataDir == "" || r.raw == nil && !r.stands {
		return nil
	}
	path := SafetyHaltFilePath(dataDir)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil // no text to put right
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := body
	if old, bad := evidenceOfFile(body); r.raw != nil && old != nil {
		if have, _, err := decodeForkEvidence(old); err == nil && completes(r.certs, have) {
			text = bytes.Replace(text, []byte(evidenceFileLine(old)), []byte(evidenceFileLine(r.raw)), 1)
		}
	} else if r.raw != nil && bad == nil && !r.stands {
		text = slices.Concat(bytes.TrimSuffix(text, []byte("\n")), []byte("\n"+haltPending+evidenceFileLine(r.raw)))
	}
	if r.stands {
		text = bytes.ReplaceAll(text, []byte(haltPending), []byte(haltStays))
	}
	if bytes.Equal(text, body) {
		return nil
	}
	return replaceHaltFile(dataDir, text)
}

// replaceHaltFile gives the halt file another text. That is written beside the file, synced and
// renamed over it, so at each moment there is a halt file.
func replaceHaltFile(dataDir string, body []byte) error {
	path := SafetyHaltFilePath(dataDir)
	beside := path + ".new"
	f, err := os.OpenFile(beside, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(body)
	if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(beside, path); err != nil {
		return err
	}
	return syncHaltDir(dataDir)
}

func syncHaltDir(dataDir string) error {
	dir, err := os.Open(dataDir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// haltRecord is a halt still to be written: the evidence in the stores, if raw has one, and
// the file.
type haltRecord struct {
	dataDir, evidence, links string

	certs  []QuorumCertificate // those in raw
	raw    []byte
	stores []kv.RwDB
	kept   bool // the evidence is in all stores, or there is none; guarded by haltMu
	tried  atomic.Bool

	mu     sync.Mutex
	keyed  bool // the file says whether the evidence is in the stores
	stands bool // it is
	filed  bool
	right  bool   // and the file does not say otherwise
	failed bool   // the file, once
	cut    string // the text of a write of this halt that failed
}

// ownCut reports whether the file is what a failed write of this halt left: a beginning of its
// text. Another content was put there since, and stays.
func (r *haltRecord) ownCut() bool {
	if r.cut == "" {
		return false
	}
	body, err := os.ReadFile(SafetyHaltFilePath(r.dataDir))
	return err == nil && strings.HasPrefix(r.cut, string(body))
}

// stand notes that the evidence is in the stores.
func (r *haltRecord) stand() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stands = true
}

// file writes the halt file, and puts its text right once the evidence is in the stores.
func (r *haltRecord) file() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	haltFileMu.Lock()
	defer haltFileMu.Unlock()
	if r.filed {
		return r.putRight()
	}
	links := r.links
	if r.keyed && r.stands {
		links = haltStays + links
	} else if r.keyed {
		links = haltPending + links
	}
	if r.raw != nil {
		links += evidenceFileLine(r.raw)
	}
	var err error
	if text := haltFileText(r.evidence, links); r.ownCut() {
		err = replaceHaltFile(r.dataDir, []byte(text))
	} else if err = writeHaltFile(r.dataDir, text, forkHaltMark); errors.Is(err, errHaltFileCut) {
		r.cut = text
	}
	r.filed = err == nil || errors.Is(err, errNoHaltDataDir) // no use in trying again
	if err == nil && r.failed {
		log.Warn("hotstuff: safety halt recorded on disk after a retry", "file", SafetyHaltFilePath(r.dataDir))
	}
	if r.failed = err != nil; r.failed {
		return err
	}
	return r.putRight() // the file can be an earlier one
}

// putRight is putHaltFileRight until the evidence is in the stores. Caller must hold r.mu.
func (r *haltRecord) putRight() error {
	if r.right {
		return nil
	}
	if err := r.putHaltFileRight(); err != nil {
		return fmt.Errorf("%w: %w", errHaltFileText, err)
	}
	r.right = r.stands
	return nil
}

// writeHalt writes the evidence, then the halt file: before it returns with now, otherwise in
// a goroutine. What fails is tried again until it succeeds, for the last time when the service
// stops: until then only this process knows that the node must stay halted.
func (s *Service) writeHalt(r *haltRecord, now bool) {
	if r == nil {
		return
	}
	if r.raw != nil {
		s.haltUnwritten.Store(r)
	} else if !s.haltUnwritten.CompareAndSwap(nil, r) {
		return // the one with the evidence writes the file too
	}
	if now && s.writeHaltAgain() {
		return
	}
	every := haltFileRetry
	go func() {
		for wait := now; ; wait = true {
			if wait {
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(every):
				}
			}
			if s.writeHaltAgain() {
				return
			}
		}
	}()
}

// fileMeanwhile writes the halt file if the write of the evidence is not done after wait, and
// again after each every until it succeeds.
func (r *haltRecord) fileMeanwhile(done <-chan struct{}, wait, every time.Duration) {
	for ; ; wait = every {
		select {
		case <-done:
			return
		case <-time.After(wait):
		}
		err := r.file()
		log.Error("hotstuff: the write of the evidence of the found fork takes long, the halt file is written before it", "err", err)
		if err == nil || errors.Is(err, errNoHaltDataDir) {
			return
		}
	}
}

// writeHaltAgain writes what is not on disk yet of a halt, and reports whether nothing is left
// to write. The file is written also when the evidence cannot be, or takes too long.
func (s *Service) writeHaltAgain() bool {
	kinds := s.writeKindsAgain()
	s.haltMu.Lock()
	defer s.haltMu.Unlock()
	r := s.haltUnwritten.Load()
	if r == nil {
		return kinds
	}
	if !r.kept {
		done := make(chan struct{})
		go r.fileMeanwhile(done, haltFileWait, haltFileRetry)
		whole, err := r.keep()
		close(done)
		if r.kept = err == nil; err != nil {
			log.Error("hotstuff: the evidence of the found fork is NOT in the stores, it is tried again", "err", err)
		} else if r.raw != nil {
			r.stand()
			if ce := s.consensusEngine(); ce != nil && whole {
				ce.forkKept.Store(true)
			}
		}
	}
	err := r.file()
	if errors.Is(err, errHaltFileText) {
		if r.kept {
			s.haltOnDisk.Store(r)
		}
		log.Error("hotstuff: the halt file is there, but what it says of the evidence could not be put right; it halts all the same", "inTheStores", r.kept, "err", err)
	} else if err != nil {
		log.Error("hotstuff: safety halt NOT recorded on disk: only this process knows that it must stay halted, "+
			"do not restart it", "err", err)
	}
	s.cleanRecordSoon() // the engine has let go of the other chain by then
	r.tried.Store(true)
	return r.kept && (err == nil || errors.Is(err, errNoHaltDataDir)) && s.haltUnwritten.CompareAndSwap(r, nil) && kinds
}

// kindHalt is a halt of another kind than commits on two chains, still to be written.
type kindHalt struct{ dataDir, evidence, meaning string }

// write puts the halt into the file. The meaning comes last: a file that has it has all of
// the halt.
func (k kindHalt) write() error {
	haltFileMu.Lock()
	defer haltFileMu.Unlock()
	return writeHaltFile(k.dataDir, fmt.Sprintf("time: %s\n%s\n%s", time.Now().UTC().Format(time.RFC3339), k.evidence, k.meaning), k.meaning)
}

// recordHalt reports whether the halt is in the file now. What fails is tried again.
func (s *Service) recordHalt(k kindHalt) bool {
	s.kindMu.Lock()
	defer s.kindMu.Unlock()
	s.kindsUnwritten.Add(1) // until it is in the file
	err := k.write()
	if err == nil {
		s.kindsUnwritten.Add(-1)
		return true
	}
	log.Error("hotstuff: safety halt NOT recorded on disk: only this process knows that it must stay halted, "+
		"do not restart it", "err", err)
	if errors.Is(err, errNoHaltDataDir) ||
		slices.ContainsFunc(s.kindHalts, func(u kindHalt) bool { return u.meaning == k.meaning }) {
		s.kindsUnwritten.Add(-1)
		return false
	}
	if s.kindHalts = append(s.kindHalts, k); len(s.kindHalts) > 1 {
		return false // the retries go on already
	}
	every := haltFileRetry
	go func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(every):
			}
			if s.writeKindsAgain() {
				return
			}
		}
	}()
	return false
}

// writeKindsAgain writes the halts of recordHalt that are not on disk yet, and reports
// whether none is left to write.
func (s *Service) writeKindsAgain() bool {
	s.kindMu.Lock()
	defer s.kindMu.Unlock()
	var left []kindHalt
	for _, k := range s.kindHalts {
		if err := k.write(); err != nil {
			log.Error("hotstuff: safety halt still NOT recorded on disk", "err", err)
			left = append(left, k)
			continue
		}
		s.kindsUnwritten.Add(-1)
		log.Warn("hotstuff: safety halt recorded on disk after a retry", "file", SafetyHaltFilePath(k.dataDir))
	}
	s.kindHalts = left
	return len(left) == 0
}

// restoreSafetyHalt halts the node when dataDir holds the halt file, or when
// its presence cannot be determined (treated as present).
func (s *Service) restoreSafetyHalt(dataDir string) {
	if dataDir == "" {
		return
	}
	path := SafetyHaltFilePath(dataDir)
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	body, rerr := os.ReadFile(path)
	s.haltBody = body
	s.safetyHalted.Store(true)
	metricSafetyHalted.Set(1)
	s.conflictRecorded.Store(rerr != nil || bytes.Contains(body, []byte(forkHaltMark)))
	if ce := s.consensusEngine(); ce != nil {
		ce.takeHaltLinks(string(body))
	}
	log.Error("hotstuff: STARTING HALTED -- an earlier run met a conflicting commit, a message with this key's signature that is not in the record, or a committed block that its own execution refused. This node neither votes nor "+
		"produces, and it answers no view report request. The file names the kind of halt and says what is on disk. "+SafetyHaltAction,
		"file", path, "err", errors.Join(err, rerr), "evidence", string(body[:min(len(body), maxHaltFileLogged)]))
}
