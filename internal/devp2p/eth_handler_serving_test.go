package devp2p

import (
	"bytes"
	"testing"

	gethp2p "github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/holiman/uint256"

	n42block "github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/network/eth69"
)

type servingFakeProvider struct {
	headersByNumber map[uint64]*n42block.Header
	headersByHash   map[types.Hash]*n42block.Header
	bodies          map[types.Hash]*BlockBody
}

func (p *servingFakeProvider) CurrentHead() (*n42block.Header, types.Hash, error) {
	return nil, types.Hash{}, nil
}

func (p *servingFakeProvider) GetHeaderByNumber(number uint64) (*n42block.Header, error) {
	return p.headersByNumber[number], nil
}

func (p *servingFakeProvider) GetHeaderByHash(hash types.Hash) (*n42block.Header, error) {
	return p.headersByHash[hash], nil
}

func (p *servingFakeProvider) GetBlockBodyByHash(hash types.Hash) (*BlockBody, error) {
	return p.bodies[hash], nil
}

func TestHandleGetBlockHeadersServesRequestedRange(t *testing.T) {
	headers := make(map[uint64]*n42block.Header)
	byHash := make(map[types.Hash]*n42block.Header)
	for number := uint64(1); number <= 4; number++ {
		header := &n42block.Header{Number: uint256.NewInt(number), Difficulty: uint256.NewInt(0)}
		headers[number] = header
		byHash[header.Hash()] = header
	}
	provider := &servingFakeProvider{headersByNumber: headers, headersByHash: byHash}
	h := &EthHandler{provider: provider}
	req := &eth69.GetBlockHeadersPacket{RequestID: 42, GetBlockHeadersQuery: &eth69.GetBlockHeadersQuery{
		Origin: eth69.HashOrNumber{Hash: headers[1].Hash()}, Amount: 2, Skip: 1,
	}}
	encoded, err := rlp.EncodeToBytes(req)
	if err != nil {
		t.Fatal(err)
	}
	msg := gethp2p.Msg{Code: 3, Size: uint32(len(encoded)), Payload: bytes.NewReader(encoded)}
	rw1, rw2 := gethp2p.MsgPipe()
	defer rw1.Close()
	defer rw2.Close()
	errCh := make(chan error, 1)
	go func() { errCh <- h.handleGetBlockHeaders(rw1, msg) }()

	respMsg, err := rw2.ReadMsg()
	if err != nil {
		t.Fatal(err)
	}
	var resp blockHeadersPacket
	if err := respMsg.Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if resp.RequestID != 42 || len(resp.Headers) != 2 {
		t.Fatalf("response = id %d, %d headers", resp.RequestID, len(resp.Headers))
	}
	for i, want := range []uint64{1, 3} {
		var got n42block.Header
		if err := rlp.DecodeBytes(resp.Headers[i], &got); err != nil {
			t.Fatal(err)
		}
		if got.Number.Uint64() != want {
			t.Fatalf("header %d number = %d, want %d", i, got.Number.Uint64(), want)
		}
	}
}

func TestHandleGetBlockBodiesServesUntilFirstMissing(t *testing.T) {
	h1 := types.HexToHash("0x01")
	h2 := types.HexToHash("0x02")
	provider := &servingFakeProvider{bodies: map[types.Hash]*BlockBody{
		h1: {Transactions: []rlp.RawValue{{0xc0}}, Uncles: []rlp.RawValue{}, Withdrawals: []rlp.RawValue{{0xc4, 0x01, 0x02, 0x80, 0x03}}},
	}}
	h := &EthHandler{provider: provider}
	encoded, err := rlp.EncodeToBytes(&getBlockBodiesPacket{RequestID: 7, Hashes: []types.Hash{h1, h2}})
	if err != nil {
		t.Fatal(err)
	}
	msg := gethp2p.Msg{Code: 5, Size: uint32(len(encoded)), Payload: bytes.NewReader(encoded)}
	rw1, rw2 := gethp2p.MsgPipe()
	defer rw1.Close()
	defer rw2.Close()
	errCh := make(chan error, 1)
	go func() { errCh <- h.handleGetBlockBodies(rw1, msg) }()

	respMsg, err := rw2.ReadMsg()
	if err != nil {
		t.Fatal(err)
	}
	var resp blockBodiesPacket
	if err := respMsg.Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	if resp.RequestID != 7 || len(resp.Bodies) != 1 {
		t.Fatalf("response = id %d, %d bodies", resp.RequestID, len(resp.Bodies))
	}
	if len(resp.Bodies[0].Withdrawals) != 1 {
		t.Fatalf("withdrawals = %d, want 1", len(resp.Bodies[0].Withdrawals))
	}
}

