// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// ExportOptions tunes ExportBundle.
type ExportOptions struct {
	// ChainID, when non-zero, must equal the source chain's ID.
	ChainID uint64
	// Wait bounds how long the exporter polls for header(P+1) and a commit
	// QC reaching it. On a running node the applied pivot is usually not
	// committed yet when the state is read; the anchor appears a few blocks
	// later. Zero: one look only (a stopped node).
	Wait time.Duration
	// Poll is the interval between looks (default 500 ms).
	Poll time.Duration
	// AllowLaterAnchor accepts an anchor QC that names a block above P+1.
	// Without it the export fails: an importer that adopts the anchor QC
	// only for P+1 starts without it (n42-26), so another pivot is needed.
	AllowLaterAnchor bool
	// Logger receives progress (default log.New()).
	Logger log.Logger
	// OnStateRead, when set, is called once the state of the pivot has been
	// read and its read transaction closed, before the anchor is looked for.
	OnStateRead func(pivot uint64, hash types.Hash)
	// OmitEmptyCounts writes the manifest in the shape of the pin exporter:
	// no empty_counts_complete flag and none of the three counters. It
	// reproduces bundles (and the frozen v2 vector) written before the
	// counters existed.
	OmitEmptyCounts bool
}

// ExportBundle writes the bundle of db's applied QMDB head P into dir. One
// read transaction binds the JSONL, the portable snapshot and block P to
// the same tree; later read transactions find header(P+1) and the commit QC
// anchoring it. Nothing is published unless the tree's root equals
// header(P+1).Root and the anchor verifies against the genesis set.
func ExportBundle(ctx context.Context, db kv.RoDB, dir string, opts ExportOptions) (*Manifest, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := CheckExportDir(dir); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(dir, ".stage-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	st, err := StageState(ctx, db, stage, opts)
	if err != nil {
		return nil, err
	}
	if opts.OnStateRead != nil {
		opts.OnStateRead(st.PivotNumber, st.PivotHash)
	}
	return finishBundle(ctx, db, stage, dir, opts, os.Rename)
}

// FileStage names the record of a staged state (StagedState), written last.
const FileStage = "stage.json"

// StagedState describes the state half of a bundle that StageState wrote:
// the JSONL, the portable snapshot, header(P) and block P of one read
// transaction, with their digests. FinishBundle completes it once the
// anchor exists.
type StagedState struct {
	ChainID      uint64     `json:"chain_id"`
	GenesisHash  types.Hash `json:"genesis_hash"`
	PivotNumber  uint64     `json:"pivot_number"`
	PivotHash    types.Hash `json:"pivot_hash"`
	Root         types.Hash `json:"root"`
	NextSlot     uint64     `json:"qmdb_next_slot"`
	LiveLeaves   uint64     `json:"qmdb_live_leaves"`
	Accounts     uint64     `json:"accounts"`
	StorageSlots uint64     `json:"storage_slots"`
	// EmptyAccounts counts the exported accounts with nonce 0, balance 0 and
	// no code; EmptyWithStorage those of them with a storage slot.
	EmptyCountsComplete bool              `json:"empty_counts_complete,omitempty"`
	EmptyAccounts       uint64            `json:"empty_accounts"`
	EmptyWithStorage    uint64            `json:"empty_accounts_with_storage"`
	RetainedEmpty       uint64            `json:"retained_empty"`
	Files               map[string]string `json:"files_sha256"`
}

// stagedFiles are the files StageState writes.
var stagedFiles = []string{FileState, FileQMDB, FileHeader, FileBlock}

// ReadStagedState reads the record of a stage directory. A stage without
// its record is incomplete.
func ReadStagedState(stage string) (*StagedState, error) {
	raw, err := os.ReadFile(filepath.Join(stage, FileStage))
	if err != nil {
		return nil, fmt.Errorf("staged state: %w", err)
	}
	st := new(StagedState)
	if err := json.Unmarshal(raw, st); err != nil {
		return nil, fmt.Errorf("staged state %s: %w", stage, err)
	}
	return st, nil
}

// StageState writes the state half of the bundle of db's applied QMDB head
// P into stage (an existing, empty directory): the JSONL, the portable
// snapshot, header(P) and block P, all from one read transaction, then
// FileStage. Every file is synced before the record is written.
func StageState(ctx context.Context, db kv.RoDB, stage string, opts ExportOptions) (*StagedState, error) {
	if opts.Logger == nil {
		opts.Logger = log.New()
	}
	started := time.Now()
	var (
		cfg        *params.ChainConfig
		pivot      *block.Header
		pivotBlock []byte
		st         StagedState
	)
	newFile := func(name string) (*os.File, error) {
		return os.OpenFile(filepath.Join(stage, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	}
	if err := db.View(ctx, func(tx kv.Tx) error {
		number, hash, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil {
			return fmt.Errorf("read QMDB applied head: %w", err)
		}
		if !ok {
			return errors.New("the database has no QMDB applied marker")
		}
		if st.GenesisHash, err = rawdb.ReadCanonicalHash(tx, 0); err != nil {
			return err
		}
		if cfg, err = rawdb.ReadChainConfig(tx, st.GenesisHash); err != nil {
			return err
		}
		if cfg == nil || cfg.ChainID == nil || !cfg.ChainID.IsUint64() {
			return errors.New("the database has no chain config with a uint64 chain ID")
		}
		if opts.ChainID != 0 && cfg.ChainID.Uint64() != opts.ChainID {
			return fmt.Errorf("chain ID %d does not match the source chain config %d", opts.ChainID, cfg.ChainID.Uint64())
		}
		if !cfg.IsProfile1() {
			return errors.New("the bundle is defined for profile-1 chains only")
		}
		blk := rawdb.ReadBlock(tx, hash, number)
		if blk == nil {
			return fmt.Errorf("applied block %d %x is absent", number, hash)
		}
		if blk.Hash() != hash {
			return fmt.Errorf("applied block hash mismatch: marker %x, block %x", hash, blk.Hash())
		}
		if err := checkBodyRead(blk); err != nil {
			return fmt.Errorf("applied block %d: %w", number, err)
		}
		if pivotBlock, err = rlp.EncodeToBytes(blk); err != nil {
			return fmt.Errorf("encode block %d: %w", number, err)
		}
		pivot = blk.Header().(*block.Header)

		computer := commitment.NewQMDBRootComputer()
		computer.SetCold(tx)
		if err := computer.LoadFrom(tx); err != nil {
			return fmt.Errorf("load QMDB forest: %w", err)
		}
		tree := computer.Tree()
		if err := tree.VerifyPersistedValues(tx); err != nil {
			return fmt.Errorf("authenticate QMDB live entries: %w", err)
		}
		if tree.LastTwigDead() {
			return errLastTwigDead
		}
		root := tree.Root()
		st.Root, st.NextSlot, st.LiveLeaves = types.Hash(root), tree.NextSlot(), uint64(tree.LiveCount())

		// The JSONL: every row a leaf of the tree, every live leaf a row.
		out, err := newFile(FileState)
		if err != nil {
			return err
		}
		buffered := bufio.NewWriterSize(out, 4<<20)
		encoder := json.NewEncoder(buffered)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(map[string]string{"root": types.Hash(root).Hex()}); err != nil {
			_ = out.Close()
			return err
		}
		var empties EmptyCounts
		if st.Accounts, st.StorageSlots, err = ExportAccountsCounted(tx, tree, encoder, 0, opts.Logger, started, &empties); err != nil {
			_ = out.Close()
			return err
		}
		st.setEmptyCounts(empties)
		if err := checkRetainedEmpty(st.RetainedEmpty); err != nil {
			_ = out.Close()
			return err
		}
		if err := closeSynced(out, buffered); err != nil {
			return err
		}

		// The portable snapshot of the same tree, labelled with the pivot.
		qf, err := newFile(FileQMDB)
		if err != nil {
			return err
		}
		qbuf := bufio.NewWriterSize(qf, 1<<20)
		md := qmdb.PortableSnapshotMetadata{
			ChainID:     cfg.ChainID.Uint64(),
			GenesisHash: qmdb.Hash(st.GenesisHash),
			BlockNumber: number,
			BlockHash:   qmdb.Hash(hash),
			Root:        root,
			NextSlot:    st.NextSlot,
		}
		if _, err := qmdb.WritePortableSnapshotTombstone(qbuf, md, tree, tx); err != nil {
			_ = qf.Close()
			return fmt.Errorf("write portable snapshot: %w", err)
		}
		return closeSynced(qf, qbuf)
	}); err != nil {
		return nil, err
	}
	st.ChainID = cfg.ChainID.Uint64()
	st.PivotNumber, st.PivotHash = pivot.Number.Uint64(), pivot.Hash()
	headerRLP, err := rlp.EncodeToBytes(pivot)
	if err != nil {
		return nil, err
	}
	for _, f := range []struct {
		name string
		data []byte
	}{{FileHeader, headerRLP}, {FileBlock, pivotBlock}} {
		if err := writeAtomic(filepath.Join(stage, f.name), f.data); err != nil {
			return nil, err
		}
	}
	st.Files = map[string]string{}
	for _, name := range stagedFiles {
		d, err := fileDigest(filepath.Join(stage, name))
		if err != nil {
			return nil, err
		}
		st.Files[name] = d
	}
	raw, err := json.MarshalIndent(&st, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(filepath.Join(stage, FileStage), append(raw, '\n')); err != nil {
		return nil, err
	}
	if err := syncDir(stage); err != nil {
		return nil, err
	}
	opts.Logger.Info("snapshot bundle: state read", "pivot", st.PivotNumber, "hash", st.PivotHash, "root", st.Root,
		"accounts", st.Accounts, "storageSlots", st.StorageSlots, "liveLeaves", st.LiveLeaves,
		"emptyAccounts", st.EmptyAccounts, "emptyAccountsWithStorage", st.EmptyWithStorage, "retainedEmpty", st.RetainedEmpty, "elapsed", time.Since(started).Round(time.Millisecond))
	return &st, nil
}

// FinishBundle completes the state staged in stage (StageState) into dir,
// an empty export directory: it finds header(P+1) and a commit QC reaching
// it in db, checks them against the staged root, and publishes the bundle.
// The staged files are hard-linked (copied where links fail) and stay in
// stage, so a failed finish can be retried and every finish of the same
// stage on the same chain writes the same bytes.
func FinishBundle(ctx context.Context, db kv.RoDB, stage, dir string, opts ExportOptions) (*Manifest, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := CheckExportDir(dir); err != nil {
		return nil, err
	}
	return finishBundle(ctx, db, stage, dir, opts, linkOrCopy)
}

func finishBundle(ctx context.Context, db kv.RoDB, stage, dir string, opts ExportOptions, place func(from, to string) error) (*Manifest, error) {
	if opts.Logger == nil {
		opts.Logger = log.New()
	}
	if opts.Poll <= 0 {
		opts.Poll = 500 * time.Millisecond
	}
	started := time.Now()
	st, err := ReadStagedState(stage)
	if err != nil {
		return nil, err
	}
	// A stage written before StageState refused these.
	if err := checkRetainedEmpty(st.RetainedEmpty); err != nil {
		return nil, err
	}
	headerRLP, err := os.ReadFile(filepath.Join(stage, FileHeader))
	if err != nil {
		return nil, fmt.Errorf("staged state: %w", err)
	}
	pivot := new(block.Header)
	if err := rlp.DecodeBytes(headerRLP, pivot); err != nil {
		return nil, fmt.Errorf("staged header: %w", err)
	}
	if pivot.Number == nil || pivot.Number.Uint64() != st.PivotNumber || pivot.Hash() != st.PivotHash {
		return nil, fmt.Errorf("staged header is not the staged pivot %d %x", st.PivotNumber, st.PivotHash)
	}
	pivotNumber, pivotHash := st.PivotNumber, st.PivotHash

	// header(P+1) and a commit QC reaching it.
	var cfg *params.ChainConfig
	if err := db.View(ctx, func(tx kv.Tx) error {
		g, err := rawdb.ReadCanonicalHash(tx, 0)
		if err != nil {
			return err
		}
		if g != st.GenesisHash {
			return fmt.Errorf("the staged state is for genesis %x, the database's is %x", st.GenesisHash, g)
		}
		cfg, err = rawdb.ReadChainConfig(tx, g)
		return err
	}); err != nil {
		return nil, err
	}
	if cfg == nil || cfg.ChainID == nil || cfg.ChainID.Uint64() != st.ChainID {
		return nil, fmt.Errorf("the database's chain config is not chain %d", st.ChainID)
	}
	id, err := IdentityFor(cfg, st.GenesisHash)
	if err != nil {
		return nil, err
	}
	var (
		post   *block.Header
		anchor *Anchor
		later  uint64 // the block a QC above P+1 names, when only that is stored
	)
	deadline := time.Now().Add(opts.Wait)
	for {
		err := db.View(ctx, func(tx kv.Tx) error {
			var err error
			if post, err = PostStateHeader(tx, cfg, pivot); err != nil {
				return err
			}
			if anchor, err = FindAnchor(tx, id, pivotNumber, pivotHash, 1); err != nil || anchor == nil || opts.AllowLaterAnchor {
				return err
			}
			if n := anchor.Headers[0].Number.Uint64(); n != pivotNumber+1 {
				lost, err := nextAnchorLost(tx, pivotNumber)
				if err != nil {
					return err
				}
				anchor, later = nil, n
				if lost {
					return fmt.Errorf("pivot %d: %w: the lowest one names block %d", pivotNumber, ErrAnchorNotNext, n)
				}
			}
			return nil
		})
		switch {
		case err == nil && anchor != nil:
		case err == nil || errors.Is(err, ErrPostStateHeaderMissing):
			if time.Now().After(deadline) {
				if err == nil && later != 0 {
					err = fmt.Errorf("%w: the lowest one names block %d", ErrAnchorNotNext, later)
				} else if err == nil {
					err = errors.New("no commit QC reaching the pivot's next block is stored yet")
				}
				return nil, fmt.Errorf("pivot %d: %w (waited %s; export from a running node with a longer wait)", pivotNumber, err, opts.Wait)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(opts.Poll):
			}
			continue
		default:
			return nil, err
		}
		break
	}
	if post.Number.Uint64() != pivotNumber+1 {
		return nil, fmt.Errorf("profile-1 chain without deferred execution at block %d", pivotNumber+1)
	}
	if post.Root != st.Root {
		return nil, fmt.Errorf("QMDB root %x at pivot %d is not header(%d).Root %x", st.Root, pivotNumber, pivotNumber+1, post.Root)
	}
	if _, _, err := id.VerifyAnchor(anchor, pivotNumber, 1); err != nil {
		return nil, err
	}
	// Block P+1, when its body is stored: bound to header(P+1) by the same
	// checks an importer runs, so a bad file is never published. A missing
	// body is no error; the bundle then omits the optional file.
	var nextBlockRLP []byte
	if err := db.View(ctx, func(tx kv.Tx) error {
		blk := rawdb.ReadBlock(tx, post.Hash(), pivotNumber+1)
		if blk == nil {
			return nil
		}
		if err := checkBodyRead(blk); err != nil {
			return fmt.Errorf("stored block %d: %w", pivotNumber+1, err)
		}
		if err := CheckNextBlock(cfg, blk, post); err != nil {
			return fmt.Errorf("stored block %d does not match its header: %w", pivotNumber+1, err)
		}
		enc, err := rlp.EncodeToBytes(blk)
		if err != nil {
			return fmt.Errorf("encode block %d: %w", pivotNumber+1, err)
		}
		// The bytes an importer reads must pass its checks too.
		if _, err := DecodeNextBlock(cfg, enc, post); err != nil {
			return err
		}
		nextBlockRLP = enc
		return nil
	}); err != nil {
		return nil, err
	}
	if nextBlockRLP == nil {
		opts.Logger.Info("snapshot bundle: block P+1 has no stored body; the bundle omits "+FileNextBlock, "number", pivotNumber+1)
	}
	if exportBeforePublish != nil {
		if err := exportBeforePublish(); err != nil {
			return nil, err
		}
	}

	// Publish: the small files, then the staged ones, then the manifest.
	nextRLP, err := rlp.EncodeToBytes(post)
	if err != nil {
		return nil, err
	}
	anchorBytes, err := EncodeAnchor(anchor)
	if err != nil {
		return nil, err
	}
	small := []struct {
		name string
		data []byte
	}{{FileNextHeader, nextRLP}, {FileAnchor, anchorBytes}}
	if nextBlockRLP != nil {
		small = append(small, struct {
			name string
			data []byte
		}{FileNextBlock, nextBlockRLP})
	}
	for _, f := range small {
		if err := writeAtomic(filepath.Join(dir, f.name), f.data); err != nil {
			return nil, err
		}
	}
	// The staged files are checked against the digests the stage recorded
	// before any of them is linked into the bundle: a damaged stage never
	// reaches dir.
	verified := map[string]string{}
	for _, name := range []string{FileHeader, FileBlock, FileState, FileQMDB} {
		want, ok := st.Files[name]
		if !ok {
			return nil, fmt.Errorf("%s: the stage records no sha256 for it", name)
		}
		d, err := fileDigest(filepath.Join(stage, name))
		if err != nil {
			return nil, err
		}
		if d != want {
			return nil, fmt.Errorf("%s: sha256 %s, the staged state recorded %s (damaged stage)", name, d, want)
		}
		verified[name] = d
	}
	for _, name := range []string{FileHeader, FileBlock, FileState, FileQMDB} {
		if err := place(filepath.Join(stage, name), filepath.Join(dir, name)); err != nil {
			return nil, err
		}
	}
	m := &Manifest{
		Format:        ManifestFormat,
		ChainID:       st.ChainID,
		GenesisHash:   st.GenesisHash.Hex(),
		PivotNumber:   pivotNumber,
		PivotHash:     pivotHash.Hex(),
		PostStateRoot: st.Root.Hex(),
		DeferredDepth: 1,
		RootLabel:     rootLabelText,
		AnchorQCView:  anchor.QC.View,
		AnchorNumber:  anchor.Headers[0].Number.Uint64(),
		AnchorHash:    anchor.QC.BlockHash.Hex(),
		AnchorDomain:  anchorDomainText,
		AnchorLow:     anchor.Headers[len(anchor.Headers)-1].Number.Uint64(),
		Accounts:      st.Accounts,
		StorageSlots:  st.StorageSlots,
		LiveLeaves:    st.LiveLeaves,
		NextSlot:      st.NextSlot,
		Files:         map[string]string{},
	}
	if !opts.OmitEmptyCounts {
		m.setEmptyCounts(st)
	}
	published := []string{FileState, FileHeader, FileQMDB, FileNextHeader, FileAnchor, FileBlock}
	if nextBlockRLP != nil {
		published = append(published, FileNextBlock)
	}
	for _, name := range published {
		// A hard link is the verified staged file itself; a copy is hashed
		// again.
		if d, ok := verified[name]; ok && sameFile(filepath.Join(stage, name), filepath.Join(dir, name)) {
			m.Files[name] = d
			continue
		}
		d, err := fileDigest(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		if want, ok := st.Files[name]; ok && want != d {
			return nil, fmt.Errorf("%s: sha256 %s, the staged state recorded %s (damaged stage)", name, d, want)
		}
		m.Files[name] = d
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(filepath.Join(dir, FileManifest), append(raw, '\n')); err != nil {
		return nil, err
	}
	opts.Logger.Info("snapshot bundle written", "dir", dir, "pivot", pivotNumber, "postStateRoot", st.Root,
		"anchorView", anchor.QC.View, "anchorBlock", m.AnchorNumber, "headers", len(anchor.Headers),
		"nextBlock", nextBlockRLP != nil, "elapsed", time.Since(started).Round(time.Millisecond))
	return m, nil
}

// exportBeforePublish, set by tests, runs after the anchor verified and
// before any bundle file is published; an error aborts the export.
var exportBeforePublish func() error

// SetExportBeforePublishForTest installs a hook that runs before a bundle
// is published (an error aborts the export) and returns a restore func.
// Tests only.
func SetExportBeforePublishForTest(f func() error) (restore func()) {
	prev := exportBeforePublish
	exportBeforePublish = f
	return func() { exportBeforePublish = prev }
}

// linkOrCopy hard-links from to to, copying when the link fails.
func linkOrCopy(from, to string) error {
	if err := os.Link(from, to); err == nil {
		return nil
	}
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	f, err := os.CreateTemp(filepath.Dir(to), "."+filepath.Base(to)+".partial-*")
	if err != nil {
		return err
	}
	partial := f.Name()
	defer os.Remove(partial)
	if _, err := io.Copy(f, in); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(partial, to)
}

// syncDir fsyncs a directory so the names in it are durable.
func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

// SyncDir fsyncs dir, making the entries created in it durable.
func SyncDir(dir string) error { return syncDir(dir) }

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// CheckExportDir refuses an export directory that already holds a bundle
// file. A missing directory passes (ExportBundle creates it).
func CheckExportDir(dir string) error {
	for _, name := range []string{FileState, FileHeader, FileQMDB, FileNextHeader, FileAnchor, FileBlock, FileNextBlock, FileManifest} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("%s: %w", filepath.Join(dir, name), errBundleExists)
		}
	}
	return nil
}

func closeSynced(f *os.File, w *bufio.Writer) error {
	if err := w.Flush(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func writeAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".partial-*")
	if err != nil {
		return err
	}
	partial := f.Name()
	defer os.Remove(partial)
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(partial, path)
}

// sha256Reader hashes what is read through it.
type sha256Reader struct {
	r io.Reader
	h interface {
		io.Writer
		Sum([]byte) []byte
	}
}

func newSHA256Reader(r io.Reader) *sha256Reader { return &sha256Reader{r: r, h: sha256.New()} }

func (s *sha256Reader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	_, _ = s.h.Write(p[:n])
	return n, err
}

func (s *sha256Reader) hex() string { return hex.EncodeToString(s.h.Sum(nil)) }

// setEmptyCounts records the counters of a full export in the stage record.
func (st *StagedState) setEmptyCounts(c EmptyCounts) {
	st.EmptyCountsComplete = c.Complete
	st.EmptyAccounts, st.EmptyWithStorage, st.RetainedEmpty = c.Accounts, c.AccountsWithStorage, c.Retained
}

// setEmptyCounts copies the counters of the stage record into the manifest.
func (m *Manifest) setEmptyCounts(st *StagedState) {
	m.EmptyCountsComplete = st.EmptyCountsComplete
	m.EmptyAccounts, m.EmptyWithStorage, m.RetainedEmpty = st.EmptyAccounts, st.EmptyWithStorage, st.RetainedEmpty
}

// checkBodyRead refuses a stored block whose verifiers or rewards could not be
// read: its encoding would say that it has none.
func checkBodyRead(blk *block.Block) error {
	body, ok := blk.Body().(*block.Body)
	if !ok || body == nil {
		return nil
	}
	return errors.Join(body.Unread())
}
