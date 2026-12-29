// Command txflood is a throwaway load generator for the local qs fleet. Two modes:
//   - single faucet (default): sequential-nonce transfers from the dev faucet key.
//   - multi-sender (-senders N): funds N derived accounts from the faucet, then floods
//     transfers from ALL of them in parallel — removes the single-nonce serialization
//     so every rotating proposer can fill a block from many independent senders.
//
// Pre-signs the whole batch first (bounded workers) so the flood loop does NO CGO.
// NOT for production.
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"crypto/ecdsa"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

var httpClient = &http.Client{
	Timeout:   10 * time.Second,
	Transport: &http.Transport{MaxIdleConns: 512, MaxIdleConnsPerHost: 128, MaxConnsPerHost: 128, IdleConnTimeout: 30 * time.Second},
}

// unlimitedCredit is injectionCredit's own return value when neither
// -target-depth nor -rate constrains this tick -- a sentinel far larger than
// any real single-tick injection count this generator could ever reach
// (senders * pertx tops out in the tens of millions), not a literal permit
// count the caller loops that many times: in production this path is never
// reached (the depth branch that calls injectionCredit only runs when
// -target-depth > 0), but a defined, tested contract costs less than an
// undefined one.
const unlimitedCredit = 1 << 30

// injectionCredit computes how many transactions the depth-throttle tick
// (S46/S47, docs/QS_BLOCK_TIME_BUDGET.md 6e7) may release THIS second,
// combining -target-depth and -rate: the depth throttle's own shortfall
// (targetDepth-depth, positive only while the pool estimate reads BELOW
// target) is capped so it never exceeds rate, regardless of how large the
// shortfall is -- "submit at most rate per second AND only while the depth
// estimate is below target-depth" (both conditions must hold; whichever is
// smaller/stricter wins). targetDepth<=0 means the depth throttle itself is
// off (this generator is really in the separate, unthrottled-by-depth
// -rate-only branch further down commitWork's caller, `else if *rate > 0`)
// -- modelled here as "unconstrained by depth", reducing to rate alone, or
// fully unlimited if rate is ALSO off. This is a pure extraction of the
// SAME arithmetic the depth branch always used (see its own call site) --
// no behaviour change, just a named, independently testable seam.
func injectionCredit(targetDepth, depth, rate int) int {
	if targetDepth <= 0 {
		if rate <= 0 {
			return unlimitedCredit
		}
		return rate
	}
	short := targetDepth - depth
	if rate > 0 && short > rate {
		short = rate // never exceed the requested ceiling
	}
	return short
}

// nextSample returns the next `size` sender indices to refresh, starting at
// cursor and wrapping mod total, plus the cursor to use next tick. A full
// sweep (every sender refreshed exactly once) takes ceil(total/size) calls.
// size is clamped to total so a fleet smaller than the sample cannot repeat
// an index within one call.
func nextSample(cursor, total, size int) (sample []int, nextCursor int) {
	if total <= 0 {
		return nil, cursor
	}
	if size > total {
		size = total
	}
	cursor %= total
	sample = make([]int, size)
	for i := 0; i < size; i++ {
		sample[i] = (cursor + i) % total
	}
	return sample, (cursor + size) % total
}

// sampleDepthExact extrapolates the fleet-wide in-flight backlog from a
// same-tick sample of senders, instead of accumulating per-sender chain
// nonces across ticks (-depth-by-nonce's own mechanism below, which only
// refreshes depth-sample of the senders each second and leaves the rest at
// whatever they read on a PREVIOUS tick -- with depth-sample=128 and 1000
// senders that is up to an 8-second-old mined count, still charged as
// in-flight; round 35zzzy's B2 read 3-6x high and capped a 300k target at
// 26-33% block fill, docs/QS_BLOCK_TIME_BUDGET.md 6e10). Every sender in
// `sample` is queried fresh THIS tick via chainNonceOf, so there is no
// staleness to compound; the mean shortfall over the sample, scaled by
// totalSenders, estimates the whole fleet's backlog. A sender chainNonceOf
// fails to reach is skipped, not counted as zero or as the whole target.
func sampleDepthExact(sample []int, nextNonceToSend func(s int) int64, chainNonceOf func(s int) (uint64, error), totalSenders int) (depth int64, sampled int) {
	var sum int64
	for _, s := range sample {
		n, err := chainNonceOf(s)
		if err != nil {
			continue
		}
		shortfall := nextNonceToSend(s) - int64(n)
		if shortfall < 0 {
			shortfall = 0
		}
		sum += shortfall
		sampled++
	}
	if sampled == 0 {
		return 0, 0
	}
	mean := float64(sum) / float64(sampled)
	return int64(mean*float64(totalSenders) + 0.5), sampled
}

// rpcBatchNonces fetches eth_getTransactionCount for several senders in one
// JSON-RPC batch request (an array of request objects; the node's own codec
// already accepts standard batches -- modules/rpc/jsonrpc/json.go readBatch)
// instead of len(sample) sequential round trips. The request id carries the
// sender index so responses, which the spec does not promise are returned in
// request order, still map back to the right sender.
func rpcBatchNonces(url string, addrs []types.Address, sample []int, tag string) (map[int]uint64, error) {
	if len(sample) == 0 {
		return nil, nil
	}
	reqs := make([]map[string]interface{}, len(sample))
	for i, s := range sample {
		reqs[i] = map[string]interface{}{
			"jsonrpc": "2.0",
			"id":      s,
			"method":  "eth_getTransactionCount",
			"params":  []interface{}{addrs[s].Hex(), tag},
		}
	}
	body, err := json.Marshal(reqs)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()
	var out []struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	res := make(map[int]uint64, len(out))
	for _, r := range out {
		if r.Error != nil {
			continue
		}
		var h string
		if json.Unmarshal(r.Result, &h) != nil {
			continue
		}
		res[r.ID] = hexToU64(h)
	}
	return res, nil
}

// isPoolBackpressure reports whether an RPC submission error means the pool
// itself is temporarily out of room -- N42_TX_INGEST_HIGH_WATER's own
// "txpool: above high water" (internal/api/tx_ingest_high_water.go) or the
// pool's own pre-existing overflow, "txpool is full"
// (internal/txspool/txs_pool_types.go ErrTxPoolOverflow) -- rather than
// something wrong with the transaction itself (underpriced, bad nonce,
// malformed). The caller retries the SAME submission instead of treating it
// as failed: skipping to the next index here is not recoverable -- every
// later transaction from that sender then sits queued behind the permanent
// gap for the rest of the run (S49 PART 1(b)).
func isPoolBackpressure(msg string) bool {
	return strings.Contains(msg, "above high water") || strings.Contains(msg, "txpool is full")
}

// waitForBarrier is the funding barrier's pure core: call onWait exactly
// once, then poll exists via sleep until it reports true. Real callers pass
// an os.Stat-backed exists and a time.Sleep-backed sleep; a test passes fakes
// so it exercises the polling loop without a real file or a real wait.
func waitForBarrier(exists func() bool, sleep func(), onWait func()) {
	onWait()
	for !exists() {
		sleep()
	}
}

