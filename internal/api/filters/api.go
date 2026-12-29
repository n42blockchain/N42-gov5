package filters

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/params"
)

// deferRecover is a deferred panic handler for filter subscription goroutines.
func deferRecover(label string) {
	if r := recover(); r != nil {
		buf := make([]byte, 4096)
		n := runtime.Stack(buf, false)
		log.Error("panic in filter goroutine, recovered", "label", label, "panic", r, "stack", string(buf[:n]))
	}
}

// filter is a helper struct that holds metadata information over the filter type
// and associated subscription in the event system.
type filter struct {
	typ      Type
	deadline *time.Timer // filter is inactiv when deadline triggers
	hashes   []types.Hash
	crit     FilterCriteria
	logs     []*block.Log
	s        *Subscription // associated subscription in event system
}

// FilterAPI offers support to create and manage filters. This will allow external clients to retrieve various
// information related to the Ethereum protocol such als blocks, transactions and logs.
type FilterAPI struct {
	api       Api
	events    *EventSystem
	filtersMu sync.Mutex
	filters   map[jsonrpc.ID]*filter
	reserved  int // slots taken by creates that are still subscribing
	max       int // cap on len(filters)+reserved
	timeout   time.Duration
	ctx       context.Context
	cancel    context.CancelFunc
}

// DefaultMaxFilters is the default cap on installed polling filters
// (eth_newFilter, eth_newBlockFilter, eth_newPendingTransactionFilter).
const DefaultMaxFilters = 10000

// ErrTooManyFilters is returned by a filter create call when the cap is reached.
var ErrTooManyFilters = errors.New("too many filters installed, uninstall some or wait for them to expire")

// NewFilterAPI returns a new FilterAPI instance with the default filter cap.
func NewFilterAPI(api Api, timeout time.Duration) *FilterAPI {
	return NewFilterAPIWithLimit(api, timeout, DefaultMaxFilters)
}

// NewFilterAPIWithLimit returns a new FilterAPI that holds at most maxFilters
// polling filters at a time; maxFilters <= 0 means DefaultMaxFilters.
func NewFilterAPIWithLimit(api Api, timeout time.Duration, maxFilters int) *FilterAPI {
	if maxFilters <= 0 {
		maxFilters = DefaultMaxFilters
	}
	ctx, cancel := context.WithCancel(context.Background())
	filterAPI := &FilterAPI{
		api:     api,
		events:  NewEventSystem(api),
		filters: make(map[jsonrpc.ID]*filter),
		max:     maxFilters,
		timeout: timeout,
		ctx:     ctx,
		cancel:  cancel,
	}
	go filterAPI.timeoutLoop(timeout)

	return filterAPI
}

// Close stops the timeout loop and releases resources.
func (filterApi *FilterAPI) Close() {
	filterApi.cancel()
}

// reserveSlot takes a filter slot before a create subscribes, so a create
// at the cap fails without creating anything. The caller must either
// installReserved the filter or releaseSlot.
func (filterApi *FilterAPI) reserveSlot() error {
	filterApi.filtersMu.Lock()
	defer filterApi.filtersMu.Unlock()
	if len(filterApi.filters)+filterApi.reserved >= filterApi.max {
		return ErrTooManyFilters
	}
	filterApi.reserved++
	return nil
}

// releaseSlot gives back a slot whose create failed.
func (filterApi *FilterAPI) releaseSlot() {
	filterApi.filtersMu.Lock()
	filterApi.reserved--
	filterApi.filtersMu.Unlock()
}

// installReserved turns a reserved slot into the installed filter f.
func (filterApi *FilterAPI) installReserved(id jsonrpc.ID, f *filter) {
	filterApi.filtersMu.Lock()
	filterApi.reserved--
	filterApi.filters[id] = f
	filterApi.filtersMu.Unlock()
}

// timeoutLoop runs at the interval set by 'timeout' and deletes filters
// that have not been recently used. It is started when the API is created.
func (filterApi *FilterAPI) timeoutLoop(timeout time.Duration) {
	var toUninstall []*Subscription
	ticker := time.NewTicker(timeout)
	defer ticker.Stop()
	for {
		select {
		case <-filterApi.ctx.Done():
			return
		case <-ticker.C:
		}
		filterApi.filtersMu.Lock()
		for id, f := range filterApi.filters {
			select {
			case <-f.deadline.C:
				toUninstall = append(toUninstall, f.s)
				delete(filterApi.filters, id)
			default:
				continue
			}
		}
		filterApi.filtersMu.Unlock()

		// Unsubscribes are processed outside the lock to avoid the following scenario:
		// event loop attempts broadcasting events to still active filters while
		// Unsubscribe is waiting for it to process the uninstall request.
		for _, s := range toUninstall {
			s.Unsubscribe()
		}
		toUninstall = nil
	}
}

