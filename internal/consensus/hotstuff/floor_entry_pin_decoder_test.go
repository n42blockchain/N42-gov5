// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// N5: the record decoder of the pin 3fc75ccb (the rollback binary), copied
// verbatim so the floor-entry records are decoded by the pin's own code in
// every test run, not by a replica of its offsets. Only the name differs.
// TestFloorEntryPinDecoderSource checks the copy against `git show
// 3fc75ccb` and that the helpers it calls (codec.go, join_cert.go,
// readLenPrefixed) are unchanged since the pin, when that commit is in the
// local repository; with N42_REQUIRE_PIN_SOURCE=1 (CI) it fails instead
// of skipping.

package hotstuff

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"os/exec"
	"testing"
)

const pinCommit = "3fc75ccb"

// pinDecodeConsensusStateV2 is decodeConsensusStateV2 of 3fc75ccb
// (internal/consensus/hotstuff/persistence.go), verbatim.
func pinDecodeConsensusStateV2(val []byte) (*ConsensusState, error) {
	if len(val) < consensusStateHeaderV2+8 {
		return nil, fmt.Errorf("hotstuff state corrupted: v2 record too short (%d bytes)", len(val))
	}
	st := &ConsensusState{}
	pos := len(consensusStateMagicV2)
	st.View = binary.LittleEndian.Uint64(val[pos:])
	pos += 8
	st.ConsecutiveTimeouts = binary.LittleEndian.Uint32(val[pos:])
	pos += 4
	st.LastVotedView = binary.LittleEndian.Uint64(val[pos:])
	pos += 8
	copy(st.LastVotedHash[:], val[pos:pos+32])
	pos += 32
	st.LastCommitVotedView = binary.LittleEndian.Uint64(val[pos:])
	pos += 8
	copy(st.LastCommitVotedHash[:], val[pos:pos+32])
	pos += 32

	lockedQCBytes, next, err := readLenPrefixed(val, pos, "locked_qc")
	if err != nil {
		return nil, err
	}
	lockedQC, err := decodeQC(lockedQCBytes)
	if err != nil {
		return nil, fmt.Errorf("decode locked_qc: %w", err)
	}
	committedQCBytes, next, err := readLenPrefixed(val, next, "committed_qc")
	if err != nil {
		return nil, err
	}
	// Optional trailing field (E7a); absent in records written before it.
	switch rest := len(val) - next; {
	case rest >= 8:
		st.HighestTimeoutView = binary.LittleEndian.Uint64(val[next:])
		next += 8
	case rest != 0:
		return nil, fmt.Errorf("hotstuff state corrupted: truncated highest_timeout_view (%d bytes)", rest)
	}
	// Optional trailing fields (AM43): voteFloor(8) + flags(1).
	switch rest := len(val) - next; {
	case rest >= 9:
		st.VoteFloor = binary.LittleEndian.Uint64(val[next:])
		st.VoteFloorPending = val[next+8]&1 != 0
		next += 9
	case rest != 0:
		return nil, fmt.Errorf("hotstuff state corrupted: truncated vote_floor (%d bytes)", rest)
	}
	// Optional trailing fields (V14-1): entry TC, entry JC, entry QC.
	if len(val) > next {
		tcBytes, after, err := readLenPrefixed(val, next, "entry_tc")
		if err != nil {
			return nil, err
		}
		jcBytes, end, err := readLenPrefixed(val, after, "entry_jc")
		if err != nil {
			return nil, err
		}
		// entry_qc is absent in records written before it. Bytes after it
		// are a later version's trailing fields: ignored, as every earlier
		// decoder ignores the fields appended after it (the pin ignores this
		// whole section), so a rollback still loads the record.
		if end < len(val) {
			qcBytes, afterQC, err := readLenPrefixed(val, end, "entry_qc")
			if err != nil {
				return nil, err
			}
			if len(qcBytes) > 0 {
				if st.EntryQC, err = decodeQC(qcBytes); err != nil {
					return nil, fmt.Errorf("decode entry_qc: %w", err)
				}
			}
			// Optional seal reservation slot, after entry_qc; bytes after
			// it are a later version's fields, ignored as above.
			if afterQC < len(val) {
				res, _, err := readLenPrefixed(val, afterQC, "seal_reservation")
				if err != nil {
					return nil, err
				}
				switch len(res) {
				case 0:
				case sealReservationLen:
					st.SealReservedView = binary.LittleEndian.Uint64(res)
					copy(st.SealReservedHash[:], res[8:])
				default:
					return nil, fmt.Errorf("hotstuff state corrupted: seal_reservation of %d bytes", len(res))
				}
			}
		}
		if len(tcBytes) > 0 {
			if st.EntryTC, err = decodeTC(tcBytes); err != nil {
				return nil, fmt.Errorf("decode entry_tc: %w", err)
			}
		}
		if len(jcBytes) > 0 {
			if st.EntryJC, err = decodeJCLayout(jcBytes); err != nil {
				return nil, fmt.Errorf("decode entry_jc: %w", err)
			}
		}
	}
	committedQC, err := decodeQC(committedQCBytes)
	if err != nil {
		return nil, fmt.Errorf("decode committed_qc: %w", err)
	}
	st.LockedQC = *lockedQC
	st.LastCommittedQC = *committedQC
	return st, nil
}

