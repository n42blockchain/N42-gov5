// One-shot tool to ClearBucket a named table in a chaindata MDBX env.
// Used to wipe partial / inconsistent CommitmentBranches before a fresh
// bulk rebuild.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/internal/offlineguard"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
)

// checkClear runs before any write: Profile-1 datadirs are refused outright
// (AM41), and consensus/commitment tables need an explicit flag everywhere.
func checkClear(dir, table string, allowConsensus bool) error {
	if err := offlineguard.RefuseOnProfile1(dir, "clear-table"); err != nil {
		return err
	}
	if offlineguard.ProtectedTable(table) && !allowConsensus {
		return fmt.Errorf("clear-table: refusing to clear %q: it holds consensus or commitment state; pass -allow-consensus-tables to confirm", table)
	}
	return nil
}

func main() {
	dir := flag.String("dir", `D:/N42-eth1177-test/chaindata`, "chaindata MDBX path")
	table := flag.String("table", "CommitmentBranches", "table name to clear")
	allow := flag.Bool("allow-consensus-tables", false, "allow clearing HotStuffState and the Commitment*/QMDB tables (non-Profile-1 datadirs only)")
	flag.Parse()

	if err := checkClear(*dir, *table, *allow); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	logger := log.New()
	db, err := mdbx.NewMDBX(logger).Path(*dir).Label(kv.ChainDB).
		PageSize(4096).MapSize(4 * datasize.TB).Accede().
		Open(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "open:", err)
		os.Exit(1)
	}
	defer db.Close()

	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		fmt.Printf("clearing table %q in %s\n", *table, *dir)
		return tx.ClearBucket(*table)
	}); err != nil {
		fmt.Fprintln(os.Stderr, "clear:", err)
		os.Exit(1)
	}
	fmt.Println("done")
}
