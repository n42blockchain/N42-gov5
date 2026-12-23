// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// testdata/v14_withheld_certificate_3.json is the cross-client vector file
// "n42-withheld-certificate-3" (ruling 52).

package hotstuff

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
)

const withheldSHA256 = "f349c9a6fb4cca7d286fe9fe1ff282c1044ff95ebfa46a9f0458996ce37a368d"

type whBlock struct {
	View  ViewNumber `json:"view"`
	Block string     `json:"block"`
}

type whTimeout struct {
	Of   int        `json:"timeout_of"`
	View ViewNumber `json:"view"`
	High ViewNumber `json:"high_qc_view"`
}

type whAnswer struct {
	View  ViewNumber   `json:"view"`
	Times int          `json:"times"`
	High  []ViewNumber `json:"high_qc_view_one_of"`
}

type whVector struct {
	Name   string `json:"name"`
	Record struct {
		View       ViewNumber `json:"view"`
		LastCommit ViewNumber `json:"last_commit_vote"`
		Lock       *whBlock   `json:"lock"`
		HasBlocks  []string   `json:"has_blocks"`
		Highest    whBlock    `json:"highest"`
		Timeout    *struct {
			View   ViewNumber `json:"view"`
			HighQC whBlock    `json:"high_qc"`
		} `json:"timeout"`
		Floor    ViewNumber `json:"floor"`
		Abstains bool       `json:"abstains"`
	} `json:"member_0_record"`
	AfterStart struct {
		Timeouts []ViewNumber `json:"sends_timeouts_for"`
		High     ViewNumber   `json:"high_qc_view"`
	} `json:"member_0_after_start"`
	Gets     []whTimeout   `json:"member_0_gets"`
	ThenGets []whTimeout   `json:"then_member_0_gets"`
	Sends    *whAnswer     `json:"member_0_sends_timeout"`
	Member2  [][]whTimeout `json:"member_2_gets"`
	Forms    struct {
		View   ViewNumber `json:"view"`
		Enters ViewNumber `json:"enters"`
	} `json:"member_2_forms_timeout_certificate"`
}

// whNet is the setup of the file: four members, member 0 restarted from a
// record, blocks named as there.
type whNet struct{ *lostNet }

func (n whNet) hash(name string) types.Hash { return types.Hash{0x52, name[0]} }

func (n whNet) qc(b whBlock) QuorumCertificate {
	return p1VoteQC(n.t, n.setup, p1TestIdentity, b.View, n.hash(b.Block))
}

func (n whNet) highQC(view ViewNumber) QuorumCertificate {
	if view == 0 {
		return GenesisQC()
	}
	return n.qc(whBlock{view, "P"})
}

func (n whNet) startMember0(v *whVector) *ConsensusEngine {
	n.t.Helper()
	r, highest := v.Record, n.qc(v.Record.Highest)
	st := &ConsensusState{View: r.View, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), EntryQC: &highest,
		VoteFloor: r.Floor, VoteFloorPending: r.Abstains}
	if r.Lock != nil {
		st.LockedQC = n.qc(*r.Lock)
		st.LastVotedView, st.LastVotedHash = r.Lock.View, n.hash(r.Lock.Block)
		st.LastCommitVotedView, st.LastCommitVotedHash = r.LastCommit, n.hash(r.Lock.Block)
	}
	if r.Timeout != nil {
		tc := p1TC(n.t, n.setup, r.Timeout.View, n.qc(r.Timeout.HighQC))
		st.EntryTC = &tc
	}
	db := memdb.NewTestDB(n.t)
	if err := db.Update(context.Background(), func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
		n.t.Fatal(err)
	}
	if err := n.start(0, db, nil); err != nil {
		n.t.Fatal(err)
	}
	e := n.engines[0]
	for _, b := range r.HasBlocks {
		e.MarkImportedOnRecovery(n.hash(b), types.Hash{})
	}
	if got := e.CurrentView(); got != r.View {
		n.t.Fatalf("started in view %d, want %d", got, r.View)
	}
	return e
}

// timeouts are the Timeouts member i sent; none may carry a withheld TC.
func (n whNet) timeouts(i int) (out []*TimeoutMessage, fetched []types.Hash) {
	for _, o := range drainOutputs(n.outs[i]) {
		if o.Type == OutputExecuteBlock && o.View == 0 {
			fetched = append(fetched, o.Hash)
		}
		if o.Message == nil {
			continue
		}
		if tm, ok := o.Message.Payload.(*TimeoutMessage); ok {
			out = append(out, tm)
		}
	}
	return out, fetched
}