// NewPendingTransactionFilter creates a filter that fetches pending transaction hashes
// as transactions enter the pending state.
//
// It is part of the filter package because this filter can be used through the
// `eth_getFilterChanges` polling method that is also used for log filters.
func (filterApi *FilterAPI) NewPendingTransactionFilter() (jsonrpc.ID, error) {
	if err := filterApi.reserveSlot(); err != nil {
		return "", err
	}
	var (
		pendingTxs   = make(chan []types.Hash)
		pendingTxSub = filterApi.events.SubscribePendingTxs(pendingTxs)
	)

	filterApi.installReserved(pendingTxSub.ID, &filter{typ: PendingTransactionsSubscription, deadline: time.NewTimer(filterApi.timeout), hashes: make([]types.Hash, 0), s: pendingTxSub})

	go func() {
		defer deferRecover("NewPendingTransactionFilter")
		for {
			select {
			case ph := <-pendingTxs:
				filterApi.filtersMu.Lock()
				if f, found := filterApi.filters[pendingTxSub.ID]; found {
					f.hashes = append(f.hashes, ph...)
				}
				filterApi.filtersMu.Unlock()
			case <-pendingTxSub.Err():
				filterApi.filtersMu.Lock()
				delete(filterApi.filters, pendingTxSub.ID)
				filterApi.filtersMu.Unlock()
				return
			}
		}
	}()

	return pendingTxSub.ID, nil
}

// NewPendingTransactions creates a subscription that is triggered each time a transaction
// enters the transaction pool and was signed from one of the transactions this nodes manages.
func (filterApi *FilterAPI) NewPendingTransactions(ctx context.Context) (*jsonrpc.Subscription, error) {
	notifier, supported := jsonrpc.NotifierFromContext(ctx)
	if !supported {
		return &jsonrpc.Subscription{}, jsonrpc.ErrNotificationsUnsupported
	}

	rpcSub, err := notifier.CreateSubscription()
	if err != nil {
		return &jsonrpc.Subscription{}, err
	}

	go func() {
		defer deferRecover("NewPendingTransactions")
		txHashes := make(chan []types.Hash, 128)
		pendingTxSub := filterApi.events.SubscribePendingTxs(txHashes)

		for {
			select {
			case hashes := <-txHashes:
				// To keep the original behaviour, send a single tx hash in one notification.
				// TODO(rjl493456442) Send a batch of tx hashes in one notification
				for _, h := range hashes {
					notifier.Notify(rpcSub.ID, h)
				}
			case <-rpcSub.Err():
				pendingTxSub.Unsubscribe()
				return
			case <-notifier.Closed():
				pendingTxSub.Unsubscribe()
				return
			}
		}
	}()

	return rpcSub, nil
}

// NewBlockFilter creates a filter that fetches blocks that are imported into the chain.
// It is part of the filter package since polling goes with eth_getFilterChanges.
func (filterApi *FilterAPI) NewBlockFilter() (jsonrpc.ID, error) {
	if err := filterApi.reserveSlot(); err != nil {
		return "", err
	}
	var (
		headers   = make(chan block.IHeader, chainEvChanSize)
		headerSub = filterApi.events.SubscribeNewHeads(headers)
	)

	filterApi.installReserved(headerSub.ID, &filter{typ: BlocksSubscription, deadline: time.NewTimer(filterApi.timeout), hashes: make([]types.Hash, 0), s: headerSub})

	go func() {
		defer deferRecover("NewBlockFilter")
		for {
			select {
			case h := <-headers:
				filterApi.filtersMu.Lock()
				if f, found := filterApi.filters[headerSub.ID]; found {
					f.hashes = append(f.hashes, h.Hash())
				}
				filterApi.filtersMu.Unlock()
			case <-headerSub.Err():
				filterApi.filtersMu.Lock()
				delete(filterApi.filters, headerSub.ID)
				filterApi.filtersMu.Unlock()
				return
			}
		}
	}()

	return headerSub.ID, nil
}

