package internal

import (
	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// Commit-time log events (HotStuff, profile 1 included).
//
// HotStuff imports every candidate as a side block and makes it canonical
// only in CommitToCanonicalWith, so the import-time NewLogsEvent (sent for
// CanonStatTy only) never fired on a follower, and the leader's seal-time
// event announced a block that might never commit. On HotStuff the logs of a
// block are announced once, when it is committed, from here:
//
//   - CommitToCanonicalWith only WAKES the announcer, with a non-blocking
//     send on a one-slot channel, after its transaction has committed. Wakes
//     coalesce; nothing about the commit is queued, so commit timing never
//     depends on a subscriber and memory stays bounded.
//   - One goroutine announces. On each wake it reads the durable committed
//     head (HotStuffCommittedHead) and walks the committed lineage back from
//     it by parent links until it reaches a block it already announced (or
//     the committed head it started with), then sends one NewLogsEvent per
//     block that has logs, oldest first, read from the block's own stored
//     receipts. Because the announcer, not the committers, decides what to
//     send, concurrent CommitToCanonical calls on different goroutines
//     (HotStuff's decide paths) cannot reorder events: delivery is strictly
//     ascending with no duplicate and no gap, and a commit whose wake was
//     coalesced is picked up by the next walk.
//   - A walk announces at most commitLogsMaxSpan blocks (the newest); the
//     older blocks above the last announced height are counted in
//     chain_commit_logs_dropped_blocks with a Warn.
//   - A commit that rewrites the canonical chain below the last announced
//     height announces the blocks of the new lineage it has not announced
//     yet; a block already announced (same hash) is never announced again,
//     also when a canonical pull-back re-commits it.
//   - The goroutine does the feed Send; a subscriber that does not read
//     blocks only this goroutine (the event hub delivers outside its lock).
//     The blocks committed meanwhile are announced by the next walk once the
//     send returns (subject to the span cap).
//   - A committed block whose receipts cannot be read (GetReceipts returns
//     nothing for a block with transactions, a non-canonical hash, or a
//     missing body) is skipped with a Warn and counted in
//     chain_commit_logs_unreadable_blocks.
//   - Only CommitToCanonicalWith wakes the announcer. Blocks made canonical
//     any other way never get log events: replay-v2 output, the headers and
//     pivot a snapshot import (snapshotjoin) writes, and eth-el payloads
//     written by the engine API (internal/api/engine_state_adapter.go,
//     writeEnginePayloadBlock). The announcer starts above the committed
//     head it finds at start (after the start-up repairs), so such history
//     is never announced later either; eth_getLogs serves it.
//   - Committed blocks are final: no RemovedLogsEvent is ever sent on
//     HotStuff, so log subscribers never see removed: true.
//   - Nothing is replayed across a restart: the announcer starts at the
//     committed head the start-up repairs leave (BlockChain.Start). When
//     the repairs pull the committed head back below the stored one, the
//     blocks above it are announced again when they are re-committed.
//     Subscriptions do not survive a restart either; a new subscriber sees
//     the logs of blocks committed after it subscribed.
//
// Non-HotStuff chains are unchanged: they keep the import-time event.

// commitLogsMaxSpan bounds the blocks one walk announces, and the heights
// the announcer remembers.
const commitLogsMaxSpan = 4096

var (
	commitLogsDropped    = prometheus.GetOrCreateCounter("chain_commit_logs_dropped_blocks")
	commitLogsUnreadable = prometheus.GetOrCreateCounter("chain_commit_logs_unreadable_blocks")
)

// LogsEventAtCommit reports whether a chain driven by engine announces logs
// when a block is committed (CommitToCanonicalWith) instead of when it is
// imported or sealed: HotStuff chains, profile 1 included. It is the same
// predicate as BlockChain.canonicalByCommitOnly (the canonical head moves
// only at commit), so the import-time event is suppressed exactly when the
// commit-time one runs; deriving the two from different sources (the
// config's Consensus field and the engine type) could silence both.
func LogsEventAtCommit(engine consensus.Engine) bool {
	return engine != nil && !engine.Type().UsesTimerDrivenSealing()
}

// startCommitLogs starts the announcer on HotStuff chains. Start calls it
// after the start-up repairs, so its floor is the committed head the repairs
// leave: alignCanonicalToAppliedOnStartup can lower the committed head below
// the one stored, and the blocks above the lowered head are announced when
// they are committed again. No commit can precede it: CommitToCanonicalWith
// is reached only from the HotStuff service, the decide follower and the
// miner, which the node starts after BlockChain.Start returns
// (internal/node/node.go), so no wake is lost before the announcer exists.
// It is not in bc.wg: a subscriber that stopped reading can hold its feed
// Send indefinitely, and Close must not wait on that. It exits on bc.ctx.
func (bc *BlockChain) startCommitLogs() {
	if !bc.canonicalByCommitOnly() || bc.commitLogsWake != nil {
		return
	}
	a := &commitLogsAnnouncer{bc: bc, announced: make(map[uint64]types.Hash)}
	if hash, num, ok := bc.committedHeadForLogs(); ok {
		a.floor, a.hwm = num, num
		a.announced[num] = hash
	}
	bc.commitLogsWake = make(chan struct{}, 1)
	go a.loop(bc.commitLogsWake)
}

// queueCommitLogs wakes the announcer after a commit; it never blocks.
func (bc *BlockChain) queueCommitLogs() {
	if bc.commitLogsWake == nil {
		return
	}
	select {
	case bc.commitLogsWake <- struct{}{}:
	default: // a wake is already pending; its walk sees this commit too
	}
}

// committedHeadForLogs reads the durable committed head (the head block
// when no committed-head marker was ever written).
func (bc *BlockChain) committedHeadForLogs() (hash types.Hash, num uint64, ok bool) {
	_ = bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		hash = rawdb.ReadHotStuffCommittedHead(tx)
		if hash == (types.Hash{}) {
			hash = rawdb.ReadHeadBlockHash(tx)
		}
		if hash == (types.Hash{}) {
			return nil
		}
		if n := rawdb.ReadHeaderNumber(tx, hash); n != nil {
			num, ok = *n, true
		}
		return nil
	})
	return hash, num, ok
}

