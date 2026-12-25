// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Cross-client replay of ruling 57 (n42-rs d52cc6a81, schema
// n42-v14-ruling57-vectors-1): a TC's HighQC has no relation to the TC's
// view, enter(TC) = max(VAT(tc.view), high_qc.view + 1), and the best
// certificate is chosen by enter(). view_report and view_cert alike.

package hotstuff

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

const v14R57SHA256 = "19218dbfcb95ffceacefbc01e82f080c132ce7781e7a5f6b0c0e1fb06203abc7"

type v14R57File struct {
	ChainID       uint64                    `json:"chain_id"`
	EpochLength   uint64                    `json:"epoch_length"`
	Generator     string                    `json:"generator"`
	GenesisHash   string                    `json:"genesis_hash"`
	KeyDerivation string                    `json:"key_derivation"`
	LeaderTenure  uint64                    `json:"leader_tenure"`
	Nonce         string                    `json:"nonce"`
	Pubkeys       []string                  `json:"pubkeys"`
	Requester     map[string]v14ReportEntry `json:"requester"`
	Responder     []struct {
		Case        string `json:"case"`
		Chosen      int    `json:"chosen"`
		ChosenByVAT int    `json:"chosen_by_view_after_timeout_alone"`
		CurrentView uint64 `json:"current_view"`
		Held        []struct {
			Cert       string `json:"cert"`
			CertKind   uint8  `json:"cert_kind"`
			Enter      uint64 `json:"enter"`
			HighQCView uint64 `json:"high_qc_view"`
			View       uint64 `json:"view"`
			VAT        uint64 `json:"view_after_timeout"`
		} `json:"held"`
		Member   uint32         `json:"member"`
		Note     string         `json:"note"`
		Report   v14ReportEntry `json:"report"`
		ViewCert struct {
			Enter        uint64 `json:"enter"`
			RequestView  uint64 `json:"request_view"`
			ResponseBody string `json:"response_body"`
		} `json:"view_cert"`
	} `json:"responder"`
	RotateFrom uint64 `json:"rotate_on_timeout_view"`
	Round      struct {
		Floor          uint64   `json:"floor"`
		FloorByVAT     uint64   `json:"floor_by_view_after_timeout_alone"`
		N0             uint64   `json:"n0"`
		Note           string   `json:"note"`
		ResponseBodies []string `json:"response_bodies"`
	} `json:"round"`
	Rule   string `json:"rule"`
	Schema string `json:"schema"`
}

// loadV14R57 reads the file and the shared fixture it is built on.
func loadV14R57(t *testing.T) (*v14R57File, *v14Fixture, types.Hash) {
	t.Helper()
	raw, err := os.ReadFile("testdata/v14_ruling57_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != v14R57SHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, v14R57SHA256)
	}
	v := &v14R57File{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatal(err)
	}
	if v.Schema != "n42-v14-ruling57-vectors-1" {
		t.Fatalf("schema %q", v.Schema)
	}
	f := loadV14Fixture(t)
	if v.ChainID != f.v.ChainID || v.GenesisHash != f.v.GenesisHash || strings.Join(v.Pubkeys, " ") != strings.Join(f.v.Pubkeys, " ") {
		t.Fatal("another chain or key set than v14_draft_vectors.json")
	}
	if got := (EnterRule{Tenure: v.LeaderTenure, EpochLength: v.EpochLength, Rotate: true, RotateFrom: v.RotateFrom}); got != v14T8Rule {
		t.Fatalf("rule %+v, want %+v", got, v14T8Rule)
	}
	return v, f, v14Hash(t, "nonce", v.Nonce)
}

// v14R57Entry rebuilds the bytes of one report with gov5's codec and key and
// checks its verdict.
func (f *v14Fixture) v14R57Entry(t *testing.T, e *v14ReportEntry, nonce types.Hash) {
	t.Helper()
	cert, changes := v14Hex(t, "cert", e.Cert), v14Hash(t, "changes_hash", e.ChangesHash)
	tc, err := decodeCanonicalTC(cert)
	if err != nil {
		t.Fatal(err)
	}
	v14Bytes(t, "cert (re-encoded)", v14EncTC(t, *tc), cert)
	v14Bytes(t, "preimage", ViewReportPreimage(f.id, nonce, *e.VM, *e.CertKind, changes, cert), v14Hex(t, "preimage", e.Preimage))
	rep := f.signReport(int(*e.Member), nonce, *e.Member, *e.VM, *e.CertKind, changes, cert)
	v14Bytes(t, "signature", rep.Sig, v14Hex(t, "signature", e.Signature))
	body := v14Hex(t, "response_body", e.ResponseBody)
	v14Bytes(t, "response_body", rep.Encode(), body)

	got, err := VerifyViewReport(body, nonce, 99, f.id, f.vs, v14T8Rule)
	if e.Result.Accept {
		if err != nil || got.CertView != *e.Result.CertView || got.Enter != *e.Result.Enter || got.VM != *e.VM {
			t.Fatalf("accept view %d enter %d: gov5 %+v, err %v", *e.Result.CertView, *e.Result.Enter, got, err)
		}
		return
	}
	if err == nil {
		t.Fatalf("accepted (enter %d), want a refusal at %s", got.Enter, e.Result.Check)
	}
	if id := v14CheckID(err); !v14CheckMatches(t, e.Result.Check, id) {
		t.Fatalf("refused at %q (%v), want %s", id, err, e.Result.Check)
	}
	if strings.HasPrefix(e.Result.Reason, "bound: ") && !strings.HasSuffix(err.Error(), e.Result.Reason) {
		t.Fatalf("refused with %v, want %q", err, e.Result.Reason)
	}
}

