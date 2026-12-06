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
//   - CommitToCanonicalWith hands one job per successful commit (the old and
//     new committed heights and the committed hash) to a bounded queue with a
//     non-blocking send, after its transaction has committed and outside the
//     writer lock. A full queue DROPS the job: a Warn and the
//     chain_commit_logs_dropped_blocks counter (blocks whose logs were not
//     announced). Commit timing never depends on a subscriber.
//   - One goroutine drains the queue in order. For each job it walks the
//     committed lineage back from the committed hash to the old head + 1 by
//     parent links and sends one NewLogsEvent per block that has logs, in
//     ascending block order, read from the block's own stored receipts. A
//     catch-up commit of N blocks is therefore N events, ascending. A job
//     spanning more than commitLogsMaxSpan blocks announces only the newest
//     commitLogsMaxSpan and counts the rest as dropped.
//   - The goroutine does the feed Send; a subscriber that does not read
//     blocks only this goroutine (the event hub delivers outside its lock),
//     so the queue fills and further jobs are dropped as above.
//   - Committed blocks are final: no RemovedLogsEvent is ever sent on
//     HotStuff, so log subscribers never see removed: true.
//   - Nothing is replayed across a restart: the queue is in memory and the
//     first job after a restart starts at the committed head the node
//     restarted with. Subscriptions do not survive a restart either; a new
//     subscriber sees the logs of blocks committed after it subscribed.
//
// Non-HotStuff chains are unchanged: they keep the import-time event.

// commitLogsQueueSize bounds the commit-log queue (jobs, one per commit).
// A variable so tests can shrink it before the chain is built.
var commitLogsQueueSize = 1024

// commitLogsMaxSpan bounds the blocks one commit job announces.
const commitLogsMaxSpan = 4096

var commitLogsDropped = prometheus.GetOrCreateCounter("chain_commit_logs_dropped_blocks")

// commitLogsJob is one successful commit: blocks from+1..to on the lineage
// ending in hash became canonical.
type commitLogsJob struct {
	from, to uint64
	hash     types.Hash
}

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

// startCommitLogs starts the drain goroutine on HotStuff chains. It is not
// in bc.wg: a subscriber that stopped reading can hold its feed Send
// indefinitely, and Close must not wait on that. It exits on bc.ctx.
func (bc *BlockChain) startCommitLogs() {
	if !bc.canonicalByCommitOnly() {
		return
	}
	bc.commitLogsCh = make(chan commitLogsJob, commitLogsQueueSize)
	go bc.commitLogsLoop()
}

// queueCommitLogs hands a commit to the drain goroutine without blocking.
func (bc *BlockChain) queueCommitLogs(from, to uint64, hash types.Hash) {
	if bc.commitLogsCh == nil || to <= from {
		return
	}
	select {
	case bc.commitLogsCh <- commitLogsJob{from: from, to: to, hash: hash}:
	default:
		commitLogsDropped.Add(int(to - from))
		log.Warn("commit logs queue full; logs of committed blocks not announced to subscribers",
			"from", from+1, "to", to)
	}
}

func (bc *BlockChain) commitLogsLoop() {
	for {
		select {
		case <-bc.ctx.Done():
			return
		case job := <-bc.commitLogsCh:
			bc.announceCommittedLogs(job)
		}
	}
}

// announceCommittedLogs sends one NewLogsEvent per block of job that has
// logs, oldest first.
func (bc *BlockChain) announceCommittedLogs(job commitLogsJob) {
	from := job.from
	if job.to-from > commitLogsMaxSpan {
		commitLogsDropped.Add(int(job.to - from - commitLogsMaxSpan))
		log.Warn("commit logs: commit spans too many blocks; announcing only the newest",
			"from", from+1, "to", job.to, "announced", commitLogsMaxSpan)
		from = job.to - commitLogsMaxSpan
	}
	hashes := make([]types.Hash, 0, job.to-from)
	if err := bc.ChainDB.View(bc.ctx, func(tx kv.Tx) error {
		h, n := job.hash, job.to
		for n > from {
			hashes = append(hashes, h)
			hdr := rawdb.ReadHeader(tx, h, n)
			if hdr == nil {
				break
			}
			h, n = hdr.ParentHash, n-1
		}
		return nil
	}); err != nil {
		if bc.ctx.Err() == nil {
			log.Warn("commit logs: reading the committed lineage failed", "to", job.to, "err", err)
		}
		return
	}
	for i := len(hashes) - 1; i >= 0; i-- {
		if bc.ctx.Err() != nil {
			return
		}
		receipts, err := bc.GetReceipts(hashes[i])
		if err != nil {
			log.Warn("commit logs: reading receipts failed", "hash", hashes[i], "err", err)
			continue
		}
		var logs []*block.Log
		for _, r := range receipts {
			logs = append(logs, r.Logs...)
		}
		if len(logs) > 0 {
			event.GlobalEvent.Send(common.NewLogsEvent{Logs: logs})
		}
	}
}