// submitWithBackoff calls submit and, on a pool-backpressure error, retries
// the SAME call (same nonce(s), nothing advances) after a backoff that
// starts at 20ms and doubles to a 100ms ceiling -- mirroring n42-rs's own
// generators, which push against a node-side high-water gate and simply
// retry (docs/QS_BLOCK_TIME_BUDGET.md 6f0). Any other error is returned
// immediately, unretried, for the caller's existing handling. retries counts
// how many backpressure attempts were made before success or a different
// error, so the caller can charge that many transactions to `deferred`
// instead of `failed`.
func submitWithBackoff(submit func() (json.RawMessage, error)) (ok bool, err error, retries int64) {
	backoff := 20 * time.Millisecond
	const maxBackoff = 100 * time.Millisecond
	for {
		_, e := submit()
		if e == nil {
			return true, nil, retries
		}
		if !isPoolBackpressure(e.Error()) {
			return false, e, retries
		}
		retries++
		time.Sleep(backoff)
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// poolDepth reports how much EXECUTABLE work is waiting, as the largest
// single-node pending count.
//
// Queued transactions are excluded on purpose. A queued transaction is one
// whose nonce is ahead of its account, so the chain cannot include it and it
// is not work the pool can deliver. Counting it made the loop read a pool as
// full when it had nothing to give: a stale queue of 118,530 transactions,
// stranded behind a one-nonce hole and surviving restarts because the pool is
// persisted, held the measured depth at ~139,000 and the loop injected nothing
// for the whole run. Throughput read 39 TPS on a chain that was idle.
//
// Summing was wrong: gossip replicates every transaction to every peer, so
// once propagation settles each of the seven nodes holds the same set and the
// sum reads about 7x the real depth. A closed loop fed that number believes
// the pool is full when it is nearly empty and stops injecting.
func poolDepth(urls []string) (int, error) {
	deepest, ok := 0, 0
	var lastErr error
	for _, u := range urls {
		raw, err := rpcCall(u, "txpool_status", []interface{}{})
		if err != nil {
			lastErr = err
			continue
		}
		var st struct {
			Pending string `json:"pending"`
			Queued  string `json:"queued"`
		}
		if err := json.Unmarshal(raw, &st); err != nil {
			lastErr = fmt.Errorf("%s: invalid txpool_status: %w", u, err)
			continue
		}
		if !strings.HasPrefix(st.Pending, "0x") {
			lastErr = fmt.Errorf("%s: missing/invalid pending quantity", u)
			continue
		}
		d, err := strconv.ParseUint(st.Pending[2:], 16, strconv.IntSize-1)
		if err != nil {
			lastErr = fmt.Errorf("%s: invalid pending quantity: %w", u, err)
			continue
		}
		ok++
		if int(d) > deepest {
			deepest = int(d)
		}
	}
	if ok == 0 || ok != len(urls) {
		// Reporting 0 here would look like an empty pool and make the loop
		// inject its full target every second -- open-loop behaviour wearing
		// closed-loop clothes. The usual cause is the txpool RPC namespace not
		// being enabled on the node (--http.api must include txpool).
		return 0, fmt.Errorf("valid txpool_status from %d/%d nodes (is the txpool namespace enabled?): %v", ok, len(urls), lastErr)
	}
	return deepest, nil
}

func parseHexUint(s string) int {
	s = strings.TrimPrefix(s, "0x")
	n, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return 0
	}
	return int(n)
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// refillDepthPermits reconciles unsent credit with the latest pool snapshot.
// One credit represents at most batchSize transactions. Queued and in-flight
// requests already own credit: adding the whole shortfall on every poll lets
// slow RPC accumulate an unbounded backlog. A saturated pool revokes queued
// credit; requests already in flight are allowed to finish.
func refillDepthPermits(permits chan struct{}, target, depth, batchSize, inFlight, rate int) int {
	batchSize = max(batchSize, 1)
	shortfall := max(target-depth, 0)
	frames := shortfall / batchSize
	if shortfall%batchSize != 0 {
		frames++
	}
	desired := max(frames-inFlight, 0)
	delta := desired - len(permits)
	if delta > 0 && rate > 0 {
		limit := rate / batchSize
		if rate%batchSize != 0 {
			limit++
		}
		if delta > limit {
			delta = limit
		}
	}
	changed := 0
	for ; delta > 0; delta-- {
		select {
		case permits <- struct{}{}:
			changed++
		default:
			return changed
		}
	}
	for ; delta < 0; delta++ {
		select {
		case <-permits:
			changed--
		default:
			return changed
		}
	}
	return changed
}

func rpcCall(url, method string, params []interface{}) (json.RawMessage, error) {
	body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	resp, err := httpClient.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Drain to EOF before closing, or the connection is not reused. Decode
	// stops at the end of the first JSON value and leaves whatever follows --
	// even a single newline -- unread, and net/http will not put a body that
	// still has bytes pending back in the idle pool. With keep-alive silently
	// defeated this way every transaction cost a fresh TCP connection: a
	// sustained flood pushed the host to 45,000 sockets in TIME_WAIT, ran the
	// ephemeral port range (49152-65535) dry, and then failed with WinError
	// 10048 -- not only for the load tool, but for the nodes' own outbound P2P
	// connections, which stalled consensus. It capped measured throughput at a
	// number that said more about the client than the chain.
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}()
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, fmt.Errorf("%s", out.Error.Message)
	}
	return out.Result, nil
}

func hexToU64(s string) uint64 {
	n := new(big.Int)
	n.SetString(strings.TrimPrefix(s, "0x"), 16)
	return n.Uint64()
}

func hexToBig(s string) (*big.Int, error) {
	n, ok := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
	if !ok {
		return nil, fmt.Errorf("invalid hex quantity %q", s)
	}
	return n, nil
}

// getNonce reads the sender's next nonce, retrying rather than guessing.
//
// It used to return 0 on any error. A sender that has already been used --
// which every derived account is, after the first run against a chain -- then
// got a batch signed from nonce 0: the mined ones came back "nonce too low"
// and everything above the account's real nonce sat in the queue, unexecutable.
// A run could therefore load a million transactions into the pool and have
// blocks come out nearly empty, with nothing in the output saying why. With
// 2000 senders probing at once, a handful of failures is enough to do it.
func getNonceAt(url string, a types.Address, tag string) (uint64, error) {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		r, err := rpcCall(url, "eth_getTransactionCount", []interface{}{a.Hex(), tag})
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(50*(attempt+1)) * time.Millisecond)
			continue
		}
		var h string
		if err := json.Unmarshal(r, &h); err != nil {
			lastErr = err
			continue
		}
		return hexToU64(h), nil
	}
	return 0, fmt.Errorf("%s nonce for %s: %w", tag, a.Hex(), lastErr)
}

func getNonce(url string, a types.Address) (uint64, error) {
	return getNonceAt(url, a, "pending")
}

// faucetNonce returns the highest pending nonce any node reports for the
// faucet -- the nonce the next funding batch must start from. A single node
// can be a block behind the leader that just mined the previous generator's
// batch; the maximum across the fleet cannot. Errors only when every node
// fails.
func faucetNonce(urls []string, a types.Address) (uint64, error) {
	var (
		best    uint64
		got     bool
		lastErr error
	)
	for _, u := range urls {
		n, err := getNonceAt(u, a, "pending")
		if err != nil {
			lastErr = err
			continue
		}
		if !got || n > best {
			best, got = n, true
		}
	}
	if !got {
		return 0, lastErr
	}
	return best, nil
}

func getBalanceAt(url string, a types.Address, tag string) (*big.Int, error) {
	// Retried: with eight generators funding at once a node under load
	// answered one preflight with an empty quantity and the whole leg died
	// (round 35q warm-up). Five tries, a second apart.
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		r, err := rpcCall(url, "eth_getBalance", []interface{}{a.Hex(), tag})
		if err != nil {
			lastErr = err
			continue
		}
		var h string
		if err := json.Unmarshal(r, &h); err != nil {
			lastErr = err
			continue
		}
		n, err := hexToBig(h)
		if err != nil {
			lastErr = fmt.Errorf("invalid %s balance for %s: %w", tag, a.Hex(), err)
			continue
		}
		return n, nil
	}
	return nil, lastErr
}

// fundingGasLimit is the gas limit of a funding transfer. Under Profile 1
// (EIP-8037) a transfer that creates its recipient owes new-account state
// gas on top of the 21,000 intrinsic: 21,000 + 120 bytes x 1530 = 204,600.
// A 21,000-gas funding transfer to a fresh sender runs out of gas and
// delivers nothing. 250,000 covers it with margin; only the gas used is
// charged, so the limit is harmless before Profile 1.
const fundingGasLimit = 250_000

// fundingLanded reports whether a sender's head balance cur shows its
// funding landed: it has risen above pre, the balance before funding.
func fundingLanded(pre, cur *big.Int) bool {
	return pre != nil && cur != nil && cur.Cmp(pre) > 0
}

func fundingAmounts(senders, perTx int, gasPrice uint64) (*uint256.Int, *big.Int) {
	perTransferGas := new(big.Int).Mul(big.NewInt(int64(txGas)), new(big.Int).SetUint64(gasPrice))
	fundValBig := new(big.Int).Mul(big.NewInt(int64(perTx+10)), perTransferGas)
	// Besides the value credited to every derived sender, the faucet pays gas
	// for the funding transfer itself, at worst its whole gas limit (the
	// pool and the Profile-1 vote check both charge the limit).
	fundingGas := new(big.Int).Mul(big.NewInt(fundingGasLimit), new(big.Int).SetUint64(gasPrice))
	perSenderCost := new(big.Int).Add(new(big.Int).Set(fundValBig), fundingGas)
	totalCost := new(big.Int).Mul(perSenderCost, big.NewInt(int64(senders)))
	return new(uint256.Int).SetBytes(fundValBig.Bytes()), totalCost
}

// senderOffset shifts the derived sender set. Derived accounts accumulate
// nonces across every run against the same chain, and a single transaction
// lost anywhere in that history -- rejected, or dropped from the pool before
// it was mined -- leaves a permanent hole: everything above it stays queued
// and can never be promoted, because promotion needs the account's exact next
// nonce. Observed here as a pool holding 118,530 queued transactions with zero
// pending, and blocks coming out nearly empty. Moving the offset gives a fresh
// account set whose nonces start at zero, which cannot have a hole.
var senderOffset uint64

func deriveKey(i int) *ecdsa.PrivateKey {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], senderOffset+uint64(i)+1)
	seed := crypto.Keccak256([]byte("n42-txflood-sender-v1"), b[:])
	k, _ := crypto.ToECDSA(seed)
	return k
}

// deriveRecipient returns the i-th flood recipient. A separate domain from
// deriveKey's, so a recipient can never collide with a sender: the two sets
// touching would silently turn a spread workload back into a partly-shared one.
//
// Only the address is derived, never a key -- these accounts receive and never
// send, so there is nothing to sign for them and no funding to do.
func deriveRecipient(i int) types.Address {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(i))
	h := crypto.Keccak256([]byte("n42-txflood-recipient-v1"), b[:])
	var a types.Address
	copy(a[:], h[12:])
	return a
}

