// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/testlog"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// evidenceDB refuses the next writes of the evidence, or lets them hang until hang is closed.
type evidenceDB struct {
	kv.RwDB
	fails atomic.Int32
	hang  chan struct{}
	hangs atomic.Bool
	reads atomic.Int32 // so many reads of the key fail
}

type evidenceReadTx struct {
	kv.Tx
	db *evidenceDB
}

func (d *evidenceDB) View(ctx context.Context, f func(tx kv.Tx) error) error {
	return d.RwDB.View(ctx, func(tx kv.Tx) error { return f(evidenceReadTx{tx, d}) })
}

func (tx evidenceReadTx) Has(table string, k []byte) (bool, error) {
	if bytes.Equal(k, forkEvidenceKey) && tx.db.reads.Add(-1) >= 0 {
		return false, errors.New("no reader left")
	}
	return tx.Tx.Has(table, k)
}

var errHangs = errors.New("cut off")

type evidenceTx struct {
	kv.RwTx
	db *evidenceDB
}

func (d *evidenceDB) Update(ctx context.Context, f func(tx kv.RwTx) error) error {
	err := d.RwDB.Update(ctx, func(tx kv.RwTx) error { return f(evidenceTx{tx, d}) })
	if errors.Is(err, errHangs) {
		<-d.hang // the transaction is given back, so that others can write
	}
	return err
}

func (tx evidenceTx) Put(table string, k, v []byte) error {
	if bytes.Equal(k, forkEvidenceKey) && tx.db.fails.Add(-1) >= 0 {
		return errors.New("no space")
	}
	if bytes.Equal(k, forkEvidenceKey) && tx.db.hangs.Load() {
		return errHangs
	}
	return tx.RwTx.Put(table, k, v)
}

// evidence is the key's value in chaindata, nil if there is none.
func (m *ffMember) evidence() (v []byte) {
	m.t.Helper()
	if err := m.db.View(context.Background(), func(tx kv.Tx) error {
		b, err := tx.GetOne(modules.HotStuffState, forkEvidenceKey)
		v = slices.Clone(b)
		return err
	}); err != nil {
		m.t.Fatal(err)
	}
	return v
}

// haltedBy checks that the member is halted and silent, and that the key, with both
// certificates, and the halt file name the same two blocks.
func (m *ffMember) haltedBy(a, b types.Hash) {
	m.t.Helper()
	file := m.haltFile()
	m.fileNames(file, a, b)
	certs, text, err := decodeForkEvidence(m.evidence())
	if err != nil || !m.s.SafetyHalted() || m.report() || m.net.count() != 0 {
		m.t.Fatalf("halted %v, sent %v, evidence: %v", m.s.SafetyHalted(), m.net.sent, err)
	}
	for _, h := range []types.Hash{a, b} {
		if !strings.Contains(file, h.Hex()) || !strings.Contains(text, h.Hex()) {
			m.t.Fatalf("block %s is not named\nfile %q\nevidence %q", h.Hex(), file, text)
		}
		i := slices.IndexFunc(certs, func(qc QuorumCertificate) bool { return qc.BlockHash == h })
		if i < 0 {
			m.t.Fatalf("no certificate for %s", h.Hex())
		}
		if err := m.e.verifyQCAnyDomainWithSet(&certs[i], m.setup.vs); err != nil {
			m.t.Fatalf("the certificate for %s: %v", h.Hex(), err)
		}
	}
}

// fileNames checks that the file has a line for the certificate of each of the two blocks.
func (m *ffMember) fileNames(file string, a, b types.Hash) {
	m.t.Helper()
	for _, h := range []types.Hash{a, b} {
		if !regexp.MustCompile(`(?m)^certificate: block ` + h.Hex() + ` view [1-9][0-9]*, (a CommitQC|of the first round)$`).MatchString(file) {
			m.t.Fatalf("no line for the certificate of %s in %q", h.Hex(), file)
		}
	}
}