// commitLogsAnnouncer is the announcer's state, owned by its goroutine.
type commitLogsAnnouncer struct {
	bc *BlockChain
	// floor: the committed height at start; nothing at or below it is
	// announced. hwm: the highest height announced (or the floor).
	floor, hwm uint64
	// announced holds the hash announced at each recent height, so a walk
	// stops at the first block it already announced. Pruned to the
	// commitLogsMaxSpan heights below the newest committed head.
	announced map[uint64]types.Hash
}

func (a *commitLogsAnnouncer) loop(wake <-chan struct{}) {
	for {
		select {
		case <-a.bc.ctx.Done():
			return
		case <-wake:
			a.announce()
		}
	}
}

// announce walks the committed lineage down from the committed head to the
// newest block already announced and sends the logs of the blocks above it,
// oldest first.
func (a *commitLogsAnnouncer) announce() {
	bc := a.bc
	headHash, headNum, ok := bc.committedHeadForLogs()
	if !ok {
		return
	}
	type numHash struct {
		num  uint64
		hash types.Hash
	}
	var walk []numHash // newest first
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		h, n := headHash, headNum
		for n > a.floor {
			if seen, ok := a.announced[n]; ok && seen == h {
				return nil
			}
			if len(walk) == commitLogsMaxSpan {
				if n > a.hwm {
					commitLogsDropped.Add(int(n - a.hwm))
					log.Warn("commit logs: too many blocks committed since the last announcement; announcing only the newest",
						"from", a.hwm+1, "to", headNum, "announced", commitLogsMaxSpan)
				} else {
					log.Warn("commit logs: canonical rewrite deeper than the announced window; older blocks of the new lineage not announced",
						"below", n+1, "head", headNum)
				}
				return nil
			}
			walk = append(walk, numHash{n, h})
			hdr := rawdb.ReadHeader(tx, h, n)
			if hdr == nil {
				log.Warn("commit logs: committed lineage has no header; older blocks not announced",
					"number", n, "hash", h)
				return nil
			}
			h, n = hdr.ParentHash, n-1
		}
		return nil
	}); err != nil {
		if bc.ctx.Err() == nil {
			log.Warn("commit logs: reading the committed lineage failed", "head", headNum, "err", err)
		}
		return
	}
	for i := len(walk) - 1; i >= 0; i-- {
		if bc.ctx.Err() != nil {
			return
		}
		b := walk[i]
		a.announced[b.num] = b.hash
		if b.num > a.hwm {
			a.hwm = b.num
		}
		if logs := a.blockLogs(b.num, b.hash); len(logs) > 0 {
			event.GlobalEvent.Send(common.NewLogsEvent{Logs: logs})
		}
	}
	if headNum > commitLogsMaxSpan {
		for n := range a.announced {
			if n < headNum-commitLogsMaxSpan {
				delete(a.announced, n)
			}
		}
	}
}

// blockLogs returns the logs of committed block (num, hash) from its stored
// receipts. A block with transactions whose receipts read back empty is
// counted and warned about rather than silently skipped.
func (a *commitLogsAnnouncer) blockLogs(num uint64, hash types.Hash) []*block.Log {
	bc := a.bc
	receipts, err := bc.GetReceipts(hash)
	if err != nil {
		commitLogsUnreadable.Inc()
		log.Warn("commit logs: reading receipts failed; block's logs not announced", "number", num, "hash", hash, "err", err)
		return nil
	}
	if receipts == nil {
		blk, _ := bc.GetBlockByHash(hash)
		if blk == nil || len(blk.Transactions()) > 0 {
			commitLogsUnreadable.Inc()
			log.Warn("commit logs: no receipts for a committed block (non-canonical, missing body or receipts); block's logs not announced",
				"number", num, "hash", hash)
		}
		return nil
	}
	var logs []*block.Log
	for _, r := range receipts {
		logs = append(logs, r.Logs...)
	}
	return logs
}