// pinDecode decodes a stored record with the pin's decoder, after the
// magic check the pin's LoadConsensusState makes.
func pinDecode(t *testing.T, val []byte) *ConsensusState {
	t.Helper()
	if !bytes.HasPrefix(val, consensusStateMagicV2) {
		t.Fatalf("not a v2 record (%d bytes)", len(val))
	}
	st, err := pinDecodeConsensusStateV2(val)
	if err != nil {
		t.Fatalf("pin decoder: %v", err)
	}
	return st
}

// pinFuncSource returns the printed source of the top-level function name
// in src, renamed to as.
func pinFuncSource(t *testing.T, src []byte, name, as string) string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name+".go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == name {
			fd.Name.Name = as
			var b bytes.Buffer
			if err := printer.Fprint(&b, fset, fd); err != nil {
				t.Fatal(err)
			}
			return b.String()
		}
	}
	t.Fatalf("function %s not found", name)
	return ""
}

// pinUnavailable skips, or fails under N42_REQUIRE_PIN_SOURCE=1.
func pinUnavailable(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv("N42_REQUIRE_PIN_SOURCE") == "1" {
		t.Fatalf(format+" (N42_REQUIRE_PIN_SOURCE=1)", args...)
	}
	t.Skipf(format, args...)
}

func pinShow(t *testing.T, path string) []byte {
	t.Helper()
	out, err := exec.Command("git", "show", pinCommit+":internal/consensus/hotstuff/"+path).Output()
	if err != nil {
		pinUnavailable(t, "pin %s not available here (%v): the copy is not re-checked", pinCommit, err)
	}
	return out
}

// pinConstValues evaluates the top-level constants and []byte("...")
// variables named in names from src: integer sums of literals, or the
// string of a []byte conversion. Anything else fails the test.
func pinConstValues(t *testing.T, src []byte, names ...string) map[string]string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "pin.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var eval func(ast.Expr) (int64, bool)
	eval = func(x ast.Expr) (int64, bool) {
		switch x := x.(type) {
		case *ast.BasicLit:
			var v int64
			_, err := fmt.Sscan(x.Value, &v)
			return v, x.Kind == token.INT && err == nil
		case *ast.BinaryExpr:
			a, ok1 := eval(x.X)
			b, ok2 := eval(x.Y)
			return a + b, ok1 && ok2 && x.Op == token.ADD
		case *ast.ParenExpr:
			return eval(x.X)
		}
		return 0, false
	}
	out := map[string]string{}
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, sp := range g.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, id := range vs.Names {
				if !want[id.Name] || i >= len(vs.Values) {
					continue
				}
				if c, ok := vs.Values[i].(*ast.CallExpr); ok && len(c.Args) == 1 {
					if lit, ok := c.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						out[id.Name] = lit.Value
						continue
					}
				}
				v, ok := eval(vs.Values[i])
				if !ok {
					t.Fatalf("pin %s: cannot evaluate %s", pinCommit, id.Name)
				}
				out[id.Name] = fmt.Sprint(v)
			}
		}
	}
	for _, n := range names {
		if _, ok := out[n]; !ok {
			t.Fatalf("pin %s does not define %s", pinCommit, n)
		}
	}
	return out
}

func TestFloorEntryPinDecoderSource(t *testing.T) {
	if err := exec.Command("git", "cat-file", "-e", pinCommit+"^{commit}").Run(); err != nil {
		pinUnavailable(t, "pin %s not in this repository: %v", pinCommit, err)
	}
	read := func(path string) []byte {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	pinPersist := pinShow(t, "persistence.go")
	if got, want := pinFuncSource(t, read("floor_entry_pin_decoder_test.go"), "pinDecodeConsensusStateV2", "decodeConsensusStateV2"),
		pinFuncSource(t, pinPersist, "decodeConsensusStateV2", "decodeConsensusStateV2"); got != want {
		t.Fatalf("the copy differs from %s:\n%s\n--- pin:\n%s", pinCommit, got, want)
	}
	if got, want := pinFuncSource(t, read("persistence.go"), "readLenPrefixed", "x"),
		pinFuncSource(t, pinPersist, "readLenPrefixed", "x"); got != want {
		t.Fatal("readLenPrefixed changed since the pin")
	}
	for _, f := range []string{"codec.go", "join_cert.go"} {
		if !bytes.Equal(read(f), pinShow(t, f)) {
			t.Fatalf("%s changed since the pin: the QC/TC/JC decoders the copy calls may differ", f)
		}
	}
	pin := pinConstValues(t, pinPersist, "consensusStateMagicV2", "consensusStateHeaderV2", "sealReservationLen")
	if got := pin["consensusStateMagicV2"]; got != fmt.Sprintf("%q", consensusStateMagicV2) {
		t.Fatalf("record magic: pin %s, now %q", got, consensusStateMagicV2)
	}
	if got := pin["consensusStateHeaderV2"]; got != fmt.Sprint(consensusStateHeaderV2) {
		t.Fatalf("record header: pin %s, now %d", got, consensusStateHeaderV2)
	}
	if got := pin["sealReservationLen"]; got != fmt.Sprint(sealReservationLen) {
		t.Fatalf("seal reservation: pin %s, now %d", got, sealReservationLen)
	}
}