func (n whNet) give(i int, in []whTimeout) {
	n.t.Helper()
	for _, x := range in {
		if err := am38Deliver(n.t, n.engines[i], am38Timeout(n.setup, n.engines[i], x.View, x.Of, n.highQC(x.High))); err != nil {
			n.t.Fatal(err)
		}
	}
}

func (n whNet) sendTimeout(e *ConsensusEngine) {
	n.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.sendTimeout(e.roundState.CurrentView(), "test"); err != nil {
		n.t.Fatal(err)
	}
}

func TestV14WithheldCertificateVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/v14_withheld_certificate_3.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != withheldSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, withheldSHA256)
	}
	var file struct {
		Schema  string     `json:"schema"`
		Vectors []whVector `json:"vectors"`
		Without []whVector `json:"without_an_answer"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if file.Schema != "n42-withheld-certificate-3" || len(file.Vectors) != 2 || len(file.Without) != 4 {
		t.Fatalf("schema %q, %d and %d vectors", file.Schema, len(file.Vectors), len(file.Without))
	}

	silent := func(t *testing.T, e *ConsensusEngine, asked ViewNumber) {
		t.Helper()
		if _, err := e.BuildViewReport(types.Hash{1}); !errors.Is(err, ErrViewReportWithheld) {
			t.Fatalf("a view report while a certificate is withheld: %v", err)
		}
		if body, err := e.BuildViewCert(asked); err != nil || body != nil {
			t.Fatalf("a withheld certificate was served: %x, %v", body, err)
		}
	}
	check := func(t *testing.T, sent []*TimeoutMessage, want *whAnswer) *TimeoutMessage {
		t.Helper()
		if len(sent) != want.Times {
			t.Fatalf("%d Timeouts sent, want %d", len(sent), want.Times)
		}
		if tm := sent[0]; tm.View != want.View || !slices.Contains(want.High, tm.HighQC.View) || tm.HighTC != nil {
			t.Fatalf("sent %+v, want view %d, high QC of %v, no TC", tm, want.View, want.High)
		}
		return sent[0]
	}

	for i := range file.Vectors {
		v := &file.Vectors[i]
		t.Run(v.Name, func(t *testing.T) {
			n := whNet{newLostNet(t)}
			n.t = t
			e := n.startMember0(v)
			silent(t, e, 1)
			n.sendTimeout(e)
			own, fetched := n.timeouts(0)
			if len(own) != len(v.AfterStart.Timeouts) || own[0].View != v.AfterStart.Timeouts[0] ||
				own[0].HighQC.View != v.AfterStart.High || own[0].HighTC != nil {
				t.Fatalf("after the start: %d Timeouts, first %+v", len(own), own[0])
			}
			missing := n.hash(v.Record.Highest.Block)
			if !slices.Contains(fetched, missing) {
				t.Fatal("the missing block was not asked for")
			}
			n.give(0, v.Gets)
			sent, _ := n.timeouts(0)
			answer := check(t, sent, v.Sends)
			silent(t, e, 26) // the lock is PrepareQC(25) now

			// Asked again after a timeout interval it signs the same again.
			e.mu.Lock()
			e.pacemaker.baseTimeout = 0
			e.mu.Unlock()
			n.give(0, v.Gets[:1])
			sent, _ = n.timeouts(0)
			if again := check(t, sent, v.Sends); string(again.Signature) != string(answer.Signature) {
				t.Fatal("another signature for the same view")
			}

			for _, order := range v.Member2 {
				m := whNet{newLostNet(t)}
				m.t = t
				qc := m.highQC(v.Forms.View - 1)
				if err := m.engines[2].AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: qc.View, QC: &qc}); err != nil {
					t.Fatal(err)
				}
				if got := m.engines[2].CurrentView(); got != v.Forms.View {
					t.Fatalf("member 2 in view %d", got)
				}
				m.give(2, order)
				if got := m.engines[2].CurrentView(); got != v.Forms.Enters {
					t.Fatalf("member 2 in view %d after %v, want %d", got, order, v.Forms.Enters)
				}
			}

			// The block arrives: the certificate is let go and reported.
			if err := e.ProcessEvent(ConsensusEvent{Type: EventBlockImported, Hash: missing}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.BuildViewReport(types.Hash{1}); err != nil {
				t.Fatalf("no view report with the block here: %v", err)
			}
			if body, err := e.BuildViewCert(1); err != nil || body == nil {
				t.Fatalf("the certificate is not served with its block here: %v", err)
			}
			n.timeouts(0)
			n.give(0, v.Gets[:1])
			if sent, _ := n.timeouts(0); len(sent) != 0 {
				t.Fatal("a late Timeout with nothing withheld")
			}
			n.sendTimeout(e)
			if own, fetched := n.timeouts(0); len(own) != 1 || (own[0].HighTC != nil) != (v.Record.Timeout != nil) || len(fetched) != 0 {
				t.Fatalf("after the block: %d Timeouts, %d fetches", len(own), len(fetched))
			}
		})
	}
	for i := range file.Without {
		v := &file.Without[i]
		t.Run(v.Name, func(t *testing.T) {
			n := whNet{newLostNet(t)}
			n.t = t
			e := n.startMember0(v)
			silent(t, e, v.Record.View-1)
			n.sendTimeout(e)
			n.timeouts(0)
			n.give(0, v.Gets)
			if sent, _ := n.timeouts(0); len(sent) != 0 {
				t.Fatalf("answered with a Timeout for view %d", sent[0].View)
			}
			if v.ThenGets != nil {
				n.give(0, v.ThenGets)
				sent, _ := n.timeouts(0)
				check(t, sent, v.Sends)
			}
		})
	}
}

// The wider ruling 52 (e): seven members, 0, 5 and 6 withhold QC(26) and are in
// view 27, 1 joined them there by their three Timeouts and withholds nothing.
// 5 and 6 go away, and 2, 3 and 4 come back in 26. Without the help of member 1
// four Timeouts are the most that view 26 gets.
func TestLateTimeoutAnswerOfAMemberThatJoined(t *testing.T) {
	setup := newTestSetup(t, 7)
	e, out := newP1Engine(t, setup, 1)
	db := memdb.NewTestDB(t)
	e.SetVoteJournal(&dbVoteJournal{db: db})
	lock := p1QC(t, setup.keys, setup.vs, 25, types.Hash{0x25}, H2V4VoteSigningMessage(p1TestIdentity, 25, types.Hash{0x25}), 0, 1, 2, 3, 4)
	if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindQCVote, CertView: 25, QC: &lock}); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 5, 6} {
		if err := am38Deliver(t, e, am38Timeout(setup, e, 27, i, GenesisQC())); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.CurrentView(); got != 27 {
		t.Fatalf("joined view %d, want 27", got)
	}
	late := func(view ViewNumber) (n int) {
		drainOutputs(out)
		if err := am38Deliver(t, e, am38Timeout(setup, e, view, 2, GenesisQC())); err != nil {
			t.Fatal(err)
		}
		for _, o := range drainOutputs(out) {
			if o.Message == nil || o.Message.Type != MsgTimeout {
				continue
			}
			tm := o.Message.Payload.(*TimeoutMessage)
			if tm.View != view || tm.HighQC.View != 25 {
				t.Fatalf("answered with view %d, high QC %d", tm.View, tm.HighQC.View)
			}
			n++
		}
		return n
	}
	if n := late(25); n != 0 { // QC(25) leads past it
		t.Fatalf("%d answers for a view that a certificate held here leads past", n)
	}
	if n := late(26); n != 1 {
		t.Fatalf("%d answers for view 26, want 1", n)
	}
	if n := late(26); n != 0 {
		t.Fatalf("%d answers within one timeout interval, want none", n)
	}
	forged := am38Timeout(setup, e, 26, 3, GenesisQC())
	forged.Signature = setup.keys[2].Sign(e.timeoutSigningMessage(26)).Marshal()
	e.mu.Lock()
	e.lateAnswered = nil
	e.mu.Unlock()
	drainOutputs(out)
	_ = am38Deliver(t, e, forged)
	if n := countOutputs(drainOutputs(out), OutputBroadcast, MsgTimeout); n != 0 {
		t.Fatal("answered a Timeout with a false signature")
	}
}
