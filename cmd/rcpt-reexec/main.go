// Command rcpt-reexec re-executes one source transaction under (A) the source
// chain's rules and state, (B) the Profile-1 rules on the source pre-state and
// (C) the Profile-1 rules on the replay target's own pre-state, and prints a
// gas breakdown for each. Read-only on both databases.
//
//	rcpt-reexec -src <dir with mdbx.dat> -dst <dir with mdbx.dat> -block N -idx I [-dstblock M]
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

func open(p string) kv.RwDB {
	db, err := mdbx.NewMDBX(log.New()).Path(p).Label(kv.ChainDB).MapSize(2 * datasize.TB).Readonly().Accede().Open(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, "open", p, err)
		os.Exit(1)
	}
	return db
}

// tracer records the top frame and the last op before a failure.
type tracer struct {
	on                bool
	depth             int
	topGas, topUsed   uint64
	topErr            error
	topOutLen         int
	topOut            []byte
	lastOp, faultInfo string
	childCalls        []string
}

func (t *tracer) CaptureTxStart(uint64) {}
func (t *tracer) CaptureTxEnd(uint64)   {}
func (t *tracer) CaptureStart(env vm2.VMInterface, from, to types.Address, create bool, input []byte, gas uint64, value *uint256.Int) {
	t.topGas = gas
	t.depth = 1
}
func (t *tracer) CaptureEnd(output []byte, usedGas uint64, err error) {
	t.topUsed, t.topErr, t.topOutLen = usedGas, err, len(output)
	if len(output) > 200 {
		output = output[:200]
	}
	t.topOut = append([]byte(nil), output...)
}
func (t *tracer) CaptureEnter(typ vm2.OpCode, from, to types.Address, input []byte, gas uint64, value *uint256.Int) {
	t.depth++
	t.childCalls = append(t.childCalls, fmt.Sprintf("d%d %s to=%s gas=%d", t.depth-1, typ, to, gas))
}
func (t *tracer) CaptureExit(output []byte, usedGas uint64, err error) { t.depth-- }
func (t *tracer) CaptureState(pc uint64, op vm2.OpCode, gas, cost uint64, scope *vm2.ScopeContext, rData []byte, depth int, err error) {
	t.lastOp = fmt.Sprintf("depth=%d pc=%d %s gasLeft=%d cost=%d", depth, pc, op, gas, cost)
}
func (t *tracer) CaptureFault(pc uint64, op vm2.OpCode, gas, cost uint64, scope *vm2.ScopeContext, depth int, err error) {
	t.faultInfo = fmt.Sprintf("FAULT depth=%d pc=%d %s gasLeft=%d cost=%d err=%v", depth, pc, op, gas, cost, err)
}

// ruleSummary prints a fixed whitelist of chain-config fields: the chain id,
// the fork activations and the consensus name. Never print the whole config:
// a profile-1 genesis embeds secrets (hotstuff.committeePool.seedHex).
func ruleSummary(cfg *params.ChainConfig) string {
	return fmt.Sprintf("chainId=%v homestead=%v berlin=%v london=%v merge=%v shanghaiT=%v cancunT=%v pragueT=%v osakaT=%v amsterdamT=%v glamsterdamT=%v consensus=%s",
		cfg.ChainID, cfg.HomesteadBlock, cfg.BerlinBlock, cfg.LondonBlock, cfg.MergeNetsplitBlock, cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime, cfg.OsakaTime, cfg.AmsterdamTime, cfg.GlamsterdamTime, string(cfg.Consensus))
}

// readConfig loads the chain config of db's genesis. A failure exits with a
// fixed message: the decode error could quote config content.
func readConfig(tx kv.Tx, which string) *params.ChainConfig {
	g, _ := rawdb.ReadCanonicalHash(tx, 0)
	cfg, err := rawdb.ReadChainConfig(tx, g)
	if err != nil || cfg == nil {
		fmt.Fprintf(os.Stderr, "%s: chain config unreadable\n", which)
		os.Exit(1)
	}
	return cfg
}

// protoState reads the source chain's accounts: its history and changeset
// values are protobuf records whose first byte (field 1 = initialised, 0x08)
// defeats DecodeForStorage's V2/proto auto-detection.
type protoState struct {
	*state.PlainState
	tx     kv.Tx
	blockN uint64
	hist   kv.Cursor
	chg    kv.CursorDupSort
}

func newProtoState(tx kv.Tx, n uint64) *protoState {
	h, _ := tx.Cursor(modules.AccountsHistory)
	c, _ := tx.CursorDupSort(modules.AccountChangeSet)
	return &protoState{PlainState: state.NewPlainState(tx, n), tx: tx, blockN: n, hist: h, chg: c}
}

