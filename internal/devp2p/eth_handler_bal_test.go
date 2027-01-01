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

package devp2p

import (
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/rlp"

	n42block "github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/network/eth69"
)

// balFakeProvider implements BlockProvider + the optional balServer.
type balFakeProvider struct {
	bals  map[types.Hash][]byte
	calls int
}

func (p *balFakeProvider) CurrentHead() (*n42block.Header, types.Hash, error) {
	return nil, types.Hash{}, nil
}
func (p *balFakeProvider) GetHeaderByNumber(uint64) (*n42block.Header, error) { return nil, nil }
func (p *balFakeProvider) GetHeaderByHash(types.Hash) (*n42block.Header, error) {
	return nil, nil
}
func (p *balFakeProvider) BlockAccessList(hash types.Hash) []byte {
	p.calls++
	return p.bals[hash]
}

// askAccessLists sends a request over eth/71 and returns the answered entries.
func askAccessLists(t *testing.T, provider BlockProvider, hashes []types.Hash) []rlp.RawValue {
	t.Helper()
	req, err := rlp.EncodeToBytes(&getBlockAccessListsPacket{RequestID: 42, Hashes: hashes})
	if err != nil {
		t.Fatal(err)
	}
	rw := newCaptureRW()
	h := &EthHandler{provider: provider}
	if err := h.handleMessage(dispatchTestPeer(), rw, rawMsg(eth69.GetBlockAccessListsMsg, req), eth69.ETH71, nil); err != nil {
		t.Fatal(err)
	}
	code, payload := rw.last(t)
	var resp blockAccessListsPacket
	if err := rlp.DecodeBytes(payload, &resp); err != nil {
		t.Fatal(err)
	}
	if code != eth69.BlockAccessListsMsg || resp.RequestID != 42 {
		t.Fatalf("answer code %#x, request id %d", code, resp.RequestID)
	}
	return resp.BALs
}

// The entries follow the request, repeated hashes included. A list that is not
// held is the RLP empty string, which differs from a held empty list.
func TestBlockAccessListsInRequestOrder(t *testing.T) {
	full, empty, unknown := types.Hash{1}, types.Hash{2}, types.Hash{3}
	provider := &balFakeProvider{bals: map[types.Hash][]byte{full: {0xc2, 0x01, 0x02}, empty: {0xc0}}}
	got := askAccessLists(t, provider, []types.Hash{unknown, full, empty, unknown, full})
	want := []rlp.RawValue{{0x80}, {0xc2, 0x01, 0x02}, {0xc0}, {0x80}, {0xc2, 0x01, 0x02}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entries %x, want %x", got, want)
	}
	if got := askAccessLists(t, provider, nil); len(got) != 0 {
		t.Fatalf("empty request: %d entries", len(got))
	}
	if got := askAccessLists(t, balNoServeProvider{}, []types.Hash{full}); !reflect.DeepEqual(got, []rlp.RawValue{{0x80}}) {
		t.Fatalf("provider without lists: %x", got)
	}
}

func TestBlockAccessListsBounds(t *testing.T) {
	provider := &balFakeProvider{}
	got := askAccessLists(t, provider, make([]types.Hash, maxBlockAccessListsServe+50))
	if len(got) != maxBlockAccessListsServe || provider.calls != maxBlockAccessListsServe {
		t.Fatalf("%d entries, %d lookups, want %d", len(got), provider.calls, maxBlockAccessListsServe)
	}
	// Three lists of 1 MiB: the second one reaches the byte limit.
	big, err := rlp.EncodeToBytes([][]byte{make([]byte, 1<<20)})
	if err != nil {
		t.Fatal(err)
	}
	provider = &balFakeProvider{bals: map[types.Hash][]byte{{1}: big}}
	if got := askAccessLists(t, provider, []types.Hash{{1}, {1}, {1}}); len(got) != 2 {
		t.Fatalf("%d entries past the byte limit, want 2", len(got))
	}
}

// balNoServeProvider implements BlockProvider but NOT balServer.
type balNoServeProvider struct{ BlockProvider }
