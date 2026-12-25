// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// V14-1 tenure amendment (n42-rs 1071d87df, vectors schema 4; schema 5 adds check ids): enter(cert),
// check 5 as enter(cert) >= v_m, the responder's maximal-enter() choice,
// the ViewAfterTimeout tables run through hotstuff.ViewAfterTimeout, and the
// VAT sweep the proof needs (VAT(t) >= t + 1, non-decreasing, t >= 1).

package hotstuff

import (
	"bytes"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"testing"

	"github.com/n42blockchain/N42/common/types"
)

// v14T8Rule is the schema-4 tenure-8 genesis: tenure 8, epoch 200,
// rotation from view 0.
var v14T8Rule = EnterRule{Tenure: 8, EpochLength: 200, Rotate: true}

func TestV14DraftViewAfterTimeout(t *testing.T) {
	f := loadV14Fixture(t)
	vat := f.v.VAT
	if len(vat.Standard104) != 16 || len(vat.Tenure1) != 10 || len(vat.Tenure8Epoch200) != 50 {
		t.Fatalf("tables: %d / %d / %d entries", len(vat.Standard104), len(vat.Tenure1), len(vat.Tenure8Epoch200))
	}
	u64 := func(raw json.RawMessage) uint64 {
		v, err := strconv.ParseUint(string(raw), 10, 64)
		if err != nil {
			t.Fatalf("u64 %s: %v", raw, err)
		}
		return v
	}
	for _, row := range vat.Standard104 {
		var rotate bool
		if err := json.Unmarshal(row[3], &rotate); err != nil {
			t.Fatal(err)
		}
		tc, tenure, epoch, want := u64(row[0]), u64(row[1]), u64(row[2]), u64(row[4])
		if got := ViewAfterTimeout(tc, tenure, epoch, rotate); got != want {
			t.Errorf("standard 10.4 (%d, T %d, E %d, rotate %v): %d, want %d", tc, tenure, epoch, rotate, got, want)
		}
	}
	for _, row := range vat.Tenure8Epoch200 {
		if got := ViewAfterTimeout(row[0], 8, 200, true); got != row[1] || v14T8Rule.VAT(row[0]) != row[1] {
			t.Errorf("T8/E200 VAT(%d) = %d, want %d", row[0], got, row[1])
		}
	}
	for _, row := range vat.Tenure1 {
		if got := ViewAfterTimeout(row[0], 1, 0, true); got != row[1] || (EnterRule{}).VAT(row[0]) != row[1] {
			t.Errorf("T1 VAT(%d) = %d, want %d", row[0], got, row[1])
		}
	}
}

// TestEnterRuleVATSweep: for t >= 1, VAT(t) >= t + 1 and VAT is
// non-decreasing, over tenure {1,2,3,8,16} x epoch {0,1,7,200,256} x
// 1 <= t <= 20,000.
func TestEnterRuleVATSweep(t *testing.T) {
	violations := 0
	for _, tenure := range []uint64{1, 2, 3, 8, 16} {
		for _, epoch := range []uint64{0, 1, 7, 200, 256} {
			r := EnterRule{Tenure: tenure, EpochLength: epoch, Rotate: true}
			prev := ViewNumber(0)
			for v := ViewNumber(1); v <= 20000; v++ {
				got := r.VAT(v)
				if got < v+1 || got < prev {
					violations++
					if violations < 10 {
						t.Errorf("T %d E %d: VAT(%d) = %d (previous %d)", tenure, epoch, v, got, prev)
					}
				}
				prev = got
			}
		}
	}
	if violations != 0 {
		t.Fatalf("%d violations", violations)
	}
}

// v14T8Certs rebuilds the tenure-8 certificates with gov5's codec and blst.
func (f *v14Fixture) v14T8Certs(t *testing.T) map[string][]byte {
	h := func(s string) types.Hash { return v14Keccak(s) }
	h39, h40, h41, h47, h199 := h("n42-v14-vector-block-39"), h("n42-v14-vector-block-40"),
		h("n42-v14-vector-block-41"), h("n42-v14-vector-block-47"), h("n42-v14-vector-block-199")
	return map[string][]byte{
		"tc40":  v14EncTC(t, f.timeoutCert(40, f.voteQC(39, h39, h39, 0, 1, 3), 0, 2, 3)),
		"qc40":  v14EncQC(t, f.voteQC(40, h40, h40, 0, 1, 2)),
		"qc41":  v14EncQC(t, f.voteQC(41, h41, h41, 0, 1, 2)),
		"qc47":  v14EncQC(t, f.voteQC(47, h47, h47, 1, 2, 3)),
		"tc200": v14EncTC(t, f.timeoutCert(200, f.voteQC(199, h199, h199, 0, 1, 2), 0, 2, 3)),
		"jcmid": f.jc(t, [2]int{1, 43}, [2]int{3, 45}),
	}
}