// NewHeads send a notification each time a new (header) block is appended to the chain.
func (filterApi *FilterAPI) NewHeads(ctx context.Context) (*jsonrpc.Subscription, error) {
	notifier, supported := jsonrpc.NotifierFromContext(ctx)
	if !supported {
		return &jsonrpc.Subscription{}, jsonrpc.ErrNotificationsUnsupported
	}

	rpcSub, err := notifier.CreateSubscription()
	if err != nil {
		return &jsonrpc.Subscription{}, err
	}

	go func() {
		defer deferRecover("NewHeads")
		headers := make(chan block.IHeader, chainEvChanSize)
		headersSub := filterApi.events.SubscribeNewHeads(headers)
		for {
			select {
			case h := <-headers:
				notifier.Notify(rpcSub.ID, filterApi.pushedHeader(h))
			case <-rpcSub.Err():
				headersSub.Unsubscribe()
				return
			case <-notifier.Closed():
				headersSub.Unsubscribe()
				return
			}
		}
	}()

	return rpcSub, nil
}

// headerMarshaler is an Api that renders a header as its own calls do.
type headerMarshaler interface {
	MarshalHeader(h block.IHeader) map[string]interface{}
}

// pushedHeader is what a newHeads subscriber gets: the header with the block's own hash, so
// that the subscriber can look the block up and link it to the next one.
func (filterApi *FilterAPI) pushedHeader(h block.IHeader) interface{} {
	if m, ok := filterApi.api.(headerMarshaler); ok {
		if fields := m.MarshalHeader(h); fields != nil {
			return fields
		}
	}
	return avmtypes.FromN42Header(h)
}

// Logs creates a subscription that fires for all new log that match the given filter criteria.
func (filterApi *FilterAPI) Logs(ctx context.Context, crit FilterCriteria) (*jsonrpc.Subscription, error) {
	notifier, supported := jsonrpc.NotifierFromContext(ctx)
	if !supported {
		return &jsonrpc.Subscription{}, jsonrpc.ErrNotificationsUnsupported
	}

	rpcSub, err := notifier.CreateSubscription()
	if err != nil {
		return &jsonrpc.Subscription{}, err
	}
	matchedLogs := make(chan []*block.Log)

	logsSub, err := filterApi.events.SubscribeLogs(crit, matchedLogs)
	if err != nil {
		return nil, err
	}

	go func() {
		defer deferRecover("Logs")
		for {
			select {
			case logs := <-matchedLogs:
				for _, log := range filterApi.returnLogs(logs) {
					notifier.Notify(rpcSub.ID, log)
				}
			case <-rpcSub.Err(): // client send an unsubscribe request
				logsSub.Unsubscribe()
				return
			case <-notifier.Closed(): // connection dropped
				logsSub.Unsubscribe()
				return
			}
		}
	}()

	return rpcSub, nil
}

// NewFilter creates a new filter and returns the filter id. It can be
// used to retrieve logs when the state changes. This method cannot be
// used to fetch logs that are already stored in the state.
//
// Default criteria for the from and to block are "latest".
// Using "latest" as block number will return logs for mined blocks.
// Using "pending" as block number returns logs for not yet mined (pending) blocks.
// In case logs are removed (chain reorg) previously returned logs are returned
// again but with the removed property set to true.
//
// In case "fromBlock" > "toBlock" an error is returned.
func (filterApi *FilterAPI) NewFilter(crit FilterCriteria) (jsonrpc.ID, error) {
	if err := filterApi.reserveSlot(); err != nil {
		return "", err
	}
	logs := make(chan []*block.Log)
	logsSub, err := filterApi.events.SubscribeLogs(crit, logs)
	if err != nil {
		filterApi.releaseSlot()
		return "", err
	}

	filterApi.installReserved(logsSub.ID, &filter{typ: LogsSubscription, crit: crit, deadline: time.NewTimer(filterApi.timeout), logs: make([]*block.Log, 0), s: logsSub})

	go func() {
		defer deferRecover("NewFilter")
		for {
			select {
			case l := <-logs:
				filterApi.filtersMu.Lock()
				if f, found := filterApi.filters[logsSub.ID]; found {
					f.logs = append(f.logs, l...)
				}
				filterApi.filtersMu.Unlock()
			case <-logsSub.Err():
				filterApi.filtersMu.Lock()
				delete(filterApi.filters, logsSub.ID)
				filterApi.filtersMu.Unlock()
				return
			}
		}
	}()

	return logsSub.ID, nil
}

// maxFilterBlockRange bounds an eth_getLogs / getFilterLogs scan.
const maxFilterBlockRange = 10000