// ask runs one request handler and decodes its answer.
func ask(t *testing.T, handle func(gethp2p.MsgReadWriter, gethp2p.Msg) error, code uint64, req, resp any) {
	t.Helper()
	encoded, err := rlp.EncodeToBytes(req)
	if err != nil {
		t.Fatal(err)
	}
	rw1, rw2 := gethp2p.MsgPipe()
	defer rw1.Close()
	defer rw2.Close()
	errCh := make(chan error, 1)
	go func() {
		errCh <- handle(rw1, gethp2p.Msg{Code: code, Size: uint32(len(encoded)), Payload: bytes.NewReader(encoded)})
	}()
	msg, err := rw2.ReadMsg()
	if err != nil {
		t.Fatal(err)
	}
	if err := msg.Decode(resp); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
}

// Bodies and pooled transactions stop at the soft response limit, and a hash
// named twice is served once.
func TestServingIsBoundedInBytes(t *testing.T) {
	const items, itemSize = 40, 100_000
	item, err := rlp.EncodeToBytes(make([]byte, itemSize))
	if err != nil {
		t.Fatal(err)
	}
	provider := &servingFakeProvider{bodies: map[types.Hash]*BlockBody{}}
	pool := &pooledTxPoolStub{byHash: map[types.Hash]*transaction.Transaction{}}
	var blocks, txs []types.Hash
	for i := range items {
		blocks = append(blocks, types.Hash{byte(i), 1})
		provider.bodies[blocks[i]] = &BlockBody{Transactions: []rlp.RawValue{item}}
		tx := transaction.NewTx(&transaction.LegacyTx{Nonce: uint64(i), GasPrice: uint256.NewInt(1), Value: uint256.NewInt(0), Data: make([]byte, itemSize)})
		txs = append(txs, tx.Hash())
		pool.byHash[tx.Hash()] = tx
	}
	h := &EthHandler{provider: provider, txpool: pool}
	bodies := func(hashes []types.Hash) int {
		var resp blockBodiesPacket
		ask(t, h.handleGetBlockBodies, 5, &getBlockBodiesPacket{RequestID: 1, Hashes: hashes}, &resp)
		return len(resp.Bodies)
	}
	pooled := func(hashes []types.Hash) int {
		var resp pooledTransactionsPacket
		ask(t, h.handleGetPooledTransactions, 9, &eth69.GetPooledTransactionsPacket{RequestID: 1, Hashes: hashes}, &resp)
		return len(resp.Transactions)
	}
	const most = softResponseLimit/itemSize + 1
	if n := bodies(blocks); n != most {
		t.Fatalf("%d bodies served, want %d", n, most)
	}
	if n := pooled(txs); n != most {
		t.Fatalf("%d transactions served, want %d", n, most)
	}
	if n := bodies([]types.Hash{blocks[0], blocks[0], blocks[1], blocks[0]}); n != 2 {
		t.Fatalf("%d bodies served for two hashes", n)
	}
	if n := pooled([]types.Hash{txs[0], txs[0], txs[1], txs[0]}); n != 2 {
		t.Fatalf("%d transactions served for two hashes", n)
	}
}
