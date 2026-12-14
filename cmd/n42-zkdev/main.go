// Command n42-zkdev runs an isolated N42 chain with no P2P, downloader,
// engine API, txpool, prefetch or historical replay services.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/api"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/apos"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/node"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	elog "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

const rules = "n42-1337-paris-mpt-v1"

type server struct {
	mu       sync.Mutex
	verifier string
	queue    map[types.Hash]*pending
	bc       *internal.BlockChain
	engine   consensus.Engine
	role     string
	funded   types.Address
	key      *ecdsa.PrivateKey
	rpc      *jsonrpc.Server
}

func check(e error) {
	if e != nil {
		log.Fatal(e)
	}
}

func main() {
	dev := flag.Bool("ethdev", false, "use isolated Paris ethdev only")
	dir := flag.String("data.dir", "", "exclusive chain DB")
	role := flag.String("role", "", "producer, control or strict")
	port := flag.Uint("port", 0, "loopback port")
	addr := flag.String("alloc", "", "producer address for genesis")
	verifier := flag.String("verifier", "", "absolute trusted verifier path")
	flag.Parse()
	if !*dev || *dir == "" || *port == 0 || *port > 65535 || os.Getenv("N42_MPT_HISTORY_PROOFS") != "1" {
		log.Fatal("require --ethdev, --data.dir, --port and historical MPT")
	}
	commitment.EnableParisHistory()
	s := &server{role: *role, engine: apos.NewParisDevFaker(), rpc: jsonrpc.NewServer()}
	var err error
	switch s.role {
	case "producer":
		s.key, err = crypto.GenerateKey()
		check(err)
		s.funded = crypto.PubkeyToAddress(s.key.PublicKey)
	case "control", "strict":
		if !types.IsHexAddress(*addr) {
			log.Fatal("bad alloc")
		}
		s.funded = types.HexToAddress(*addr)
	default:
		log.Fatal("invalid role")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	spec := node.ParisDevGenesis(s.funded)
	want, _, err := (&internal.GenesisBlock{GenesisConfig: spec}).ToBlock()
	check(err)
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(elog.Root()).Label(kv.ChainDB).Path(*dir).Exclusive().Open(ctx)
	check(err)
	defer db.Close()
	var genesis *block.Block
	check(db.Update(ctx, func(tx kv.RwTx) error {
		id, e := rawdb.ReadCanonicalHash(tx, 0)
		if e != nil {
			return e
		}
		if id == (types.Hash{}) {
			genesis, e = node.WriteGenesisBlock(tx, spec)
			if e != nil {
				return e
			}
			if e = commitment.NewMPTRootComputer().SaveCheckpoint(tx, 0, genesis.StateRoot()); e != nil {
				return e
			}
		} else {
			genesis, e = rawdb.ReadBlockByHash(tx, id)
			if e != nil {
				return e
			}
			cfg, e := rawdb.ReadChainConfig(tx, id)
			if e != nil {
				return e
			}
			a, err := json.Marshal(cfg)
			if err != nil {
				return err
			}
			b, err := json.Marshal(spec.Config)
			if err != nil {
				return err
			}
			if !bytes.Equal(a, b) {
				return errors.New("rules mismatch")
			}
		}
		if genesis == nil || genesis.Hash() != want.Hash() {
			return errors.New("genesis mismatch")
		}
		return nil
	}))
	chain, err := internal.NewBlockChain(ctx, genesis, s.engine, db, nil, spec.Config)
	check(err)
	s.bc = chain.(*internal.BlockChain)
	s.bc.SetMPTRootComputer(commitment.NewPersistentMPTRootComputer())
	check(db.View(ctx, func(tx kv.Tx) error {
		current := s.bc.CurrentBlock()
		root, err := commitment.PlainRoot(tx)
		if err != nil {
			return err
		}
		historical, err := commitment.ReadHistoricalMPTRoot(tx, current.Number64().Uint64())
		if err != nil || root != historical || root != current.StateRoot() || rawdb.ReadHeadBlockHash(tx) != current.Hash() {
			return errors.New("inconsistent starting state")
		}
		return nil
	}))
	if s.role != "producer" {
		internal.StartExecutionAudit(s.role == "strict")
	}
	if s.role == "strict" {
		s.bc.EnableStrictParis()
		s.verifier = *verifier
		_, err = s.verify(nil)
		check(err)
		s.queue = make(map[types.Hash]*pending)
		go func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case now := <-tick.C:
					s.mu.Lock()
					s.expire(now)
					s.mu.Unlock()
				}
			}
		}()
	}
	a := api.NewAPI(chain, db, s.engine, nil, nil, spec.Config)
	for _, service := range a.Apis() {
		if service.Namespace == "eth" {
			check(s.rpc.RegisterName("eth", service.Service))
		}
	}
	httpd := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", *port), Handler: s, ReadTimeout: 12 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 30 * time.Second}
	go func() { <-ctx.Done(); httpd.Close() }()
	log.Println("ready", s.role, s.funded, genesis.Hash())
	if e := httpd.ListenAndServe(); e != nil && e != http.ErrServerClosed {
		log.Fatal(e)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
}

