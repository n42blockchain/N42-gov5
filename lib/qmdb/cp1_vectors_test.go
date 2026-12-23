package qmdb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The CP1 FMT_03 (N42QMDB\x03) vectors published by n42-rs. Keys and values
// follow the generator the files themselves show: key(i) = BE64(i) || 0xcd*24,
// value(gen, i) = [gen, i mod 251] (gen 1 first write, 2 rewrite).

const cp1VectorsSHA256 = "e4b6f801601cca486fe5ff077714d6ea13899e2d9980eadb724eb442b9d8fc3b"

type cp1Vector struct {
	File        string `json:"file"`
	ChainID     uint64 `json:"chainId"`
	GenesisHash string `json:"genesisHash"`
	BlockNumber uint64 `json:"blockNumber"`
	BlockHash   string `json:"blockHash"`
	Root        string `json:"root"`
	NextSlot    uint64 `json:"nextSlot"`
	Live        uint64 `json:"live"`
	Bytes       int    `json:"bytes"`
	Tombstones  uint64 `json:"tombstonesHeader"`
}

func cp1Hash(t *testing.T, s string) Hash {
	t.Helper()
	raw, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil || len(raw) != 32 {
		t.Fatalf("bad hash %q", s)
	}
	var h Hash
	copy(h[:], raw)
	return h
}

func cp1Vectors(t *testing.T) []cp1Vector {
	t.Helper()
	raw, err := os.ReadFile("testdata/cp1/cp1_fmt03_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != cp1VectorsSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, cp1VectorsSHA256)
	}
	var doc struct {
		Vectors []cp1Vector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Vectors) != 4 {
		t.Fatalf("%d vectors, want 4", len(doc.Vectors))
	}
	return doc.Vectors
}

func cp1Key(i uint64) Hash {
	var k Hash
	for j := 0; j < 8; j++ {
		k[j] = byte(i >> (56 - 8*j))
	}
	for j := 8; j < 32; j++ {
		k[j] = 0xcd
	}
	return k
}

func cp1Value(gen byte, i uint64) []byte { return []byte{gen, byte(i % 251)} }

// cp1Build rebuilds the state each vector's "about" describes.
func cp1Build(t *testing.T, file string) *Tree {
	tr := New()
	set := func(gen byte, from, to uint64) {
		for i := from; i < to; i++ {
			tr.Set(cp1Key(i), cp1Value(gen, i))
		}
	}
	del := func(from, to uint64) {
		for i := from; i < to; i++ {
			tr.Delete(cp1Key(i))
		}
	}
	switch file {
	case "cp1_fmt03_hollow_twig.n42qmdb":
		set(1, 0, 2100)
		del(0, 2048)
	case "cp1_fmt03_tombstones_across_boundary.n42qmdb":
		set(1, 0, 4000)
		set(2, 2000, 2100)
	case "cp1_fmt03_open_twig.n42qmdb":
		set(1, 0, 300)
		set(2, 0, 50)
		del(100, 110)
	case "cp1_fmt03_open_twig_all_dead.n42qmdb":
		set(1, 0, 10)
		del(0, 10)
	default:
		t.Fatalf("no builder for %s", file)
	}
	return tr
}

func TestCP1VectorsReader(t *testing.T) {
	for _, v := range cp1Vectors(t) {
		t.Run(v.File, func(t *testing.T) {
			enc, err := os.ReadFile(filepath.Join("testdata/cp1", v.File))
			if err != nil {
				t.Fatal(err)
			}
			if len(enc) != v.Bytes {
				t.Fatalf("file is %d bytes, json says %d", len(enc), v.Bytes)
			}
			tree, ver, err := ImportPortableSnapshot(enc, v.ChainID, cp1Hash(t, v.GenesisHash))
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			if got, want := tree.Root(), cp1Hash(t, v.Root); got != want {
				t.Fatalf("rebuilt root %x, json %x", got, want)
			}
			if ver.Format != PortableFormatTombstone || ver.LiveCount != v.Live || ver.Tombstones != v.Tombstones ||
				ver.Metadata.NextSlot != v.NextSlot || ver.Metadata.BlockNumber != v.BlockNumber ||
				ver.Metadata.BlockHash != cp1Hash(t, v.BlockHash) || ver.Metadata.Root != cp1Hash(t, v.Root) {
				t.Fatalf("verification %+v does not match json %+v", ver, v)
			}
		})
	}
}

func TestCP1VectorsWriter(t *testing.T) {
	for _, v := range cp1Vectors(t) {
		t.Run(v.File, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("testdata/cp1", v.File))
			if err != nil {
				t.Fatal(err)
			}
			tr := cp1Build(t, v.File)
			md := PortableSnapshotMetadata{ChainID: v.ChainID, GenesisHash: cp1Hash(t, v.GenesisHash),
				BlockNumber: v.BlockNumber, BlockHash: cp1Hash(t, v.BlockHash), Root: tr.Root(), NextSlot: tr.NextSlot()}
			if md.Root != cp1Hash(t, v.Root) || md.NextSlot != v.NextSlot {
				t.Fatalf("rebuilt state: root %x next slot %d, json %x / %d", md.Root, md.NextSlot, cp1Hash(t, v.Root), v.NextSlot)
			}
			var buf bytes.Buffer
			if _, err := WritePortableSnapshotTombstone(&buf, md, tr, nil); err != nil {
				t.Fatal(err)
			}
			got := buf.Bytes()
			if !bytes.Equal(got, want) {
				off := 0
				for off < len(got) && off < len(want) && got[off] == want[off] {
					off++
				}
				t.Fatalf("bytes differ at offset %d (got %d bytes, want %d)", off, len(got), len(want))
			}
		})
	}
}
