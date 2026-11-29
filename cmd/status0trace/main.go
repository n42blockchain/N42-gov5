// Command status0trace re-executes status-0 transactions of a replay target
// against the target's own historical state and prints a frame-level trace
// summary (read-only on the database).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

type frame struct {
	Depth  int    `json:"d"`
	Op     string `json:"op"`
	To     string `json:"to"`
	Sel    string `json:"sel,omitempty"`
	GasIn  uint64 `json:"gasIn"`
	Err    string `json:"err,omitempty"`
	Used   uint64 `json:"used"`
	Out    string `json:"out,omitempty"`
	LastOp string `json:"lastOp,omitempty"`
}

type tracer struct {
	on     bool
	frames []frame
	stack  []int // indices into frames
	last   map[int]string
	nops   map[string]int
	sstore []string
	rets   []string
}

func (t *tracer) reset() {
	t.frames, t.stack, t.last = nil, nil, map[int]string{}
	t.nops = map[string]int{}
	t.sstore, t.rets = nil, nil
}
func (t *tracer) CaptureTxStart(uint64) {}
func (t *tracer) CaptureTxEnd(uint64)   {}
func (t *tracer) push(op string, to types.Address, in []byte, gas uint64) {
	if !t.on {
		return
	}
	f := frame{Depth: len(t.stack), Op: op, To: to.String(), GasIn: gas}
	if len(in) >= 4 {
		f.Sel = fmt.Sprintf("%x", in[:4])
	}
	t.frames = append(t.frames, f)
	t.stack = append(t.stack, len(t.frames)-1)
}
func (t *tracer) pop(out []byte, used uint64, err error) {
	if !t.on || len(t.stack) == 0 {
		return
	}
	i := t.stack[len(t.stack)-1]
	d := len(t.stack) - 1
	t.stack = t.stack[:len(t.stack)-1]
	f := &t.frames[i]
	f.Used = used
	if err != nil {
		f.Err = err.Error()
		f.LastOp = t.last[d]
	}
	if len(out) > 0 {
		n := len(out)
		if n > 100 {
			n = 100
		}
		f.Out = fmt.Sprintf("%x", out[:n])
	}
}
func (t *tracer) CaptureStart(env vm2.VMInterface, from types.Address, to types.Address, create bool, input []byte, gas uint64, value *uint256.Int) {
	op := "CALL"
	if create {
		op = "CREATE"
	}
	t.push("TX/"+op, to, input, gas)
}
func (t *tracer) CaptureEnd(output []byte, usedGas uint64, err error) { t.pop(output, usedGas, err) }
func (t *tracer) CaptureEnter(typ vm2.OpCode, from types.Address, to types.Address, input []byte, gas uint64, value *uint256.Int) {
	t.push(typ.String(), to, input, gas)
}
func (t *tracer) CaptureExit(output []byte, usedGas uint64, err error) { t.pop(output, usedGas, err) }
func (t *tracer) CaptureState(pc uint64, op vm2.OpCode, gas, cost uint64, scope *vm2.ScopeContext, rData []byte, depth int, err error) {
	if !t.on {
		return
	}
	d := len(t.stack) - 1
	t.last[d] = fmt.Sprintf("pc=%d %s gas=%d cost=%d", pc, op.String(), gas, cost)
	t.nops[op.String()]++
	switch op {
	case vm2.SSTORE:
		t.sstore = append(t.sstore, fmt.Sprintf("d%d:%d", d, cost))
	case vm2.RETURN:
		if scope != nil && scope.Stack != nil && scope.Stack.Len() >= 2 {
			t.rets = append(t.rets, fmt.Sprintf("d%d:size=%d,gas=%d", d, scope.Stack.Back(1).Uint64(), gas))
		}
	}
}
func (t *tracer) CaptureFault(pc uint64, op vm2.OpCode, gas, cost uint64, scope *vm2.ScopeContext, depth int, err error) {
	if !t.on {
		return
	}
	d := len(t.stack) - 1
	t.last[d] = fmt.Sprintf("FAULT pc=%d %s gas=%d cost=%d err=%v", pc, op.String(), gas, cost, err)
}

type result struct {
	Block   uint64         `json:"block"`
	Idx     int            `json:"idx"`
	Hash    string         `json:"hash"`
	Status  uint64         `json:"status"`
	GasUsed uint64         `json:"gasUsed"`
	WantGas uint64         `json:"recGasUsed"`
	Match   bool           `json:"matchRec"`
	Frames  []frame        `json:"frames"`
	Ops     map[string]int `json:"ops,omitempty"`
	SStore  []string       `json:"sstore,omitempty"`
	Rets    []string       `json:"rets,omitempty"`
}

