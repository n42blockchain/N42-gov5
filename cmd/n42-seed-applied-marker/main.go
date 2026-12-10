// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.

// Command n42-seed-applied-marker writes the QMDB applied-head marker into a
// STOPPED seed datadir whose state already sits at its canonical head but was
// built before the marker existed (perf bench seeds such as qs-era-linux).
//
// It refuses to write unless the QMDB tree reloaded from the database has the
// head header's state root, so the marker never claims a state the tree does
// not hold. The marker is written with rawdb.WriteQMDBApplied, the same call
// the snapshot import uses for its pivot (internal/snapshotjoin/import.go).
//
//	n42-seed-applied-marker -datadir <dir>/chaindata            # check only
//	n42-seed-applied-marker -datadir <dir>/chaindata -apply     # check, then write
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

func main() {
	dir := flag.String("datadir", "", "chaindata dir of a stopped node")
	apply := flag.Bool("apply", false, "write the marker (default: check only)")
	mapGB := flag.Uint64("mapsize-gb", 320, "MDBX map size in GiB")
	flag.Parse()
	if *dir == "" {
		fmt.Fprintln(os.Stderr, "usage: n42-seed-applied-marker -datadir <chaindata> [-apply]")
		os.Exit(2)
	}
	if err := run(*dir, *apply, *mapGB); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type headInfo struct {
	num  uint64
	hash types.Hash
	root types.Hash
}

func run(dir string, apply bool, mapGB uint64) error {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	opts := mdbx.NewMDBX(log2.New()).Path(dir).Label(kv.ChainDB).MapSize(datasize.ByteSize(mapGB) * datasize.GB)
	if apply {
		opts = opts.Accede()
	} else {
		opts = opts.Readonly()
	}
	db, err := opts.Open(context.Background())
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer db.Close()

	var head headInfo
	var qmdbRoot types.Hash
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		h, err := readHead(tx)
		if err != nil {
			return err
		}
		head = h
		if n, hh, ok, err := rawdb.ReadQMDBApplied(tx); err != nil {
			return fmt.Errorf("read marker: %w", err)
		} else if ok {
			fmt.Printf("marker before: present num=%d hash=%x\n", n, hh)
		} else {
			fmt.Printf("marker before: absent\n")
		}
		rc := commitment.NewQMDBRootComputer()
		rc.SetCold(tx)
		if err := rc.LoadFrom(tx); err != nil {
			return fmt.Errorf("qmdb load: %w", err)
		}
		qmdbRoot = rc.Root()
		return nil
	}); err != nil {
		return err
	}
	fmt.Printf("head num=%d hash=%x\n", head.num, head.hash)
	fmt.Printf("head stateRoot=%x\n", head.root)
	fmt.Printf("qmdb reloaded root=%x\n", qmdbRoot)
	if qmdbRoot != head.root {
		return fmt.Errorf("QMDB root does not match the head state root; refusing to write a marker")
	}
	fmt.Println("qmdb root matches head stateRoot: true")
	if !apply {
		fmt.Println("check only; nothing written")
		return nil
	}

	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		if n, hh, ok, err := rawdb.ReadQMDBApplied(tx); err != nil {
			return err
		} else if ok && (n != head.num || types.Hash(hh) != head.hash) {
			return fmt.Errorf("a different marker is present (num=%d hash=%x); refusing to overwrite", n, hh)
		}
		return rawdb.WriteQMDBApplied(tx, head.num, head.hash)
	}); err != nil {
		return err
	}

	return db.View(context.Background(), func(tx kv.Tx) error {
		n, hh, ok, err := rawdb.ReadQMDBApplied(tx)
		if err != nil || !ok {
			return fmt.Errorf("marker not readable after write (ok=%v err=%v)", ok, err)
		}
		after, err := readHead(tx)
		if err != nil {
			return err
		}
		fmt.Printf("marker after: num=%d hash=%x\n", n, hh)
		fmt.Printf("head after: num=%d hash=%x stateRoot=%x unchanged=%v\n",
			after.num, after.hash, after.root, after == head)
		if n != head.num || types.Hash(hh) != head.hash || after != head {
			return fmt.Errorf("post-write check failed")
		}
		return nil
	})
}

// readHead returns the canonical head and checks that the head block hash is
// the canonical hash at its height.
func readHead(tx kv.Tx) (headInfo, error) {
	hash := rawdb.ReadHeadBlockHash(tx)
	hdr, err := rawdb.ReadHeaderByHash(tx, hash)
	if err != nil || hdr == nil {
		return headInfo{}, fmt.Errorf("head header %x: %v", hash, err)
	}
	num := hdr.Number.Uint64()
	canon, err := rawdb.ReadCanonicalHash(tx, num)
	if err != nil {
		return headInfo{}, fmt.Errorf("canonical hash %d: %w", num, err)
	}
	if canon != hash {
		return headInfo{}, fmt.Errorf("head %x is not canonical at %d (canonical %x)", hash, num, canon)
	}
	if hdr.Hash() != hash {
		return headInfo{}, fmt.Errorf("stored head header hashes to %x, head pointer says %x", hdr.Hash(), hash)
	}
	return headInfo{num: num, hash: hash, root: hdr.Root}, nil
}
