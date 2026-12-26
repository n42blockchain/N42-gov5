package internal_test

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
)

// startNet runs during when the service registers its handler, that is, while it starts.
type startNet struct {
	voteNet
	during func()
}

func (startNet) SendRawBytes(context.Context, []byte, string, peer.ID) error { return nil }
func (startNet) ConnectedPeers() []peer.ID                                   { return nil }
func (n startNet) SetStreamHandler(string, func([]byte, peer.ID))            { n.during() }

// knows reports whether the map called field of *owner holds h, under the mutex called mu.
func knows(owner any, mu, field string, h types.Hash) bool {
	v := reflect.ValueOf(owner).Elem()
	l := (*sync.Mutex)(unsafe.Pointer(v.FieldByName(mu).UnsafeAddr()))
	l.Lock()
	defer l.Unlock()
	return v.FieldByName(field).MapIndex(reflect.ValueOf(h)).IsValid()
}

// A block that is executed while the service starts isn't reported to it. The next one is.
func TestExecutedBlockIsReportedAfterTheStart(t *testing.T) {
	c := newOCChain(t)
	last := c.Blocks[ocTop-1]
	execute := func(m *ocMember, b *block.Block) {
		if _, err := m.bc.InsertChain([]block.IBlock{b}); err != nil {
			t.Error(err)
		}
		if !m.bc.AppliedHeadIs(b.Hash()) {
			t.Errorf("block %d did not run", b.Number64().Uint64())
		}
		time.Sleep(300 * time.Millisecond) // the report has its own goroutine
	}
	reported := func(m *ocMember, h types.Hash) (service, engine bool) {
		return knows(m.svc, "pendingMu", "notifiedImports", h), knows(m.e, "mu", "importedBlocks", h)
	}
	starting := 0
	c.during = func(m *ocMember) {
		starting++
		execute(m, last)
		if s, e := reported(m, last.Hash()); s || e {
			t.Errorf("reported during the start: service %v, engine %v", s, e)
		}
	}
	m := c.start(t, c.Dir(t, ocTop-1, ocTop-1), t.TempDir())
	if starting != 1 {
		t.Fatalf("the start registered %d handlers", starting)
	}
	execute(m, c.Next)
	if s, e := reported(m, last.Hash()); s || e {
		t.Errorf("reported after the start: service %v, engine %v", s, e)
	}
	if s, e := reported(m, c.Next.Hash()); !s || !e {
		t.Errorf("the next block is not reported: service %v, engine %v", s, e)
	}
}
