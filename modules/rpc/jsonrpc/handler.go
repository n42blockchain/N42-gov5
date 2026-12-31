// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// Per-connection JSON-RPC request/response handler.
// The handler struct owns a serviceRegistry, unsubscribe callback,
// subscription ID generator, respWait map of in-flight requestOp
// entries and a sync.WaitGroup over live call goroutines. rootCtx
// propagates shutdown via cancelRoot, serverSubs tracks outgoing
// Subscription objects and allowSubscribe gates subscribe calls.

package jsonrpc

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/n42blockchain/N42/internal/tracing"
	"github.com/n42blockchain/N42/log"
)

type handler struct {
	reg            *serviceRegistry
	unsubscribeCb  *callback
	idgen          func() ID             // subscription ID generator
	respWait       map[string]*requestOp // active client requests
	callWG         sync.WaitGroup        // pending call goroutines
	rootCtx        context.Context       // canceled by close()
	cancelRoot     func()                // cancel function for rootCtx
	conn           jsonWriter            // where responses will be sent
	allowSubscribe bool

	subLock    sync.Mutex
	serverSubs map[ID]*Subscription

	log log.Logger
}

type callProc struct {
	ctx       context.Context
	notifiers []*Notifier
}

func newHandler(connCtx context.Context, conn jsonWriter, idgen func() ID, reg *serviceRegistry) *handler {
	rootCtx, cancelRoot := context.WithCancel(connCtx)
	h := &handler{
		reg:            reg,
		idgen:          idgen,
		conn:           conn,
		respWait:       make(map[string]*requestOp),
		rootCtx:        rootCtx,
		cancelRoot:     cancelRoot,
		allowSubscribe: true,
		serverSubs:     make(map[ID]*Subscription),
		log:            log.Root(),
	}
	if conn.remoteAddr() != "" {
		h.log = h.log.New("conn", conn.remoteAddr())
	}
	h.unsubscribeCb = newCallback(reflect.Value{}, reflect.ValueOf(h.unsubscribe))
	return h
}

// handleBatch executes all messages in a batch and returns the responses.
func (h *handler) handleBatch(msgs []*jsonrpcMessage) {
	// Emit error response for empty batches:
	if len(msgs) == 0 {
		h.startCallProc(func(cp *callProc) {
			h.conn.writeJSON(cp.ctx, errorMessage(&invalidRequestError{"empty batch"}))
		})
		return
	}

	// Handle non-call messages first:
	calls := make([]*jsonrpcMessage, 0, len(msgs))
	for _, msg := range msgs {
		if handled := h.handleImmediate(msg); !handled {
			calls = append(calls, msg)
		}
	}
	if len(calls) == 0 {
		return
	}
	// Process calls on a goroutine because they may block indefinitely:
	h.startCallProc(func(cp *callProc) {
		answers := h.runBatchCalls(cp, calls)
		h.addSubscriptions(cp.notifiers)
		if len(answers) > 0 {
			h.conn.writeJSON(cp.ctx, answers)
		}
		for _, n := range cp.notifiers {
			n.activate()
		}
	})
}

// batchConcurrency bounds how many calls of one batch run at once
// (Erigon's --rpc.batch.concurrency). Indexers such as Blockscout send
// batches of 10-500 independent reads; serving them one after another left
// all but one core idle per connection. 1 restores the serial (geth) order.
var batchConcurrency = func() int {
	if v, err := strconv.Atoi(os.Getenv("N42_RPC_BATCH_CONCURRENCY")); err == nil && v > 0 {
		return v
	}
	return 8
}()

// runBatchCalls answers the calls of a batch in request order. Without
// subscription calls (whose notifiers live on the shared callProc) they run
// concurrently, at most batchConcurrency at a time, each on its own
// callProc so per-call span contexts do not interleave.
func (h *handler) runBatchCalls(cp *callProc, calls []*jsonrpcMessage) []*jsonrpcMessage {
	answers := make([]*jsonrpcMessage, 0, len(calls))
	limit := batchConcurrency
	if limit > len(calls) {
		limit = len(calls)
	}
	if limit <= 1 || batchHasSubscription(calls) {
		for _, msg := range calls {
			if answer := h.handleCallMsg(cp, msg); answer != nil {
				answers = append(answers, answer)
			}
		}
		return answers
	}
	results := make([]*jsonrpcMessage, len(calls))
	next := make(chan int, len(calls))
	for i := range calls {
		next <- i
	}
	close(next)
	var wg sync.WaitGroup
	for w := 0; w < limit; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				results[i] = h.handleCallMsg(&callProc{ctx: cp.ctx}, calls[i])
			}
		}()
	}
	wg.Wait()
	for _, answer := range results {
		if answer != nil {
			answers = append(answers, answer)
		}
	}
	return answers
}