func TestV14Ruling57Requester(t *testing.T) {
	v, f, nonce := loadV14R57(t)
	accepted, refused := 0, 0
	for _, name := range vcvSorted(v.Requester) {
		e := v.Requester[name]
		if strings.HasPrefix(name, "accept_") != e.Result.Accept {
			t.Errorf("%s: result.accept %v", name, e.Result.Accept)
		}
		if e.Result.Accept {
			accepted++
		} else {
			refused++
		}
		t.Run(name, func(t *testing.T) { f.v14R57Entry(t, &e, nonce) })
	}
	if accepted != 2 || refused != 3 {
		t.Fatalf("replayed %d accepts and %d refusals, want 2 and 3", accepted, refused)
	}
}

func TestV14Ruling57Responder(t *testing.T) {
	v, f, nonce := loadV14R57(t)
	if len(v.Responder) != 2 {
		t.Fatalf("%d responder cases, want 2", len(v.Responder))
	}
	for _, c := range v.Responder {
		t.Run(c.Case, func(t *testing.T) {
			probe := f.v14T8Engine(t, int(c.Member), 1, GenesisQC(), nil)
			var held []viewReportCert
			var tcs []*TimeoutCertificate
			byVAT := 0
			for i, h := range c.Held {
				tc, err := decodeCanonicalTC(v14Hex(t, "held cert", h.Cert))
				if err != nil || h.CertKind != ViewReportKindTC {
					t.Fatalf("held %d: kind %d, %v", i, h.CertKind, err)
				}
				cert, ok := probe.viewReportTCLocked(tc)
				if !ok || cert.view != h.View || cert.high != h.HighQCView || cert.enter(v14T8Rule) != h.Enter || v14T8Rule.VAT(cert.view) != h.VAT {
					t.Fatalf("held %d: offered %v, view %d high %d enter %d", i, ok, cert.view, cert.high, cert.enter(v14T8Rule))
				}
				v14Bytes(t, "held cert", cert.cert, v14Hex(t, "held cert", h.Cert))
				held, tcs = append(held, cert), append(tcs, tc)
				if h.VAT > c.Held[byVAT].VAT {
					byVAT = i
				}
			}
			if byVAT != c.ChosenByVAT {
				t.Errorf("by VAT alone %d, file %d", byVAT, c.ChosenByVAT)
			}
			// The choice, in both orders and from both servers.
			for _, order := range [][]viewReportCert{held, {held[len(held)-1], held[0]}} {
				best, _ := maximalViewReportCert(v14T8Rule, order)
				asked, ok := pickViewCert(v14T8Rule, order, c.ViewCert.RequestView)
				if !ok || !bytes.Equal(best.cert, held[c.Chosen].cert) || !bytes.Equal(asked.cert, held[c.Chosen].cert) {
					t.Fatalf("chose TC(%d) and TC(%d) (%v), want held[%d]", best.view, asked.view, ok, c.Chosen)
				}
				if _, ok := pickViewCert(v14T8Rule, order, c.ViewCert.Enter); ok {
					t.Error("answers a request for the view the certificate enters")
				}
			}

			// An engine that holds the chosen TC gives the bytes of the file.
			f.v14R57Entry(t, &c.Report, nonce)
			e := f.v14T8Engine(t, int(c.Member), c.CurrentView, GenesisQC(), tcs[c.Chosen])
			body, err := e.BuildViewReport(nonce)
			if err != nil {
				t.Fatal(err)
			}
			v14Bytes(t, "report (engine)", body, v14Hex(t, "response_body", c.Report.ResponseBody))
			body, err = e.BuildViewCert(c.ViewCert.RequestView)
			if err != nil {
				t.Fatal(err)
			}
			v14Bytes(t, "view_cert (engine)", body, v14Hex(t, "response_body", c.ViewCert.ResponseBody))

			// The asker one view below the TC's VAT enters what the file says.
			from := v14T8Rule.VAT(tcs[c.Chosen].View) - 1
			asker := f.v14T8Engine(t, 0, from, GenesisQC(), nil)
			if r, err := asker.AcceptViewCert(body, from); err != nil || r.Enter != c.ViewCert.Enter || r.To != c.ViewCert.Enter {
				t.Errorf("asker in %d: %+v, %v, want view %d", from, r, err, c.ViewCert.Enter)
			}
		})
	}
}

