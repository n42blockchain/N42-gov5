// n42-drop-witness copies an N42 datadir (or a bare chaindata MDBX env) into
// a fresh destination, leaving out the contents of the BlockWitness table.
//
// A replay-v2 target written before the witness became opt-in carries the
// per-block execution witness (state-read stream) in modules.BlockWitness; on
// the old-chain replay target that table was about half of the data. No node
// runtime reads it; only the archive tools n42-ancient and n42-ancient-seal
// do, and both accept a missing row. This tool produces the same target
// without re-running the replay.
//
// What it does:
//
//   - opens --src READ-ONLY and never writes it (only the MDBX reader slot in
//     mdbx.lck is touched, as for any reader); it refuses if another process
//     holds the source mdbx.dat open; the whole run reads the source through
//     ONE read transaction, so the copy and the verify see the same snapshot
//     even if a writer appeared after the holder check;
//   - refuses a non-empty --dst and builds the output in a sibling work dir
//     <dst>.drop-witness-partial (refusing if that exists from an earlier
//     run); --dst itself is only created by the final rename, see below;
//   - copies every named table of the source env row for row, except
//     BlockWitness, which is created empty. The table list and every table's
//     flags (DupSort, DupFixed, ...) are read from the source env itself,
//     not from the static N42 table config, so tables the config does not
//     know are copied too; DupSort tables are copied with every duplicate
//     value; per-table sequences are carried over;
//   - in datadir mode also copies every non-chaindata entry (checkpoint.json,
//     network.json, other files and directories) byte for byte, skipping
//     MDBX lock files and LOCK;
//   - verifies: per table the row count and a streaming SHA-256 over all
//     keys and values must be equal in source and destination (BlockWitness
//     is expected to be empty), copied files must match in size and hash;
//     it prints name, rows and destination bytes per table and the total
//     destination size, and exits non-zero on any difference;
//   - only after VERIFY OK: writes the completion marker DROP_WITNESS_OK
//     (the same report, last line "VERIFY OK") into the work dir, then
//     renames the work dir to --dst. On any failure the work dir is removed,
//     so --dst never holds a partial copy. A run killed mid-way leaves only
//     <dst>.drop-witness-partial, without a marker; delete it and rerun. An
//     output without DROP_WITNESS_OK is not usable.
//
// AM41 safety: the source is never modified, and the consensus tables
// (HotStuffState, the vote stores, QC and evidence tables) are copied
// unchanged, exactly as a reflink copy of the datadir would carry them. The
// tool does not sign, vote, replay or rewrite any consensus state, so the
// destination is indistinguishable from a copy of the source with one table
// emptied. It deliberately does not touch internal/offlineguard.
//
// The tool never swaps the source. After a successful run the operator stops
// every process on the source, moves it aside, moves the destination in its
// place and starts the node (see scripts/replay-drop-witness.sh).
//
// Usage:
//
//	n42-drop-witness --src <datadir|chaindata> --dst <new dir>
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/erigontech/mdbx-go/mdbx"
)

// witnessTable is the one table left empty in the destination.
const witnessTable = "BlockWitness"

// persistentDBIFlags masks the per-table flags that define how a table is
// stored (reverse key, dupsort, integer key, dupfixed, integer dup, reverse
// dup); the rest of the value txn.Flags returns is DBI state.
const persistentDBIFlags = 0x02 | 0x04 | 0x08 | 0x10 | 0x20 | 0x40

// markerName is the completion marker written into the output root as the
// last step before the rename; an output without it must not be used.
// The marker, every copied side file and every directory of the output are
// fsynced, and the parent directory after the rename, before success is
// reported.
const markerName = "DROP_WITNESS_OK"

// partialSuffix names the work dir, a sibling of --dst, the output is built
// in before the rename.
const partialSuffix = ".drop-witness-partial"

// testHook, when set by a test, is called at named stages of run; an error
// it returns fails the run at that point.
var testHook func(stage string) error

func hook(stage string) error {
	if testHook != nil {
		return testHook(stage)
	}
	return nil
}

// commitBytes is the amount of key+value bytes after which the destination
// write transaction is committed and a new one started.
const commitBytes = 256 << 20

type options struct {
	src, dst string
	out      io.Writer
}