func (m *ffMember) moveHaltFile() {
	m.t.Helper()
	path := SafetyHaltFilePath(m.haltDir)
	if err := os.Rename(path, path+".moved"); err != nil {
		m.t.Fatal(err)
	}
}

// A kill after each step of a halt: in memory, the evidence in the stores, the halt file. The
// next start is halted, and so is the one after it without the file. Only where nothing had
// been written does it need the header of the other block for that: a file without the evidence
// in the stores brings it there at the start.
func TestKillAfterEachStepOfAHalt(t *testing.T) {
	for _, step := range []string{"memory", "one store", "evidence", "file", "file without the evidence"} {
		t.Run(step, func(t *testing.T) {
			m := newFFMember(t, step == "one store", 26)
			db := &evidenceDB{RwDB: m.db}
			m.db = db
			k, own := m.k.Hash(), m.chain[4].Hash()
			dir := m.haltDir
			if step == "memory" || step == "one store" || step == "evidence" {
				m.haltDir = filepath.Join(dir, "later") // the file cannot be written
			}
			if step == "memory" || step == "one store" || step == "file without the evidence" {
				db.fails.Store(1 << 20)
			}
			m.record(26, m.commits[4])
			m.start()
			m.decide(26, k, m.kQC)
			m.wait("the header is asked for", func() bool { return m.asked(k) })
			m.s.NotifyCommittedHeader(m.k)
			if !m.s.SafetyHalted() {
				t.Fatal("not halted")
			}
			file := m.haltFile()
			if has := m.evidence() != nil; (file != "") != (m.haltDir == dir) || has != (step == "evidence" || step == "file") {
				t.Fatalf("file %q, evidence %v", file, has)
			}
			if !m.s.tryCleanRecord() { // whoever writes the record before the evidence
				t.Fatal("the record is not written")
			}
			m.stop(true)

			db.fails.Store(0)
			if m.haltDir != dir {
				if err := os.Mkdir(m.haltDir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if step == "memory" {
				m.headers(m.k)
			}
			m.start()
			if body := m.haltFile(); !m.s.SafetyHalted() || !strings.Contains(body, k.Hex()) || !strings.Contains(body, own.Hex()) {
				t.Fatalf("halted %v, file %q", m.s.SafetyHalted(), body)
			}
			if m.evidence() == nil {
				t.Fatal("the start wrote no evidence")
			}
			m.stop(false)
			m.moveHaltFile()
			m.start()
			defer m.stop(false)
			m.haltedBy(k, own)
			m.goOn(m.chain[5], true)
			time.Sleep(200 * time.Millisecond)
			m.haltedBy(k, own)
		})
	}
}

// The first write of the evidence fails: the file is written all the same, the evidence after
// a retry, or at the latest when the service stops.
func TestForkEvidenceIsWrittenAgain(t *testing.T) {
	defer func(d time.Duration) { haltFileRetry = d }(haltFileRetry)
	for _, retry := range []time.Duration{20 * time.Millisecond, time.Hour} {
		haltFileRetry = retry
		m := newFFMember(t, false, 26)
		db := &evidenceDB{RwDB: m.db}
		db.fails.Store(1)
		m.db = db
		m.record(26, m.commits[4])
		m.start()
		m.decide(26, m.k.Hash(), m.kQC)
		m.wait("the header is asked for", func() bool { return m.asked(m.k.Hash()) })
		m.s.NotifyCommittedHeader(m.k)
		if !m.s.SafetyHalted() || m.haltFile() == "" {
			t.Fatalf("halted %v, file %q", m.s.SafetyHalted(), m.haltFile())
		}
		if retry < time.Hour {
			m.wait("the evidence", func() bool { return m.evidence() != nil })
			m.wait("the text of the file", func() bool { return strings.Contains(m.haltFile(), haltStays) })
		} else if m.evidence() != nil || !strings.Contains(m.haltFile(), haltPending) {
			t.Fatalf("the write did not fail, or the file does not say so: %q", m.haltFile())
		}
		m.stop(false)
		if body := m.haltFile(); !strings.Contains(body, haltStays) || strings.Contains(body, haltPending) {
			t.Fatalf("the text was not put right: %q", body)
		}
		m.fileNames(m.haltFile(), m.k.Hash(), m.chain[4].Hash())
		m.moveHaltFile()
		m.start() // k's header is not stored
		m.haltedBy(m.k.Hash(), m.chain[4].Hash())
		m.stop(false)
	}
}

// The write of the evidence hangs: the file is written before it, and says so. After a kill the
// start is halted by the file alone, which names both certificates.
func TestHaltFileWhileTheEvidenceHangs(t *testing.T) {
	defer func(d time.Duration) { haltFileWait = d }(haltFileWait)
	haltFileWait = 20 * time.Millisecond
	m := newFFMember(t, false, 26)
	inner := m.db
	db := &evidenceDB{RwDB: inner, hang: make(chan struct{})}
	defer close(db.hang)
	db.hangs.Store(true)
	m.db = db
	m.record(26, m.commits[4])
	m.start()
	k, own := m.k.Hash(), m.chain[4].Hash()
	m.decide(26, k, m.kQC)
	m.wait("the header is asked for", func() bool { return m.asked(k) })
	m.s.NotifyCommittedHeader(m.k)
	read := func() string {
		body, _ := os.ReadFile(SafetyHaltFilePath(m.haltDir))
		return string(body)
	}
	m.wait("the file", func() bool { return strings.HasSuffix(read(), "\n") && strings.Contains(read(), haltPending) })
	m.fileNames(read(), k, own)
	if m.evidence() != nil || !m.s.SafetyHalted() {
		t.Fatalf("evidence %x, halted %v", m.evidence(), m.s.SafetyHalted())
	}
	m.stop(true)

	m.db = inner
	m.start()
	defer m.stop(false)
	file := m.haltFile()
	m.fileNames(file, k, own)
	if !m.s.SafetyHalted() || m.report() || m.net.count() != 0 {
		t.Fatalf("halted %v, sent %v", m.s.SafetyHalted(), m.net.sent)
	}
	if m.evidence() == nil || strings.Contains(file, haltPending) || !strings.Contains(file, haltStays) {
		t.Fatalf("evidence %x, file %q", m.evidence(), file)
	}
}

// The evidence hangs and the file cannot be written either at first: it is tried again while the
// evidence still hangs. An orderly stop has the file before it returns, and waits for the
// evidence.
func TestHaltFileIsTriedAgainWhileTheEvidenceHangs(t *testing.T) {
	defer func(wait, retry time.Duration) { haltFileWait, haltFileRetry = wait, retry }(haltFileWait, haltFileRetry)
	haltFileWait, haltFileRetry = 20*time.Millisecond, 20*time.Millisecond
	m := newFFMember(t, false, 26)
	db := &evidenceDB{RwDB: m.db, hang: make(chan struct{})}
	db.hangs.Store(true)
	m.db = db
	m.haltDir = filepath.Join(m.haltDir, "later")
	m.record(26, m.commits[4])
	m.start()
	m.decide(26, m.k.Hash(), m.kQC)
	m.wait("the header is asked for", func() bool { return m.asked(m.k.Hash()) })
	m.s.NotifyCommittedHeader(m.k)
	time.Sleep(100 * time.Millisecond) // more than one try
	if err := os.Mkdir(m.haltDir, 0o700); err != nil {
		t.Fatal(err)
	}
	m.wait("the file", func() bool { _, err := os.Stat(SafetyHaltFilePath(m.haltDir)); return err == nil })
	if m.evidence() != nil {
		t.Fatal("the evidence does not hang")
	}
	stopped := make(chan struct{})
	go func() { m.s.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("the stop did not wait for the evidence")
	case <-time.After(200 * time.Millisecond):
	}
	db.hangs.Store(false)
	close(db.hang)
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("the stop hangs")
	}
	if body := m.haltFile(); m.evidence() == nil || !strings.Contains(body, haltStays) || strings.Contains(body, haltPending) {
		t.Fatalf("evidence %x, file %q", m.evidence(), body)
	}
}

// A kill between the evidence and the text of the file: the start puts the text right and leaves
// the rest of the file. A text without the sentence is not touched, and any text halts.
func TestHaltFileTextIsPutRightByAStart(t *testing.T) {
	m := newFFMember(t, false, 26)
	m.record(26, m.commits[4])
	raw, err := encodeForkEvidence([]QuorumCertificate{m.kQC, m.commits[4]}, "text\n"+haltStays)
	if err != nil {
		t.Fatal(err)
	}
	m.update(func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, forkEvidenceKey, raw) })
	path := SafetyHaltFilePath(m.haltDir)
	for body, want := range map[string]string{
		"first\n" + haltPending + "last\n": "first\n" + haltStays + "last\n",
		"another text\n":                   "another text\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".new", []byte("cut off"), 0o600); err != nil { // by a kill
			t.Fatal(err)
		}
		m.start()
		if got := m.haltFile(); got != want || !m.s.SafetyHalted() {
			t.Fatalf("halted %v, file %q, want %q", m.s.SafetyHalted(), got, want)
		}
		m.stop(false)
	}
}