// checkT8Entry rebuilds one signed tenure-8 entry and checks its result
// under the tenure-8 rule.
func (f *v14Fixture) checkT8Entry(t *testing.T, raw json.RawMessage, nonce types.Hash, cert []byte) {
	t.Helper()
	var e v14ReportEntry
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		t.Fatalf("entry: %v", err)
	}
	body := v14Hex(t, "response_body", e.ResponseBody)
	v14Bytes(t, "cert (gov5 codec + blst)", v14Hex(t, "cert", e.Cert), cert)
	rep := f.signReport(int(*e.Member), nonce, *e.Member, *e.VM, *e.CertKind, types.Hash{}, cert)
	v14Bytes(t, "response_body (gov5)", rep.Encode(), body)
	got, err := VerifyViewReport(body, nonce, 99, f.id, f.vs, v14T8Rule)
	if e.Result.Accept {
		if err != nil || e.Result.CertView == nil || e.Result.Enter == nil ||
			got.CertView != *e.Result.CertView || got.Enter != *e.Result.Enter {
			t.Fatalf("expected accept (view %v enter %v): %+v err %v", e.Result.CertView, e.Result.Enter, got, err)
		}
		return
	}
	if err == nil || !errors.Is(err, v14RsCheck(e.Result.Reason)) || !bytes.HasSuffix([]byte(err.Error()), []byte(e.Result.Reason)) {
		t.Fatalf("expected refusal %q, gov5: %v", e.Result.Reason, err)
	}
	if id := v14CheckID(err); !v14CheckMatches(t, e.Result.Check, id) {
		t.Fatalf("rs check %s, gov5 refuses at %q", e.Result.Check, id)
	}
}

