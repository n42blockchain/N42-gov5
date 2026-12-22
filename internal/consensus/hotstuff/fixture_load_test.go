// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// am48PinFixtureDir holds consensus records written by the pin binary
// (gov5 3fc75ccb, sha256 06807419...) in the cellpinrestore test cell: a fresh
// test genesis (chainId 41419, profile 1, 4 validators), not chain 94. Each
// case directory holds the byte-exact value of the HotStuffState "state" key
// (the only HotStuffState record the pin wrote: the vote journal, the entry
// certificates and the QCs all live in it; the pin has no separate vote
// store). chain.json carries the public chain identity and the validators'
// PUBLIC BLS keys only. No key or seed material is checked in.
const am48PinFixtureDir = "testdata/am48-pin-3fc75ccb"

type am48PinChain struct {
	ChainID      uint64 `json:"chainId"`
	GenesisHash  string `json:"genesisHash"`
	LeaderTenure uint64 `json:"leaderTenure"`
	EpochLength  uint64 `json:"epochLength"`
	Validators   []params.HotStuffValidatorConfig
}

// am48PinCase is what the pin journalled at its last stop (cross-checked
// against the cell's REPORT.md, journals-final-pin.txt).
type am48PinCase struct {
	dir                       string
	view, locked, committed   ViewNumber
	lastVoted, lastCommitVote ViewNumber
	highestTimeout            ViewNumber
	entryTC, entryQC          ViewNumber // 0: none
	signed, enter             ViewNumber // JournalSigned / JournalEnter(t 8, el 32, rotate)
}

var am48PinCases = []am48PinCase{
	// node0: leader of view 104 after TC 100, clean SIGTERM.
	{dir: "n0-entrytc100-view104", view: 104, locked: 99, committed: 99, lastVoted: 100, lastCommitVote: 99,
		highestTimeout: 100, entryTC: 100, signed: 100, enter: 104},
	// node1: SIGTERM right after it logged "TC formed" for view 100.
	{dir: "n1-sigterm-after-tc100", view: 104, locked: 99, committed: 99, lastVoted: 100, lastCommitVote: 99,
		highestTimeout: 100, entryTC: 100, signed: 100, enter: 104},
	// node2: did not vote in view 100 (last Round-1 vote 99).
	{dir: "n2-entrytc100-voted99", view: 104, locked: 99, committed: 99, lastVoted: 99, lastCommitVote: 99,
		highestTimeout: 100, entryTC: 100, signed: 100, enter: 104},
	// node3: stopped at view 100, holding entry TC 80 and entry QC 73.
	{dir: "n3-entrytc80-entryqc73-view100", view: 100, locked: 99, committed: 99, lastVoted: 99, lastCommitVote: 99,
		highestTimeout: 80, entryTC: 80, entryQC: 73, signed: 99, enter: 100},
}

// am48VerifySums checks every line of dir/SHA256SUMS against the file it names.
func am48VerifySums(t *testing.T, dir string) {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			t.Fatalf("%s: malformed SHA256SUMS line %q", dir, sc.Text())
		}
		data, err := os.ReadFile(filepath.Join(dir, fields[1]))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != fields[0] {
			t.Fatalf("%s/%s: sha256 %s, SHA256SUMS says %s", dir, fields[1], got, fields[0])
		}
		n++
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatalf("%s: empty SHA256SUMS", dir)
	}
}

