// Command n42-ce-vectors dumps cross-client committee-evidence vectors from a
// profile-1 chaindata: one row per parent block (number, hash, receiptsRoot)
// with the child header's ParentBeaconRoot. The file carries no seed; another
// client recomputes each row from the genesis committeePool config. With
// --self-check the rows are also rebuilt with gov5's blspool and must match.
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"

	"github.com/c2h5oh/datasize"
	log "github.com/n42blockchain/N42/lib/log/v3"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/blspool"
	"github.com/n42blockchain/N42/lib/kv"
	mdbxkv "github.com/n42blockchain/N42/lib/kv/mdbx"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
)

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	dbPath := flag.String("db", "", "profile-1 chaindata directory")
	out := flag.String("out", "", "output CSV file")
	midRamp := flag.Int("mid-ramp", 900, "sampled parents below the ramp end")
	postRamp := flag.Int("post-ramp", 900, "sampled parents from the ramp end to --live-from")
	liveFrom := flag.Uint64("live-from", 0, "every parent from this number to head-1 is included (0: none)")
	selfCheck := flag.Bool("self-check", true, "rebuild every row with gov5's blspool and require a match")
	flag.Parse()
	if *dbPath == "" || *out == "" {
		fatalf("usage: n42-ce-vectors --db <chaindata> --out <file.csv> [--live-from N]")
	}

	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbxkv.NewMDBX(log.New()).Path(*dbPath).Label(kv.ChainDB).
		MapSize(512 * datasize.GB).Accede().Readonly().Open(context.Background())
	if err != nil {
		fatalf("open: %v", err)
	}
	defer db.Close()
	tx, err := db.BeginRo(context.Background())
	if err != nil {
		fatalf("begin: %v", err)
	}
	defer tx.Rollback()

	genesisHash, err := rawdb.ReadCanonicalHash(tx, 0)
	if err != nil {
		fatalf("genesis hash: %v", err)
	}
	cfg, err := rawdb.ReadChainConfig(tx, genesisHash)
	if err != nil || cfg == nil || cfg.HotStuff == nil || cfg.HotStuff.CommitteePool == nil {
		fatalf("chain config has no hotstuff committeePool: %v", err)
	}
	cp := cfg.HotStuff.CommitteePool
	headHash := rawdb.ReadHeadHeaderHash(tx)
	headNum := rawdb.ReadHeaderNumber(tx, headHash)
	if headNum == nil {
		fatalf("no head header")
	}
	head := *headNum

	set := map[uint64]bool{}
	ramp := cp.RampBlocks
	if ramp > head {
		ramp = head
	}
	for _, n := range []uint64{1, 2, ramp - 2, ramp - 1, ramp, ramp + 1} {
		if n >= 1 && n < head {
			set[n] = true
		}
	}
	rng := rand.New(rand.NewSource(94))
	sample := func(lo, hi uint64, k int) {
		if hi <= lo {
			return
		}
		for i := 0; i < k; i++ {
			set[lo+uint64(rng.Int63n(int64(hi-lo)))] = true
		}
	}
	postEnd := head
	if *liveFrom > 0 && *liveFrom < head {
		postEnd = *liveFrom
	}
	sample(1, ramp, *midRamp)
	sample(ramp, postEnd, *postRamp)
	if *liveFrom > 0 {
		for n := *liveFrom; n < head; n++ {
			set[n] = true
		}
	}
	nums := make([]uint64, 0, len(set))
	for n := range set {
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })

	var pool *blspool.Pool
	if *selfCheck {
		seedBytes, err := hex.DecodeString(strings.TrimPrefix(cp.SeedHex, "0x"))
		if err != nil || len(seedBytes) != 32 {
			fatalf("committeePool seed is not 32 bytes")
		}
		var seed [32]byte
		copy(seed[:], seedBytes)
		pool, err = blspool.NewSimulatedPool(blspool.PoolConfig{Seed: seed, PoolSize: cp.PoolSize, CommitteeSize: cp.CommitteeSize, RampBlocks: cp.RampBlocks})
		if err != nil {
			fatalf("pool: %v", err)
		}
	}

	f, err := os.Create(*out)
	if err != nil {
		fatalf("create: %v", err)
	}
	defer f.Close()
	fmt.Fprintf(os.Stderr, "n42-ce-vectors/1 chainId=%d genesis=%s poolSize=%d committeeSize=%d rampBlocks=%d head=%d\n",
		cfg.ChainID.Uint64(), genesisHash.Hex(), cp.PoolSize, cp.CommitteeSize, cp.RampBlocks, head)
	fmt.Fprintln(f, "parentNumber,parentHash,parentReceiptsRoot,childParentBeaconRoot")
	matched, mismatched := 0, 0
	for _, n := range nums {
		ph, err := rawdb.ReadCanonicalHash(tx, n)
		if err != nil || ph == (types.Hash{}) {
			fatalf("canonical hash %d: %v", n, err)
		}
		parent := rawdb.ReadHeader(tx, ph, n)
		ch, err := rawdb.ReadCanonicalHash(tx, n+1)
		if err != nil || ch == (types.Hash{}) || parent == nil {
			fatalf("header pair at %d missing: %v", n, err)
		}
		child := rawdb.ReadHeader(tx, ch, n+1)
		if child == nil || child.ParentBeaconRoot == nil {
			fatalf("child %d has no ParentBeaconRoot", n+1)
		}
		pbr := *child.ParentBeaconRoot
		if pool != nil {
			ce, err := pool.BuildSimulatedCE(n, ph, parent.ReceiptHash)
			if err != nil {
				fatalf("build CE %d: %v", n, err)
			}
			if ce.BeaconRoot() == pbr {
				matched++
			} else {
				mismatched++
				fmt.Fprintf(os.Stderr, "MISMATCH parent %d: header %s\n", n, pbr.Hex())
			}
		}
		fmt.Fprintf(f, "%d,%s,%s,%s\n", n, ph.Hex(), parent.ReceiptHash.Hex(), pbr.Hex())
	}
	fmt.Fprintf(os.Stderr, "rows=%d head=%d selfCheck matched=%d mismatched=%d\n", len(nums), head, matched, mismatched)
	if mismatched > 0 {
		os.Exit(2)
	}
}