func (p *protoState) ReadAccountData(a types.Address) (*account.StateAccount, error) {
	enc, err := state.GetAsOf(p.tx, p.hist, p.chg, false, a[:], p.blockN)
	if err != nil {
		return nil, err
	}
	if len(enc) == 0 {
		return nil, nil
	}
	var acc account.StateAccount
	if err := acc.Unmarshal(enc); err != nil {
		return nil, fmt.Errorf("proto account %x: %w", a, err)
	}
	return &acc, nil
}

// run executes block blk's transaction idx on the start-of-block state of stateTx at
// stateBlock, applying the block's earlier transactions first.
func run(label string, cfg *params.ChainConfig, stx kv.Tx, stateBlock uint64, hdr *block.Header, blk *block.Block, idx int, hashTx kv.Tx, proto bool) {
	fmt.Printf("\n===== %s =====\nrules: %s\n", label, ruleSummary(cfg))
	var rd state.StateReader = state.NewPlainState(stx, stateBlock)
	if proto {
		rd = newProtoState(stx, stateBlock)
	}
	ibs := state.New(rd)
	noop := state.NewNoopWriter()
	pbr := rawdb.ParentBeaconRoot(stx, stateBlock)
	_ = internal.ProcessBeaconBlockRootWithWriter(&pbr, cfg, ibs, hdr, noop)
	_ = internal.ProcessPragueBlockStart(cfg, ibs, hdr)
	gp := new(common.GasPool).AddGas(hdr.GasLimit)
	var used uint64
	hashFn := func(m uint64) types.Hash { h, _ := rawdb.ReadCanonicalHash(hashTx, m); return h }
	txs := blk.Transactions()
	for i := 0; i < idx; i++ {
		ibs.Prepare(txs[i].Hash(), blk.Hash(), i)
		if _, _, err := internal.ApplyTransaction(cfg, hashFn, nil, &hdr.Coinbase, gp, ibs, noop, hdr, txs[i], &used, vm2.Config{}); err != nil {
			fmt.Println("preceding tx", i, "error:", err)
		}
	}
	tx := txs[idx]
	from := *tx.From()
	fmt.Printf("tx %x type=%d gasLimit=%d value=%v dataLen=%d to=%v\n", tx.Hash(), tx.Type(), tx.Gas(), tx.Value(), len(tx.Data()), tx.To())
	fmt.Printf("pre-state: sender nonce=%d (tx nonce %d) balance=%v | header: gasLimit=%d baseFee=%v time=%d\n", ibs.GetNonce(from), tx.Nonce(), ibs.GetBalance(from), hdr.GasLimit, hdr.BaseFee, hdr.Time)
	if tx.To() == nil {
		ca := crypto.CreateAddress(from, ibs.GetNonce(from))
		fmt.Printf("created address %s: pre-state nonce=%d codesize=%d balance=%v\n", ca, ibs.GetNonce(ca), ibs.GetCodeSize(ca), ibs.GetBalance(ca))
	} else {
		fmt.Printf("callee %s: codesize=%d nonce=%d balance=%v\n", tx.To(), ibs.GetCodeSize(*tx.To()), ibs.GetNonce(*tx.To()), ibs.GetBalance(*tx.To()))
	}
	rules := cfg.RulesWithTimestamp(hdr.Number.Uint64(), hdr.Time)
	create := tx.To() == nil
	hasValue := !tx.Value().IsZero()
	ig, err := internal.IntrinsicGas(tx.Data(), tx.AccessList(), nil, create, rules.IsHomestead, rules.IsIstanbul, rules.IsShanghai, rules.IsPrague, rules.IsGlamsterdam, hasValue, false)
	fmt.Printf("intrinsic gas = %d (err=%v)\n", ig, err)
	tr := &tracer{on: true}
	ibs.Prepare(tx.Hash(), blk.Hash(), idx)
	rc, _, err := internal.ApplyTransaction(cfg, hashFn, nil, &hdr.Coinbase, gp, ibs, noop, hdr, tx, &used, vm2.Config{Tracer: tr, Debug: true})
	if err != nil {
		fmt.Println("ApplyTransaction error:", err)
		return
	}
	fmt.Printf("RESULT status=%d gasUsed=%d (tx gasLimit %d) logs=%d contractAddr=%x\n", rc.Status, rc.GasUsed, tx.Gas(), len(rc.Logs), rc.ContractAddress[:])
	fmt.Printf("top frame: gasIn=%d used=%d err=%v returnLen=%d returnHead=%x\n", tr.topGas, tr.topUsed, tr.topErr, tr.topOutLen, tr.topOut)
	fmt.Printf("last op: %s\n%s\n", tr.lastOp, tr.faultInfo)
	if len(tr.childCalls) > 0 {
		fmt.Println("child frames:", len(tr.childCalls), "first:", tr.childCalls[0])
	}
	if rules.IsGlamsterdam {
		na := vm2.NewAccountStateGas
		fmt.Printf("EIP-8037 charges: new-account state gas = %d", na)
		if create && tr.topErr == nil {
			words := (uint64(tr.topOutLen) + 31) / 32
			fmt.Printf("; code deposit: hash %d words x %d = %d exec gas + %d bytes x %d = %d state gas", words, params.Keccak256WordGas, words*params.Keccak256WordGas, tr.topOutLen, params.CostPerStateByteEIP8037, uint64(tr.topOutLen)*params.CostPerStateByteEIP8037)
		}
		fmt.Println()
	} else if create && tr.topErr == nil {
		fmt.Printf("legacy code deposit: %d bytes x %d = %d gas\n", tr.topOutLen, params.CreateDataGas, uint64(tr.topOutLen)*params.CreateDataGas)
	}
}

