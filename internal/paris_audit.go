package internal

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/n42blockchain/N42/common/types"
)

// One process per chain in the isolated experiment. No instrumentation
// or per-hash allocations are enabled in a regular node.
type ExecutionAudit struct {
	Serial, Parallel, Transactions, Fallback, ExecutionUS uint64
}

type devProbe struct {
	sync.Mutex
	strict bool
	seen   map[types.Hash]ExecutionAudit
}

var devAudit atomic.Pointer[devProbe]

func StartExecutionAudit(strict bool) {
	devAudit.Store(&devProbe{strict: strict, seen: make(map[types.Hash]ExecutionAudit)})
}

func ExecutionCounts(id types.Hash) ExecutionAudit {
	p := devAudit.Load()
	if p == nil {
		return ExecutionAudit{}
	}
	p.Lock()
	defer p.Unlock()
	return p.seen[id]
}

func enterExecution(id types.Hash, stage string) func() {
	p := devAudit.Load()
	p.Lock()
	v := p.seen[id]
	switch stage {
	case "serial":
		v.Serial++
	case "parallel":
		v.Parallel++
	case "tx":
		v.Transactions++
	case "fallback":
		v.Fallback++
	}
	p.seen[id] = v
	p.Unlock()
	if p.strict {
		panic("strict Paris execution forbidden " + stage + " " + id.Hex())
	}
	start := time.Now()
	return func() {
		if stage == "tx" {
			return
		}
		p.Lock()
		defer p.Unlock()
		v := p.seen[id]
		v.ExecutionUS += uint64(time.Since(start).Microseconds())
		p.seen[id] = v
	}
}