func main() {
	// MDBX transactions are bound to the OS thread that began them; the copy
	// runs its transactions on the main goroutine, so pin it to one thread.
	runtime.LockOSThread()
	src := flag.String("src", "", "source datadir (holding chaindata/) or chaindata dir (read-only, never written)")
	dst := flag.String("dst", "", "destination dir (created; must not exist or be empty)")
	flag.Parse()
	if *src == "" || *dst == "" {
		fmt.Fprintln(os.Stderr, "n42-drop-witness: --src and --dst are required")
		os.Exit(2)
	}
	if err := run(options{src: *src, dst: *dst, out: os.Stdout}); err != nil {
		fmt.Fprintf(os.Stderr, "n42-drop-witness: FAILED: %v\n", err)
		os.Exit(1)
	}
}

// layout resolves the source and destination env directories.
type layout struct {
	srcRoot, dstRoot string
	srcEnv, dstEnv   string
	datadir          bool
}

func resolveLayout(src, dst string) (layout, error) {
	src = filepath.Clean(src)
	dst = filepath.Clean(dst)
	l := layout{srcRoot: src, dstRoot: dst}
	switch {
	case isFile(filepath.Join(src, "chaindata", "mdbx.dat")):
		l.datadir = true
		l.srcEnv = filepath.Join(src, "chaindata")
		l.dstEnv = filepath.Join(dst, "chaindata")
	case isFile(filepath.Join(src, "mdbx.dat")):
		l.srcEnv = src
		l.dstEnv = dst
	default:
		return l, fmt.Errorf("source %s holds neither chaindata/mdbx.dat nor mdbx.dat", src)
	}
	return l, nil
}

// withDstRoot returns the layout with the destination moved to root.
func (l layout) withDstRoot(root string) layout {
	if l.datadir {
		l.dstEnv = filepath.Join(root, "chaindata")
	} else {
		l.dstEnv = root
	}
	l.dstRoot = root
	return l
}

