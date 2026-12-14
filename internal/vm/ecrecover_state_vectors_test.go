package vm

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/params"
)

// Cross-client ecrecover vectors across account code states
// (docs/DIFFERENTIAL_CORPUS.md, "Required vectors: ecrecover across account code states").
// Set N42_UPDATE_ECREC_VECTORS=1 to rewrite the committed file.

const ecrecStateSchema = "n42-ecrecover-state-2"

const ecrecStateFile = "../../testdata/corpus/ecrecover-state/vectors.json"

type ecrecCell struct {
	ID            string `json:"id"`
	CodeState     string `json:"code_state,omitempty"`
	InputKind     string `json:"input_kind"`
	Signer        string `json:"signer,omitempty"`
	Input         string `json:"input"`
	Output        string `json:"output"`
	Gas           uint64 `json:"gas"`
	Supplementary bool   `json:"supplementary,omitempty"`
}

type ecrecStateFileDoc struct {
	Schema   string      `json:"schema"`
	Note     string      `json:"note"`
	Contract string      `json:"precompile"`
	Cells    []ecrecCell `json:"cells"`
}

func ecrecSeedKey(t *testing.T, i int) []byte {
	t.Helper()
	return crypto.Keccak256([]byte("n42-ecrecover-state-1/" + string(rune('0'+i))))
}

// Probe cells recomputed independently (pure Python secp256k1 and
// libsecp256k1) by the 2026-12-14 review; inputs derive from empty/valid.
var ecrecProbeCells = []struct{ kind, input, output string }{
	{"high_s",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001bec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f9d9c70d7a4944886a26d664ead0eb34b4d04ff001c589cc2c228ecba1bb45c237",
		"000000000000000000000000fd5de5cf1b54d7c844f7ece006b067c680f69e2c"},
	{"flip_s_byte",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f92638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0b",
		"000000000000000000000000aedb8849fbf54e5a20f87c866d1a58f05741e91e"},
	{"flip_r_byte",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f82638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0a",
		"000000000000000000000000e0ac534387114d07e87aa58076ecc94a74d5bf53"},
	{"flip_hash_byte",
		"04051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f92638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0a",
		"000000000000000000000000bdd44193bb2556f64d711edd7cf956c20f3be582"},
	{"r_zero",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001c00000000000000000000000000000000000000000000000000000000000000002638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0a",
		""},
	{"s_zero",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f90000000000000000000000000000000000000000000000000000000000000000",
		""},
	{"r_eq_n",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cfffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd03641412638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0a",
		""},
	{"s_eq_n",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f9fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141",
		""},
	{"s_max_valid",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f9fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364140",
		"00000000000000000000000012914873ee24a0fbfc4e58750e5ae7d124d4ecd8"},
	{"v_word_high_byte",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084010000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f92638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0a",
		""},
	{"v_raw_0",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d0840000000000000000000000000000000000000000000000000000000000000001ec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f92638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0a",
		""},
	{"v_raw_1",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d0840000000000000000000000000000000000000000000000000000000000000001ec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f92638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0a",
		""},
	{"short_input_97",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f926",
		"000000000000000000000000e61e1fc4574ee3890135a5632dd19d08d7d26e5b"},
	{"long_input_160",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001cec74131dea6662607cc5b75270f93d785f8bec131b83be829470f280e15fa7f92638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0aabababababababababababababababababababababababababababababababab",
		"000000000000000000000000fd5de5cf1b54d7c844f7ece006b067c680f69e2c"},
	{"empty_input",
		"",
		""},
	{"r_not_on_curve",
		"05051e4f8b0d2063dca8bd77f53b4ab704fbe3fe07e13517ece4b0588045d084000000000000000000000000000000000000000000000000000000000000001c00000000000000000000000000000000000000000000000000000000000000052638f285b6bb7795d9299b152f14cb49ea5eece4e9bed40f9d4392eb14f07f0a",
		""},
}