func TestV14DraftViewReportTenure8(t *testing.T) {
	f := loadV14Fixture(t)
	t8 := f.v.Item1T8
	var tenure, epoch, from uint64
	var nonceHex string
	for k, p := range map[string]any{"leader_tenure": &tenure, "epoch_length": &epoch, "rotate_on_timeout_view": &from, "nonce": &nonceHex} {
		if err := json.Unmarshal(t8[k], p); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
	}
	if tenure != 8 || epoch != 200 || from != 0 {
		t.Fatalf("tenure %d epoch %d rotate from %d", tenure, epoch, from)
	}
	nonce := v14Hash(t, "nonce", nonceHex)
	certs := f.v14T8Certs(t)
	entries := map[string]string{
		"accept_tc_rotated":           "tc40",
		"refuse_tc_rotated_bound":     "tc40",
		"refuse_qc_not_rotated":       "qc40",
		"accept_tc_epoch_clamp":       "tc200",
		"refuse_tc_epoch_clamp_bound": "tc200",
		"accept_jc_mid_window":        "jcmid",
		"refuse_jc_mid_window_bound":  "jcmid",
	}
	var names []string
	for k := range t8 {
		names = append(names, k)
	}
	sort.Strings(names)
	known := len(entries) + 5 // responder, leader_tenure, epoch_length, rotate_on_timeout_view, nonce
	if len(names) != known {
		t.Errorf("item1_view_report_tenure8: %d keys, the test knows %d: %v", len(names), known, names)
	}
	for name, cert := range entries {
		t.Run(name, func(t *testing.T) { f.checkT8Entry(t, t8[name], nonce, certs[cert]) })
	}
	// At tenure 1 the rotated TC is refused (it only counts under the tenure).
	var e v14ReportEntry
	if err := json.Unmarshal(t8["accept_tc_rotated"], &e); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyViewReport(v14Hex(t, "body", e.ResponseBody), nonce, 99, f.id, f.vs, EnterRule{}); !errors.Is(err, ErrViewReportBound) {
		t.Errorf("accept_tc_rotated at tenure 1: %v, want check 5", err)
	}

	// Responder: a tenure-8 profile-1 engine holding the listed certificates
	// signs exactly the file's report.
	type certRef struct {
		Kind  byte       `json:"cert_kind"`
		View  ViewNumber `json:"view"`
		Enter ViewNumber `json:"enter"`
	}
	var cases []struct {
		Case        string          `json:"case"`
		Held        []certRef       `json:"held"`
		CurrentView ViewNumber      `json:"current_view"`
		Chosen      certRef         `json:"chosen"`
		VM          uint64          `json:"v_m"`
		Floor       ViewNumber      `json:"floor_if_highest"`
		ByView      json.RawMessage `json:"highest_view_choice"`
		Report      json.RawMessage `json:"report"`
	}
	if err := json.Unmarshal(t8["responder"], &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) != 3 {
		t.Fatalf("%d responder cases", len(cases))
	}
	byKey := map[[2]uint64][]byte{
		{uint64(ViewReportKindTC), 40}:     certs["tc40"],
		{uint64(ViewReportKindQCVote), 40}: certs["qc40"],
		{uint64(ViewReportKindQCVote), 41}: certs["qc41"],
		{uint64(ViewReportKindQCVote), 47}: certs["qc47"],
	}
	for _, c := range cases {
		t.Run("responder/"+c.Case, func(t *testing.T) {
			var lock QuorumCertificate = GenesisQC()
			var tc *TimeoutCertificate
			for _, h := range c.Held {
				if got := v14T8Rule.Enter(h.Kind, h.View); got != h.Enter {
					t.Fatalf("enter(%d, %d) = %d, file %d", h.Kind, h.View, got, h.Enter)
				}
				b := byKey[[2]uint64{uint64(h.Kind), h.View}]
				if h.Kind == ViewReportKindTC {
					d, err := decodeTC(b)
					if err != nil {
						t.Fatal(err)
					}
					tc = d
				} else {
					q, err := DecodeQC(b)
					if err != nil {
						t.Fatal(err)
					}
					lock = *q
				}
			}
			var rep v14ReportEntry
			if err := json.Unmarshal(c.Report, &rep); err != nil {
				t.Fatal(err)
			}
			e := f.v14T8Engine(t, int(*rep.Member), c.CurrentView, lock, tc)
			body, err := e.BuildViewReport(nonce)
			if err != nil {
				t.Fatal(err)
			}
			v14Bytes(t, "responder report (gov5 engine)", body, v14Hex(t, "response_body", rep.ResponseBody))
			got, err := VerifyViewReport(body, nonce, 99, f.id, f.vs, v14T8Rule)
			if err != nil || got.Kind != c.Chosen.Kind || got.CertView != c.Chosen.View || got.Enter != c.Chosen.Enter || got.VM != c.VM {
				t.Fatalf("report %+v err %v, want %+v v_m %d", got, err, c.Chosen, c.VM)
			}
			if floor := ViewReportFloor(got.Enter, 0, v14T8Rule); floor != c.Floor {
				t.Fatalf("floor VAT(%d) = %d, file %d", got.Enter, floor, c.Floor)
			}
		})
	}
}

// v14T8Engine is fixture member idx on a tenure-8, epoch-200 profile-1
// engine in view current, locked on lock, holding tc as its highest TC.
func (f *v14Fixture) v14T8Engine(t *testing.T, idx int, current ViewNumber, lock QuorumCertificate, tc *TimeoutCertificate) *ConsensusEngine {
	t.Helper()
	em := NewEpochManagerWithLength(f.vs, 200)
	em.SetFixedSet()
	e := NewConsensusEngineWithEpochManager(ValidatorIndex(idx), f.sks[idx], em, 1000, 10000, make(chan EngineOutput, 64))
	e.EnableH2V4(f.id)
	e.SetProfile1(f.vs)
	e.mu.Lock()
	e.leaderTenure = 8
	e.mu.Unlock()
	e.SetRotateOnTimeout(true, 0)
	e.RestoreState(current, lock, GenesisQC(), 0)
	signedUpTo(e, lock.View)
	if tc != nil {
		signedUpTo(e, max(tc.View, tc.HighQC.View))
	}
	e.RestoreEntryCertificates(tc, nil)
	if got := e.EnterRule(); got != v14T8Rule {
		t.Fatalf("engine rule %+v, want %+v", got, v14T8Rule)
	}
	return e
}