func overlap(a, b string) bool {
	return a == b || strings.HasPrefix(b+"/", a+"/") || strings.HasPrefix(a+"/", b+"/")
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func run(o options) (err error) {
	final, err := resolveLayout(o.src, o.dst)
	if err != nil {
		return err
	}
	partial := final.dstRoot + partialSuffix
	l := final.withDstRoot(partial)
	absSrc, err := filepath.Abs(l.srcRoot)
	if err != nil {
		return err
	}
	for _, d := range []string{final.dstRoot, partial} {
		absD, err := filepath.Abs(d)
		if err != nil {
			return err
		}
		if overlap(absSrc, absD) {
			return fmt.Errorf("source %s and destination %s overlap", absSrc, absD)
		}
	}
	if ents, err := os.ReadDir(final.dstRoot); err == nil && len(ents) > 0 {
		return fmt.Errorf("refusing: destination %s exists and is not empty", final.dstRoot)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("destination %s: %w", final.dstRoot, err)
	}
	if _, err := os.Lstat(partial); err == nil {
		return fmt.Errorf("refusing: %s exists (output of an earlier unfinished run, not usable); remove it and rerun", partial)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("work dir %s: %w", partial, err)
	}
	if h := holders(filepath.Join(l.srcEnv, "mdbx.dat"), true); len(h) > 0 {
		return fmt.Errorf("refusing: source env is held open by %s", strings.Join(h, "; "))
	}
	if err := os.MkdirAll(l.dstEnv, 0o755); err != nil {
		return err
	}
	// Until the rename below succeeds the output lives only in the work dir;
	// any failure removes it, so nothing usable-looking is left behind.
	done := false
	defer func() {
		if !done {
			if rerr := os.RemoveAll(partial); rerr != nil {
				err = fmt.Errorf("%w (and removing work dir %s: %v)", err, partial, rerr)
			}
		}
	}()

	fmt.Fprintf(o.out, "source env      : %s\nwork env        : %s\ndestination     : %s (created by rename once the verify passes)\ndatadir mode    : %v\n",
		l.srcEnv, l.dstEnv, final.dstRoot, l.datadir)

	// Every source transaction below belongs to this goroutine; MDBX binds a
	// transaction to the OS thread that began it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	srcEnv, err := openRO(l.srcEnv)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer srcEnv.Close()
	// One read transaction is the single snapshot of the source: the table
	// list, the copy of every table and the source side of the verify all
	// read through it, so a writer that slipped past the holder check cannot
	// make the copy and the verify see different states.
	srcTxn, err := srcEnv.BeginTxn(nil, mdbx.Readonly)
	if err != nil {
		return fmt.Errorf("begin source snapshot: %w", err)
	}
	defer srcTxn.Abort()
	fmt.Fprintf(o.out, "source snapshot : txn %d\n", srcTxn.ID())

	tables, err := copyEnv(o, srcEnv, srcTxn, l.dstEnv)
	if err != nil {
		return fmt.Errorf("copy: %w", err)
	}
	if err := hook("copied"); err != nil {
		return err
	}

	var others []string
	if l.datadir {
		if others, err = copyOthers(l.srcRoot, l.dstRoot); err != nil {
			return fmt.Errorf("copy datadir entries: %w", err)
		}
	}

	dstEnv, err := openRO(l.dstEnv)
	if err != nil {
		return fmt.Errorf("reopen destination: %w", err)
	}
	fmt.Fprintln(o.out, "\nverifying (row count + SHA-256 of all keys and values, source vs destination)")
	rows, err := verify(srcTxn, dstEnv, tables)
	dstEnv.Close() // closed before the rename
	if err != nil {
		return err
	}
	if err := verifyOthers(l.srcRoot, l.dstRoot, others); err != nil {
		return err
	}
	if err := hook("verified"); err != nil {
		return err
	}

	var rep bytes.Buffer
	fmt.Fprintf(&rep, "n42-drop-witness report\nsource          : %s\ndestination     : %s\nsource snapshot : txn %d\n",
		l.srcRoot, final.dstRoot, srcTxn.ID())
	fmt.Fprintf(&rep, "\n%-28s %14s %16s  %s\n", "table", "rows", "dst bytes", "sha256(rows)")
	for _, r := range rows {
		fmt.Fprintf(&rep, "%-28s %14d %16d  %x\n", r.name, r.rows, r.dstBytes, r.hash)
	}
	total := dirSize(l.dstRoot)
	fmt.Fprintf(&rep, "\nBlockWitness rows in destination: %d (source had %d)\n", witnessRows(rows, false), witnessRows(rows, true))
	fmt.Fprintf(&rep, "total destination size: %d bytes (%.2f GB)\n", total, float64(total)/(1<<30))
	fmt.Fprintln(&rep, "VERIFY OK")

	if err := writeMarker(filepath.Join(l.dstRoot, markerName), rep.Bytes()); err != nil {
		return fmt.Errorf("write marker: %w", err)
	}
	if err := hook("marked"); err != nil {
		return err
	}
	if err := syncDirs(l.dstRoot); err != nil {
		return err
	}
	if err := publish(partial, final.dstRoot); err != nil {
		return err
	}
	done = true
	fmt.Fprint(o.out, rep.String())
	fmt.Fprintf(o.out, "output          : %s (marker %s)\n", final.dstRoot, markerName)
	return nil
}

// writeMarker writes the completion marker; it must not exist yet.
func writeMarker(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// fsyncPath fsyncs a file or directory.
func fsyncPath(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("fsync %s: %w", p, err)
	}
	return f.Close()
}

// syncDirs fsyncs every directory under root (root included), so the
// entries of all files written there (mdbx.dat, copied side files, the
// marker) are durable. File contents are synced where they are written.
func syncDirs(root string) error {
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return fsyncPath(p)
		}
		return nil
	})
}

// publish renames the finished work dir to dst. An existing dst must be an
// empty directory (checked at start); it is removed first because rename
// does not replace a directory. If the rename went through but a later step
// failed, the published dst is removed again so a failed run never leaves
// anything at dst.
func publish(partial, dst string) error {
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove empty destination %s: %w", dst, err)
	}
	if err := hook("before-rename"); err != nil {
		return err
	}
	if err := os.Rename(partial, dst); err != nil {
		return fmt.Errorf("rename %s -> %s: %w", partial, dst, err)
	}
	// Make the rename itself durable before success is reported.
	err := fsyncPath(filepath.Dir(dst))
	if err == nil {
		err = hook("renamed")
	}
	if err != nil {
		if rerr := os.RemoveAll(dst); rerr != nil {
			return fmt.Errorf("%w (and removing %s: %v)", err, dst, rerr)
		}
		return err
	}
	return nil
}

func witnessRows(rows []tableResult, src bool) uint64 {
	for _, r := range rows {
		if r.name == witnessTable {
			if src {
				return r.srcRows
			}
			return r.rows
		}
	}
	return 0
}