func batchHasSubscription(calls []*jsonrpcMessage) bool {
	for _, msg := range calls {
		if msg.isSubscribe() || msg.isUnsubscribe() {
			return true
		}
	}
	return false
}

func (h *handler) handleMsg(msg *jsonrpcMessage) {
	if ok := h.handleImmediate(msg); ok {
		return
	}
	h.startCallProc(func(cp *callProc) {
		answer := h.handleCallMsg(cp, msg)
		h.addSubscriptions(cp.notifiers)
		if answer != nil {
			h.conn.writeJSON(cp.ctx, answer)
		}
		for _, n := range cp.notifiers {
			n.activate()
		}
	})
}

func (h *handler) close(err error, inflightReq *requestOp) {
	h.cancelAllRequests(err, inflightReq)
	h.callWG.Wait()
	h.cancelRoot()
	h.cancelServerSubscriptions(err)
}

func (h *handler) addRequestOp(op *requestOp) {
	for _, id := range op.ids {
		h.respWait[string(id)] = op
	}
}

func (h *handler) removeRequestOp(op *requestOp) {
	for _, id := range op.ids {
		delete(h.respWait, string(id))
	}
}

func (h *handler) cancelAllRequests(err error, inflightReq *requestOp) {
	didClose := make(map[*requestOp]bool)
	if inflightReq != nil {
		didClose[inflightReq] = true
	}

	for id, op := range h.respWait {
		// Remove the op so that later calls will not close op.resp again.
		delete(h.respWait, id)

		if !didClose[op] {
			op.err = err
			close(op.resp)
			didClose[op] = true
		}
	}
}

func (h *handler) addSubscriptions(nn []*Notifier) {
	h.subLock.Lock()
	defer h.subLock.Unlock()

	for _, n := range nn {
		if sub := n.takeSubscription(); sub != nil {
			h.serverSubs[sub.ID] = sub
		}
	}
}

// cancelServerSubscriptions removes all subscriptions and closes their error channels.
func (h *handler) cancelServerSubscriptions(err error) {
	h.subLock.Lock()
	defer h.subLock.Unlock()

	for id, s := range h.serverSubs {
		s.err <- err
		close(s.err)
		delete(h.serverSubs, id)
	}
}

func (h *handler) startCallProc(fn func(*callProc)) {
	h.callWG.Add(1)
	go func() {
		ctx, cancel := context.WithCancel(h.rootCtx)
		defer h.callWG.Done()
		defer cancel()
		fn(&callProc{ctx: ctx})
	}()
}

func (h *handler) handleImmediate(msg *jsonrpcMessage) bool {
	switch {
	case msg.isNotification():
		if strings.HasSuffix(msg.Method, notificationMethodSuffix) {
			h.handleSubscriptionResult(msg)
			return true
		}
		return false
	case msg.isResponse():
		start := time.Now()
		h.handleResponse(msg)
		h.log.Debug("Handled RPC response", "reqid", idForLog{msg.ID}, "t", time.Since(start))
		return true
	default:
		return false
	}
}

func (h *handler) handleSubscriptionResult(msg *jsonrpcMessage) {
	// Subscription result delivery is handled by the client dispatcher;
	// the server-side handler only needs to acknowledge receipt.
}

func (h *handler) handleResponse(msg *jsonrpcMessage) {
	op := h.respWait[string(msg.ID)]
	if op == nil {
		h.log.Debug("Unsolicited RPC response", "reqid", idForLog{msg.ID})
		return
	}
	delete(h.respWait, string(msg.ID))
	op.resp <- msg
}

// maxTextForLog is how much of a call's parameters or result a log line takes: a refused
// transaction can be as long as the largest request.
const maxTextForLog = 512

func textForLog[T ~string | ~[]byte](text T) string {
	if len(text) <= maxTextForLog {
		return string(text)
	}
	return fmt.Sprintf("%s… (%d bytes)", string(text[:maxTextForLog]), len(text))
}

// refusedWarn lets one refused call a second into the log as a warning, so that
// callers can't fill it; refusedHidden counts those since the last one shown.
var (
	refusedWarn   = rate.Sometimes{Interval: time.Second}
	refusedHidden atomic.Uint64
)

func logRefused(l log.Logger, reason, text string, fields []interface{}) {
	shown := false
	if reason != "already known" { // a transaction sent again is nothing to warn of
		refusedWarn.Do(func() {
			shown = true
			l.Warn(text, append(fields, "hidden", refusedHidden.Swap(0))...)
		})
		if !shown {
			refusedHidden.Add(1)
		}
	}
	if !shown {
		l.Debug(text, fields...)
	}
}