func main() {
	srcP := flag.String("src", "", "source chaindata dir (contains mdbx.dat)")
	dstP := flag.String("dst", "", "target chaindata dir (reflink copy)")
	bn := flag.Uint64("block", 0, "source block")
	idx := flag.Int("idx", 0, "tx index in the block")
	dbn := flag.Uint64("dstblock", 0, "target block holding the tx (found by search when 0)")
	flag.Parse()
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	src, dst := open(*srcP), open(*dstP)
	stx, _ := src.BeginRo(context.Background())
	dtx, _ := dst.BeginRo(context.Background())
	defer stx.Rollback()
	defer dtx.Rollback()
	if err := changeset.RefusePackedStore(stx); err != nil {
		panic(err)
	}
	scfg := readConfig(stx, "source")
	pcfg := readConfig(dtx, "target")
	sh, _ := rawdb.ReadCanonicalHash(stx, *bn)
	sblk := rawdb.ReadBlock(stx, sh, *bn)
	if sblk == nil || *idx < 0 || *idx >= len(sblk.Transactions()) {
		fmt.Fprintf(os.Stderr, "source block %d has no tx index %d\n", *bn, *idx)
		os.Exit(1)
	}
	shdr := sblk.Header().(*block.Header)
	th := sblk.Transactions()[*idx].Hash()

	// A: source rules, source state.
	run("A: SOURCE rules, SOURCE pre-state (should reproduce the source receipt)", scfg, stx, *bn, shdr, sblk, *idx, stx, true)
	srec := rawdb.ReadRawReceipts(stx, *bn)
	if *idx < len(srec) {
		fmt.Printf("stored source receipt: status=%d cumGas=%d logs=%d\n", srec[*idx].Status, srec[*idx].CumulativeGasUsed, len(srec[*idx].Logs))
	}
	// B: P1 rules, source state, source header.
	run("B: PROFILE-1 rules, SOURCE pre-state (isolates the rules)", pcfg, stx, *bn, shdr, sblk, *idx, stx, true)

	// C: P1 rules, target state.
	m := *dbn
	if m == 0 {
		for n := uint64(1); n < 20000000 && m == 0; n++ {
			h, _ := rawdb.ReadCanonicalHash(dtx, n)
			if h == (types.Hash{}) {
				break
			}
			_, _, amt, _ := rawdb.ReadBodyByNumber(dtx, n)
			if amt == 0 {
				continue
			}
			b := rawdb.ReadBlock(dtx, h, n)
			for _, t := range b.Transactions() {
				if t.Hash() == th {
					m = n
				}
			}
		}
	}
	if m == 0 {
		fmt.Println("tx not found in target")
		return
	}
	dh, _ := rawdb.ReadCanonicalHash(dtx, m)
	dblk := rawdb.ReadBlock(dtx, dh, m)
	dhdr := dblk.Header().(*block.Header)
	di := -1
	for i, t := range dblk.Transactions() {
		if t.Hash() == th {
			di = i
		}
	}
	fmt.Printf("\ntarget block %d tx index %d\n", m, di)
	run("C: PROFILE-1 rules, TARGET pre-state and header (what the replay saw)", pcfg, dtx, m, dhdr, dblk, di, dtx, false)
	drec := rawdb.ReadRawReceipts(dtx, m)
	if di < len(drec) {
		fmt.Printf("stored target receipt: status=%d cumGas=%d logs=%d\n", drec[di].Status, drec[di].CumulativeGasUsed, len(drec[di].Logs))
	}
}