func am48LoadPinChain(t *testing.T) (am48PinChain, *ValidatorSet, H2V4ChainIdentity) {
	t.Helper()
	am48VerifySums(t, am48PinFixtureDir)
	raw, err := os.ReadFile(filepath.Join(am48PinFixtureDir, "chain.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c am48PinChain
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	vals, err := validatorsFromConfig(&params.HotStuffConfig{Validators: c.Validators})
	if err != nil {
		t.Fatal(err)
	}
	if len(vals) != 4 {
		t.Fatalf("%d validators, want 4", len(vals))
	}
	vs := NewValidatorSet(vals, uint32((len(vals)-1)/3))
	return c, vs, H2V4ChainIdentity{ChainID: c.ChainID, GenesisHash: types.HexToHash(c.GenesisHash)}
}

// TestAM48PinFixtureLoad loads each pin-written record through the current
// persistence code (LoadConsensusState, then the monotonic merge of
// SaveConsensusState over the record itself) and re-verifies its
// certificates against the genesis validator set under the chain's H2-v4
// domain (AM48 item 6).
//
// Coverage is C.view <= V only: every captured case has LastCommittedQC.View
// at or below the persisted view. The precondition for shipping gov5's 1.5b
// C-refusal stays OPEN until a pin-written C.view > V case is captured and
// passes here.
func TestAM48PinFixtureLoad(t *testing.T) {
	c, vs, identity := am48LoadPinChain(t)
	e := NewConsensusEngine(0, nil, vs, 24000, 96000, make(chan EngineOutput, 16))
	e.EnableH2V4(identity)
	e.SetProfile1(vs)
	rule := EnterRule{Tenure: c.LeaderTenure, EpochLength: c.EpochLength, Rotate: true}

	for _, tc := range am48PinCases {
		t.Run(tc.dir, func(t *testing.T) {
			dir := filepath.Join(am48PinFixtureDir, tc.dir)
			am48VerifySums(t, dir)
			blob, err := os.ReadFile(filepath.Join(dir, "state.bin"))
			if err != nil {
				t.Fatal(err)
			}
			db := memdb.NewTestDB(t)
			ctx := context.Background()
			if err := db.Update(ctx, func(tx kv.RwTx) error {
				return tx.Put(modules.HotStuffState, hotstuffStateKey, blob)
			}); err != nil {
				t.Fatal(err)
			}
			var st *ConsensusState
			if err := db.View(ctx, func(tx kv.Tx) (err error) {
				st, err = LoadConsensusState(tx)
				return err
			}); err != nil {
				t.Fatalf("LoadConsensusState: %v", err)
			}
			if st == nil {
				t.Fatal("no record")
			}
			entryTC, entryQC := ViewNumber(0), ViewNumber(0)
			if st.EntryTC != nil {
				entryTC = st.EntryTC.View
			}
			if st.EntryQC != nil {
				entryQC = st.EntryQC.View
			}
			t.Logf("view=%d locked=%d committed=%d lastVoted=%d lastCommitVoted=%d highestTimeout=%d entryTC=%d entryQC=%d signed=%d enter=%d",
				st.View, st.LockedQC.View, st.LastCommittedQC.View, st.LastVotedView, st.LastCommitVotedView,
				st.HighestTimeoutView, entryTC, entryQC, JournalSigned(st), JournalEnter(st, rule))

			// Views and watermarks as the pin journalled them.
			got := am48PinCase{dir: tc.dir, view: st.View, locked: st.LockedQC.View, committed: st.LastCommittedQC.View,
				lastVoted: st.LastVotedView, lastCommitVote: st.LastCommitVotedView, highestTimeout: st.HighestTimeoutView,
				entryTC: entryTC, entryQC: entryQC, signed: JournalSigned(st), enter: JournalEnter(st, rule)}
			if got != tc {
				t.Fatalf("decoded %+v, want %+v", got, tc)
			}
			if st.EntryJC != nil {
				t.Fatal("the pin journalled an entry JC; no case covers one")
			}
			// recoverState's sanity gate on the current code.
			if st.LockedQC.View > st.View || st.LastCommittedQC.View > st.View {
				t.Fatalf("recoverState would refuse: QC view above state view %d", st.View)
			}

			// AM48 item 6: LastCommittedQC and LockedQC re-verify on this build.
			if err := e.verifyQCAnyDomainWithSet(&st.LastCommittedQC, vs); err != nil {
				t.Fatalf("LastCommittedQC %d does not verify: %v", st.LastCommittedQC.View, err)
			}
			if err := e.verifyQCAnyDomainWithSet(&st.LockedQC, vs); err != nil {
				t.Fatalf("LockedQC %d does not verify: %v", st.LockedQC.View, err)
			}
			if ftc, fjc, fqc, fuc := e.EntryCertificateFailures(st); ftc || fjc || fqc || fuc {
				t.Fatalf("entry certificates fail to verify: tc %v jc %v qc %v", ftc, fjc, fqc)
			}
			// Negative control: the same QC bound to another block must not verify.
			forged := st.LastCommittedQC
			forged.BlockHash[0] ^= 0xff
			if err := e.verifyQCAnyDomainWithSet(&forged, vs); err == nil {
				t.Fatal("a QC with a flipped block hash verified")
			}

			// The current monotonic merge accepts the record over itself and
			// changes none of the decoded fields.
			if err := db.Update(ctx, func(tx kv.RwTx) error { return SaveConsensusState(tx, st) }); err != nil {
				t.Fatalf("SaveConsensusState over the pin record: %v", err)
			}
			var again *ConsensusState
			var rewritten []byte
			if err := db.View(ctx, func(tx kv.Tx) (err error) {
				if again, err = LoadConsensusState(tx); err != nil {
					return err
				}
				rewritten, err = tx.GetOne(modules.HotStuffState, hotstuffStateKey)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(again, st) {
				t.Fatalf("merge changed the record:\n got %+v\nwant %+v", again, st)
			}
			if !bytes.Equal(rewritten, blob) {
				t.Logf("re-encoded record differs from the pin bytes (%d vs %d bytes)", len(rewritten), len(blob))
			}
		})
	}

	// AM48 step 3 (1.5b restore, AM50): each pin-written record through the
	// real restore path (Service.recoverState) on profile 1. Every case has
	// L.view <= V and C.view <= V, so nothing is re-verified, nothing is
	// marked and nothing refuses: the node restarts in the 5b view,
	// max(V, lvv, lcvv, tv) (the entry view is V in gov5), with the lock,
	// the committed QC, c and the watermarks as journalled, and the record
	// is not rewritten. The C-refusal precondition (a pin-written
	// C.view > V that re-verifies) is NOT covered here and stays OPEN.
	t.Run("repair", func(t *testing.T) {
		for _, tc := range am48PinCases {
			t.Run(tc.dir, func(t *testing.T) {
				blob, err := os.ReadFile(filepath.Join(am48PinFixtureDir, tc.dir, "state.bin"))
				if err != nil {
					t.Fatal(err)
				}
				db := memdb.NewTestDB(t)
				ctx := context.Background()
				if err := db.Update(ctx, func(tx kv.RwTx) error {
					return tx.Put(modules.HotStuffState, hotstuffStateKey, blob)
				}); err != nil {
					t.Fatal(err)
				}
				var st *ConsensusState
				if err := db.View(ctx, func(tx kv.Tx) (err error) { st, err = LoadConsensusState(tx); return err }); err != nil {
					t.Fatal(err)
				}
				if st.LockedQC.View > st.View || st.LastCommittedQC.View > st.View {
					t.Fatalf("case outside C.view <= V / L.view <= V: %+v", st)
				}
				if st.UnverifiedLockView != 0 || st.UnverifiedCommitView != 0 {
					t.Fatal("the pin wrote an AM50 mark")
				}

				re := NewConsensusEngine(0, nil, vs, 24000, 96000, make(chan EngineOutput, 64))
				re.EnableH2V4(identity)
				re.SetProfile1(vs)
				re.leaderTenure = c.LeaderTenure
				plan, err := re.PlanRestart(st)
				if err != nil {
					t.Fatalf("plan: %v", err)
				}
				want := max(st.View, st.LastVotedView, st.LastCommitVotedView, st.HighestTimeoutView)
				if plan.view != want || plan.resetTimeouts || plan.lockMark.isSet() || plan.commitMark.isSet() {
					t.Fatalf("plan %+v, want view %d, c kept, no marks", plan, want)
				}

				s := &Service{engine: &HotStuff{engine: re}, db: db, ctx: ctx}
				if err := s.recoverState(); err != nil {
					t.Fatalf("recoverState refused a pin-written record: %v", err)
				}
				restartAssert(t, re, want, st.LockedQC, st.LastCommittedQC, st.ConsecutiveTimeouts)
				re.mu.Lock()
				lvv, _, lcvv, _ := re.roundState.VoteCommitments()
				tv := re.roundState.HighestTimeoutView()
				re.mu.Unlock()
				if lvv != st.LastVotedView || lcvv != st.LastCommitVotedView || tv != st.HighestTimeoutView {
					t.Fatalf("watermarks %d/%d/%d, journalled %d/%d/%d", lvv, lcvv, tv,
						st.LastVotedView, st.LastCommitVotedView, st.HighestTimeoutView)
				}
				if lock, committed := re.RestoreMarks(); lock || committed {
					t.Fatal("a pin-written record was marked unverified")
				}
				var after []byte
				if err := db.View(ctx, func(tx kv.Tx) (err error) {
					after, err = tx.GetOne(modules.HotStuffState, hotstuffStateKey)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(after, blob) {
					t.Fatal("the restore rewrote the pin record although the view did not move")
				}
			})
		}
	})
}