var nonceFailures int64

// hintStreamer copies every submitted batch to the fleet's hint-only ingest
// endpoints (internal/ingest, N42_... --ingest.hint-only): one goroutine and
// one TCP connection per peer, a bounded queue in between, and a batch that
// finds the queue full is dropped and counted rather than slowing the submit
// path. The wire format is the ingest server's: u32 count, then per
// transaction u16 length, the raw bytes and a 20-byte sender the hint mode
// ignores; the server answers each batch with a u32 the streamer must read.
type hintStreamer struct {
	peers   []string
	queues  []chan [][]byte
	dropped atomic.Int64
	sent    atomic.Int64
	errs    atomic.Int64
}

func newHintStreamer(peers []string) *hintStreamer {
	h := &hintStreamer{peers: peers}
	for range peers {
		h.queues = append(h.queues, make(chan [][]byte, 256))
	}
	for i := range peers {
		go h.run(i)
	}
	return h
}

func (h *hintStreamer) offer(raws [][]byte) {
	for _, q := range h.queues {
		select {
		case q <- raws:
		default:
			h.dropped.Add(int64(len(raws)))
		}
	}
}

func (h *hintStreamer) run(i int) {
	var conn net.Conn
	var zero [20]byte
	buf := make([]byte, 0, 1<<20)
	for raws := range h.queues[i] {
		if conn == nil {
			c, err := net.DialTimeout("tcp", h.peers[i], 2*time.Second)
			if err != nil {
				h.errs.Add(1)
				h.dropped.Add(int64(len(raws)))
				time.Sleep(200 * time.Millisecond)
				continue
			}
			conn = c
		}
		buf = buf[:0]
		var n [4]byte
		binary.LittleEndian.PutUint32(n[:], uint32(len(raws)))
		buf = append(buf, n[:]...)
		for _, raw := range raws {
			var l [2]byte
			binary.LittleEndian.PutUint16(l[:], uint16(len(raw)))
			buf = append(buf, l[:]...)
			buf = append(buf, raw...)
			buf = append(buf, zero[:]...)
		}
		if _, err := conn.Write(buf); err != nil {
			h.errs.Add(1)
			h.dropped.Add(int64(len(raws)))
			conn.Close()
			conn = nil
			continue
		}
		var resp [4]byte
		if _, err := io.ReadFull(conn, resp[:]); err != nil {
			h.errs.Add(1)
			conn.Close()
			conn = nil
			continue
		}
		h.sent.Add(int64(len(raws)))
	}
}

// rawBytes decodes the 0x-prefixed hex a submit batch carries back to bytes.
func rawBytes(hexStr string) []byte {
	b, err := hex.DecodeString(strings.TrimPrefix(hexStr, "0x"))
	if err != nil {
		return nil
	}
	return b
}

// senderNonceAt maps run index i to (sender, nonce offset). Sender-major
// (default): sender i/perTx, offset i%perTx. Interleaved: sender i%senders,
// offset i/senders.
func senderNonceAt(i int64, senders, perTx int, interleave bool) (int, int) {
	if interleave && senders > 0 {
		return int(i % int64(senders)), int(i / int64(senders))
	}
	return int(i / int64(perTx)), int(i % int64(perTx))
}

// recipientIndex picks the recipient of sender s's j-th transfer. With a base
// it follows the run index (the inverse of senderNonceAt), otherwise the
// historical stride by sender.
func recipientIndex(s, j, senders, perTx, recipients, base int, interleave bool) int {
	switch {
	case base < 0:
		return (s*perTx + j) % recipients
	case interleave:
		return base + (j*senders+s)%recipients
	default:
		return base + (s*perTx+j)%recipients
	}
}

func senderIndexAt(i int64, senders, perTx int, interleave bool) int {
	s, _ := senderNonceAt(i, senders, perTx, interleave)
	return s
}

// claimedOfSender returns how many of sender s's transactions are among the
// first `claimed` indexes, capped to [0, perTx].
func claimedOfSender(claimed int64, s, senders, perTx int, interleave bool) int64 {
	var n int64
	if interleave && senders > 0 {
		n = claimed / int64(senders)
		if int64(s) < claimed%int64(senders) {
			n++
		}
	} else {
		n = claimed - int64(s)*int64(perTx)
	}
	if n < 0 {
		return 0
	}
	if n > int64(perTx) {
		return int64(perTx)
	}
	return n
}

// txGas is the gas limit of every transaction the flood signs (-gaslimit).
var txGas uint64 = 21000