// openRO opens an existing env read-only without changing it.
func openRO(path string) (*mdbx.Env, error) {
	env, err := mdbx.NewEnv(mdbx.Default)
	if err != nil {
		return nil, err
	}
	if err := env.SetOption(mdbx.OptMaxDB, 4096); err != nil {
		env.Close()
		return nil, err
	}
	if err := env.SetOption(mdbx.OptMaxReaders, 256); err != nil {
		env.Close()
		return nil, err
	}
	if err := env.Open(path, mdbx.Readonly|mdbx.Accede, 0o664); err != nil {
		env.Close()
		return nil, err
	}
	return env, nil
}

type tableInfo struct {
	name  string
	flags uint
}

// listTables returns every named table visible in txn with its stored flags.
func listTables(txn *mdbx.Txn) ([]tableInfo, error) {
	names, err := txn.ListDBI()
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	out := make([]tableInfo, 0, len(names))
	for _, n := range names {
		dbi, err := txn.OpenDBISimple(n, mdbx.DBAccede)
		if err != nil {
			return nil, fmt.Errorf("open table %s: %w", n, err)
		}
		fl, err := txn.Flags(dbi)
		if err != nil {
			return nil, fmt.Errorf("flags of %s: %w", n, err)
		}
		out = append(out, tableInfo{name: n, flags: fl & persistentDBIFlags})
	}
	return out, nil
}

// copyEnv creates the destination env at dstPath and copies all tables, all
// read through the source snapshot srcTxn.
func copyEnv(o options, srcEnv *mdbx.Env, srcTxn *mdbx.Txn, dstPath string) ([]tableInfo, error) {
	tables, err := listTables(srcTxn)
	if err != nil {
		return nil, err
	}
	info, err := srcEnv.Info(srcTxn)
	if err != nil {
		return nil, err
	}
	upper := info.Geo.Upper
	if upper == 0 {
		upper = 4 << 40
	}

	dst, err := mdbx.NewEnv(mdbx.Default)
	if err != nil {
		return nil, err
	}
	defer dst.Close()
	if err := dst.SetOption(mdbx.OptMaxDB, 4096); err != nil {
		return nil, err
	}
	if err := dst.SetGeometry(-1, -1, int(upper), 1<<30, -1, int(info.PageSize)); err != nil {
		return nil, err
	}
	if err := dst.Open(dstPath, mdbx.WriteMap|mdbx.SafeNoSync|mdbx.NoMemInit, 0o664); err != nil {
		return nil, err
	}

	// Create every table first (BlockWitness included, empty).
	dbis := make(map[string]mdbx.DBI, len(tables))
	wtx, err := dst.BeginTxn(nil, 0)
	if err != nil {
		return nil, err
	}
	for _, t := range tables {
		dbi, err := wtx.OpenDBISimple(t.name, t.flags|mdbx.Create)
		if err != nil {
			wtx.Abort()
			return nil, fmt.Errorf("create %s: %w", t.name, err)
		}
		dbis[t.name] = dbi
	}
	if _, err := wtx.Commit(); err != nil {
		return nil, err
	}

	for _, t := range tables {
		if t.name == witnessTable {
			fmt.Fprintf(o.out, "skipping %s (created empty)\n", t.name)
			continue
		}
		n, err := copyTable(srcTxn, dst, t, dbis[t.name])
		if err != nil {
			return nil, fmt.Errorf("table %s: %w", t.name, err)
		}
		fmt.Fprintf(o.out, "copied %-28s rows=%d dupsort=%v\n", t.name, n, t.flags&mdbx.DupSort != 0)
	}
	if err := dst.Sync(true, false); err != nil {
		return nil, err
	}
	return tables, nil
}

