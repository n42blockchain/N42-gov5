// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/urfave/cli/v2"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log2 "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/ethdb"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
)

// qs-history-questions asks the history index of a kept perf leg "what was
// this account before block n" and compares each answer with the rows that the
// serial replay (qs-serial-proof) wrote for the same chain. The replay's side
// never uses an index: its rows are read block by block from n on, and the
// first row of the account is the truth. Both databases are opened read-only.
var qsHistoryQuestionsCommand = &cli.Command{
	Name:  "qs-history-questions",
	Usage: "compare sampled answers of a leg's account history index with its serial replay (read-only)",
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "q.source", Required: true, Usage: "datadir of the leg's full node"},
		&cli.StringFlag{Name: "q.replay", Required: true, Usage: "datadir that qs-serial-proof filled from it"},
		&cli.Uint64Flag{Name: "q.from", Value: 1, Usage: "first block of the range (the first loaded block)"},
		&cli.Uint64Flag{Name: "q.to", Required: true, Usage: "last block of the range (the last loaded block)"},
		&cli.IntFlag{Name: "q.count", Value: 1000, Usage: "number of questions"},
		&cli.Int64Flag{Name: "q.seed", Value: 1, Usage: "seed of the sample"},
		&cli.StringFlag{Name: "q.control", Usage: "negative control that must fail: answer (one answer changed) or shift (the index is asked one block later)"},
	},
	Action: func(c *cli.Context) error {
		open := func(dir string) (kv.RoDB, error) {
			return mdbx.NewMDBX(log2.New()).Path(dir + "/chaindata").Label(kv.ChainDB).
				PageSize(4096).MapSize(4 * datasize.TB).Readonly().Accede().Open(c.Context)
		}
		src, err := open(c.String("q.source"))
		if err != nil {
			return fmt.Errorf("open the source: %w", err)
		}
		defer src.Close()
		rep, err := open(c.String("q.replay"))
		if err != nil {
			return fmt.Errorf("open the replay: %w", err)
		}
		defer rep.Close()
		return askHistory(c.Context, src, rep, c.Uint64("q.from"), c.Uint64("q.to"), c.Int("q.count"), c.Int64("q.seed"), c.String("q.control"))
	},
}

// historyQuestion asks for account addr before block n. The account changes in
// block changed >= n, so the index must know the answer.
type historyQuestion struct {
	addr       string
	n, changed uint64
	truth      []byte
	answered   bool
}