// The key alone halts, also when it cannot be read. It is left as it is.
func TestUnreadableForkEvidenceIsAHalt(t *testing.T) {
	m := newFFMember(t, false, 26)
	good, err := encodeForkEvidence([]QuorumCertificate{m.kQC, m.commits[4]}, "text")
	if err != nil {
		t.Fatal(err)
	}
	if certs, text, err := decodeForkEvidence(good); err != nil || len(certs) != 2 || text != "text" || certs[0].BlockHash != m.k.Hash() {
		t.Fatalf("read back: %d certificates, %q, %v", len(certs), text, err)
	}
	for i, bad := range [][]byte{{1}, {9, 9, 9}, good[:len(good)-1], append(slices.Clone(good), 0), append([]byte{2}, good[1:]...)} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			m := newFFMember(t, i%2 == 1, 26)
			m.record(26, m.commits[4])
			m.update(func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, forkEvidenceKey, bad) })
			for range 2 {
				m.start()
				if body := m.haltFile(); !m.s.SafetyHalted() || m.report() || !strings.Contains(body, "it cannot be read") || !strings.Contains(body, haltStays) {
					t.Fatalf("halted %v, file %q", m.s.SafetyHalted(), body)
				}
				m.stop(false)
				m.moveHaltFile()
				if got := m.evidence(); !bytes.Equal(got, bad) {
					t.Fatalf("the evidence was changed to %x", got)
				}
			}
		})
	}
}