func copyTable(rtx *mdbx.Txn, dst *mdbx.Env, t tableInfo, dstDBI mdbx.DBI) (uint64, error) {
	sdbi, err := rtx.OpenDBISimple(t.name, mdbx.DBAccede)
	if err != nil {
		return 0, err
	}
	cur, err := rtx.OpenCursor(sdbi)
	if err != nil {
		return 0, err
	}
	defer cur.Close()

	putFlags := uint(mdbx.Append)
	if t.flags&mdbx.DupSort != 0 {
		putFlags = mdbx.AppendDup
	}

	wtx, err := dst.BeginTxn(nil, 0)
	if err != nil {
		return 0, err
	}
	var rows uint64
	var pending int
	for k, v, err := cur.Get(nil, nil, mdbx.First); ; k, v, err = cur.Get(nil, nil, mdbx.Next) {
		if mdbx.IsNotFound(err) {
			break
		}
		if err != nil {
			wtx.Abort()
			return rows, err
		}
		// Next walks every duplicate of a DupSort key, in order.
		if err := wtx.Put(dstDBI, k, v, putFlags); err != nil {
			wtx.Abort()
			return rows, fmt.Errorf("put row %d: %w", rows, err)
		}
		rows++
		pending += len(k) + len(v)
		if pending >= commitBytes {
			if _, err := wtx.Commit(); err != nil {
				return rows, err
			}
			if wtx, err = dst.BeginTxn(nil, 0); err != nil {
				return rows, err
			}
			pending = 0
		}
	}
	if seq, err := rtx.Sequence(sdbi, 0); err == nil && seq > 0 {
		if _, err := wtx.Sequence(dstDBI, seq); err != nil {
			wtx.Abort()
			return rows, fmt.Errorf("sequence: %w", err)
		}
	}
	if _, err := wtx.Commit(); err != nil {
		return rows, err
	}
	return rows, nil
}

type tableResult struct {
	name     string
	rows     uint64
	dstBytes uint64
	srcRows  uint64
	hash     []byte
}

// verify compares every table of the source snapshot srcTxn with dst: flags,
// sequence, row count and a content hash. BlockWitness must be empty in dst.
// The source side is scanned on the calling goroutine (which owns srcTxn);
// the destination side runs at the same time on its own locked goroutine
// with one read transaction of its own.
func verify(srcTxn *mdbx.Txn, dst *mdbx.Env, tables []tableInfo) ([]tableResult, error) {
	type side struct {
		tables []tableInfo
		scans  []scanResult
		err    error
	}
	dch := make(chan side, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		var d side
		d.tables, d.scans, d.err = scanEnv(dst)
		dch <- d
	}()
	var serr error
	sscans := make([]scanResult, 0, len(tables))
	for _, t := range tables {
		r, err := scanTable(srcTxn, t.name)
		if err != nil {
			serr = fmt.Errorf("verify: scan src %s: %w", t.name, err)
			break
		}
		sscans = append(sscans, r)
	}
	d := <-dch // always wait: the caller closes dst after we return
	if serr != nil {
		return nil, serr
	}
	if d.err != nil {
		return nil, fmt.Errorf("verify: scan dst: %w", d.err)
	}
	if len(d.tables) != len(tables) {
		return nil, fmt.Errorf("verify: table count differs: src %d, dst %d", len(tables), len(d.tables))
	}
	out := make([]tableResult, 0, len(tables))
	for i, t := range tables {
		if d.tables[i] != t {
			return nil, fmt.Errorf("verify: table %d differs: src %+v, dst %+v", i, t, d.tables[i])
		}
		s, dr := sscans[i], d.scans[i]
		if t.name == witnessTable {
			if dr.rows != 0 {
				return nil, fmt.Errorf("verify: %s has %d rows in destination, want 0", t.name, dr.rows)
			}
		} else {
			if s.rows != dr.rows || !bytes.Equal(s.hash, dr.hash) {
				return nil, fmt.Errorf("verify: table %s differs: src rows=%d hash=%x, dst rows=%d hash=%x", t.name, s.rows, s.hash, dr.rows, dr.hash)
			}
			if s.seq != dr.seq {
				return nil, fmt.Errorf("verify: table %s sequence differs: src %d, dst %d", t.name, s.seq, dr.seq)
			}
		}
		st := dr.stat
		dstBytes := (st.BranchPages + st.LeafPages + st.OverflowPages) * uint64(st.PSize)
		out = append(out, tableResult{name: t.name, rows: dr.rows, srcRows: s.rows, dstBytes: dstBytes, hash: dr.hash})
	}
	return out, nil
}

// scanEnv lists and scans every table of env in one read transaction. The
// caller must run it on a goroutine locked to its OS thread.
func scanEnv(env *mdbx.Env) ([]tableInfo, []scanResult, error) {
	txn, err := env.BeginTxn(nil, mdbx.Readonly)
	if err != nil {
		return nil, nil, err
	}
	defer txn.Abort()
	tables, err := listTables(txn)
	if err != nil {
		return nil, nil, err
	}
	scans := make([]scanResult, 0, len(tables))
	for _, t := range tables {
		r, err := scanTable(txn, t.name)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", t.name, err)
		}
		scans = append(scans, r)
	}
	return tables, scans, nil
}

