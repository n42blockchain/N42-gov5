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
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// evidenceDB refuses the next writes of the evidence.
type evidenceDB struct {
	kv.RwDB
	fails atomic.Int32
}

type evidenceTx struct {
	kv.RwTx
	db *evidenceDB
}

func (d *evidenceDB) Update(ctx context.Context, f func(tx kv.RwTx) error) error {
	return d.RwDB.Update(ctx, func(tx kv.RwTx) error { return f(evidenceTx{tx, d}) })
}

func (tx evidenceTx) Put(table string, k, v []byte) error {
	if bytes.Equal(k, forkEvidenceKey) && tx.db.fails.Add(-1) >= 0 {
		return errors.New("no space")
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

func (m *ffMember) moveHaltFile() {
	m.t.Helper()
	path := SafetyHaltFilePath(m.haltDir)
	if err := os.Rename(path, path+".moved"); err != nil {
		m.t.Fatal(err)
	}
}

// A kill after each step of a halt: in memory, the evidence in the stores, the halt file. The
// next start is halted, and so is the one after it without the file. Only where nothing had
// been written does it need the header of the other block for that.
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
			m.stop(false)
			if step == "file without the evidence" {
				m.headers(m.k)
			}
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
		} else if m.evidence() != nil {
			t.Fatal("the write did not fail")
		}
		m.stop(false)
		m.moveHaltFile()
		m.start() // k's header is not stored
		m.haltedBy(m.k.Hash(), m.chain[4].Hash())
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