func main() {
	debug.SetMaxThreads(200000)
	defaultFaucetKey := os.Getenv("N42_DEV_FAUCET_KEY")
	if defaultFaucetKey == "" {
		defaultFaucetKey = "922c1ad85fb8691315b1ae54b39f7111ae3cfb2c36b038740af36844e9673eee"
	}
	key := flag.String("key", "", "faucet privkey hex (default: N42_DEV_FAUCET_KEY or the qs dev faucet)")
	rpcs := flag.String("rpc", "http://127.0.0.1:20012", "comma-separated rpc urls")
	ingest := flag.String("ingest", "", "comma-separated binary ingest host:ports matching the RPC endpoints (funding/depth still use RPC; requires -rpcbatch >= 2)")
	ingestProtocol := flag.String("ingest-protocol", "gov5", "binary ingest wire protocol: gov5 or n42-rs; both send the same signed transfer workload")
	chainID := flag.Int64("chainid", 94, "chain id")
	gasPrice := flag.Uint64("gasprice", 1000000008, "gas price (wei)")
	flag.Uint64Var(&txGas, "gaslimit", 21000, "gas limit of every flood transfer and refund; funding transfers use a fixed 250000 (21000 = legacy; Profile 1 / Glamsterdam charges more for a transfer that creates an account, W2 rules use 60000)")
	conc := flag.Int("conc", 48, "concurrent HTTP submitters")
	rate := flag.Int("rate", 0, "submissions per second (0 = as fast as possible)")
	targetDepth := flag.Int("target-depth", 0, "keep this many txs pending in the pool; each second top up only the shortfall (0 = off, requires the txpool RPC namespace)")
	depthByBlocks := flag.Bool("depth-by-blocks", false, "with -target-depth: measure depth as submitted minus mined (summing each new block's transaction count) minus rejected, instead of asking txpool_status -- exact when this generator is the chain's only traffic, and immune to the pool's not-yet-demoted backlog")
	depthByNonce := flag.Bool("depth-by-nonce", false, "with -target-depth: measure depth as THIS generator's submitted minus mined, from its own senders' chain nonces (sampled: -depth-sample senders a second, round-robin over the ones with anything in flight). Exact per generator whatever else is on the chain. -depth-by-blocks with -depth-share credits N generators with 1/N of every block, which is a fixed point at ANY rate: round 35s ran at 35k TPS and 16% occupancy with every generator believing it had 25k in flight")
	lazySign := flag.Bool("lazy-sign", false, "sign each transaction when it is submitted instead of pre-signing the whole run. Pre-signing 8 x 1000 x 4500 transactions is ~29 GB of resident memory across the generators, which is what pushed the box under its memory watchdog on 2026-09-08 while a neighbouring build held 29 GB. Signing costs ~50 us a transaction, so one generator at 8k tx/s spends under half a core on it")
	sweep := flag.Bool("sweep", false, "return the derived senders' balances (-senders from -sender-offset) to the faucet and exit: each sender sends balance minus one transfer's gas. Round 35y: fresh senders every leg left ~44k ETH stranded across a day's offsets and the faucet ran dry")
	fundGasPrice := flag.Uint64("fund-gasprice", 0, "gas price for the faucet's funding transfers (0 = twice -gasprice). The builder orders equal-tip candidates account by account, so a faucet batch at the flood's price gets ~1 slot per block among thousands of flooding senders: round 35u A1 confirmed 4 of 1,000 funding transfers a block and timed out. A strictly higher price puts the whole batch in the next block")
	depthSample := flag.Int("depth-sample", 128, "with -depth-by-nonce: senders whose chain nonce is refreshed each second")
	depthShare := flag.Int("depth-share", 1, "with -depth-by-blocks: this generator is one of N symmetric generators, so credit it with 1/N of each block's transactions (round 35r: eight generators each counted every block as their own, read the pool as empty, and pushed 12M transactions through a 300k pool)")
	depthByNonceExact := flag.Bool("depth-by-nonce-exact", false, "with -target-depth -depth-by-nonce: replace the rotating per-sender chain-nonce accumulator with a fresh sample each second (-depth-sample-exact senders, one JSON-RPC batch call) extrapolated by its mean to every sender. -depth-by-nonce refreshes only depth-sample of up to -senders chain nonces a tick, so most senders' own mined count is up to a full sweep old and still counts already-mined transactions as in flight -- round 35zzzy read 3-6x high and capped a 300k target at 26-33% block fill. A same-tick sample has no such staleness")
	depthSampleExact := flag.Int("depth-sample-exact", 100, "with -depth-by-nonce-exact: senders sampled fresh each second; a full sweep over -senders takes senders/depth-sample-exact seconds")
	waitForFile := flag.String("wait-for-file", "", "a funding barrier: once this generator's own funding/pre-signing is done, print 'waiting for barrier' once and poll every 200ms for this file to exist before starting to flood. S49 (docs/QS_BLOCK_TIME_BUDGET.md 6f1/6f2): with N42_TX_INGEST_HIGH_WATER on, bench-run.sh's existing sequential start let the FIRST generator begin flooding (unthrottled) while later generators were still funding -- the first one alone held every node's pool at the high-water mark, so the later generators' own funding transactions were rejected forever (one generator recorded deferred=16,903,400 and never reached the flooding stage). bench-run.sh passes this flag to every generator and touches the file only once ALL of them report the barrier line, so funding for the whole fleet completes before any of them floods")
	senders := flag.Int("senders", 0, "0=single faucet; N=fund+flood from N derived accounts")
	perTx := flag.Int("pertx", 300, "txs per sender (multi-sender mode)")
	count := flag.Int("count", 80000, "txs to submit (single-faucet mode)")
	broadcast := flag.Bool("broadcast", false, "submit each tx to ALL rpcs")
	stream := flag.Bool("stream", false, "sign transactions on demand in submitters instead of retaining the whole signed workload")
	offset := flag.Uint64("sender-offset", 0, "shift the derived sender set; use a fresh offset to get accounts with no nonce history")
	interleave := flag.Bool("interleave", false, "multi-sender mode: spread consecutive transaction indexes across senders (sender = i % senders, nonce offset = i / senders) instead of feeding senders one after another. Sender-major order keeps only a few dozen senders in the pool at a time, which starves a builder that rotates over senders")
	shardSenders := flag.Bool("shard-senders", false, "route each sender's txs to one node (sender%rpcs) so every proposer owns full nonce sequences")
	// The flood used to pay ONE hard-coded address, so a full 22,857-tx block
	// wrote ~1,201 distinct accounts (the senders, plus the sink) where a block
	// spread over N recipients writes up to N more. That is the difference
	// between measuring a chain's transfer path and measuring its state growth,
	// and it made every cross-client per-transaction comparison in
	// docs/QS_TPS_BENCHMARK.md incomparable. Default 0 keeps the old behaviour
	// so recorded rounds stay reproducible; set it to make the state work real.
	recipientBase := flag.Int("recipient-base", -1, "with -recipients N: go round recipients base..base+N-1 in the order of sending, so any N consecutive transactions of this generator touch all N; give every generator its own range (-1 = the historical per-sender stride, where generators share recipients)")
	recipients := flag.Int("recipients", 0, "spread transfers over N derived recipients (0 = the single 0x..dEaD sink, the historical behaviour)")
	skipFunding := flag.Bool("skip-funding", false, "assume the derived senders are already funded (re-run after a funding round that mined but aborted)")
	fundTimeout := flag.Int("fund-timeout", 300, "seconds to wait for the funding batch to mine before aborting (35zc warm-up: the eighth generator's batch took >80 s behind seven flooding generators)")
	hintPeers := flag.String("hint-peers", "", "comma-separated host:port ingest endpoints (hint-only mode) that receive every submitted transaction as well, so followers recover senders ahead of the block")
	rpcBatch := flag.Int("rpcbatch", 0, "submit N txs per eth_batchRawTransaction call (0 = one eth_sendRawTransaction per tx; max 200)")
	framesMode := flag.Bool("frames", false, "pack the pre-signed transactions 500 to a gateway-signed frame and send them over the binary ingest port (-frame-peers) instead of JSON-RPC; one frame in flight per -conc connection, paced by acks. The node must list -gateway-key's address in N42_FRAME_GATEWAYS. Funding and nonces still use -rpc")
	framePeers := flag.String("frame-peers", "127.0.0.1:9100", "with -frames: comma-separated host:port ingest endpoints; connection w goes to peer w % len")
	gatewayKey := flag.String("gateway-key", "", "with -frames: gateway private key (hex) that signs every frame")
	gatewayKeyFile := flag.String("gateway-key-file", "", "file that holds the gateway private key (hex), instead of -gateway-key: a flag shows in the process list")
	frameBroadcast := flag.Bool("frame-broadcast", false, "with -frames: send every frame to every -frame-peers endpoint (each connection worker holds one connection per peer); needed with N42_FRAME_BLOCKS=1 so every rotating leader holds every frame")
	signWorkers := flag.Int("sign-workers", 1, "with -frames: goroutines that sign and encode frames ahead of the in-order per-peer senders (frame content depends only on its index, so this keeps delivery order). One worker is the historical single producer, which caps a generator near 37k tx/s")
	frameSenders := flag.Bool("frame-senders", false, "with -frames (perf/g5-s2, RULE-BREAKING): every frame carries its transactions' senders (20 bytes each, tx type bit 0x80) inside the gateway-signed payload, taken from the pre-signed corpus. Only nodes with N42_PERF_S2_TRUST_SENDERS=1 read them; others ignore the list. Part of the -presign-reuse fingerprint")
	presignFile := flag.String("presign", "", "with -frames: after funding and the nonce probe, sign and encode every frame into this corpus file (-sign-workers goroutines), then stream the run from it. Opt-in; takes the signing off the flood's critical path")
	presignOnly := flag.Bool("presign-only", false, "with -frames -presign -senders: sign the corpus for senders whose nonces start at 0 (a genesis that funds them), then exit; no node is asked for anything")
	allocOut := flag.String("alloc-out", "", "with -presign-only: also write the genesis allocation of this generator's senders (100 ETH) and recipients (1 wei) as JSON")
	checkCorpusFile := flag.String("check-corpus", "", "read a corpus made with -presign-only and the same flags, recover every sender and compare every transaction with its place, print the counts and exit")
	presignReuse := flag.Bool("presign-reuse", false, "with -presign: if the file already holds a complete corpus for this exact run (same frame shape, gateway, start nonces and sampled signed transactions: see corpusFingerprint), stream it instead of signing again. Legs that reseed the same chain state and flood the same senders produce byte-identical corpora, so a harness that keeps the file across legs signs once per round")
	corpusNoCache := flag.Bool("corpus-nocache", false, "with -presign/-replay: keep the corpus out of the page cache -- sync and drop it after -presign writes it, and drop what has been streamed every 64 MB (posix_fadvise DONTNEED). A corpus kept across legs (-presign-reuse) otherwise holds tens of GB of page cache through the measured windows")
	paceFile := flag.String("pace-file", "", "with -frames and one frame peer, or -frame-broadcast (a frame counts once every peer has it): a file shared by -pace-of generators; none sends a frame more than -pace-window frames ahead of the slowest, so every block draws on all of them. It must be new for every run")
	paceIndex := flag.Int("pace-index", 0, "with -pace-file: which of the generators this is")
	paceOf := flag.Int("pace-of", 1, "with -pace-file: how many generators share it")
	paceWindow := flag.Int64("pace-window", 13, "with -pace-file: how many frames a generator may be ahead of the slowest")
	replayFile := flag.String("replay", "", "with -frames: stream a corpus written by -presign (same -senders/-pertx/-frame-peers/-frame-broadcast/-sender-offset, nonces unchanged) and sign nothing; combine with -skip-funding. Depth-by-nonce pacing needs the same process to have probed nonces, so prefer -presign for that")
	cpuProfile := flag.String("cpuprofile", "", "write a CPU profile of the whole run to this file")
	flag.Parse()
	if *gatewayKeyFile != "" {
		if *gatewayKey != "" {
			fmt.Fprintln(os.Stderr, "FATAL: -gateway-key and -gateway-key-file exclude each other")
			os.Exit(2)
		}
		raw, err := os.ReadFile(*gatewayKeyFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "FATAL: gateway key file: %v\n", err)
			os.Exit(2)
		}
		*gatewayKey = strings.TrimSpace(string(raw))
	}
	if *cpuProfile != "" {
		pf, perr := os.Create(*cpuProfile)
		if perr != nil {
			panic(perr)
		}
		_ = pprof.StartCPUProfile(pf)
		defer pprof.StopCPUProfile()
	}
	if *replayFile != "" {
		*lazySign = true // nothing to pre-sign: only nonces are probed
	}
	if *lazySign {
		*stream = true
	}
	if *key == "" {
		*key = defaultFaucetKey
	}
	// Keep the permit accounting and actual submitted batch size identical.
	// Silently clamping only the worker to 200 underfed -rate/-target-depth
	// when a caller supplied a larger batch (for example the Rust rig's 500).
	if *rpcBatch < 0 || *rpcBatch > 200 {
		fmt.Fprintln(os.Stderr, "rpcbatch must be between 0 and 200 (eth_batchRawTransaction limit)")
		os.Exit(2)
	}
	if *senders < 0 || *perTx <= 0 || *count <= 0 || (*senders > 0 && *perTx > int(^uint(0)>>1) / *senders) {
		fmt.Fprintln(os.Stderr, "senders must be non-negative; pertx/count must be positive and the total must fit an int")
		os.Exit(2)
	}
	if *targetDepth < 0 || *rate < 0 || *conc <= 0 {
		fmt.Fprintln(os.Stderr, "target-depth/rate must be non-negative and conc must be positive")
		os.Exit(2)
	}
	senderOffset = *offset

	priv, err := crypto.HexToECDSA(strings.TrimPrefix(*key, "0x"))
	if err != nil {
		panic(err)
	}
	from := crypto.PubkeyToAddress(priv.PublicKey)
	urls := strings.Split(*rpcs, ",")
	ingestTargets := make(map[string]string)
	if *ingest != "" {
		addrs := strings.Split(*ingest, ",")
		if len(addrs) != len(urls) || *rpcBatch < 2 {
			fmt.Fprintln(os.Stderr, "ingest requires one address per RPC URL and rpcbatch >= 2")
			os.Exit(2)
		}
		for i, addr := range addrs {
			if _, _, err := net.SplitHostPort(addr); err != nil {
				fmt.Fprintf(os.Stderr, "invalid ingest address: %v\n", err)
				os.Exit(2)
			}
			ingestTargets[urls[i]] = addr
		}
	}
	useIngest := len(ingestTargets) > 0
	if *ingestProtocol != "gov5" && *ingestProtocol != "n42-rs" {
		fmt.Fprintln(os.Stderr, "ingest-protocol must be gov5 or n42-rs")
		os.Exit(2)
	}
	if *ingestProtocol == "n42-rs" && !useIngest {
		fmt.Fprintln(os.Stderr, "n42-rs ingest-protocol requires -ingest")
		os.Exit(2)
	}
	rustIngest := useIngest && *ingestProtocol == "n42-rs"
	nativeEncoding := useIngest && !rustIngest
	var hints *hintStreamer
	if *hintPeers != "" {
		hints = newHintStreamer(strings.Split(*hintPeers, ","))
		fmt.Printf("hint peers: %d ingest endpoints receive every batch\n", len(hints.peers))
	}
	signer := transaction.NewLondonSigner(big.NewInt(*chainID))
	dead := types.HexToAddress("0x000000000000000000000000000000000000dEaD")
	sink := "single 0x..dEaD sink"
	if *recipients > 0 {
		sink = fmt.Sprintf("%d derived recipients", *recipients)
	}
	fmt.Printf("faucet=%s chainId=%d rpcs=%d senders=%d recipients=%s\n", from.Hex(), *chainID, len(urls), *senders, sink)

	signAt := func(priv *ecdsa.PrivateKey, from, to types.Address, nonce uint64, value *uint256.Int, gas, price uint64, native bool) string {
		inner := &transaction.LegacyTx{Nonce: nonce, GasPrice: uint256.NewInt(price), Gas: gas, To: &to, Value: value, From: &from}
		signed, _ := transaction.SignTx(transaction.NewTx(inner), signer, priv)
		var raw []byte
		if native {
			raw, _ = signed.Marshal()
		} else {
			raw, _ = transaction.EncodeEthereumTransaction(signed)
		}
		return "0x" + fmt.Sprintf("%x", raw)
	}
	signOne := func(priv *ecdsa.PrivateKey, from, to types.Address, nonce uint64, value *uint256.Int, gas uint64, native bool) string {
		return signAt(priv, from, to, nonce, value, gas, *gasPrice, native)
	}
	fundPrice := 2 * *gasPrice
	if *fundGasPrice > 0 {
		fundPrice = *fundGasPrice
	}

	if *sweep {
		os.Exit(runSweep(urls, priv, from, *senders, *conc, *gasPrice, func(priv *ecdsa.PrivateKey, from, to types.Address, nonce uint64, value *uint256.Int, gas, price uint64) string {
			return signAt(priv, from, to, nonce, value, gas, price, false)
		}))
	}

	// ---------- build the raw tx list ----------
	var raws []string
	var rawCount int
	var rawAt func(int64) string
	var senderAt func(int64) types.Address
	// Per-sender address and pre-sign base nonce, kept for -depth-by-nonce:
	// sender s owns raws[s*perTx : (s+1)*perTx], so its submitted count is a
	// function of the shared claim index and its mined count is its chain
	// nonce minus the base.
	var senderAddrs []types.Address
	var senderBase []uint64
	var totalTxs int64
	if *senders <= 0 {
		startNonce, err := getNonce(urls[0], from)
		if err != nil {
			fmt.Fprintf(os.Stderr, "faucet nonce: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("single-faucet: startNonce=%d, transactions=%d stream=%v...\n", startNonce, *count, *stream)
		rawCount = *count
		totalTxs = int64(rawCount)
		senderAt = func(int64) types.Address { return from }
		rawAt = func(i int64) string {
			return signOne(priv, from, dead, startNonce+uint64(i), uint256.NewInt(1), txGas, nativeEncoding)
		}
		if !*stream {
			raws = make([]string, *count)
			var wg sync.WaitGroup
			sc := make(chan int, 16)
			for i := 0; i < *count; i++ {
				sc <- 1
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					defer func() { <-sc }()
					raws[idx] = rawAt(int64(idx))
				}(i)
			}
			wg.Wait()
		}
	} else {
		// derive + fund N senders
		keys := make([]*ecdsa.PrivateKey, *senders)
		addrs := make([]types.Address, *senders)
		for i := 0; i < *senders; i++ {
			keys[i] = deriveKey(i)
			addrs[i] = crypto.PubkeyToAddress(keys[i].PublicKey)
		}
		senderAddrs = addrs
		senderBase = make([]uint64, *senders)
		// The faucet nonce is the HIGHEST pending nonce any node reports, not
		// the one node this generator talks to. Round 35zb warm-up: eight
		// generators fund in sequence, each from its own node; the previous
		// generator's 1000 funding transactions had just been mined on the
		// leader, this generator's node had not imported that block yet, and
		// its pending nonce was 1000 behind -- the whole batch went out with
		// used nonces, nothing was mined, and five of eight generators died
		// at the 80 s funding deadline (3 generators, 33 full blocks, no
		// window). A node that is behind cannot know; the max across the
		// fleet can.
		if *checkCorpusFile != "" {
			os.Exit(runCorpusCheck(*checkCorpusFile, corpusShape{
				signer: signer, senders: addrs, perTx: *perTx, recipients: *recipients, base: *recipientBase,
				gas: txGas, gasPrice: *gasPrice, workers: *signWorkers,
			}))
		}
		if *presignOnly {
			if !*framesMode || *presignFile == "" || !*stream || !*interleave || *recipients <= 0 || *recipientBase < 0 {
				fmt.Fprintln(os.Stderr, "-presign-only needs -frames, -presign, -lazy-sign, -interleave, -recipients and -recipient-base")
				os.Exit(2)
			}
			if *allocOut != "" {
				if err := writeAlloc(*allocOut, addrs, *recipientBase, *recipients); err != nil {
					fmt.Fprintf(os.Stderr, "alloc: %v\n", err)
					os.Exit(1)
				}
			}
			*skipFunding = true
		}
		var fn uint64
		if !*presignOnly {
			fn, err = faucetNonce(urls, from)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "faucet nonce: %v\n", err)
			os.Exit(1)
		}
		fundVal, fundingCost := fundingAmounts(*senders, *perTx, *gasPrice)
		if fundPrice > *gasPrice {
			// The transfer itself is paid at the funding price.
			extra := new(big.Int).Mul(big.NewInt(fundingGasLimit), new(big.Int).SetUint64(fundPrice-*gasPrice))
			fundingCost.Add(fundingCost, extra.Mul(extra, big.NewInt(int64(*senders))))
		}
		fmt.Printf("funding %d senders (nonce %d..), value=%s wei each...\n", *senders, fn, fundVal.Dec())
		if !*skipFunding {
			faucetBalance, err := getBalanceAt(urls[0], from, "latest")
			if err != nil {
				fmt.Fprintf(os.Stderr, "FATAL: faucet balance preflight failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("funding preflight: faucet=%s wei required=%s wei\n", faucetBalance, fundingCost)
			if faucetBalance.Cmp(fundingCost) < 0 {
				fmt.Fprintf(os.Stderr, "FATAL: faucet balance is insufficient before funding (have %s wei, need %s wei, deficit %s wei)\n",
					faucetBalance, fundingCost, new(big.Int).Sub(fundingCost, faucetBalance))
				os.Exit(1)
			}
		}
		var lastFundHash string
		// The last sender's balance before its funding: the funding has
		// landed once the head balance rises above it (a re-run against
		// already-funded senders must not read the old balance as landed).
		var lastPre *big.Int
		if !*skipFunding {
			if lastPre, err = getBalanceAt(urls[0], addrs[*senders-1], "latest"); err != nil {
				fmt.Fprintf(os.Stderr, "FATAL: last sender balance read failed: %v\n", err)
				os.Exit(1)
			}
		}
		// A "nonce too low" on the first funding transaction means the nonce
		// read above was still stale (or another generator raced this one):
		// re-read the fleet-wide nonce and start the batch over, up to three
		// times, instead of sending 999 more doomed transactions and waiting
		// 80 s to find out.
		for attempt := 0; !*skipFunding && attempt < 3; attempt++ {
			restart := false
			for i := 0; i < *senders; i++ {
				raw := signAt(priv, from, addrs[i], fn+uint64(i), fundVal, fundingGasLimit, fundPrice, false)
				r, err := rpcCall(urls[0], "eth_sendRawTransaction", []interface{}{raw})
				if err != nil {
					if i == 0 && strings.Contains(err.Error(), "nonce too low") && attempt < 2 {
						nfn, nerr := faucetNonce(urls, from)
						fmt.Printf("fund 0 err: %v -- re-reading the faucet nonce (%d -> %d, err=%v) and restarting the batch\n", err, fn, nfn, nerr)
						if nerr == nil && nfn > fn {
							fn = nfn
							restart = true
							break
						}
					}
					fmt.Printf("fund %d err: %v\n", i, err)
					continue
				}
				if i == *senders-1 {
					_ = json.Unmarshal(r, &lastFundHash)
				}
			}
			if !restart {
				break
			}
		}
		// Wait until the last sender is funded (its balance rose), and ABORT if it
		// never happens. The old loop timed out silently and fell through to
		// the flood, which then offered millions of transactions from unfunded
		// senders -- 8.88M rejections at 36k/s, wearing the shape of a node
		// problem. A funding round can genuinely fail wholesale (e.g. right
		// after a fleet-wide restart, before the gossip mesh has re-formed,
		// the funding batch published from one node reaches no one).
		funded := *skipFunding
		if funded {
			fmt.Println("skipping funding (senders assumed already funded)")
		} else {
			fmt.Println("waiting for funding to mine...")
		}
		// The senders spend only once their funding is in the head block or
		// before it, so every spend lands in a LATER block than its funding:
		// the Profile-1 vote check counts no credit from earlier in the same
		// block. The faucet's nonces are consecutive, so the last funding
		// landing means all of them have.
		for w := 0; !funded && w < *fundTimeout/2; w++ {
			time.Sleep(2 * time.Second)
			r, _ := rpcCall(urls[0], "eth_getBalance", []interface{}{addrs[*senders-1].Hex(), "latest"})
			var h string
			json.Unmarshal(r, &h)
			if cur, err := hexToBig(h); err == nil && fundingLanded(lastPre, cur) {
				fmt.Printf("funded after %ds (last sender balance=0x%s)\n", (w+1)*2, strings.TrimPrefix(h, "0x"))
				funded = true
				break
			}
			// A mined transaction advances the faucet nonce even when execution
			// fails (for example after an earlier round exhausted the faucet).
			// Check the receipt instead of treating nonce advancement as proof
			// that the sender was credited.
			if lastFundHash != "" {
				r, _ = rpcCall(urls[0], "eth_getTransactionReceipt", []interface{}{lastFundHash})
				var receipt struct {
					Status string `json:"status"`
				}
				if json.Unmarshal(r, &receipt) == nil && receipt.Status != "" {
					if hexToU64(receipt.Status) == 1 {
						fmt.Printf("funded after %ds (last funding receipt succeeded)\n", (w+1)*2)
						funded = true
						break
					}
					fmt.Fprintln(os.Stderr, "FATAL: last funding transaction reverted; faucet balance is insufficient")
					os.Exit(1)
				}
			}
		}
		if !funded {
			latestNonce, latestErr := getNonceAt(urls[0], from, "latest")
			pendingNonce, pendingErr := getNonceAt(urls[0], from, "pending")
			fmt.Fprintf(os.Stderr, "FATAL: funding was not confirmed within %ds (latest nonce %d err=%v; pending nonce %d err=%v; expected latest >= %d)\n",
				*fundTimeout, latestNonce, latestErr, pendingNonce, pendingErr, fn+uint64(*senders))
			os.Exit(1)
		}
		// pre-sign perTx transfers from each sender
		total := *senders * *perTx
		fmt.Printf("preparing %d txs (%d senders x %d), stream=%v...\n", total, *senders, *perTx, *stream)
		rawCount = total
		totalTxs = int64(total)
		senderAddrs = addrs
		senderBase = make([]uint64, *senders)
		senderAt = func(i int64) types.Address { return addrs[senderIndexAt(i, *senders, *perTx, *interleave)] }
		baseNonces := senderBase
		// signAtSender signs sender s's j-th transfer. Stride the recipient by
		// sender so two senders rarely share a recipient inside one block; the
		// block's write set is then min(recipients, txs in the block).
		signAtSender := func(s, j int) string {
			to := dead
			if *recipients > 0 {
				to = deriveRecipient(recipientIndex(s, j, *senders, *perTx, *recipients, *recipientBase, *interleave))
			}
			return signOne(keys[s], addrs[s], to, baseNonces[s]+uint64(j), uint256.NewInt(1), txGas, nativeEncoding)
		}
		rawAt = func(i int64) string {
			s, j := senderNonceAt(i, *senders, *perTx, *interleave)
			return signAtSender(s, j)
		}
		if !*stream {
			raws = make([]string, total)
		}
		var wg sync.WaitGroup
		sc := make(chan int, 16)
		for s := 0; s < *senders; s++ {
			sc <- 1
			wg.Add(1)
			go func(s int) {
				defer wg.Done()
				defer func() { <-sc }()
				// Start from the sender's CURRENT nonce so re-runs against already-used
				// accounts don't sign a batch of stale (already-mined) nonces.
				var base uint64
				var err error
				if !*presignOnly {
					base, err = getNonce(urls[s%len(urls)], addrs[s])
				}
				if err != nil {
					atomic.AddInt64(&nonceFailures, 1)
					return // leave this sender's slots empty rather than sign from a guessed nonce
				}
				baseNonces[s] = base
				if !*stream {
					for j := 0; j < *perTx; j++ {
						raws[s*(*perTx)+j] = signAtSender(s, j)
					}
				}
			}(s)
		}
		wg.Wait()
	}

	// All nonce reads and optional pre-signing have completed before workers
	// call rawAt. Stream (lazy-sign) mode keeps only a worker batch alive,
	// including while broadcasting it: every endpoint receives the exact same
	// signed bytes. The index mapping (senderNonceAt, -interleave) is the one
	// the pre-signing loop used, so both modes submit byte-identical
	// transactions in the same order.
	if !*stream {
		rawAt = func(i int64) string {
			if *senders > 0 {
				s, j := senderNonceAt(i, *senders, *perTx, *interleave)
				return raws[s*(*perTx)+j]
			}
			return raws[i]
		}
	}

	// ---------- flood ----------
	if nf := atomic.LoadInt64(&nonceFailures); nf > 0 {
		fmt.Fprintf(os.Stderr, "FATAL: %d senders had no usable nonce after retries; refusing to submit a partial benchmark load\n", nf)
		os.Exit(1)
	}
	// -presign: build the whole frame corpus before the barrier so the
	// signing is off the flood's critical path.
	if *framesMode && *presignFile != "" && *replayFile == "" {
		gk, gerr := crypto.HexToECDSA(strings.TrimPrefix(*gatewayKey, "0x"))
		if gerr != nil {
			fmt.Fprintf(os.Stderr, "FATAL: -presign needs a valid -gateway-key: %v\n", gerr)
			os.Exit(2)
		}
		pre := &frameRun{
			peers:         strings.Split(*framePeers, ","),
			key:           gk,
			total:         totalTxs,
			rawAt:         func(i int64) []byte { return rawBytes(rawAt(i)) },
			broadcast:     *frameBroadcast,
			workers:       *signWorkers,
			corpusNoCache: *corpusNoCache,
			frameSenders:  *frameSenders,
			senderAt:      senderAt,
		}
		t0 := time.Now()
		pre.fingerprint = pre.corpusFingerprint(senderBase)
		reused := false
		if *presignReuse {
			ok, why := pre.reusableCorpus(*presignFile)
			if ok {
				reused = true
				fmt.Printf("presign: reusing %s (%d txs, fingerprint %x, checked in %s)\n", *presignFile, totalTxs, pre.fingerprint[:6], time.Since(t0).Round(time.Millisecond))
			} else {
				fmt.Printf("presign: not reusing %s: %s\n", *presignFile, why)
			}
		}
		if !reused {
			if err := pre.writeCorpus(*presignFile); err != nil {
				fmt.Fprintf(os.Stderr, "FATAL: presign: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("presigned %d txs into %s in %s (fingerprint %x)\n", pre.presigned.Load(), *presignFile, time.Since(t0).Round(time.Millisecond), pre.fingerprint[:6])
		}
	}
	if *presignOnly {
		return
	}
	// Funding barrier (S49, docs/QS_BLOCK_TIME_BUDGET.md 6f1/6f2): funding is
	// done and this generator is about to start flooding. If -wait-for-file is
	// set, stop here until bench-run.sh has seen every generator reach this
	// same point and releases them together -- otherwise the first generator
	// to finish floods, unthrottled, while the others are still funding, and
	// under N42_TX_INGEST_HIGH_WATER the first one alone can hold every node's
	// pool at the mark, rejecting the others' own funding forever.
	if *waitForFile != "" {
		path := *waitForFile
		waitForBarrier(
			func() bool { _, err := os.Stat(path); return err == nil },
			func() { time.Sleep(200 * time.Millisecond) },
			func() { fmt.Println("waiting for barrier") },
		)
	}
	fmt.Printf("flooding %d txs to %d node(s) (broadcast=%v conc=%d lazySign=%v)...\n", totalTxs, len(urls), *broadcast, *conc, *stream)
	var idx int64 = -1
	var submitted, failed int64
	// deferred (S49 PART 2, docs/QS_BLOCK_TIME_BUDGET.md 6f0/6f2): count of
	// submissions retried after a pool-backpressure error (isPoolBackpressure)
	// -- these are NOT failures, the same nonce is re-sent until it is
	// accepted, so they must not advance idx or inflate `failed`.
	var deferred int64
	tf := time.Now()
	var wg sync.WaitGroup

	// Optional paced submission. Firing everything at once makes the pool the
	// thing under test rather than the chain: the backlog overruns the pool's
	// capacity, the excess is rejected, and the measured rate says how fast
	// transactions can be REFUSED. A steady offered rate lets the chain drain
	// at its own pace and keeps the pool at a stable depth. The ticker hands
	// out permits in 10ms batches so a high rate does not spend its time in
	// timer wakeups.
	var permits chan struct{}
	var inFlight atomic.Int64
	if *targetDepth > 0 {
		// Closed-loop injection. Handing the pool a fixed rate regardless of
		// what it already holds just builds a backlog, and then the measurement
		// reports how fast transactions can be QUEUED rather than how fast the
		// chain drains them -- and once the backlog passes the pool's capacity
		// the surplus is rejected outright. Read the depth each second and top
		// up only the shortfall, so the pool sits at a known level and the
		// offered rate converges on what the chain actually consumes.
		batchSize := max(*rpcBatch, 1)
		frames := *targetDepth/batchSize + 1
		permits = make(chan struct{}, frames)
		// -depth-by-blocks: round 29 found the pool reporting 200-250k pending
		// that were already mined and not yet demoted, so the loop believed
		// the pool full and fed it ~21k a second. Counting what the CHAIN has
		// taken is exact for a single generator and does not depend on the
		// pool's reorg keeping up.
		var minedSinceStart int64
		lastCounted := uint64(0)
		chainNonce := make([]uint64, len(senderAddrs))
		for s := range chainNonce {
			chainNonce[s] = senderBase[s]
		}
		nonceCursor := 0
		exactCursor := 0
		if *depthByBlocks {
			if r, err := rpcCall(urls[0], "eth_blockNumber", nil); err == nil {
				var h string
				if json.Unmarshal(r, &h) == nil {
					lastCounted = hexToU64(h)
				}
			}
		}
		go func() {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for range t.C {
				var depth int
				var err error
				if *depthByNonce && len(senderAddrs) > 0 {
					// Claimed (not acknowledged) indexes count as in flight:
					// a batch inside its HTTP call is about to be.
					claimed := atomic.LoadInt64(&idx) + 1
					nS := len(senderAddrs)
					refreshed := 0
					inflight := int64(0)
					for k := 0; k < len(senderAddrs); k++ {
						s := (nonceCursor + k) % len(senderAddrs)
						sub := claimedOfSender(claimed, s, nS, *perTx, *interleave)
						if sub <= 0 {
							continue // not reached yet
						}
						mined := int64(chainNonce[s]) - int64(senderBase[s])
						if mined >= sub {
							continue // fully mined as of the last refresh
						}
						if refreshed < *depthSample {
							if n, e := getNonceAt(urls[s%len(urls)], senderAddrs[s], "latest"); e == nil {
								chainNonce[s] = n
								mined = int64(n) - int64(senderBase[s])
							}
							refreshed++
							nonceCursor = s + 1
						}
						if mined < sub {
							inflight += sub - mined
						}
					}
					depth = int(inflight)

					if *depthByNonceExact {
						sample, nc := nextSample(exactCursor, len(senderAddrs), *depthSampleExact)
						exactCursor = nc
						nonces, e := rpcBatchNonces(urls[0], senderAddrs, sample, "latest")
						if e != nil {
							refillDepthPermits(permits, 0, 0, batchSize, int(inFlight.Load()), 0)
							fmt.Printf("  !! exact depth sample failed, keeping the rotating estimate: %v\n", e)
						} else {
							nextNonceToSend := func(s int) int64 {
								c := claimedOfSender(claimed, s, len(senderAddrs), *perTx, *interleave)
								return int64(senderBase[s]) + c
							}
							chainNonceOf := func(s int) (uint64, error) {
								n, ok := nonces[s]
								if !ok {
									return 0, fmt.Errorf("sender %d missing from batch", s)
								}
								return n, nil
							}
							if exact, sampled := sampleDepthExact(sample, nextNonceToSend, chainNonceOf, len(senderAddrs)); sampled > 0 {
								fmt.Printf("  pool=%d est=%d\n", exact, depth)
								depth = int(exact)
							}
						}
					}
				} else if *depthByBlocks {
					r, e := rpcCall(urls[0], "eth_blockNumber", nil)
					var h string
					if e != nil || json.Unmarshal(r, &h) != nil {
						refillDepthPermits(permits, 0, 0, batchSize, int(inFlight.Load()), 0)
						fmt.Printf("  !! head probe failed, refusing to inject blind: %v\n", e)
						continue
					}
					head := hexToU64(h)
					for b := lastCounted + 1; b <= head; b++ {
						rc, e := rpcCall(urls[0], "eth_getBlockTransactionCountByNumber", []interface{}{fmt.Sprintf("0x%x", b)})
						var hc string
						if e != nil || json.Unmarshal(rc, &hc) != nil {
							err = fmt.Errorf("block %d tx count: %v", b, e)
							break
						}
						minedSinceStart += int64(hexToU64(hc))
						lastCounted = b
					}
					if err != nil {
						refillDepthPermits(permits, 0, 0, batchSize, int(inFlight.Load()), 0)
						fmt.Printf("  !! depth probe failed, refusing to inject blind: %v\n", err)
						continue
					}
					// N symmetric generators share every block about equally;
					// counting the whole block as this generator's own read
					// the pool as empty N times too early (round 35r).
					share := int64(*depthShare)
					if share < 1 {
						share = 1
					}
					depth = int(atomic.LoadInt64(&submitted) - minedSinceStart/share - atomic.LoadInt64(&failed))
					if depth < 0 {
						depth = 0
					}
				} else {
					depth, err = poolDepth(urls)
					if err != nil {
						refillDepthPermits(permits, 0, 0, batchSize, int(inFlight.Load()), 0)
						fmt.Printf("  !! depth probe failed, refusing to inject blind: %v\n", err)
						continue
					}
				}
				active := int(inFlight.Load())
				change := refillDepthPermits(permits, *targetDepth, depth, batchSize, active, *rate)
				fmt.Printf("  pool=%d credit_delta=%d queued=%d in_flight=%d deferred=%d\n", depth, change, len(permits), active, atomic.LoadInt64(&deferred))
			}
		}()
	} else if *rate > 0 {
		permits = pacedSubmissionPermits(*rate, max(*rpcBatch, 1))
	} else {
		// Flat-out (S49 PART 2(iii)): rate<=0 and targetDepth<=0 means
		// permits stays nil and nothing above throttles submission at all --
		// n42-rs's own "generators simply push and retry" shape. Neither
		// other branch prints a periodic line in this mode, so add one here
		// purely for visibility into `deferred` (pool-backpressure retries)
		// while the round runs; nothing here affects submission itself.
		go func() {
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for range t.C {
				fmt.Printf("  flat-out submitted=%d failed=%d deferred=%d\n",
					atomic.LoadInt64(&submitted), atomic.LoadInt64(&failed), atomic.LoadInt64(&deferred))
			}
		}()
	}
	// Batched submission: claim a contiguous run of pre-signed transactions and
	// hand them to eth_batchRawTransaction in one HTTP round trip. One permit
	// covers the whole run (the top-up loop's shortfall is a transaction count,
	// so a batch worker consumes depth credit at the same rate as a single-tx
	// worker submitting the same number). Runs are split at URL boundaries so
	// shard routing still holds a sender's nonces together on one node.
	if *framesMode {
		gk, err := crypto.HexToECDSA(strings.TrimPrefix(*gatewayKey, "0x"))
		if err != nil {
			fmt.Fprintf(os.Stderr, "FATAL: -frames needs a valid -gateway-key: %v\n", err)
			os.Exit(2)
		}
		fmt.Printf("frames: gateway %s -> %s\n", crypto.PubkeyToAddress(gk.PublicKey), *framePeers)
		if *presignFile != "" {
			*replayFile = *presignFile
		}
		fr := &frameRun{
			peers:        strings.Split(*framePeers, ","),
			key:          gk,
			conc:         *conc,
			total:        totalTxs,
			rawAt:        func(i int64) []byte { return rawBytes(rawAt(i)) },
			permits:      permits,
			broadcast:    *frameBroadcast,
			workers:      *signWorkers,
			frameSenders: *frameSenders,
			senderAt:     senderAt,
		}
		if *paceFile != "" {
			var err error
			if len(fr.peers) != 1 && !fr.broadcast {
				err = fmt.Errorf("pace: needs one frame peer or -frame-broadcast, have %d peers", len(fr.peers))
			} else {
				fr.pace, err = openPace(*paceFile, *paceIndex, *paceOf, *paceWindow)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
				os.Exit(1)
			}
		}
		if *replayFile != "" {
			c, err := openCorpus(*replayFile)
			if err == nil {
				err = c.check(len(fr.peers), fr.broadcast, fr.total)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "FATAL: replay: %v\n", err)
				os.Exit(1)
			}
			c.noCache = *corpusNoCache
			fr.corpus = c
			fr.presigned.Store(int64(c.h.Total))
		}
		fmt.Printf("DONE %s\n", fr.run(true))
		return
	}
	if *rpcBatch > 1 {
		bn := int64(*rpcBatch)
		urlFor := func(i int64) string {
			if *shardSenders && *senders > 0 {
				return urls[senderIndexAt(i, *senders, *perTx, *interleave)%len(urls)]
			}
			return urls[int(i)%len(urls)]
		}
		for w := 0; w < *conc; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				clients := make(map[string]*ingestClient)
				defer func() {
					for _, client := range clients {
						client.close()
					}
				}()
				for {
					// idx starts at -1 and holds the LAST claimed index (the
					// single-tx path does AddInt64(+1) then uses the result), so
					// a bn-sized claim owns [last-bn+1, last].
					last := atomic.AddInt64(&idx, bn)
					start := last - bn + 1
					if start >= int64(rawCount) {
						return
					}
					if permits != nil {
						<-permits
						inFlight.Add(1)
					}
					end := last + 1
					if end > int64(rawCount) {
						end = int64(rawCount)
					}
					for lo := start; lo < end; {
						u := urlFor(lo)
						hi := lo + 1
						for hi < end && urlFor(hi) == u {
							hi++
						}
						targets := []string{u}
						if *broadcast {
							// A broadcast frame owns the whole claimed batch. The
							// per-index URL split otherwise degenerates to singles
							// and silently ignores -broadcast in this branch.
							hi = end
							targets = urls
						}
						batch := make([]string, hi-lo)
						for i := range batch {
							batch[i] = rawAt(lo + int64(i))
						}
						if hints != nil && !nativeEncoding {
							raws := make([][]byte, 0, len(batch))
							for _, hx := range batch {
								if b := rawBytes(hx); b != nil {
									raws = append(raws, b)
								}
							}
							hints.offer(raws)
						}
						var frame []byte
						if useIngest {
							claims := make([]types.Address, len(batch))
							for i := range claims {
								claims[i] = senderAt(lo + int64(i))
							}
							var err error
							frame, err = encodeIngestProtocolFrame(batch, claims, rustIngest)
							if err != nil {
								fmt.Fprintln(os.Stderr, err)
								os.Exit(1)
							}
						}
						ok := false
						var lastErr error
						for _, target := range targets {
							var err error
							if useIngest {
								client := clients[target]
								if client == nil {
									client = &ingestClient{addr: ingestTargets[target], rust: rustIngest}
									clients[target] = client
								}
								err = client.submit(frame, len(batch))
							} else {
								var retries int64
								_, err, retries = submitWithBackoff(func() (json.RawMessage, error) {
									return rpcCall(target, "eth_batchRawTransaction", []interface{}{batch})
								})
								atomic.AddInt64(&deferred, retries*int64(len(batch)))
							}
							if err != nil {
								lastErr = fmt.Errorf("%s: %w", target, err)
							} else {
								ok = true
							}
						}
						if !ok {
							if n := atomic.AddInt64(&failed, hi-lo); n <= int64(5*bn) || n%1000000 < bn {
								fmt.Printf("  batch submit err (i=%d n=%d): %v\n", lo, hi-lo, lastErr)
							}
						} else {
							atomic.AddInt64(&submitted, hi-lo)
						}
						lo = hi
					}
					if permits != nil {
						inFlight.Add(-1)
					}
				}
			}()
		}
		wg.Wait()
		el := time.Since(tf)
		fmt.Printf("DONE submitted=%d failed=%d deferred=%d in %s (%.0f tx/s offered)\n", submitted, failed, atomic.LoadInt64(&deferred), el.Round(time.Millisecond), float64(totalTxs)/el.Seconds())
		if hints != nil {
			fmt.Printf("hint peers: sent=%d dropped=%d errors=%d\n", hints.sent.Load(), hints.dropped.Load(), hints.errs.Load())
		}
		return
	}

	for w := 0; w < *conc; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for {
				i := atomic.AddInt64(&idx, 1)
				if i >= int64(rawCount) {
					return
				}
				if permits != nil {
					<-permits
					inFlight.Add(1)
				}
				raw := rawAt(i)
				if *broadcast {
					ok := false
					for _, url := range urls {
						if _, err := rpcCall(url, "eth_sendRawTransaction", []interface{}{raw}); err == nil {
							ok = true
						}
					}
					if ok {
						atomic.AddInt64(&submitted, 1)
					} else {
						atomic.AddInt64(&failed, 1)
					}
					if permits != nil {
						inFlight.Add(-1)
					}
					continue
				}
				var url string
				if *shardSenders && *senders > 0 {
					url = urls[senderIndexAt(i, *senders, *perTx, *interleave)%len(urls)] // all of a sender's txs → one node
				} else {
					url = urls[int(i)%len(urls)]
				}
				ok, err, retries := submitWithBackoff(func() (json.RawMessage, error) {
					return rpcCall(url, "eth_sendRawTransaction", []interface{}{raw})
				})
				if retries > 0 {
					atomic.AddInt64(&deferred, retries)
				}
				if !ok {
					// The first few distinct failures are the diagnosis; a
					// counter alone hid an 8.88M-transaction rejection.
					if n := atomic.AddInt64(&failed, 1); n <= 5 || n%1000000 == 0 {
						fmt.Printf("  submit err #%d (i=%d %s): %v\n", n, i, url, err)
					}
				} else {
					atomic.AddInt64(&submitted, 1)
				}
				if permits != nil {
					inFlight.Add(-1)
				}
			}
		}(w)
	}
	wg.Wait()
	el := time.Since(tf)
	fmt.Printf("DONE submitted=%d failed=%d deferred=%d in %s (%.0f tx/s offered)\n", submitted, failed, atomic.LoadInt64(&deferred), el.Round(time.Millisecond), float64(totalTxs)/el.Seconds())
}