func askHistory(ctx context.Context, src, rep kv.RoDB, from, to uint64, count int, seed int64, control string) error {
	if control != "" && control != "answer" && control != "shift" {
		return fmt.Errorf("control %q unknown", control)
	}
	if from < 1 || to < from || count < 1 {
		return fmt.Errorf("nothing to ask: blocks %d to %d, %d questions", from, to, count)
	}
	begin := time.Now()
	var qs []*historyQuestion
	if err := src.View(ctx, func(tx kv.Tx) error {
		marker, ok, err := rawdb.ReadHistoryIndexedThrough(tx)
		if err != nil {
			return err
		}
		if !ok || marker < to {
			return fmt.Errorf("the index reaches block %d (marker present: %v), the last loaded block is %d", marker, ok, to)
		}
		if err := sameBlocks(ctx, tx, rep, from, to); err != nil {
			return err
		}
		qs, err = sampleQuestions(tx, from, to, count, seed)
		return err
	}); err != nil {
		return err
	}
	if err := rep.View(ctx, func(tx kv.Tx) error { return answerFromRows(tx, qs, to) }); err != nil {
		return err
	}
	var wrong, between int
	err := src.View(ctx, func(tx kv.Tx) error {
		index, err := tx.Cursor(modules.AccountsHistory)
		if err != nil {
			return err
		}
		defer index.Close()
		changes, err := tx.CursorDupSort(modules.AccountChangeSet)
		if err != nil {
			return err
		}
		defer changes.Close()
		for i, q := range qs {
			at := q.n
			if control == "shift" {
				at++
			}
			got, err := state.FindByHistory(tx, index, changes, false, []byte(q.addr), at)
			if err != nil && !errors.Is(err, ethdb.ErrKeyNotFound) {
				return err
			}
			missing := err != nil
			if control == "answer" && i == len(qs)/2 {
				got = append(bytes.Clone(got), 1)
			}
			if q.n < q.changed {
				between++
			}
			if missing || !bytes.Equal(got, q.truth) {
				wrong++
				if wrong <= 5 {
					fmt.Printf("WRONG account %x before block %d: index %s, replay %s (missing in the index: %v)\n", q.addr, q.n, showAccount(got), showAccount(q.truth), missing)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	fmt.Printf("RESULT questions=%d blocks %d to %d seed=%d control=%q: wrong=%d, asked before an earlier block than that of the sampled change: %d | %s\n",
		len(qs), from, to, seed, control, wrong, between, time.Since(begin).Round(time.Second))
	if wrong > 0 {
		return fmt.Errorf("%d of %d answers are wrong", wrong, len(qs))
	}
	return nil
}

// sameBlocks requires that the replay executed exactly the source's blocks. The
// replay marks none as canonical, but keeps the result of each under its hash.
func sameBlocks(ctx context.Context, tx kv.Tx, rep kv.RoDB, from, to uint64) error {
	return rep.View(ctx, func(other kv.Tx) error {
		for n := from; n <= to; n++ {
			h, err := rawdb.ReadCanonicalHash(tx, n)
			if err != nil {
				return err
			}
			mine, ok, err := rawdb.ReadExecutedResult(tx, h)
			if err != nil {
				return err
			}
			theirs, found, err := rawdb.ReadExecutedResult(other, h)
			if err != nil {
				return err
			}
			if h == (types.Hash{}) || !ok || !found || mine != theirs {
				return fmt.Errorf("block %d %x: result present in the source %v, in the replay %v, equal %v", n, h[:8], ok, found, mine == theirs)
			}
		}
		return nil
	})
}

// sampleQuestions draws changed rows evenly over the blocks and asks for each
// account before a block at or below that of the change.
func sampleQuestions(tx kv.Tx, from, to uint64, count int, seed int64) ([]*historyQuestion, error) {
	rnd := rand.New(rand.NewSource(seed)) //nolint:gosec // a repeatable sample
	perBlock := map[uint64]int{}
	for range count {
		perBlock[from+uint64(rnd.Int63n(int64(to-from+1)))]++
	}
	qs := make([]*historyQuestion, 0, count)
	for n := from; n <= to; n++ {
		want := perBlock[n]
		if want == 0 {
			continue
		}
		var kept []string
		seen := 0
		err := changeset.ForPrefix(tx, modules.AccountChangeSet, modules.EncodeBlockNumber(n), func(_ uint64, k, _ []byte) error {
			seen++
			if len(kept) < want {
				kept = append(kept, string(k))
			} else if j := rnd.Intn(seen); j < want {
				kept[j] = string(k)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if len(kept) == 0 {
			perBlock[n+1] += want // an empty block passes its questions on
			continue
		}
		for i := range want {
			back := uint64(rnd.Int63n(int64(n - from + 1)))
			if i%2 == 0 { // half of them reach back a few blocks only
				back %= 8
			}
			qs = append(qs, &historyQuestion{addr: kept[i%len(kept)], n: n - back, changed: n})
		}
	}
	if len(qs) < count {
		return nil, fmt.Errorf("only %d of %d questions could be drawn", len(qs), count)
	}
	return qs, nil
}

// answerFromRows finds each answer in the change rows alone: the old value of
// the account's first change at or after the block asked for.
func answerFromRows(tx kv.Tx, qs []*historyQuestion, to uint64) error {
	open := map[string][]*historyQuestion{}
	first := to
	for _, q := range qs {
		open[q.addr] = append(open[q.addr], q)
		first = min(first, q.n)
	}
	for n := first; n <= to; n++ {
		if err := changeset.ForPrefix(tx, modules.AccountChangeSet, modules.EncodeBlockNumber(n), func(_ uint64, k, v []byte) error {
			for _, q := range open[string(k)] {
				if !q.answered && q.n <= n {
					q.truth, q.answered = bytes.Clone(v), true
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, q := range qs {
		if !q.answered {
			return fmt.Errorf("the replay has no change of %x in blocks %d to %d, the source has one in %d", q.addr, q.n, to, q.changed)
		}
	}
	return nil
}

func showAccount(enc []byte) string {
	if len(enc) == 0 {
		return "none"
	}
	var a account.StateAccount
	if err := a.DecodeForStorageV2(enc); err != nil {
		return fmt.Sprintf("%x (%v)", enc, err)
	}
	return fmt.Sprintf("nonce %d balance %s (%x)", a.Nonce, a.Balance.Hex(), enc)
}