// checkBlockRange rejects a log query whose block span exceeds
// maxFilterBlockRange. begin/end may be latest/pending/safe/finalized
// sentinels (negative); those are resolved to the head number for the check
// only, so a {fromBlock:0, toBlock:latest} query is bounded rather than
// falling through to a full-chain scan. The original begin/end (still
// carrying any pending sentinel) are what the caller passes to the filter.
// On an Ethereum chain a range that is reversed or ends above the head is an
// error, not an empty answer; other chains answer with what is there.
func (filterApi *FilterAPI) checkBlockRange(begin, end int64) error {
	rb, re := begin, end
	if bc := filterApi.api.BlockChain(); bc != nil {
		if cur := bc.CurrentBlock(); cur != nil {
			head := int64(cur.Number64().Uint64())
			if rb < 0 {
				rb = head
			}
			if re < 0 {
				re = head
			}
			cfg := bc.Config()
			ethereum := cfg != nil && cfg.Consensus == params.EtHashConsensus
			if ethereum && re < rb {
				return invalidRangeError("invalid block range params")
			}
			if ethereum && re > head {
				return invalidRangeError("block range extends beyond current head block")
			}
		}
	}
	if re >= rb && re-rb > maxFilterBlockRange {
		return fmt.Errorf("query returned more than %d results, limit block range", maxFilterBlockRange)
	}
	return nil
}

// invalidRangeError is a refused block range (-32602, invalid params).
type invalidRangeError string

func (e invalidRangeError) Error() string  { return string(e) }
func (e invalidRangeError) ErrorCode() int { return -32602 }

// GetLogs returns logs matching the given argument that are stored within the state.
func (filterApi *FilterAPI) GetLogs(ctx context.Context, crit FilterCriteria) ([]*avmtypes.Log, error) {
	var filter *Filter
	if crit.BlockHash != (types.Hash{}) {
		// Block filter requested, construct a single-shot filter
		if err := filterApi.gateBlockHash(crit.BlockHash); err != nil {
			return nil, err
		}
		filter = NewBlockFilter(filterApi.api, crit.BlockHash, crit.Addresses, crit.Topics)
	} else {
		// Convert the RPC block numbers into internal representations
		begin := jsonrpc.LatestBlockNumber.Int64()
		if crit.FromBlock != nil {
			begin = crit.FromBlock.Int64()
		}
		end := jsonrpc.LatestBlockNumber.Int64()
		if crit.ToBlock != nil {
			end = crit.ToBlock.Int64()
		}
		// Limit the block range to prevent DoS. Resolve latest/pending
		// sentinels to the head number first: the raw sentinels are negative
		// (latest=-1), so the naive end-begin check never trips for the common
		// {fromBlock:0, toBlock:latest} filter and it fell through to a full-
		// chain scan (result count is capped downstream, CPU/IO is not).
		begin, err := filterApi.gateRangeStart(begin)
		if err != nil {
			return nil, err
		}
		if err := filterApi.checkBlockRange(begin, end); err != nil {
			return nil, err
		}
		// Construct the range filter
		filter = NewRangeFilter(filterApi.api, begin, end, crit.Addresses, crit.Topics)
	}
	// Run the filter and return all the logs
	logs, err := filter.Logs(ctx)
	if err != nil {
		return nil, err
	}
	return filterApi.returnLogs(logs), err
}

// UninstallFilter removes the filter with the given filter id.
func (filterApi *FilterAPI) UninstallFilter(id jsonrpc.ID) bool {
	filterApi.filtersMu.Lock()
	f, found := filterApi.filters[id]
	if found {
		f.deadline.Stop()
		delete(filterApi.filters, id)
	}
	filterApi.filtersMu.Unlock()
	if found {
		f.s.Unsubscribe()
	}

	return found
}

// GetFilterLogs returns the logs for the filter with the given id.
// If the filter could not be found an empty array of logs is returned.
func (filterApi *FilterAPI) GetFilterLogs(ctx context.Context, id jsonrpc.ID) ([]*avmtypes.Log, error) {
	filterApi.filtersMu.Lock()
	f, found := filterApi.filters[id]
	filterApi.filtersMu.Unlock()

	if !found || f.typ != LogsSubscription {
		return nil, errors.New("filter not found")
	}

	var filter *Filter
	if f.crit.BlockHash != (types.Hash{}) {
		// Block filter requested, construct a single-shot filter
		if err := filterApi.gateBlockHash(f.crit.BlockHash); err != nil {
			return nil, err
		}
		filter = NewBlockFilter(filterApi.api, f.crit.BlockHash, f.crit.Addresses, f.crit.Topics)
	} else {
		// Convert the RPC block numbers into internal representations
		begin := jsonrpc.LatestBlockNumber.Int64()
		if f.crit.FromBlock != nil {
			begin = f.crit.FromBlock.Int64()
		}
		end := jsonrpc.LatestBlockNumber.Int64()
		if f.crit.ToBlock != nil {
			end = f.crit.ToBlock.Int64()
		}
		// Bound the block range like GetLogs (resolving latest/pending
		// sentinels first): a filter installed with {fromBlock:0,toBlock:latest}
		// would otherwise force an unbounded full-chain scan here.
		begin, err := filterApi.gateRangeStart(begin)
		if err != nil {
			return nil, err
		}
		if err := filterApi.checkBlockRange(begin, end); err != nil {
			return nil, err
		}
		// Construct the range filter
		filter = NewRangeFilter(filterApi.api, begin, end, f.crit.Addresses, f.crit.Topics)
	}
	// Run the filter and return all the logs
	logs, err := filter.Logs(ctx)
	if err != nil {
		return nil, err
	}
	return filterApi.returnLogs(logs), nil
}