// runSweep sends every derived sender's balance, less one transfer's gas,
// back to the faucet. Senders that hold less than that are skipped. Runs
// -conc senders at a time; one eth_sendRawTransaction each.
func runSweep(urls []string, priv *ecdsa.PrivateKey, faucet types.Address, senders, conc int, gasPrice uint64,
	signAt func(priv *ecdsa.PrivateKey, from, to types.Address, nonce uint64, value *uint256.Int, gas, price uint64) string) int {
	gasCost := new(big.Int).Mul(big.NewInt(int64(txGas)), new(big.Int).SetUint64(gasPrice))
	var swept, skipped, failed int64
	total := new(big.Int)
	var mu sync.Mutex
	var wg sync.WaitGroup
	if conc < 1 {
		conc = 1
	}
	sem := make(chan struct{}, conc)
	for i := 0; i < senders; i++ {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			k := deriveKey(i)
			addr := crypto.PubkeyToAddress(k.PublicKey)
			url := urls[i%len(urls)]
			bal, err := getBalanceAt(url, addr, "latest")
			if err != nil || bal.Cmp(gasCost) <= 0 {
				atomic.AddInt64(&skipped, 1)
				return
			}
			nonce, err := getNonceAt(url, addr, "pending")
			if err != nil {
				atomic.AddInt64(&failed, 1)
				return
			}
			value := new(big.Int).Sub(bal, gasCost)
			raw := signAt(k, addr, faucet, nonce, new(uint256.Int).SetBytes(value.Bytes()), txGas, gasPrice)
			if _, err := rpcCall(url, "eth_sendRawTransaction", []interface{}{raw}); err != nil {
				atomic.AddInt64(&failed, 1)
				return
			}
			atomic.AddInt64(&swept, 1)
			mu.Lock()
			total.Add(total, value)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	fmt.Printf("SWEEP offset=%d senders=%d swept=%d skipped=%d failed=%d returned=%s wei (%.1f ETH)\n",
		senderOffset, senders, swept, skipped, failed, total, new(big.Float).Quo(new(big.Float).SetInt(total), big.NewFloat(1e18)))
	if failed > 0 {
		return 1
	}
	return 0
}
