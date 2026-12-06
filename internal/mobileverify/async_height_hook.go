package mobileverify

import "sync"

// AsyncHeightHook runs a block-height callback on its own goroutine, so the
// caller -- BlockChain's commit hook, which runs on the HotStuff output loop
// -- never waits for it. Notify only records the height and wakes the
// goroutine.
//
// Heights coalesce: the goroutine is handed the highest height notified since
// its last call, so intermediate heights may be skipped. That is safe for
// CohortCoordinator.OnBlockCommitted, which keeps the maximum height it has
// seen and cascades every window through all transitions due at that height.
type AsyncHeightHook struct {
	fn func(uint64)

	mu      sync.Mutex
	pending uint64
	has     bool

	wake     chan struct{}
	quit     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// NewAsyncHeightHook starts the goroutine that calls fn.
func NewAsyncHeightHook(fn func(uint64)) *AsyncHeightHook {
	h := &AsyncHeightHook{
		fn:   fn,
		wake: make(chan struct{}, 1),
		quit: make(chan struct{}),
		done: make(chan struct{}),
	}
	go h.loop()
	return h
}

// Notify records number for the goroutine and returns at once.
func (h *AsyncHeightHook) Notify(number uint64) {
	h.mu.Lock()
	if !h.has || number > h.pending {
		h.pending, h.has = number, true
	}
	h.mu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// Stop delivers any height still pending, then ends the goroutine. Notify
// after Stop is a no-op.
func (h *AsyncHeightHook) Stop() {
	h.stopOnce.Do(func() { close(h.quit) })
	<-h.done
}

func (h *AsyncHeightHook) loop() {
	defer close(h.done)
	for {
		select {
		case <-h.wake:
			h.deliver()
		case <-h.quit:
			h.deliver()
			return
		}
	}
}

func (h *AsyncHeightHook) deliver() {
	h.mu.Lock()
	number, has := h.pending, h.has
	h.has = false
	h.mu.Unlock()
	if has {
		h.fn(number)
	}
}