// The evidence cannot be written, the file has it on a line, and the process is killed. A start
// with the whole line writes the key, so the member stays halted without the file. A line that
// is damaged, cut off, there twice, missing, or whose certificate does not verify is an error in
// the log: the file halts, it is not changed, and nothing is written.
func TestEvidenceFromTheHaltFile(t *testing.T) {
	for _, name := range []string{"whole", "one digit", "cut off", "no line end", "twice", "missing", "not verified"} {
		t.Run(name, func(t *testing.T) {
			m := newFFMember(t, false, 26)
			m.record(26, m.commits[4])
			certs := []QuorumCertificate{m.kQC.Clone(), m.commits[4]}
			if name == "not verified" {
				certs[0].View++
			}
			raw, err := encodeForkEvidence(certs, "text\n"+haltStays)
			if err != nil {
				t.Fatal(err)
			}
			line := evidenceFileLine(raw)
			half := len(line) / 2
			switch name {
			case "one digit":
				line = line[:half] + map[bool]string{true: "1", false: "0"}[line[half] == '0'] + line[half+1:]
			case "cut off":
				line = line[:half]
			case "no line end":
				line = strings.TrimSuffix(line, "\n")
			case "twice":
				line += line
			case "missing":
				line = ""
			}
			body := "first\n" + haltPending + "last\n" + line
			if err := os.WriteFile(SafetyHaltFilePath(m.haltDir), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			said := testlog.Lines(t, "the evidence in the halt file cannot be used", m.start)
			if !m.s.SafetyHalted() || m.report() {
				t.Fatal("not halted")
			}
			whole := name == "whole"
			want, lines := body, 1
			if whole {
				want, lines = strings.Replace(body, haltPending, haltStays, 1), 0
			}
			if got := m.haltFile(); got != want || len(said) != lines {
				t.Fatalf("file %q, the log says %q", got, said)
			}
			if got := m.evidence(); whole && !bytes.Equal(got, raw) || !whole && got != nil {
				t.Fatalf("evidence %x", got)
			}
			m.stop(false)
			m.moveHaltFile()
			m.start()
			defer m.stop(false)
			if m.s.SafetyHalted() != whole {
				t.Fatalf("without the file: halted %v", m.s.SafetyHalted())
			}
		})
	}
}

// A certificate in a store that does not verify halts like one that cannot be decoded. It is
// left as it is and not taken for the evidence of a fork.
func TestUnverifiedEvidenceIsAHalt(t *testing.T) {
	m := newFFMember(t, false, 26)
	m.record(26, m.commits[4])
	wrong := m.kQC.Clone()
	wrong.View++
	raw, err := encodeForkEvidence([]QuorumCertificate{wrong, m.commits[4]}, "text")
	if err != nil {
		t.Fatal(err)
	}
	m.update(func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, forkEvidenceKey, raw) })
	m.start()
	defer m.stop(false)
	if !m.s.SafetyHalted() || m.e.forkKept.Load() || !strings.Contains(m.haltFile(), "does not verify") || !bytes.Equal(m.evidence(), raw) {
		t.Fatalf("halted %v, kept commits may go %v, file %q", m.s.SafetyHalted(), m.e.forkKept.Load(), m.haltFile())
	}
}

