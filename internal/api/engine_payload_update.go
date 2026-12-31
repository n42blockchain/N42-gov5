package api

import (
	"errors"
	"time"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/common/utils"
)

const (
	// payloadUpdateInterval is the time between two builds of a payload that
	// has not been fetched, payloadUpdateLifetime the end of the updates.
	payloadUpdateInterval = time.Second
	payloadUpdateLifetime = 12 * time.Second
	// maxPayloadUpdateBuild ends the updates of a payload whose last build took
	// longer. A build holds the write transaction of the database, and the state
	// root and the hashed state of the parent can't be left half way: this
	// bounds the time an import can wait for one.
	maxPayloadUpdateBuild = 500 * time.Millisecond
)

// errPayloadUpdateStopped ends the build of an update that gives way.
var errPayloadUpdateStopped = errors.New("payload update gives way")

// holdPayloadUpdates makes a running payload update give way, and lets none
// start, until the returned function is called.
func (e *EngineAPIV1) holdPayloadUpdates() func() {
	overlay := e.overlay()
	if overlay == nil {
		return func() {}
	}
	overlay.holds.Add(1)
	return func() { overlay.holds.Add(-1) }
}

// checkPayloadUpdate fails when this build is an update that must give way.
func (e *EngineAPIV1) checkPayloadUpdate() error {
	if e.updateStopped != nil && e.updateStopped() {
		return errPayloadUpdateStopped
	}
	return nil
}

// poolMark tells two sets of pending transactions apart.
type poolMark struct {
	count int
	xor   types.Hash
}

func (e *EngineAPIV1) poolMark() (mark poolMark) {
	if e.api == nil || e.api.api == nil || e.api.api.txspool == nil {
		return mark
	}
	for _, txs := range e.api.api.txspool.Pending(false) {
		for _, tx := range txs {
			hash := tx.Hash()
			for i := range mark.xor {
				mark.xor[i] ^= hash[i]
			}
		}
		mark.count += len(txs)
	}
	return mark
}

// startPayload builds the payload id on head and stores it. With a state
// adapter (ETH EL) it is then built again while the pool changes, until
// getPayload fetches it, the head moves or its time is up. It returns false if
// the first build gave no payload.
func (e *EngineAPIV1) startPayload(id PayloadID, head types.Hash, build func(*EngineAPIV1) *engineBuiltPayload) bool {
	overlay := e.overlay()
	if overlay == nil || e.stateAdapter == nil {
		built := build(e)
		overlay.storeBuiltPayload(id, built)
		return built != nil
	}
	release := e.holdPayloadUpdates()
	mark, began := e.poolMark(), time.Now()
	built := build(e)
	took := time.Since(began)
	release()
	if built == nil {
		return false
	}
	round := overlay.storeBuiltPayload(id, built)
	updater := *e
	utils.SafeGo("engine/payload-update", func() { updater.updatePayload(id, round, head, mark, took, build) })
	return true
}

// updatePayload runs on a copy of the API, whose builds give way.
func (e *EngineAPIV1) updatePayload(id PayloadID, round uint64, head types.Hash, mark poolMark, took time.Duration, build func(*EngineAPIV1) *engineBuiltPayload) {
	overlay := e.overlay()
	defer overlay.closePayload(id, round)
	stopped := false
	e.updateStopped = func() bool {
		stopped = overlay.holds.Load() > 0 || !overlay.payloadOpen(id, round)
		return stopped
	}
	for end := time.Now().Add(payloadUpdateLifetime); time.Now().Before(end); {
		time.Sleep(payloadUpdateInterval)
		if took > maxPayloadUpdateBuild || !overlay.payloadOpen(id, round) || e.currentHeadHash() != head {
			return
		}
		now := e.poolMark()
		if now == mark || e.updateStopped() {
			continue
		}
		began := time.Now()
		built := build(e)
		if stopped {
			continue
		}
		took, mark = time.Since(began), now
		if built == nil || !overlay.improvePayload(id, round, built) {
			return
		}
	}
}