const limit = 13 << 20

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" || r.Header.Get("Origin") != "" || r.Host != r.Context().Value(http.LocalAddrContextKey).(interface{ String() string }).String() {
		http.Error(w, "local POST only", 403)
		return
	}
	size := int64(256 << 10)
	if r.URL.Path == "/proof" && s.role == "strict" {
		size = limit
	}
	data, e := io.ReadAll(http.MaxBytesReader(w, r.Body, size))
	if e != nil {
		http.Error(w, "size", 413)
		return
	}
	if r.URL.Path == "/" {
		var req struct{ Method string }
		if json.Unmarshal(data, &req) != nil {
			http.Error(w, "request", 400)
			return
		}
		switch req.Method {
		case "eth_chainId", "eth_blockNumber", "eth_getBlockByNumber", "eth_getBlockByHash", "eth_getBalance", "eth_getCode", "eth_getTransactionCount", "eth_getStorageAt", "eth_getProof", "eth_getBlockReceipts", "eth_getTransactionReceipt", "eth_getLogs", "eth_getTransactionByHash":
			r.Body = io.NopCloser(bytes.NewReader(data))
			s.rpc.ServeHTTP(w, r)
		default:
			log.Println("blocked", req.Method)
			http.Error(w, "disabled", 403)
		}
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out any
	switch r.URL.Path {
	case "/head":
		b := s.bc.CurrentBlock()
		h := b.Header().(*block.Header)
		var actual, hist types.Hash
		e = s.bc.DB().View(r.Context(), func(tx kv.Tx) error {
			var err error
			actual, err = commitment.PlainRoot(tx)
			if err != nil {
				return err
			}
			hist, err = commitment.ReadHistoricalMPTRoot(tx, b.Number64().Uint64())
			return err
		})
		out = map[string]any{"actual": actual, "historical": hist, "tx": h.TxHash, "receipts": h.ReceiptHash, "bloom": fmt.Sprintf("0x%x", h.Bloom.Bytes()), "difficulty": h.Difficulty.Uint64(), "parent": h.ParentHash, "number": b.Number64().Uint64(), "hash": b.Hash(), "root": b.StateRoot(), "genesis": s.bc.GenesisBlock().Hash(), "alloc": s.funded, "rules": rules}
	case "/mine":
		if s.role == "producer" {
			out, e = s.mine(data)
		} else {
			e = errors.New("not producer")
		}
	case "/proof":
		if s.role == "strict" {
			out, e = s.submit(data, true)
		} else {
			e = errors.New("disabled")
		}
	case "/block":
		if s.role == "strict" {
			out, e = s.submit(data, false)
		} else if s.role == "control" {
			var b *block.Block
			b, e = s.decode(data)
			if e == nil {
				start := time.Now()
				_, e = s.bc.InsertChain([]block.IBlock{b})
				out = map[string]any{"hash": s.bc.CurrentBlock().Hash(), "us": time.Since(start).Microseconds(), "audit": internal.ExecutionCounts(b.Hash())}
			}
		} else {
			e = errors.New("disabled")
		}
	default:
		e = errors.New("unknown endpoint")
	}
	if e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

type envelope struct {
	Rules         string
	Genesis, Hash types.Hash
	Number        uint64
	Header        []byte
	Transactions  [][]byte
}

func (s *server) decode(data []byte) (*block.Block, error) {
	var w envelope
	if len(data) > 256<<10 || !canonical(data, &w) || w.Rules != rules || w.Genesis != s.bc.GenesisBlock().Hash() || len(w.Transactions) > 32 {
		return nil, errors.New("block format")
	}
	h := new(block.Header)
	if e := h.Unmarshal(w.Header); e != nil {
		return nil, e
	}
	hdr, e := h.Marshal()
	if e != nil || !bytes.Equal(hdr, w.Header) {
		return nil, errors.New("header encoding")
	}
	if h.Number == nil || !h.Number.IsUint64() || h.Number.Uint64() != w.Number || h.Difficulty == nil || h.BaseFee == nil {
		return nil, errors.New("header")
	}
	var txs []*transaction.Transaction
	for _, raw := range w.Transactions {
		t, e := transaction.DecodeEthereumTransaction(raw)
		if e != nil {
			return nil, e
		}
		canon, e := transaction.EncodeEthereumTransaction(t)
		if e != nil || !bytes.Equal(raw, canon) || t.Type() != 0 || !t.ChainId().Eq(uint256.NewInt(1337)) {
			return nil, errors.New("not canonical EIP155")
		}
		from, e := transaction.Sender(transaction.MakeSigner(s.bc.Config(), h.Number.ToBig()), t)
		if e != nil || from != s.funded {
			return nil, errors.New("sender")
		}
		t.SetFrom(from)
		txs = append(txs, t)
	}
	b := block.NewBlock(h, txs).(*block.Block)
	if b.Hash() != w.Hash {
		return nil, fmt.Errorf("hash mismatch %s vs %s", b.Hash(), w.Hash)
	}
	return b, nil
}

type call struct {
	To    string
	Value uint64
	Data  []byte
}

func (s *server) mine(data []byte) (any, error) {
	var calls []call
	if json.Unmarshal(data, &calls) != nil || len(calls) > 32 {
		return nil, errors.New("calls")
	}
	bc := s.bc
	parent := bc.CurrentBlock().Header().(*block.Header)
	base, _ := uint256.FromBig(misc.CalcBaseFee(bc.Config(), parent))
	h := &block.Header{ParentHash: parent.Hash(), Time: max(parent.Time+1, uint64(time.Now().Unix())), Number: uint256.NewInt(parent.Number.Uint64() + 1), GasLimit: parent.GasLimit, BaseFee: base, UncleHash: hash.EmptyUncleHash, Coinbase: s.funded}
	if e := s.engine.Prepare(bc, h); e != nil {
		return nil, e
	}
	w := envelope{Rules: rules, Genesis: bc.GenesisBlock().Hash(), Number: h.Number.Uint64()}
	tx, e := bc.DB().BeginRw(context.Background())
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	before, e := readState(tx)
	if e != nil {
		return nil, e
	}
	ibs := state.New(state.NewPlainStateReader(tx))
	gp := new(common.GasPool)
	gp.AddGas(h.GasLimit)
	var txs []*transaction.Transaction
	var receipts block.Receipts
	for i, c := range calls {
		var to *types.Address
		if c.To != "" {
			a := types.HexToAddress(c.To)
			to = &a
		}
		unsigned := transaction.NewTransaction(ibs.GetNonce(s.funded), s.funded, to, uint256.NewInt(c.Value), 1000000, uint256.NewInt(2000000000), c.Data)
		t, e := transaction.SignTx(unsigned, transaction.MakeSigner(bc.Config(), h.Number.ToBig()), s.key)
		if e != nil {
			return nil, e
		}
		raw, e := transaction.EncodeEthereumTransaction(t)
		if e != nil {
			return nil, e
		}
		t, e = transaction.DecodeEthereumTransaction(raw)
		if e != nil {
			return nil, e
		}
		t.SetFrom(s.funded)
		txs = append(txs, t)
		w.Transactions = append(w.Transactions, raw)
		ibs.Prepare(t.Hash(), types.Hash{}, i)
		rec, _, e := internal.ApplyTransaction(bc.Config(), internal.GetHashFn(h, func(id types.Hash, n uint64) *block.Header { return rawdb.ReadHeader(tx, id, n) }), s.engine, &s.funded, gp, ibs, state.NewNoopWriter(), h, t, &h.GasUsed, vm.Config{})
		if e != nil {
			return nil, e
		}
		receipts = append(receipts, rec)
	}
	writer := state.NewPlainStateWriter(tx, tx, w.Number)
	if e = ibs.CommitBlock(bc.Config().Rules(w.Number), writer); e != nil {
		return nil, e
	}
	if e = writer.WriteChangeSets(); e != nil {
		return nil, e
	}
	if e = writer.WriteHistory(); e != nil {
		return nil, e
	}
	if e = commitment.NewMPTRootComputer().SaveCheckpoint(tx, w.Number, types.Hash{}); e != nil {
		return nil, e
	}
	h.Root, e = commitment.ReadHistoricalMPTRoot(tx, w.Number)
	if e != nil {
		return nil, e
	}
	h.ResetHashCache()
	b, _, _, e := s.engine.FinalizeAndAssemble(bc, h, ibs, txs, nil, receipts)
	if e != nil {
		return nil, e
	}
	if e = before.allow(b.(*block.Block), s.funded, tx); e != nil {
		return nil, e
	}
	diff, e := before.diff(tx)
	if e != nil {
		return nil, e
	}
	results := pack(receipts)
	receipts, e = unpack(b.(*block.Block), results)
	if e != nil {
		return nil, e
	}
	if e = bc.CommitParis(tx, b.(*block.Block), receipts, nil); e != nil {
		return nil, e
	}
	w.Hash = b.Hash()
	w.Header, e = b.Header().(*block.Header).Marshal()
	return map[string]any{"Block": w, "Proof": attachment{rules, w.Genesis, w.Hash, w.Number, diff, results, nil}}, e
}
