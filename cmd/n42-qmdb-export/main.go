// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

// n42-qmdb-export reads an existing replay-v2 QMDB database without modifying
// it and emits a cross-client portable snapshot for Rust observer bootstrap.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/c2h5oh/datasize"
	"github.com/n42blockchain/N42/internal/snapshotjoin"
	"github.com/n42blockchain/N42/lib/kv"
	mdbxkv "github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

func main() {
	dbPath := flag.String("db", "", "replay-v2 chaindata directory with QMDB history")
	outputPath := flag.String("out", "", "portable snapshot output file")
	mapGB := flag.Int("map.gb", 512, "MDBX map size in GiB")
	leafForm := flag.Bool("leaf-form", false, "write the v2 leaf-form snapshot (per-twig leaf hashes and live entries); the only form a node that reclaims dead entry rows can write")
	format := flag.String("format", "v1", "portable layout: v1 (every slot's key and value), v2 (the canonical tombstone layout, N42QMDB\\x03: every dead slot as its leaf hash, every full twig without a live slot as its leaf root; the same tree writes the same bytes on gov5 and n42-rs; n42-rs docs/QMDB_COMPACTION_DESIGN.md section 6), or leaf-form (same as --leaf-form)")
	wholeDeadTwigs := flag.Bool("whole-dead-twigs", false, "deprecated, no effect: --format v2 always writes a full twig without a live slot as one kind-3 record")
	unanchored := flag.Bool("unanchored-invalid", false, "diagnostics only: skip the post-state header check (for a stopped deferred-chain copy whose header N+1 is not stored); the output path must contain INVALID and the file must never be imported")
	flag.Parse()
	if *wholeDeadTwigs {
		fmt.Fprintln(os.Stderr, "warning: --whole-dead-twigs is deprecated and has no effect; the v2 export always writes whole dead twigs as kind-3 records")
	}
	if *unanchored && !strings.Contains(filepath.Base(*outputPath), "INVALID") {
		fatalf("--unanchored-invalid needs an output file name containing INVALID")
	}
	if *dbPath == "" || *outputPath == "" {
		fatalf("usage: n42-qmdb-export --db <chaindata> --out <snapshot> [--format v1|v2|leaf-form]")
	}
	tombstone := false
	switch *format {
	case "v1":
	case "v2", "tombstone":
		tombstone = true
	case "leaf-form":
		*leafForm = true
	default:
		fatalf("unknown --format %q (v1, v2 or leaf-form)", *format)
	}
	if tombstone && *leafForm {
		fatalf("--format v2 and --leaf-form are different layouts; pick one")
	}

	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbxkv.NewMDBX(log.New()).Path(*dbPath).Label(kv.ChainDB).
		MapSize(datasize.ByteSize(*mapGB) * datasize.GB).Accede().Readonly().
		Open(context.Background())
	if err != nil {
		fatalf("open replay database: %v", err)
	}
	defer db.Close()
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		fatalf("begin read-only transaction: %v", err)
	}
	defer tx.Rollback()

	genesisHash, err := rawdb.ReadCanonicalHash(tx, 0)
	if err != nil || genesisHash == ([32]byte{}) {
		fatalf("read genesis hash: %v", err)
	}
	chainConfig, err := rawdb.ReadChainConfig(tx, genesisHash)
	if err != nil || chainConfig == nil || chainConfig.ChainID == nil || !chainConfig.ChainID.IsUint64() {
		fatalf("read uint64 chain id: %v", err)
	}

	blockNumber, blockHash, ok, err := rawdb.ReadQMDBApplied(tx)
	if err != nil {
		fatalf("read QMDB applied marker: %v", err)
	}
	if !ok {
		blockHash = rawdb.ReadHeadBlockHash(tx)
		headerNumber := rawdb.ReadHeaderNumber(tx, blockHash)
		if headerNumber == nil {
			fatalf("database has neither a QMDB applied marker nor a readable head")
		}
		blockNumber = *headerNumber
	}
	header := rawdb.ReadHeader(tx, blockHash, blockNumber)
	if header == nil {
		fatalf("checkpoint header %d/%x is missing", blockNumber, blockHash)
	}

	computer := commitment.NewQMDBRootComputer()
	if err := computer.LoadFrom(tx); err != nil {
		fatalf("load QMDB forest: %v", err)
	}
	computer.SetCold(tx)
	root := computer.Tree().Root()
	// Under deferred execution (profile 1, k = 1) the applied state of N is
	// header(N+1).Root; header(N).Root is the state after N-1 (SYNC §5.3.1).
	if *unanchored {
		fmt.Fprintf(os.Stderr, "WARNING: --unanchored-invalid: root %x of applied block %d is NOT checked against any header; diagnostics only, never import\n", root, blockNumber)
	} else {
		post, err := snapshotjoin.PostStateHeader(tx, chainConfig, header)
		if err != nil {
			fatalf("%v (on a deferred chain export a bundle with n42-reth-state-dump --bundle from a running node)", err)
		}
		if root != qmdb.Hash(post.Root) {
			fatalf("QMDB root %x does not match header(%d).Root %x, the applied state of block %d", root, post.Number.Uint64(), post.Root, blockNumber)
		}
	}
	metadata := qmdb.PortableSnapshotMetadata{
		ChainID:     chainConfig.ChainID.Uint64(),
		GenesisHash: qmdb.Hash(genesisHash),
		BlockNumber: blockNumber,
		BlockHash:   qmdb.Hash(blockHash),
		Root:        root,
		NextSlot:    computer.Tree().NextSlot(),
	}
	cursor, err := tx.Cursor(qmdb.EntryTable)
	if err != nil {
		fatalf("open QMDB entry cursor: %v", err)
	}
	defer cursor.Close()
	key, value, cursorErr := cursor.First()
	source := func(slot uint64) (qmdb.SlotEntry, error) {
		if cursorErr != nil {
			return qmdb.SlotEntry{}, cursorErr
		}
		if key == nil {
			return qmdb.SlotEntry{}, fmt.Errorf("QMDB entry row for slot %d is missing; replay must retain full --qmdb-history", slot)
		}
		if len(key) != 8 || binary.BigEndian.Uint64(key) != slot {
			return qmdb.SlotEntry{}, fmt.Errorf("QMDB entry log is not contiguous at slot %d (key=%x); replay must retain full --qmdb-history", slot, key)
		}
		if len(value) < 32 {
			return qmdb.SlotEntry{}, fmt.Errorf("QMDB entry row %d is truncated", slot)
		}
		active, ok := computer.Tree().SlotActive(slot)
		if !ok {
			return qmdb.SlotEntry{}, fmt.Errorf("QMDB tree has no liveness bit for slot %d", slot)
		}
		entry := qmdb.SlotEntry{Slot: slot, Active: active}
		copy(entry.KeyHash[:], value[:32])
		entry.Value = value[32:]
		key, value, cursorErr = cursor.Next()
		if slot > 0 && slot%1_000_000 == 0 {
			fmt.Fprintf(os.Stderr, "exported %d/%d slots\n", slot, metadata.NextSlot)
		}
		return entry, nil
	}
	if *leafForm {
		stats := computer.Tree().StatsForV2(tx)
		fmt.Fprintf(os.Stderr, "leaf-form export: %d twigs (%d without leaf hashes), %d live entries\n", stats.Twigs, stats.HollowTwigs, stats.LiveEntries)
	}
	written, err := writeAtomic(*outputPath, func(w io.Writer) (int64, error) {
		if *leafForm {
			return qmdb.WritePortableSnapshotV2(w, metadata, computer.Tree(), tx)
		}
		if tombstone {
			n, st, err := qmdb.WritePortableSnapshotTombstoneStats(w, metadata, computer.Tree(), tx)
			if err == nil {
				reportTombstoneStats(st)
			}
			return n, err
		}
		return qmdb.WritePortableSnapshot(w, metadata, source)
	})
	if err != nil {
		fatalf("encode portable snapshot: %v", err)
	}
	if key != nil && !*leafForm && !tombstone {
		fatalf("QMDB entry table contains rows beyond next slot %d", metadata.NextSlot)
	}
	if cursorErr != nil {
		fatalf("advance QMDB entry cursor: %v", cursorErr)
	}
	if written <= 0 {
		fatalf("write portable snapshot: %v", err)
	}
	fmt.Printf("exported chain_id=%d genesis=%x block=%d hash=%x root=%x slots=%d live=%d bytes=%d to %s\n",
		metadata.ChainID, metadata.GenesisHash, blockNumber, blockHash, root, metadata.NextSlot, computer.Tree().LiveCount(), written, *outputPath)
}

