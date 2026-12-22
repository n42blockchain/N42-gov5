// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package lcproof

import (
	"errors"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/proto/sync_pb"
)

// A reference ordered trie (independent of common/hash) for TransactionsRoot.
func rStr(b []byte) []byte {
	if len(b) == 1 && b[0] < 0x80 {
		return []byte{b[0]}
	}
	return append(rHdr(0x80, len(b)), b...)
}
func rHdr(base byte, l int) []byte {
	if l < 56 {
		return []byte{base + byte(l)}
	}
	var lb []byte
	for x := l; x > 0; x >>= 8 {
		lb = append([]byte{byte(x)}, lb...)
	}
	return append([]byte{base + 55 + byte(len(lb))}, lb...)
}
func rList(items ...[]byte) []byte {
	var body []byte
	for _, it := range items {
		body = append(body, it...)
	}
	return append(rHdr(0xc0, len(body)), body...)
}
func hp(n []byte, leaf bool) []byte {
	f := byte(0)
	if leaf {
		f = 2
	}
	var out []byte
	if len(n)%2 == 1 {
		out = append(out, (f+1)<<4|n[0])
		n = n[1:]
	} else {
		out = append(out, f<<4)
	}
	for i := 0; i < len(n); i += 2 {
		out = append(out, n[i]<<4|n[i+1])
	}
	return out
}

type kv struct{ k, v []byte }

func ref(enc []byte) []byte {
	if len(enc) < 32 {
		return enc
	}
	return rStr(crypto.Keccak256(enc))
}
func build(p []kv, d int) []byte {
	if len(p) == 1 {
		return rList(rStr(hp(p[0].k[d:], true)), rStr(p[0].v))
	}
	cp := 0
	for {
		ok := true
		for _, x := range p {
			if len(x.k) <= d+cp || x.k[d+cp] != p[0].k[d+cp] {
				ok = false
				break
			}
		}
		if !ok {
			break
		}
		cp++
	}
	if cp > 0 {
		return rList(rStr(hp(p[0].k[d:d+cp], false)), ref(build(p, d+cp)))
	}
	items := make([][]byte, 17)
	for nib := 0; nib < 16; nib++ {
		var g []kv
		for _, x := range p {
			if int(x.k[d]) == nib {
				g = append(g, x)
			}
		}
		if len(g) == 0 {
			items[nib] = []byte{0x80}
		} else {
			items[nib] = ref(build(g, d+1))
		}
	}
	items[16] = []byte{0x80}
	return rList(items...)
}
func refRoot(txs [][]byte) types.Hash {
	var p []kv
	for i, t := range txs {
		kb, _ := rlp.EncodeToBytes(uint64(i))
		var n []byte
		for _, b := range kb {
			n = append(n, b>>4, b&15)
		}
		p = append(p, kv{n, t})
	}
	sort.Slice(p, func(a, b int) bool { return string(p[a].k) < string(p[b].k) })
	return crypto.Keccak256Hash(build(p, 0))
}

func TestTransactionsRootMatchesReference(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for it := 0; it < 300; it++ {
		n := 1 + r.Intn(40)
		txs := make([][]byte, n)
		for i := range txs {
			txs[i] = make([]byte, 2+r.Intn(300))
			r.Read(txs[i])
		}
		if got, want := TransactionsRoot(txs), refRoot(txs); got != want {
			t.Fatalf("iteration %d (%d txs): root %x, reference %x", it, n, got, want)
		}
	}
}

func TestPrepareRefusesShortTransactions(t *testing.T) {
	pins, pkt, _ := okPhoneCase(t)
	for _, short := range [][]byte{{}, {0x00}, {0x80}, {0xc0}, {0xff}} {
		p := pkt
		p.Transactions = [][]byte{short}
		rec := &SigningRecord{Signed: map[uint64]types.Hash{}}
		_, err := PreparePhoneSigning(pins, p, rec)
		var le *Error
		if !errors.As(err, &le) || le.Tag != TagPhone || !strings.Contains(le.Reason, "tx_root") {
			t.Errorf("tx %x: got %v", short, err)
		}
	}
}

func TestQCBlockHashLengthIsFormat(t *testing.T) {
	pins, _, _ := okPhoneCase(t)
	wire, err := (&sync_pb.HotStuffQC{View: 1, BlockHash: make([]byte, 31), SignersBitmap: []byte{0x0f}, AggregateSignature: make([]byte, 96)}).MarshalSSZ()
	if err != nil {
		t.Fatal(err)
	}
	if _, e := decodeQC(wire, pins); e == nil || e.Tag != TagFormat {
		t.Fatalf("31-byte block hash: got %v", e)
	}
}

func TestNilGuards(t *testing.T) {
	pins, pkt, root := okPhoneCase(t)
	for _, p := range []*Pins{nil, {}} {
		if _, err := Verify(pkt.Proof, p); err == nil || !strings.HasPrefix(err.Error(), "format") {
			t.Errorf("Verify with %v pins: %v", p, err)
		}
		if _, err := PreparePhoneSigning(p, pkt, &SigningRecord{}); err == nil {
			t.Error("Prepare with unusable pins accepted")
		}
	}
	if _, err := PreparePhoneSigning(pins, pkt, nil); err == nil || !strings.Contains(err.Error(), "phone") {
		t.Errorf("Prepare nil record: %v", err)
	}
	vb, err := PreparePhoneSigning(pins, pkt, &SigningRecord{})
	if err != nil {
		t.Fatal(err)
	}
	if err := vb.FinishSigning(root, nil); err == nil || !strings.Contains(err.Error(), "phone") {
		t.Errorf("Finish nil record: %v", err)
	}
}
