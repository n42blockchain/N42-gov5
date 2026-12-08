// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/lib/rlp"
)

// The CP1 next-block vector v2 carries real profile-1 headers: P, P+1 and
// P+2 decode under B1 (decodeProfile1Extra) and pass the B3 constants and
// the field rules. internal's TestNextBlockImportVector runs the full
// header check (checkProfile1Header via VerifyHeader) on P+1 with its chain.
// v1's header is synthetic (4-byte extra) and is refused here, which is why
// the Rust clients refused it.
func TestCP1NextBlockVectorV2Profile1Header(t *testing.T) {
	raw, err := os.ReadFile("../../snapshotjoin/testdata/cp1_next_block_vector_v2.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		HeaderP  string `json:"header_p_rlp"`
		HeaderP1 string `json:"header_p1_rlp"`
		BlockP2  string `json:"block_p2_rlp"`
		Extra    struct {
			View   uint64 `json:"view"`
			QCView uint64 `json:"parent_commit_qc_view"`
			QCHash string `json:"parent_commit_qc_block_hash"`
		} `json:"header_p1_extra"`
		HeaderPHash string `json:"header_p_hash"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	unhex := func(s string) []byte {
		b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	header := func(s string) *block.Header {
		h := new(block.Header)
		if err := rlp.DecodeBytes(unhex(s), h); err != nil {
			t.Fatal(err)
		}
		return h
	}
	p2 := new(block.Block)
	if err := rlp.DecodeBytes(unhex(v.BlockP2), p2); err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string]*block.Header{"P": header(v.HeaderP), "P+1": header(v.HeaderP1), "P+2": p2.Header().(*block.Header)} {
		view, qc, seal, err := decodeProfile1Extra(h.Extra)
		if err != nil {
			t.Fatalf("header %s: decodeProfile1Extra: %v", name, err)
		}
		if len(seal) != extraSealLen || qc == nil || view == 0 {
			t.Fatalf("header %s: view %d qc %v seal %d bytes", name, view, qc, len(seal))
		}
		if err := checkProfile1Constants(h); err != nil {
			t.Fatalf("header %s: checkProfile1Constants: %v", name, err)
		}
		if err := checkProfile1Fields(h); err != nil {
			t.Fatalf("header %s: checkProfile1Fields: %v", name, err)
		}
		if name == "P+1" {
			if uint64(view) != v.Extra.View || uint64(qc.View) != v.Extra.QCView || qc.BlockHash.Hex() != v.Extra.QCHash || qc.BlockHash.Hex() != v.HeaderPHash {
				t.Fatalf("header P+1 extra: view %d qc %d %s; vector %+v", view, qc.View, qc.BlockHash.Hex(), v.Extra)
			}
		}
	}

	// v1 is synthetic: its 4-byte extra fails B1.
	raw1, err := os.ReadFile("../../snapshotjoin/testdata/cp1_next_block_vector.json")
	if err != nil {
		t.Fatal(err)
	}
	var v1 struct {
		FileHex string `json:"file_hex"`
	}
	if err := json.Unmarshal(raw1, &v1); err != nil {
		t.Fatal(err)
	}
	b1 := new(block.Block)
	if err := rlp.DecodeBytes(unhex(v1.FileHex), b1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := decodeProfile1Extra(b1.Header().(*block.Header).Extra); !errors.Is(err, ErrProfile1Extra) {
		t.Fatalf("v1 header extra: %v, want ErrProfile1Extra", err)
	}
}
