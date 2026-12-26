package v11

import (
	"bytes"
	"errors"
	"fmt"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/sync/syncwire"
)

// codePeer serves codes and ends an answer before a code with which it would hold more
// than limit bytes, 0 for no limit.
func codePeer(name string, codes map[types.Hash][]byte, limit int, asked *int) *Peer {
	r := &Responder{CodeOf: func(h syncwire.Hash) []byte { return codes[types.Hash(h)] }}
	return LoopbackPeer(name, r, func(_ string, req, reply []byte) []byte {
		*asked++
		if limit == 0 {
			return reply
		}
		var out []byte
		hashes, _ := syncwire.DecodeCodeRequest(req)
		size := 0
		for _, h := range hashes {
			if size += len(codes[types.Hash(h)]); size > limit && out != nil {
				break
			}
			ServeCode(r.CodeOf, []syncwire.Hash{h}, func(b []byte) bool { out = append(out, b...); return true })
		}
		return out
	})
}

// One code may have 65,536 bytes and no more, at the giver and at the taker.
func TestLargestCode(t *testing.T) {
	const most = 65536
	for _, size := range []int{1, 49152, 49153, most, most + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			code := bytes.Repeat([]byte{0xfe}, size)
			h := crypto.Keccak256Hash(code)
			var reply []byte
			ServeCode(func(syncwire.Hash) []byte { return code }, []syncwire.Hash{syncwire.Hash(h)},
				func(b []byte) bool { reply = append(reply, b...); return true })
			got, err := ReadCode(bytes.NewReader(reply), 1)
			if err != nil || len(got) != 1 || size <= most != bytes.Equal(got[0], code) || size > most && got[0] != nil {
				t.Fatalf("given: %d codes, %v", len(got), err)
			}
			// A giver without the limit.
			got, err = ReadCode(bytes.NewReader(syncwire.AppendChunk(nil, syncwire.CodeSuccess, nil, code)), 1)
			if size <= most {
				if err != nil || len(got) != 1 || !bytes.Equal(got[0], code) {
					t.Fatalf("taken: %d codes, %v", len(got), err)
				}
			} else if !errors.Is(err, syncwire.ErrTooLarge) {
				t.Fatalf("a longer code: %d codes, %v", len(got), err)
			}
		})
	}
}

// Codes that don't fit into one answer together come in several. A source without a
// code costs its turn and no fault.
func TestCodesInSeveralAnswers(t *testing.T) {
	codes, need := map[types.Hash][]byte{}, map[types.Hash]bool{}
	for i := range 300 { // more than one question holds
		size := 100
		if i < 5 {
			size = 65536
		}
		code := bytes.Repeat([]byte{byte(i), byte(i >> 8)}, size/2)
		h := crypto.Keccak256Hash(code)
		codes[h], need[h] = code, true
	}
	for _, limit := range []int{0, 65536, 2*65536 - 1, 1 << 20} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			var asked, without int
			lacks := codePeer("without", nil, 0, &without)
			src := testSources(lacks, codePeer("with", codes, limit, &asked))
			src.kept.codes = map[types.Hash][]byte{}
			if err := src.fetchCodes(need); err != nil {
				t.Fatal(err)
			}
			for h := range need {
				if !bytes.Equal(src.kept.codes[h], codes[h]) {
					t.Fatalf("code %x: %d bytes", h, len(src.kept.codes[h]))
				}
			}
			if limit == 0 && asked != 2 || limit == 65536 && asked < 5 {
				t.Errorf("%d answers", asked)
			}
			if without == 0 || src.faults[lacks] != 0 {
				t.Errorf("the source without a code: asked %d times, %d faults", without, src.faults[lacks])
			}
		})
	}
}