// ecrecStateNote documents the classes in the file.
const ecrecStateNote = "ecrecover is state-independent: the output depends only on the input. code_state names the signer slot only (key i+1); account code states are covered by block-fixture.json, where the call really goes through accounts with those code states. Classes in input_kind: valid; s_ge_n (s forced above N); bad_v (v word = 29); probe cells (supplementary, recomputed independently): high_s (s replaced by N-s with v flipped, still recovers: no low-s rule), flip_s_byte / flip_r_byte / flip_hash_byte (a flipped byte recovers ANOTHER non-empty address), r_zero, s_zero, r_eq_n, s_eq_n, s_max_valid (s = N-1), r_not_on_curve (x = r has no curve point), v_word_high_byte (v word has a nonzero high byte), v_raw_0 / v_raw_1 (v not 27/28), short_input_97 (zero-padded on the right), long_input_160 (extra bytes ignored), empty_input. Gas is 3000 for every input length."

func buildEcrecStateVectors(t *testing.T) []byte {
	t.Helper()
	states := []string{"empty", "delegation", "contract"}
	doc := ecrecStateFileDoc{
		Schema:   ecrecStateSchema,
		Contract: "0x0000000000000000000000000000000000000001",
		Note:     ecrecStateNote,
	}
	var badVCells []ecrecCell
	for i, st := range states {
		key, err := crypto.ToECDSA(ecrecSeedKey(t, i+1))
		if err != nil {
			t.Fatal(err)
		}
		signer := crypto.PubkeyToAddress(key.PublicKey)
		hash := crypto.Keccak256([]byte("n42-ecrecover-state-1/msg/" + string(rune('0'+i+1))))
		sig, err := crypto.Sign(hash, key)
		if err != nil {
			t.Fatal(err)
		}
		mk := func(v byte, mutate func(s []byte)) []byte {
			in := make([]byte, 128)
			copy(in[0:32], hash)
			in[63] = v
			copy(in[64:96], sig[0:32])
			copy(in[96:128], sig[32:64])
			if mutate != nil {
				mutate(in[96:128])
			}
			return in
		}
		valid := mk(sig[64]+27, nil)
		sGeN := mk(sig[64]+27, func(s []byte) {
			for j := 0; j < 17; j++ {
				s[j] = 0xff
			}
		})
		expect := hex.EncodeToString(types.LeftPadBytes(signer[:], 32))
		add := func(kind string, in []byte, out string, supplementary bool) {
			cells := &doc.Cells
			if supplementary {
				cells = &badVCells
			}
			*cells = append(*cells, ecrecCell{
				ID: st + "/" + kind, CodeState: st, InputKind: kind, Signer: signer.Hex(),
				Input: hex.EncodeToString(in), Output: out, Gas: params.EcrecoverGas, Supplementary: supplementary,
			})
		}
		add("valid", valid, expect, false)
		add("s_ge_n", sGeN, "", false)
		badV := mk(29, nil)
		add("bad_v", badV, "", true)
	}
	// Supplementary bad-v cells follow the six matrix cells, then the probes.
	doc.Cells = append(doc.Cells, badVCells...)
	for _, p := range ecrecProbeCells {
		doc.Cells = append(doc.Cells, ecrecCell{
			ID: "probe/" + p.kind, InputKind: p.kind, Input: p.input, Output: p.output,
			Gas: params.EcrecoverGas, Supplementary: true,
		})
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(out, '\n')
}

func TestEcrecoverStateVectors(t *testing.T) {
	got := buildEcrecStateVectors(t)
	if os.Getenv("N42_UPDATE_ECREC_VECTORS") == "1" {
		if err := os.MkdirAll(filepath.Dir(ecrecStateFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ecrecStateFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(ecrecStateFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("regenerated vectors differ from committed file; rerun with N42_UPDATE_ECREC_VECTORS=1")
	}

	var doc ecrecStateFileDoc
	if err := json.Unmarshal(want, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Schema != ecrecStateSchema || len(doc.Cells) != 25 {
		t.Fatalf("unexpected schema/cell count: %s %d", doc.Schema, len(doc.Cells))
	}
	p := PrecompiledContractsHomestead[types.BytesToAddress([]byte{1})]
	for _, c := range doc.Cells {
		in, _ := hex.DecodeString(c.Input)
		// The precompile accepts any input length (zero-padded on the right,
		// extra bytes ignored); gas is fixed at 3000.
		if c.Gas != 3000 {
			t.Fatalf("%s: bad gas", c.ID)
		}
		if g := p.RequiredGas(in); g != c.Gas {
			t.Fatalf("%s: gas %d != %d", c.ID, g, c.Gas)
		}
		out, err := p.Run(in)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		if hex.EncodeToString(out) != c.Output {
			t.Fatalf("%s: output %x want %s", c.ID, out, c.Output)
		}
	}
}