func (h *handler) handleCallMsg(cp *callProc, msg *jsonrpcMessage) *jsonrpcMessage {
	start := time.Now()
	switch {
	case msg.isCall():
		// OpenTelemetry: trace each RPC method call.
		rpcTracer := tracing.Tracer("rpc")
		spanCtx, span := tracing.StartSpan(cp.ctx, rpcTracer, "rpc."+msg.Method)
		span.SetAttributes(
			tracing.StringAttr("rpc.method", msg.Method),
			tracing.StringAttr("rpc.request_id", string(msg.ID)),
		)
		cp.ctx = spanCtx
		defer func() {
			span.SetAttributes(tracing.Int64Attr("rpc.duration_ms", time.Since(start).Milliseconds()))
			span.End()
		}()

		h.log.Trace("begin "+msg.Method, "p", string(msg.Params))
		resp := h.handleCall(cp, msg)
		logFields := []interface{}{
			"reqid", idForLog{msg.ID},
			"t", time.Since(start),
			"p", textForLog(msg.Params),
			"r", textForLog(resp.Result),
		}
		if resp.Error != nil {
			logFields = append(logFields, "err", textForLog(resp.Error.Message))
			switch data := resp.Error.Data.(type) {
			case nil:
			case string:
				logFields = append(logFields, "errdata", textForLog(data))
			default:
				logFields = append(logFields, "errdata", data)
			}
			logRefused(h.log, resp.Error.Message, "Served "+msg.Method, logFields)
			tracing.SetSpanError(span, fmt.Errorf("%s", resp.Error.Message))
		} else {
			h.log.Trace("Served "+msg.Method, logFields...)
			tracing.SetSpanOK(span)
		}
		return resp
	case msg.hasValidID():
		return msg.errorResponse(&invalidRequestError{"invalid request"})
	default:
		return errorMessage(&invalidRequestError{"invalid request"})
	}
}

func (h *handler) handleCall(cp *callProc, msg *jsonrpcMessage) *jsonrpcMessage {
	if msg.isSubscribe() {
		return h.handleSubscribe(cp, msg)
	}
	var callb *callback
	if msg.isUnsubscribe() {
		callb = h.unsubscribeCb
	} else {
		callb = h.reg.callback(msg.Method)
	}
	if callb == nil {
		return msg.errorResponse(&methodNotFoundError{method: msg.Method})
	}
	args, err := parsePositionalArguments(msg.Params, callb.argTypes)
	if err != nil {
		return msg.errorResponse(&invalidParamsError{err.Error()})
	}
	start := time.Now()
	answer := h.runMethod(cp.ctx, msg, callb, args)

	// Collect metrics for RPC calls, excluding unsubscribe operations.
	if callb != h.unsubscribeCb {
		rpcRequestGauge.Inc()
		if answer != nil && answer.Error != nil {
			failedRequestGauge.Inc()
		}
		newRPCServingTimerMS(msg.Method, answer == nil || answer.Error == nil).UpdateDuration(start)
	}
	return answer
}

// handleSubscribe processes *_subscribe method calls.
func (h *handler) handleSubscribe(cp *callProc, msg *jsonrpcMessage) *jsonrpcMessage {
	if !h.allowSubscribe {
		return msg.errorResponse(ErrNotificationsUnsupported)
	}

	// Subscription method name is first argument.
	name, err := parseSubscriptionName(msg.Params)
	if err != nil {
		return msg.errorResponse(&invalidParamsError{err.Error()})
	}
	namespace := msg.namespace()
	callb := h.reg.subscription(namespace, name)
	if callb == nil {
		return msg.errorResponse(&subscriptionNotFoundError{namespace, name})
	}

	// Parse subscription name arg too, but remove it before calling the callback.
	argTypes := append([]reflect.Type{stringType}, callb.argTypes...)
	args, err := parsePositionalArguments(msg.Params, argTypes)
	if err != nil {
		return msg.errorResponse(&invalidParamsError{err.Error()})
	}
	args = args[1:]

	// Install notifier in context so the subscription handler can find it.
	n := &Notifier{h: h, namespace: namespace}
	cp.notifiers = append(cp.notifiers, n)
	ctx := context.WithValue(cp.ctx, notifierKey{}, n)

	return h.runMethod(ctx, msg, callb, args)
}

func (h *handler) runMethod(ctx context.Context, msg *jsonrpcMessage, callb *callback, args []reflect.Value) *jsonrpcMessage {
	result, err := callb.call(ctx, msg.Method, args)
	if err != nil {
		return msg.errorResponse(err)
	}
	return msg.response(result)
}

// unsubscribe is the callback function for all *_unsubscribe calls.
func (h *handler) unsubscribe(ctx context.Context, id ID) (bool, error) {
	h.subLock.Lock()
	defer h.subLock.Unlock()

	s := h.serverSubs[id]
	if s == nil {
		return false, ErrSubscriptionNotFound
	}
	close(s.err)
	delete(h.serverSubs, id)
	return true, nil
}

type idForLog struct{ json.RawMessage }

func (id idForLog) String() string {
	if s, err := strconv.Unquote(string(id.RawMessage)); err == nil {
		return s
	}
	return string(id.RawMessage)
}
