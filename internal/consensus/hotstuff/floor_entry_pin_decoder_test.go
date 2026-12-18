// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// N5: the record decoder of the pin 3fc75ccb (the rollback binary), copied
// verbatim so the floor-entry records are decoded by the pin's own code in
// every test run, not by a replica of its offsets. Only the name differs.
// TestFloorEntryPinDecoderSource checks the copy against `git show
// 3fc75ccb` and that the helpers it calls (codec.go, join_cert.go,
// readLenPrefixed) are unchanged since the pin, when that commit is in the
// local repository.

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

func pinShow(t *testing.T, path string) []byte {
	t.Helper()
	out, err := exec.Command("git", "show", pinCommit+":internal/consensus/hotstuff/"+path).Output()
	if err != nil {
		t.Skipf("pin %s not available here (%v): the copy is not re-checked", pinCommit, err)
	}
	return out
}

func TestFloorEntryPinDecoderSource(t *testing.T) {
	if err := exec.Command("git", "cat-file", "-e", pinCommit+"^{commit}").Run(); err != nil {
		t.Skipf("pin %s not in this repository: %v", pinCommit, err)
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
	for _, c := range []string{"consensusStateMagicV2", "consensusStateHeaderV2", "sealReservationLen"} {
		if !bytes.Contains(pinPersist, []byte(fmt.Sprintf("%s = ", c))) {
			t.Fatalf("%s not defined in the pin", c)
		}
	}
	if consensusStateHeaderV2 != 8+8+4+8+32+8+32 || sealReservationLen != 8+32 || string(consensusStateMagicV2) != "N42HSSv2" {
		t.Fatal("record constants changed since the pin")
	}
}