// A read of the key that fails is no evidence: the start ends with an error and writes no halt
// file, whether there is a key or not. The next start finds what is there.
func TestFailedReadOfTheEvidenceRefusesTheStart(t *testing.T) {
	for _, forked := range []bool{false, true} {
		m := newFFMember(t, false, 26)
		db := &evidenceDB{RwDB: m.db}
		m.db = db
		m.record(26, m.commits[4])
		if forked {
			raw, err := encodeForkEvidence([]QuorumCertificate{m.kQC, m.commits[4]}, "text\n"+haltStays)
			if err != nil {
				t.Fatal(err)
			}
			m.update(func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, forkEvidenceKey, raw) })
		}
		db.reads.Store(1)
		if err := m.tryStart(); err == nil || !strings.Contains(err.Error(), "no reader left") {
			t.Fatalf("Start: %v", err)
		}
		m.s.cancel()
		if _, err := os.Stat(SafetyHaltFilePath(m.haltDir)); !errors.Is(err, os.ErrNotExist) || m.s.SafetyHalted() {
			t.Fatalf("halt file: %v, halted %v", err, m.s.SafetyHalted())
		}
		m.start()
		if m.s.SafetyHalted() != forked || (m.haltFile() != "") != forked {
			t.Fatalf("evidence %v: halted %v, file %q", forked, m.s.SafetyHalted(), m.haltFile())
		}
		m.stop(false)
	}
}