// GetFilterChanges returns the logs for the filter with the given id since
// last time it was called. This can be used for polling.
//
// For pending transaction and block filters the result is []types.Hash.
// (pending)Log filters return []Log.
func (filterApi *FilterAPI) GetFilterChanges(id jsonrpc.ID) (interface{}, error) {
	filterApi.filtersMu.Lock()
	defer filterApi.filtersMu.Unlock()

	if f, found := filterApi.filters[id]; found {
		if !f.deadline.Stop() {
			// timer expired but filter is not yet removed in timeout loop
			// receive timer value and reset timer
			<-f.deadline.C
		}
		f.deadline.Reset(filterApi.timeout)

		switch f.typ {
		case PendingTransactionsSubscription, BlocksSubscription:
			hashes := f.hashes
			f.hashes = nil
			return returnHashes(hashes), nil
		case LogsSubscription, MinedAndPendingLogsSubscription:
			logs := f.logs
			f.logs = nil
			return filterApi.returnLogs(logs), nil
		}
	}

	return []interface{}{}, errors.New("filter not found")
}

// returnHashes is a helper that will return an empty hash array case the given hash array is nil,
// otherwise the given hashes array is returned.
func returnHashes(hashes []types.Hash) []types.Hash {
	if hashes == nil {
		return []types.Hash{}
	}
	return hashes
}

// returnLogs converts logs to their JSON-RPC form (hex quantities and data, as the receipt
// APIs serve them). A nil logs array becomes an empty one.
func (filterApi *FilterAPI) returnLogs(logs []*block.Log) []*avmtypes.Log {
	var (
		out  = make([]*avmtypes.Log, 0, len(logs))
		hash types.Hash
		time uint64
	)
	for _, l := range logs {
		if l.BlockHash != hash { // logs come block by block: one header read each
			hash, time = l.BlockHash, 0
			if bc := filterApi.api.BlockChain(); bc != nil {
				if header, _ := bc.GetHeaderByHash(hash); header != nil {
					if h, ok := header.(*block.Header); ok {
						time = h.Time
					}
				}
			}
		}
		rpcLog := avmtypes.FromastLog(l)
		rpcLog.BlockTimestamp = time
		out = append(out, rpcLog)
	}
	return out
}

// logsRangeGate is implemented by backends that hold no history below a
// snapshot (CP1 section 7): it maps the first block of a range, or refuses it.
type logsRangeGate interface {
	LogsRangeGate(begin int64) (int64, error)
}

func (filterApi *FilterAPI) gateRangeStart(begin int64) (int64, error) {
	if g, ok := filterApi.api.(logsRangeGate); ok {
		return g.LogsRangeGate(begin)
	}
	return begin, nil
}

// gateBlockHash applies the range gate to the block a blockHash query names.
// A snapshot node keeps headers below the pivot but no bodies or receipts, so
// without this a hash in that window would answer a silent []. The gate sees
// the header's number exactly as a range query starting there would, so the
// same -32010 error and data come back; genesis (block 0) is refused too,
// like a range from block 0. An unknown hash is left to the filter, which
// reports "unknown block".
func (filterApi *FilterAPI) gateBlockHash(hash types.Hash) error {
	g, ok := filterApi.api.(logsRangeGate)
	if !ok {
		return nil
	}
	bc := filterApi.api.BlockChain()
	if bc == nil {
		return nil
	}
	header, err := bc.GetHeaderByHash(hash)
	if err != nil || header == nil {
		return nil
	}
	num := header.Number64()
	if num == nil {
		return nil
	}
	_, err = g.LogsRangeGate(int64(num.Uint64()))
	return err
}