type scanResult struct {
	rows uint64
	hash []byte
	seq  uint64
	stat *mdbx.Stat
}

// scanTable streams every (key, value) of a table into a SHA-256, framing
// each with its length so concatenation cannot alias.
func scanTable(txn *mdbx.Txn, name string) (scanResult, error) {
	var r scanResult
	dbi, err := txn.OpenDBISimple(name, mdbx.DBAccede)
	if err != nil {
		return r, err
	}
	if r.stat, err = txn.StatDBI(dbi); err != nil {
		return r, err
	}
	if r.seq, err = txn.Sequence(dbi, 0); err != nil {
		return r, err
	}
	cur, err := txn.OpenCursor(dbi)
	if err != nil {
		return r, err
	}
	defer cur.Close()
	var h hash.Hash = sha256.New()
	var lenBuf [8]byte
	for k, v, err := cur.Get(nil, nil, mdbx.First); ; k, v, err = cur.Get(nil, nil, mdbx.Next) {
		if mdbx.IsNotFound(err) {
			break
		}
		if err != nil {
			return r, err
		}
		binary.BigEndian.PutUint32(lenBuf[:4], uint32(len(k)))
		binary.BigEndian.PutUint32(lenBuf[4:], uint32(len(v)))
		h.Write(lenBuf[:])
		h.Write(k)
		h.Write(v)
		r.rows++
	}
	if r.stat.Entries != r.rows {
		return r, fmt.Errorf("table %s: stat entries %d != scanned %d", name, r.stat.Entries, r.rows)
	}
	r.hash = h.Sum(nil)
	return r, nil
}

// skipName reports whether a datadir entry must not be copied.
func skipName(name string) bool {
	return name == "LOCK" || name == markerName || name == "mdbx.lck" || strings.HasPrefix(name, "mdbx.lck-")
}

// copyOthers copies every non-chaindata datadir entry byte for byte and
// returns the relative paths of the regular files it copied.
func copyOthers(srcRoot, dstRoot string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(srcRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if rel == "chaindata" {
			return filepath.SkipDir
		}
		if skipName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dstRoot, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm())
		case info.Mode()&os.ModeSymlink != 0:
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(l, target)
		case info.Mode().IsRegular():
			if err := copyFile(p, target, info); err != nil {
				return err
			}
			files = append(files, rel)
			return nil
		default:
			return fmt.Errorf("unsupported entry type %v at %s", info.Mode().Type(), p)
		}
	})
	if err != nil {
		return nil, err
	}
	// Directory mtimes are set after their contents are in place.
	return files, err
}

func copyFile(src, dst string, info os.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}

func fileHash(p string) ([]byte, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return h.Sum(nil), n, err
}

func verifyOthers(srcRoot, dstRoot string, files []string) error {
	for _, rel := range files {
		sh, sn, err := fileHash(filepath.Join(srcRoot, rel))
		if err != nil {
			return err
		}
		dh, dn, err := fileHash(filepath.Join(dstRoot, rel))
		if err != nil {
			return err
		}
		if sn != dn || !bytes.Equal(sh, dh) {
			return fmt.Errorf("verify: copied file %s differs", rel)
		}
	}
	return nil
}

func dirSize(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, e := d.Info(); e == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}

// holders lists processes that have the file open (via /proc/<pid>/fd).
func holders(path string, skipSelf bool) []string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		real = path
	}
	want, err := os.Stat(real)
	if err != nil {
		return nil
	}
	self := os.Getpid()
	pids, _ := filepath.Glob("/proc/[0-9]*")
	var out []string
	for _, p := range pids {
		pid, err := strconv.Atoi(filepath.Base(p))
		if err != nil || (skipSelf && pid == self) {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(p, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			st, err := os.Stat(filepath.Join(p, "fd", fd.Name()))
			if err != nil || !os.SameFile(st, want) {
				continue
			}
			cmd, _ := os.ReadFile(filepath.Join(p, "cmdline"))
			out = append(out, fmt.Sprintf("pid %d (%s)", pid, strings.TrimSpace(strings.ReplaceAll(string(cmd), "\x00", " "))))
			break
		}
	}
	return out
}