func TestV14Ruling57Round(t *testing.T) {
	v, f, nonce := loadV14R57(t)
	if len(v.Round.ResponseBodies) != 3 {
		t.Fatalf("%d replies, want 3", len(v.Round.ResponseBodies))
	}
	r := NewViewReportRound(nonce, 0, f.id, f.vs, v14T8Rule)
	byVAT := ViewNumber(0)
	for i, s := range v.Round.ResponseBodies {
		rep, err := r.Add(v14Hex(t, "response body", s))
		if err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}
		byVAT = max(byVAT, v14T8Rule.VAT(rep.CertView))
	}
	n0, done := r.N0()
	if !done || n0 != v.Round.N0 || ViewReportFloor(n0, 0, v14T8Rule) != v.Round.Floor {
		t.Fatalf("N0 %d (complete %v), floor %d; want %d, %d", n0, done, ViewReportFloor(n0, 0, v14T8Rule), v.Round.N0, v.Round.Floor)
	}
	if got := ViewReportFloor(byVAT, 0, v14T8Rule); got != v.Round.FloorByVAT {
		t.Errorf("floor by VAT alone %d, file %d", got, v.Round.FloorByVAT)
	}
}

// Two TCs given one after the other, in either order: the engine keeps one TC
// (the higher view), and the other's HighQC stands behind the lock, so what it
// reports still enters 41.
func TestRuling57TwoTCsAdopted(t *testing.T) {
	v, f, nonce := loadV14R57(t)
	for _, order := range [][2]int{{0, 1}, {1, 0}} {
		e := f.v14T8Engine(t, 1, 9, GenesisQC(), nil)
		signedUpTo(e, 40)
		for _, i := range order {
			tc, err := decodeCanonicalTC(v14Hex(t, "held cert", v.Responder[1].Held[i].Cert))
			if err != nil {
				t.Fatal(err)
			}
			if err := e.AdoptViewReport(&VerifiedViewReport{Kind: ViewReportKindTC, TC: tc}); err != nil {
				t.Fatal(err)
			}
		}
		body, err := e.BuildViewReport(nonce)
		if err != nil {
			t.Fatal(err)
		}
		rep, err := VerifyViewReport(body, nonce, 99, f.id, f.vs, v14T8Rule)
		if err != nil || rep.Enter != 41 || e.CurrentView() != 41 {
			t.Errorf("order %v: %+v, %v, view %d; want enter 41 in view 41", order, rep, err, e.CurrentView())
		}
	}
}

// E of a journal record and S of a withheld TC count the HighQC too.
func TestRuling57JournalAndWithheldEnter(t *testing.T) {
	v, f, nonce := loadV14R57(t)
	tc, err := decodeCanonicalTC(v14Hex(t, "held cert", v.Responder[1].Held[1].Cert)) // TC(9), HighQC 40
	if err != nil {
		t.Fatal(err)
	}
	st := &ConsensusState{LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), EntryTC: tc}
	if got := JournalEnter(st, v14T8Rule); got != 41 {
		t.Errorf("JournalEnter %d, want 41", got)
	}
	e := f.v14T8Engine(t, 1, 16, GenesisQC(), tc)
	e.WithholdRestoredCertificates(func(types.Hash) (types.Hash, bool) { return types.Hash{}, false })
	if got := e.withheldEnterLocked(v14T8Rule); got != 41 {
		t.Errorf("the withheld TC enters %d, want 41", got)
	}
	if _, err := e.BuildViewReport(nonce); !errors.Is(err, ErrViewReportWithheld) {
		t.Errorf("report while the TC is withheld: %v", err)
	}
}

