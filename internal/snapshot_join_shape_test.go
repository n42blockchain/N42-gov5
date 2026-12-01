package internal

import (
	"encoding/hex"
	"os"

	"context"
	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/lib/rlp"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// The CP1 bundle shape the writer must produce and the reader must demand.

func TestSnapshotJoinWriterShape(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	raw, err := readFile(filepath.Join(f.bundle, snapshotjoin.FileAnchor))
	if err != nil {
		t.Fatal(err)
	}
	a, err := snapshotjoin.DecodeAnchor(raw)
	if err != nil {
		t.Fatal(err)
	}
	// P = 6: the chain runs P+1 down to max(P-255, 1) = 1, exactly.
	if top, low := a.Headers[0].Number.Uint64(), a.Headers[len(a.Headers)-1].Number.Uint64(); top != f.pivot+1 || low != 1 || len(a.Headers) != int(f.pivot)+1 {
		t.Fatalf("anchor headers %d..%d (%d), want %d..1", top, low, len(a.Headers), f.pivot+1)
	}
	if a.QC.BlockHash != f.blocks[f.pivot].Hash() {
		t.Fatalf("QC names %x, want block P+1", a.QC.BlockHash)
	}
	// The header files are raw canonical RLP, not hex text.
	for _, name := range []string{snapshotjoin.FileHeader, snapshotjoin.FileNextHeader} {
		data, err := readFile(filepath.Join(f.bundle, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(strings.TrimSpace(string(data)), "0x") {
			t.Fatalf("%s is hex encoded", name)
		}
		h := new(block.Header)
		if err := rlpDecode(data, h); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// TestSnapshotJoinFindAnchorBounds: the QC block lies in P+1..P+256 and the
// headers run to exactly max(P-255, 1); a QC at P or P+257 yields no anchor.
func TestSnapshotJoinFindAnchorBounds(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	id, err := snapshotjoin.IdentityFor(f.cfg, f.genesis.Hash())
	if err != nil {
		t.Fatal(err)
	}
	const chainLen = 700
	for _, tc := range []struct {
		name      string
		pivot, qc uint64
		wantLow   uint64 // 0: no anchor
	}{
		{"small-P+1", 6, 7, 1},
		{"small-P+256", 6, 262, 1},
		{"small-P+257", 6, 263, 0},
		{"small-P", 6, 6, 0},
		{"P-256-P+1", 256, 257, 1},
		{"P-257-P+1", 257, 258, 2},
		{"large-P+1", 300, 301, 45},
		{"large-P+256", 300, 556, 45},
		{"large-P+257", 300, 557, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openP1DB(t, filepath.Join(t.TempDir(), "src"))
			var hashes [chainLen + 1]types.Hash
			if err := db.Update(context.Background(), func(tx kv.RwTx) error {
				parent := f.genesis.Hash()
				for n := uint64(1); n <= chainLen; n++ {
					h := &block.Header{Number: uint256.NewInt(n), ParentHash: parent, Time: n}
					hashes[n] = h.Hash()
					parent = hashes[n]
					rawdb.WriteHeader(tx, h)
					if err := rawdb.WriteCanonicalHash(tx, hashes[n], n); err != nil {
						return err
					}
				}
				qc := f.b.commitQC(1000+tc.qc, hashes[tc.qc], 0, 1, 2)
				return hotstuff.SaveConsensusState(tx, &hotstuff.ConsensusState{View: 2000, LastCommittedQC: *qc})
			}); err != nil {
				t.Fatal(err)
			}
			var a *snapshotjoin.Anchor
			if err := db.View(context.Background(), func(tx kv.Tx) error {
				var err error
				a, err = snapshotjoin.FindAnchor(tx, id, tc.pivot, hashes[tc.pivot], 1)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if tc.wantLow == 0 {
				if a != nil {
					t.Fatalf("anchor on block %d for pivot %d, want none", a.Headers[0].Number, tc.pivot)
				}
				return
			}
			if a == nil {
				t.Fatal("no anchor")
			}
			top, low := a.Headers[0].Number.Uint64(), a.Headers[len(a.Headers)-1].Number.Uint64()
			if top != tc.qc || low != tc.wantLow || uint64(len(a.Headers)) != top-low+1 {
				t.Fatalf("anchor headers %d..%d (%d), want %d..%d", top, low, len(a.Headers), tc.qc, tc.wantLow)
			}
			if _, _, err := id.VerifyAnchor(a, tc.pivot, 1); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSnapshotJoinShapeRefusals(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	raw, err := readFile(filepath.Join(f.bundle, snapshotjoin.FileAnchor))
	if err != nil {
		t.Fatal(err)
	}
	anchor, err := snapshotjoin.DecodeAnchor(raw)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		tamper func(dir string)
		want   string
	}{
		{"short-chain", func(dir string) {
			a := *anchor
			a.Headers = a.Headers[:len(a.Headers)-1]
			enc, _ := snapshotjoin.EncodeAnchor(&a)
			rewrite(t, dir, snapshotjoin.FileAnchor, enc)
		}, "exactly max(P-255, 1)"},
		{"qc-names-P", func(dir string) {
			a := snapshotjoin.Anchor{
				QC:      f.b.commitQC(anchor.QC.View, f.blocks[f.pivot-1].Hash(), 0, 1, 2),
				Headers: anchor.Headers[1:],
			}
			enc, _ := snapshotjoin.EncodeAnchor(&a)
			rewrite(t, dir, snapshotjoin.FileAnchor, enc)
		}, "must name a block in"},
		{"hex-header-file", func(dir string) {
			data, err := readFile(filepath.Join(dir, snapshotjoin.FileHeader))
			if err != nil {
				t.Fatal(err)
			}
			rewrite(t, dir, snapshotjoin.FileHeader, []byte("0x"+hexString(data)+"\n"))
		}, "hex-encoded header"},
		{"hex-next-header-file", func(dir string) {
			data, err := readFile(filepath.Join(dir, snapshotjoin.FileNextHeader))
			if err != nil {
				t.Fatal(err)
			}
			rewrite(t, dir, snapshotjoin.FileNextHeader, []byte("0x"+hexString(data)))
		}, "hex-encoded header"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := copyBundle(t, f.bundle)
			c.tamper(dir)
			db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
			if _, err := f.importInto(t, db, dir, nil); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error containing %q", err, c.want)
			}
		})
	}
}

// TestSnapshotJoinRefusesNonEmptyDatadir: a second import over an installed
// snapshot is refused before anything is written.
func TestSnapshotJoinRefusesNonEmptyDatadir(t *testing.T) {
	f := buildSnapshotJoinFixture(t)
	db := openP1DB(t, filepath.Join(t.TempDir(), "joiner"))
	if _, err := f.importInto(t, db, f.bundle, nil); err != nil {
		t.Fatal(err)
	}
	err := db.Update(context.Background(), func(tx kv.RwTx) error {
		_, err := snapshotjoin.Import(tx, f.cfg, f.genesis.Hash(), f.bundle, nil)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "datadir is not empty") {
		t.Fatalf("got %v, want a non-empty datadir refusal", err)
	}
}

func readFile(p string) ([]byte, error)  { return os.ReadFile(p) }
func rlpDecode(data []byte, v any) error { return rlp.DecodeBytes(data, v) }
func hexString(b []byte) string          { return hex.EncodeToString(b) }