// Only one certificate is at hand when a fork is found: the evidence has that one, the log says
// so and the kept commits stay. When the other one comes, evidence with both takes its place, and
// nothing after that does. Evidence with one is not replaced by one that lacks it.
func TestEvidenceWithOneCertificateIsCompleted(t *testing.T) {
	m := newFFMember(t, false, 26)
	m.record(26, m.commits[4])
	m.start()
	other := types.Hash{0xD7}
	lines := testlog.Lines(t, "not both certificates of the found fork are at hand", func() {
		m.e.mu.Lock()
		m.e.ch.fork.pair = [2]namedCert{{m.chain[4].Hash(), m.commits[4].View}, {hash: other}}
		m.e.ch.fork.said = "source: a test"
		m.e.noteForkedCommit(m.chain[4].Hash(), 4, other, other)
		m.e.mu.Unlock()
		_ = m.haltFile()
	})
	certs, _, err := decodeForkEvidence(m.evidence())
	if err != nil || len(certs) != 1 || len(lines) != 1 || m.e.forkKept.Load() {
		t.Fatalf("%d certificates, %v; the log says %q; the kept commits may go %v", len(certs), err, lines, m.e.forkKept.Load())
	}
	if !strings.Contains(m.haltFile(), "certificate: block "+other.Hex()+", not at hand") {
		t.Fatalf("file %q", m.haltFile())
	}
	m.take(33, types.Hash{0xD8}) // of neither block
	time.Sleep(100 * time.Millisecond)
	if certs, _, _ = decodeForkEvidence(m.evidence()); len(certs) != 1 {
		t.Fatalf("%d certificates", len(certs))
	}
	m.stop(false)
	m.start() // the other one can come after a restart as well
	if certs, _, _ = decodeForkEvidence(m.evidence()); len(certs) != 1 || !m.s.SafetyHalted() || m.e.forkKept.Load() {
		t.Fatalf("after a restart: %d certificates, halted %v", len(certs), m.s.SafetyHalted())
	}
	m.take(34, other)
	m.wait("the evidence is whole", func() bool { c, _, err := decodeForkEvidence(m.evidence()); return err == nil && wholeEvidence(c) })
	m.wait("the kept commits may go", m.e.forkKept.Load)
	whole := m.evidence()
	m.take(35, types.Hash{0xD9})
	time.Sleep(100 * time.Millisecond)
	m.stop(false)
	if !bytes.Equal(whole, m.evidence()) {
		t.Fatal("the whole evidence was replaced")
	}

	put := func(certs ...QuorumCertificate) []byte {
		raw, err := encodeForkEvidence(certs, "text")
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	one, a, b := m.kQC, m.commits[4], m.commits[5]
	for _, tc := range []struct {
		certs    []QuorumCertificate
		replaces bool
	}{{[]QuorumCertificate{a, b}, false}, {[]QuorumCertificate{one}, false}, {[]QuorumCertificate{one, a}, true}} {
		old, raw := put(one), put(tc.certs...)
		m.update(func(tx kv.RwTx) error { return tx.Put(modules.HotStuffState, forkEvidenceKey, old) })
		if whole, err := (&haltRecord{certs: tc.certs, raw: raw, stores: []kv.RwDB{m.db}}).keep(); err != nil || whole != tc.replaces {
			t.Fatalf("whole %v, %v", whole, err)
		}
		if want := map[bool][]byte{true: raw, false: old}[tc.replaces]; !bytes.Equal(m.evidence(), want) {
			t.Fatalf("%d certificates: replaced %v", len(tc.certs), !tc.replaces)
		}
	}
}

// A commit and a certificate of the first round of the same view for another block, which
// never came. Both are in the evidence, and the start halts without the file.
func TestTwoCertificatesOfOneViewWithoutTheFile(t *testing.T) {
	for _, separate := range []bool{false, true} {
		m := newFFMember(t, separate, 26)
		m.record(26, m.commits[4])
		m.start()
		lock, commit := types.Hash{0xB7}, m.chain[5].Hash()
		m.adopt(27, lock)
		m.take(27, commit)
		_, _, _ = m.e.WaitsForCommit()
		if !m.s.SafetyHalted() {
			t.Fatal("not halted")
		}
		if body := m.haltFile(); !strings.Contains(body, "two certificates of one view") {
			t.Fatalf("file %q", body)
		}
		m.stop(false)
		m.moveHaltFile()
		m.start()
		m.haltedBy(commit, lock)
		m.stop(false)
	}
}
