package sync

import (
	"context"
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/types"
)

// committedChainStub is a range chain that also records a QC-committed head
// marker, as internal.BlockChain does.
type committedChainStub struct {
	*rangeChainStub
	committed uint64
	marked    bool
	markerErr error
}

func (c *committedChainStub) HotStuffCommittedHead() (uint64, types.Hash, bool, error) {
	if c.markerErr != nil {
		return 0, types.Hash{}, false, c.markerErr
	}
	return c.committed, types.Hash{0x01}, c.marked, nil
}

// newAppliedAheadChain models the 2026-12-04 rehearsal datadir: blocks 1..head
// are stored and canonical, the head pointer sits at head, but only
// 1..committed carry a commit.
func newAppliedAheadChain(head, committed uint64) *committedChainStub {
	var blocks []*syncBlockStub
	for n := uint64(1); n <= head; n++ {
		blocks = append(blocks, &syncBlockStub{number: uint256.NewInt(n)})
	}
	return &committedChainStub{rangeChainStub: newRangeChainStub(head, blocks...), committed: committed, marked: true}
}

func serveV1(t *testing.T, chain *committedChainStub, start, end uint64) (int, error) {
	t.Helper()
	svc, fp := newRangeTestService(t, 0)
	svc.cfg.chain = chain
	client, server := connectedStreamServer(t, fp)
	t.Cleanup(func() { server.Close(); client.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := client.Read(buf); err != nil {
				return
			}
		}
	}()
	reply := &rangeReply{}
	err := svc.writeBodiesRange(context.Background(), uint256.NewInt(start), uint256.NewInt(end), 1, reply, server)
	return reply.blocks, err
}

// The defect: the head pointer is an applied-but-uncommitted block (3) whose
// parent (2) is the committed head. /1 must stop at the committed head.
func TestBodiesByRangeV1DoesNotServeAppliedOnlyHeadOnProfile1(t *testing.T) {
	setProfile1ForTest(t, true)
	served, err := serveV1(t, newAppliedAheadChain(3, 2), 1, 3)
	if served != 2 {
		t.Fatalf("served %d blocks, want the 2 committed ones", served)
	}
	if !errors.Is(err, errRangeTruncated) {
		t.Fatalf("err = %v, want a clean truncation at the committed head", err)
	}
	// Asking for the applied-only block alone gets nothing.
	if served, err := serveV1(t, newAppliedAheadChain(3, 2), 3, 3); served != 0 || err == nil {
		t.Fatalf("applied-only block: served %d, err %v; want none and a miss", served, err)
	}
}

// /2 (and every other committedServeCeiling user: commit_qc, blobs,
// snapshot ranges) reads the same ceiling through chainRangeSource.
func TestBodiesByRangeV2CeilingIsCommittedHeadOnProfile1(t *testing.T) {
	setProfile1ForTest(t, true)
	svc, _ := newRangeTestService(t, 0)
	chain := newAppliedAheadChain(3, 2)
	svc.cfg.chain = chain
	if got := (chainRangeSource{svc}).CommittedHead(); got != 2 {
		t.Fatalf("v2 committed head = %d, want 2 (current head 3 is applied only)", got)
	}
	// A commit of block 3 moves the ceiling up.
	chain.committed = 3
	if got := (chainRangeSource{svc}).CommittedHead(); got != 3 {
		t.Fatalf("after commit of 3: ceiling %d, want 3", got)
	}
	if served, err := serveV1(t, chain, 1, 3); served != 3 || err != nil {
		t.Fatalf("after commit of 3: served %d, err %v; want 3 and no error", served, err)
	}
}

// Committed blocks are still served in full.
func TestBodiesByRangeServesCommittedPrefixOnProfile1(t *testing.T) {
	setProfile1ForTest(t, true)
	if served, err := serveV1(t, newAppliedAheadChain(3, 3), 1, 3); served != 3 || err != nil {
		t.Fatalf("served %d, err %v; want 3 and no error", served, err)
	}
}

func TestCommittedServeCeilingCases(t *testing.T) {
	setProfile1ForTest(t, true)
	cases := []struct {
		name  string
		chain *committedChainStub
		want  uint64
	}{
		{"marker below current", newAppliedAheadChain(5, 3), 3},
		{"marker equals current", newAppliedAheadChain(5, 5), 5},
		{"marker above current is capped", newAppliedAheadChain(5, 7), 5},
		{"no marker yet: current head", &committedChainStub{rangeChainStub: newRangeChainStub(5)}, 5},
		{"untrustworthy marker fails closed", &committedChainStub{rangeChainStub: newRangeChainStub(5), markerErr: errors.New("not canonical")}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := newRangeTestService(t, 0)
			svc.cfg.chain = tc.chain
			got, ok := svc.committedServeCeiling()
			if !ok || got != tc.want {
				t.Fatalf("ceiling = (%d, %v), want (%d, true)", got, ok, tc.want)
			}
		})
	}
}

// Off the profile nothing changes: the marker is ignored and every stored
// canonical row is served.
func TestCommittedCeilingIgnoredOffProfile1(t *testing.T) {
	setProfile1ForTest(t, false)
	chain := newAppliedAheadChain(3, 2)
	svc, _ := newRangeTestService(t, 0)
	svc.cfg.chain = chain
	if _, ok := svc.committedServeCeiling(); ok {
		t.Fatal("ceiling applied off profile 1")
	}
	if got := (chainRangeSource{svc}).CommittedHead(); got != 3 {
		t.Fatalf("v2 head off profile 1 = %d, want the current head 3", got)
	}
	if served, err := serveV1(t, chain, 1, 3); served != 3 || err != nil {
		t.Fatalf("served %d, err %v; want 3 and no error", served, err)
	}
}

// Status advertises the committed head on profile 1 (an applied-only head
// would make joiners chase a block the ranges refuse), the current head
// elsewhere.
func TestStatusHeightIsCommittedHeadOnProfile1(t *testing.T) {
	svc, _ := newRangeTestService(t, 0)
	svc.cfg.chain = newAppliedAheadChain(3, 2)

	setProfile1ForTest(t, true)
	if got := svc.statusHeight().Uint64(); got != 2 {
		t.Fatalf("profile 1 status height = %d, want the committed head 2", got)
	}
	setProfile1ForTest(t, false)
	if got := svc.statusHeight().Uint64(); got != 3 {
		t.Fatalf("legacy status height = %d, want the current head 3", got)
	}
}
