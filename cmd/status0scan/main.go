// Command status0scan lists every status-0 receipt of a replay target and the
// matching source receipt (read-only on both databases).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sync"

	"github.com/c2h5oh/datasize"

	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func open(path string) kv.RoDB {
	db, err := mdbx.NewMDBX(log.New()).Path(path + "/chaindata").Label(kv.ChainDB).
		MapSize(2 * datasize.TB).Readonly().Accede().Open(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "open", path, err)
		os.Exit(1)
	}
	return db
}

func main() {
	target := flag.String("target", "", "")
	source := flag.String("source", "", "")
	from := flag.Uint64("from", 1, "")
	to := flag.Uint64("to", 0, "")
	workers := flag.Int("workers", 4, "")
	flag.Parse()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	tdb, sdb := open(*target), open(*source)
	defer tdb.Close()
	defer sdb.Close()
	if *to == 0 {
		_ = tdb.View(context.Background(), func(tx kv.Tx) error {
			if h := rawdb.ReadCurrentBlockNumber(tx); h != nil {
				*to = *h
			}
			return nil
		})
	}
	fmt.Fprintln(os.Stderr, "scanning", *from, "..", *to)
	const chunk = 5000
	var mu sync.Mutex
	next := *from
	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				lo := next
				next += chunk
				mu.Unlock()
				if lo > *to {
					return
				}
				hi := lo + chunk - 1
				if hi > *to {
					hi = *to
				}
				var out []string
				_ = tdb.View(context.Background(), func(tt kv.Tx) error {
					return sdb.View(context.Background(), func(st kv.Tx) error {
						for n := lo; n <= hi; n++ {
							rs := rawdb.ReadRawReceipts(tt, n)
							any0 := false
							for _, r := range rs {
								if r.Status == 0 && len(r.PostState) == 0 {
									any0 = true
								}
							}
							if !any0 {
								continue
							}
							blk, err := rawdb.ReadBlockByNumber(tt, n)
							if err != nil || blk == nil {
								continue
							}
							txs := blk.Transactions()
							for i, r := range rs {
								if r.Status != 0 || len(r.PostState) != 0 || i >= len(txs) {
									continue
								}
								tx := txs[i]
								h := tx.Hash()
								to := "create"
								if tx.To() != nil {
									to = tx.To().String()
								}
								from := "?"
								if f := tx.From(); f != nil {
									from = f.String()
								}
								sel := ""
								d := tx.Data()
								if len(d) >= 4 {
									sel = fmt.Sprintf("%x", d[:4])
								}
								srcBlk, srcStatus, srcGas, srcLogs := "-", "-", "-", "-"
								if sn, _ := rawdb.ReadTxLookupEntry(st, h); sn != nil {
									srcBlk = fmt.Sprint(*sn)
									srb := rawdb.ReadRawReceipts(st, *sn)
									sblk, _ := rawdb.ReadBlockByNumber(st, *sn)
									if sblk != nil {
										for j, stx := range sblk.Transactions() {
											if stx.Hash() == h && j < len(srb) {
												srcStatus = fmt.Sprint(srb[j].Status)
												if len(srb[j].PostState) != 0 {
													srcStatus = "root"
												}
												srcGas = fmt.Sprint(srb[j].GasUsed)
												srcLogs = fmt.Sprint(len(srb[j].Logs))
											}
										}
									}
								}
								out = append(out, fmt.Sprintf("%d\t%d\t%s\t%d\t%d\t%d\t%s\t%d\t%d\t%s\t%s\t%s\t%s\t%d\t%s",
									n, i, h.Hex(), tx.Type(), tx.Gas(), r.GasUsed, to, len(d), len(tx.AccessList()), sel,
									srcBlk, srcStatus, srcGas+"/"+srcLogs, len(r.Logs), from))
							}
						}
						return nil
					})
				})
				mu.Lock()
				for _, l := range out {
					fmt.Println(l)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
}
