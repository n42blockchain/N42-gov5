package vm

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/n42blockchain/N42/common/hexutil"
)

// TestFusedOpsVectorContractsFuse pins that the fused-ops vector contracts
// (internal/testdata/profile1/vectors/FUSED_OPS) really exercise the fused
// view: a contract the vector marks fusable gets synthetic opcodes from
// fuseCode, one marked rawSynthetic has its real 0x0c-0x0f bytes remapped,
// and the view never changes a byte other than an opcode at a code position.
func TestFusedOpsVectorContractsFuse(t *testing.T) {
	raw, err := os.ReadFile("../testdata/profile1/vectors/FUSED_OPS/fused_ops_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Contracts []struct {
			Name  string        `json:"name"`
			Code  hexutil.Bytes `json:"code"`
			Fused bool          `json:"fusable"`
			Raw   bool          `json:"rawSynthetic"`
		} `json:"contracts"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	fusable := 0
	for _, c := range v.Contracts {
		analysis := codeBitmap(c.Code)
		view := fuseCode(c.Code, analysis)
		synthetic, remapped := 0, 0
		for pc := range c.Code {
			if view[pc] == c.Code[pc] {
				continue
			}
			if !isCodeFromAnalysis(analysis, uint64(pc)) {
				t.Fatalf("%s: view changes push data at %d", c.Name, pc)
			}
			switch OpCode(view[pc]) {
			case fusedPush1Jump, fusedPush1Jumpi, fusedPush2Jump, fusedPush2Jumpi:
				synthetic++
			case fusedCollision:
				remapped++
			default:
				t.Fatalf("%s: view byte %#x at %d", c.Name, view[pc], pc)
			}
		}
		if c.Fused != (synthetic > 0) {
			t.Errorf("%s: fusable=%v but fuseCode made %d synthetic opcodes", c.Name, c.Fused, synthetic)
		}
		if c.Raw != (remapped > 0) {
			t.Errorf("%s: rawSynthetic=%v but fuseCode remapped %d bytes", c.Name, c.Raw, remapped)
		}
		if pv := plainView(c.Code); c.Raw == bytes.Equal(pv, c.Code) {
			t.Errorf("%s: plainView remap disagrees with rawSynthetic=%v", c.Name, c.Raw)
		}
		if synthetic > 0 {
			fusable++
		}
	}
	if fusable < 20 {
		t.Fatalf("only %d vector contracts fuse", fusable)
	}
}