func main() {
	target := flag.String("target", "", "")
	list := flag.String("list", "", "TSV from status0scan (block, idx first columns)")
	fidelity := flag.Int("fidelity", 0, "also re-execute N random successful txs per listed block and compare receipts")
	noAms := flag.Bool("pre-amsterdam", false, "counterfactual: disable Amsterdam rules")
	noOsaka := flag.Bool("pre-osaka", false, "counterfactual: disable Osaka and Amsterdam rules")
	level := flag.Int("level", -1, "fork ladder: 0 London, 1 +Shanghai, 2 +Cancun, 3 +Prague, 4 +Osaka, 5 +Amsterdam")
	prestate := flag.String("prestate", "", "write a self-contained re-execution sample for the first (block, idx) of -list to this JSON file, then verify it from the file alone")
	genesisCfg := flag.String("genesis-config", "", "with -prestate: emit `config` as the config object of this Profile-1 genesis file (hotstuff section dropped)")
	hotstuffFrom := flag.String("hotstuff-from", "", "with -genesis-config: genesis file whose config.hotstuff replaces the target's (public test set)")
	bucket := flag.String("bucket", "", "with -prestate: bucket label stored in the sample")
	describe := flag.String("describe", "", "with -prestate: description stored in the sample")
	verify := flag.String("verify", "", "re-execute a sample JSON from its content alone (no database) and compare")
	flag.Parse()
	if *verify != "" {
		raw, err := os.ReadFile(*verify)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		msg, err := verifySample(raw)
		if err != nil {
			fmt.Println("VERIFY FAIL:", msg, "|", err)
			os.Exit(2)
		}
		fmt.Println("VERIFY OK:", msg)
		return
	}
	if os.Getenv("S0_DB_ONLYCFG") != "" {
		dumpCfg(*target)
		return
	}
	_ = fidelity
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log.New()).Path(*target + "/chaindata").Label(kv.ChainDB).
		MapSize(2 * datasize.TB).Readonly().Accede().Open(context.Background())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer db.Close()

	type key struct {
		blk uint64
		idx int
	}
	var order []key
	want := map[uint64]map[int]bool{}
	f, _ := os.Open(*list)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), "\t")
		b, _ := strconv.ParseUint(p[0], 10, 64)
		i, _ := strconv.Atoi(p[1])
		if want[b] == nil {
			want[b] = map[int]bool{}
		}
		want[b][i] = true
		order = append(order, key{b, i})
	}
	var blocks []uint64
	seen := map[uint64]bool{}
	for _, k := range order {
		if !seen[k.blk] {
			seen[k.blk] = true
			blocks = append(blocks, k.blk)
		}
	}
	enc := json.NewEncoder(os.Stdout)
	_ = db.View(context.Background(), func(tx kv.Tx) error {
		gh, _ := rawdb.ReadCanonicalHash(tx, 0)
		cfg, err := rawdb.ReadChainConfig(tx, gh)
		if err != nil {
			fmt.Fprintln(os.Stderr, "chain config:", err)
			os.Exit(1)
		}
		if *noAms {
			cfg.AmsterdamTime = nil
			cfg.GlamsterdamTime = nil
		}
		if *level >= 0 {
			zero := func() *big.Int { return big.NewInt(0) }
			cfg.ShanghaiTime, cfg.CancunTime, cfg.PragueTime, cfg.OsakaTime = nil, nil, nil, nil
			cfg.GlamsterdamTime, cfg.AmsterdamTime = nil, nil
			if *level >= 1 {
				cfg.ShanghaiTime = zero()
			}
			if *level >= 2 {
				cfg.CancunTime = zero()
			}
			if *level >= 3 {
				cfg.PragueTime = zero()
			}
			if *level >= 4 {
				cfg.OsakaTime = zero()
			}
			if *level >= 5 {
				cfg.GlamsterdamTime, cfg.AmsterdamTime = zero(), zero()
			}
		}
		if *noOsaka {
			cfg.AmsterdamTime, cfg.GlamsterdamTime, cfg.OsakaTime = nil, nil, nil
		}
		if j, err := json.Marshal(cfg); err == nil {
			fmt.Fprintln(os.Stderr, "CONFIG", string(j))
		}
		if *prestate != "" {
			k := order[0]
			smp, err := capture(tx, cfg, k.blk, k.idx, *genesisCfg, *hotstuffFrom)
			if err != nil {
				fmt.Fprintln(os.Stderr, "capture:", err)
				os.Exit(1)
			}
			smp.Bucket, smp.Describe = *bucket, *describe
			raw, err := writeSample(*prestate, smp)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			msg, err := verifySample(raw)
			if err != nil {
				fmt.Println("SELF-CONSISTENCY FAIL:", msg, "|", err)
				os.Exit(2)
			}
			fmt.Println("SELF-CONSISTENCY OK:", msg)
			return nil
		}
		for _, n := range blocks {
			blk, err := rawdb.ReadBlockByNumber(tx, n)
			if err != nil || blk == nil {
				fmt.Fprintln(os.Stderr, "no block", n)
				continue
			}
			hdr := rawdb.ReadHeaderByNumber(tx, n)
			recs := rawdb.ReadRawReceipts(tx, n)
			ibs := state.New(state.NewPlainState(tx, n))
			rules := cfg.RulesWithTimestamp(n, hdr.Time)
			pbr := rawdb.ParentBeaconRoot(tx, n)
			noop := state.NewNoopWriter()
			if err := internal.ProcessBeaconBlockRootWithWriter(&pbr, cfg, ibs, hdr, noop); err != nil {
				fmt.Fprintln(os.Stderr, "beacon root", n, err)
			}
			if err := internal.ProcessPragueBlockStart(cfg, ibs, hdr); err != nil {
				fmt.Fprintln(os.Stderr, "prague start", n, err)
			}
			_ = rules
			gp := new(common.GasPool).AddGas(hdr.GasLimit)
			var used uint64
			hashFn := func(m uint64) types.Hash { h, _ := rawdb.ReadCanonicalHash(tx, m); return h }
			tr := &tracer{}
			for i, t := range blk.Transactions() {
				if i >= len(recs) {
					break
				}
				tr.reset()
				tr.on = want[n][i]
				cfgv := vm2.Config{}
				if tr.on {
					cfgv.Tracer = tr
					cfgv.Debug = true
				}
				if tr.on && t.To() == nil && os.Getenv("S0_PROBE") != "" {
					if fp := t.From(); fp != nil {
						ca := crypto.CreateAddress(*fp, ibs.GetNonce(*fp))
						fmt.Fprintf(os.Stderr, "PROBE block %d idx %d create addr %s nonce=%d codesize=%d balance=%s storage=%v\n", n, i, ca, ibs.GetNonce(ca), ibs.GetCodeSize(ca), ibs.GetBalance(ca), ibs.HasNonEmptyStorage(ca))
					}
				}
				ibs.Prepare(t.Hash(), blk.Hash(), i)
				rc, _, err := internal.ApplyTransaction(cfg, hashFn, nil, &hdr.Coinbase, gp, ibs, noop, hdr, t, &used, cfgv)
				if err != nil {
					fmt.Fprintln(os.Stderr, "apply", n, i, err)
					break
				}
				if tr.on {
					enc.Encode(result{Block: n, Idx: i, Hash: t.Hash().Hex(), Status: rc.Status, GasUsed: rc.GasUsed,
						WantGas: recs[i].GasUsed, Match: rc.Status == recs[i].Status && rc.GasUsed == recs[i].GasUsed,
						Frames: tr.frames, Ops: tr.nops, SStore: tr.sstore, Rets: tr.rets})
				} else if rc.Status != recs[i].Status || rc.GasUsed != recs[i].GasUsed {
					fmt.Fprintf(os.Stderr, "FIDELITY mismatch block %d idx %d: got st=%d gas=%d rec st=%d gas=%d\n", n, i, rc.Status, rc.GasUsed, recs[i].Status, recs[i].GasUsed)
				}
			}
		}
		return nil
	})
	_ = params.ChainConfig{}
}

func dumpCfg(path string) {
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log.New()).Path(path + "/chaindata").Label(kv.ChainDB).
		MapSize(2 * datasize.TB).Readonly().Accede().Open(context.Background())
	if err != nil {
		fmt.Println(err)
		return
	}
	defer db.Close()
	_ = db.View(context.Background(), func(tx kv.Tx) error {
		gh, _ := rawdb.ReadCanonicalHash(tx, 0)
		cfg, err := rawdb.ReadChainConfig(tx, gh)
		if err != nil {
			fmt.Println("cfg err", err)
			return nil
		}
		j, _ := json.Marshal(cfg)
		fmt.Println(string(j))
		return nil
	})
}