// A TC whose VAT is not above the asker's view moves it by a HighQC above that
// view only; one of just that view is raised in place (AM48 1.3), and nothing
// is signed.
func TestRuling57StaleTCReply(t *testing.T) {
	v, f, _ := loadV14R57(t)
	body := v14Hex(t, "response_body", v.Responder[1].ViewCert.ResponseBody) // TC(9), HighQC 40
	for _, c := range []struct{ from, to, lock ViewNumber }{{39, 41, 40}, {40, 40, 40}} {
		e := f.v14T8Engine(t, 0, c.from, GenesisQC(), nil)
		r, err := e.AcceptViewCert(body, c.from)
		if err != nil || r.From != c.from || r.To != c.to || r.Enter != 41 || e.roundState.LockedQC().View != c.lock {
			t.Errorf("from %d: %+v, %v, lock %d", c.from, r, err, e.roundState.LockedQC().View)
		}
	}
	e := f.v14T8Engine(t, 0, 41, GenesisQC(), nil)
	if _, err := e.AcceptViewCert(body, 41); !errors.Is(err, ErrViewCertLow) || e.roundState.LockedQC().View != 0 {
		t.Errorf("from 41: %v, lock %d", err, e.roundState.LockedQC().View)
	}
}

// Ruling 52 (e) with a TC of a HighQC at or above it: the late Timeout(w) is
// signed unless the TC really brings the other member out of w.
func TestRuling57LateTimeoutAnswer(t *testing.T) {
	v, f, _ := loadV14R57(t)
	for _, c := range []struct {
		held   int // of the second responder case
		w      ViewNumber
		signed bool
	}{
		{1, 15, false}, // TC(9) enters 16 by its VAT
		{1, 16, false}, // above its VAT - 1, and it enters 41
		{1, 28, false},
		{1, 39, false}, // and 41 by its HighQC 40
		{1, 40, true},  // which is only raised in place in view 40
		{0, 24, true},  // TC(17) enters 24
	} {
		tc, err := decodeCanonicalTC(v14Hex(t, "held cert", v.Responder[1].Held[c.held].Cert))
		if err != nil {
			t.Fatal(err)
		}
		out := make(chan EngineOutput, 8)
		e := f.v14T8Engine(t, 1, 42, GenesisQC(), tc)
		e.outputCh = out
		e.journalledTimeoutView = 42
		tm := &TimeoutMessage{View: c.w, HighQC: GenesisQC(), Sender: 2,
			Signature: f.sks[2].Sign(H2V4TimeoutSigningMessage(f.id, c.w)).Marshal()}
		if err := e.answerLateTimeout(tm); err != nil {
			t.Fatal(err)
		}
		_, signed := e.lateAnswered[c.w]
		if signed != c.signed {
			t.Errorf("TC(%d) held, Timeout(%d): signed %v, want %v", tc.View, c.w, signed, c.signed)
		}
	}
}

// EnterTC is the greater of the two parts and saturates at the last view.
func TestRuling57EnterTCEdges(t *testing.T) {
	last := ^ViewNumber(0)
	for _, c := range []struct{ view, high, want ViewNumber }{
		{9, 0, 16},
		{9, 14, 16},
		{9, 15, 16},
		{9, 16, 17},
		{9, last - 1, last},
		{9, last, last},
	} {
		if got := v14T8Rule.EnterTC(c.view, c.high); got != c.want {
			t.Errorf("EnterTC(%d, %d) = %d, want %d", c.view, c.high, got, c.want)
		}
	}
}

// The record keeps the TC of the higher view. When that takes away the HighQC
// by which the older TC entered, enter() of the record still covers the view.
func TestRuling57RecordMerge(t *testing.T) {
	v, _, _ := loadV14R57(t)
	held := func(i int) *TimeoutCertificate {
		tc, err := decodeCanonicalTC(v14Hex(t, "held cert", v.Responder[1].Held[i].Cert))
		if err != nil {
			t.Fatal(err)
		}
		return tc
	}
	tc17, tc9 := held(0), held(1) // TC(9) has the HighQC of view 40
	entry := tc9.HighQC.Clone()
	prev := &ConsensusState{View: 41, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), EntryTC: tc9, EntryQC: &entry}
	for name, next := range map[string]*ConsensusState{
		"a later TC":  {View: 41, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC(), EntryTC: tc17},
		"nothing new": {View: 41, LockedQC: GenesisQC(), LastCommittedQC: GenesisQC()},
	} {
		merged, err := mergeConsensusStates(next, prev)
		if err != nil {
			t.Fatal(name, err)
		}
		want := tc9
		if next.EntryTC != nil {
			want = tc17
		}
		if merged.EntryTC == nil || merged.EntryTC.View != want.View {
			t.Errorf("%s: EntryTC %+v, want view %d", name, merged.EntryTC, want.View)
		}
		if got := JournalEnter(merged, v14T8Rule); got != 41 {
			t.Errorf("%s: enter() %d, want 41", name, got)
		}
	}
}
