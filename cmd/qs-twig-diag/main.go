// Command qs-twig-diag opens a chaindata dir read-only and reports, per twig,
// whether the persisted QMDB meta row, leaf blob and entry rows agree. It
// localizes a "twig metadata inconsistent" reload failure.
//
//	qs-twig-diag -twigs 0,1,2 /path/to/chaindata
package main

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/lib/kv"
	mdbxkv "github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/modules"
)

type getter struct{ tx kv.Tx }

func (g getter) GetOne(table string, key []byte) ([]byte, error) { return g.tx.GetOne(table, key) }

func main() {
	twigs := flag.String("twigs", "0", "comma-separated twig ids, or all")
	flag.Parse()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbxkv.NewMDBX(log.New()).Path(flag.Arg(0)).Label(kv.ChainDB).
		MapSize(64 * datasize.GB).Accede().Readonly().Open(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer tx.Rollback()
	g := getter{tx}
	ns, _ := g.GetOne(qmdb.MetaTable, []byte("nextSlot"))
	if len(ns) != 8 {
		fmt.Fprintln(os.Stderr, "no nextSlot")
		os.Exit(1)
	}
	next := binary.BigEndian.Uint64(ns)
	numTwigs := int((next + qmdb.TwigSize - 1) / qmdb.TwigSize)
	fmt.Printf("nextSlot %d twigs %d\n", next, numTwigs)
	var ids []int
	if *twigs == "all" {
		for i := 0; i < numTwigs; i++ {
			ids = append(ids, i)
		}
	} else {
		for _, s := range strings.Split(*twigs, ",") {
			i, _ := strconv.Atoi(s)
			ids = append(ids, i)
		}
	}
	bad := 0
	for _, id := range ids {
		d, err := qmdb.DiagnoseTwig(g, id, next)
		ok := err == nil && d.MetaSelfConsistent && (d.BlobLeafRootMatches || (!d.BlobPresent && d.EntryLeafRootMatches))
		if !ok || *twigs != "all" {
			fmt.Println(d.String(), err)
			if !ok && d.BlobPresent {
				k, _ := qmdb.StalePrefix(g, id)
				fmt.Printf("twig %d: stored leaf root = blob with leaves [%d,%d) nulled (-1 = no prefix)\n", id, k, qmdb.TwigSize)
			}
		}
		if !ok {
			bad++
		}
	}
	fmt.Printf("checked %d twigs, %d inconsistent\n", len(ids), bad)
}
