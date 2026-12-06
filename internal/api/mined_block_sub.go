package api

import (
	"time"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/lib/metrics"
	"github.com/n42blockchain/N42/log"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/modules/state"
)

const (
	// minedBlockQueueSize bounds the notifications waiting for one minedBlock
	// client's socket.
	minedBlockQueueSize = 16
	// minedBlockMaxDrops is how many consecutive notifications a client may
	// miss (its queue full) before the subscription is ended.
	minedBlockMaxDrops = 64
)

var (
	minedBlockDropped  = metrics.GetOrCreateCounter("rpc_minedblock_dropped_total")
	minedBlockTornDown = metrics.GetOrCreateCounter("rpc_minedblock_torn_down_total")
)

// pumpMinedBlocks serves one minedBlock subscription until the client
// unsubscribes, its connection closes, a notification fails, or the client
// falls minedBlockMaxDrops notifications behind.
//
// The client paces only its own queue: the event goroutine (this one) takes
// every MinedEntireEvent at once and hands it to a bounded queue with a
// non-blocking send, and a separate writer goroutine calls notify, which
// writes to the socket and may take up to the write deadline. A client that
// stops reading therefore never holds up the miner's publish of
// MinedEntireEvent; it loses notifications (counted) and is then dropped.
//
// The stream is not lossless and may skip intermediate blocks: the miner
// publishes with TrySend, which evicts the oldest event of a full
// subscription channel (event_trysend_evicted_total), and this pump drops
// what its full queue cannot take (rpc_minedblock_dropped_total). Every
// skip is counted. A client-paced stream cannot be lossless without
// letting the client stall the node; a consumer that needs every block
// reads blocks by number.
func pumpMinedBlocks(address types.Address, unsubscribed <-chan error, closed <-chan interface{}, notify func(interface{}) error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("panic in MinedEntire subscription, recovered", "panic", r)
		}
	}()
	entire := make(chan common.MinedEntireEvent, 20)
	blocksSub, err := event.GlobalEvent.Subscribe(entire)
	if err != nil {
		log.Error("failed to subscribe to MinedEntireEvent", "err", err)
		return
	}
	defer blocksSub.Unsubscribe()

	queue := make(chan state.EntireCode, minedBlockQueueSize)
	writerFailed := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case data := <-queue:
				if err := notify(data); err != nil {
					log.Debug("minedBlock notify failed, ending subscription", "addr", address, "err", err)
					close(writerFailed)
					return
				}
			case <-stop:
				return
			}
		}
	}()

	drops := 0
	for {
		select {
		case b := <-entire:
			entireCode, ok := b.Entire.(state.EntireCode)
			if !ok {
				log.Warn("MinedEntireEvent.Entire is not state.EntireCode")
				continue
			}
			var pushData state.EntireCode
			pushData.Entire = entireCode.Entire.Clone()
			if pushData.Entire.Header != nil {
				pushData.Entire.Header.Root = types.Hash{}
				log.Trace("send mining block", "addr", address, "blockNr", entireCode.Entire.Header.Number.Hex(), "blockTime", time.Unix(int64(entireCode.Entire.Header.Time), 0).Format(time.RFC3339))
			}
			pushData.Headers = entireCode.Headers
			pushData.Codes = entireCode.Codes
			pushData.Rewards = entireCode.Rewards
			pushData.CoinBase = entireCode.CoinBase
			select {
			case queue <- pushData:
				drops = 0
			default:
				drops++
				minedBlockDropped.Inc()
				if drops >= minedBlockMaxDrops {
					minedBlockTornDown.Inc()
					log.Warn("minedBlock client not reading, ending subscription", "addr", address, "dropped", drops)
					return
				}
			}
		case <-writerFailed:
			minedBlockTornDown.Inc()
			return
		case <-unsubscribed:
			return
		case <-closed:
			return
		}
	}
}