// reportTombstoneStats prints the tombstone export's statistics on stderr,
// once as text and once as a JSON line.
func reportTombstoneStats(st *qmdb.TombstoneStats) {
	fmt.Fprintf(os.Stderr, "tombstone stats: twigs=%d kind3=%d partly_dead=%d fully_live=%d trailing_partial=%d dead_slots=%d (twig_nodes=%d leaf_store=%d row_hash=%d) live=%d total_slots=%d bytes kind1=%d kind2=%d kind3=%d\n",
		st.Twigs, st.DeadTwigRecords, st.PartlyDeadTwigs, st.FullyLiveTwigs, st.TrailingPartial, st.DeadSlotsWritten(),
		st.DeadFromNodes, st.DeadFromLeafBlob, st.DeadFromRowHash, st.LiveSlots, st.TotalSlots, st.Kind1Bytes, st.Kind2Bytes, st.Kind3Bytes)
	if js, err := json.Marshal(st); err == nil {
		fmt.Fprintf(os.Stderr, "%s\n", js)
	}
}

func writeAtomic(path string, write func(io.Writer) (int64, error)) (int64, error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".n42-qmdb-export-*")
	if err != nil {
		return 0, err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		_ = tmp.Close()
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	buffered := bufio.NewWriterSize(tmp, 1<<20)
	written, err := write(buffered)
	if err != nil {
		return 0, err
	}
	if err := buffered.Flush(); err != nil {
		return 0, err
	}
	if err := tmp.Sync(); err != nil {
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return 0, err
	}
	committed = true
	return written, nil
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
