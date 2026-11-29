package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	vm2 "github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// Sample is the self-contained re-execution package written by -prestate.
type Sample struct {
	Format       string                `json:"format"`
	Bucket       string                `json:"bucket,omitempty"`
	Describe     string                `json:"description,omitempty"`
	Note         string                `json:"note"`
	Env          Env                   `json:"env"`
	Config       json.RawMessage       `json:"config"`
	HotstuffNote string                `json:"hotstuffNote,omitempty"`
	Rules        json.RawMessage       `json:"rules"`
	Tx           TxJSON                `json:"tx"`
	Pre          map[string]*AccountJS `json:"pre"`
	Absent       []string              `json:"absent"`
	Expected     Expected              `json:"expected"`
}

type Env struct {
	Block             uint64            `json:"number"`
	TxIndex           int               `json:"txIndex"`
	Timestamp         uint64            `json:"timestamp"`
	Coinbase          string            `json:"coinbase"`
	GasLimit          uint64            `json:"gasLimit"`
	BaseFee           string            `json:"baseFee,omitempty"`
	Difficulty        string            `json:"difficulty"`
	PrevRandao        string            `json:"prevRandao"`
	ParentHash        string            `json:"parentHash"`
	ParentBeaconRoot  string            `json:"parentBeaconRoot,omitempty"`
	ExcessBlobGas     *uint64           `json:"excessBlobGas,omitempty"`
	BlobGasUsed       *uint64           `json:"blobGasUsed,omitempty"`
	SlotNumber        *uint64           `json:"slotNumber,omitempty"`
	ExecRemaining     uint64            `json:"execRemaining"`
	StateRemaining    uint64            `json:"stateRemaining"`
	AmsterdamExecGas  uint64            `json:"blockExecGasBefore"`
	AmsterdamStateGas uint64            `json:"blockStateGasBefore"`
	CumulativeBefore  uint64            `json:"cumulativeGasUsedBefore"`
	BlockHashes       map[string]string `json:"blockHashes,omitempty"`
}

type TxJSON struct {
	Hash   string `json:"hash"`
	Type   uint8  `json:"type"`
	Raw    string `json:"raw"`
	Sender string `json:"sender"`
	To     string `json:"to,omitempty"`
	Gas    uint64 `json:"gas"`
}

type AccountJS struct {
	Balance string            `json:"balance"`
	Nonce   uint64            `json:"nonce"`
	Code    string            `json:"code,omitempty"`
	Storage map[string]string `json:"storage,omitempty"`
}

type LogJS struct {
	Address string   `json:"address"`
	Topics  []string `json:"topics"`
	Data    string   `json:"data"`
}

type PostJS struct {
	Balance string            `json:"balance,omitempty"`
	Nonce   *uint64           `json:"nonce,omitempty"`
	Code    *string           `json:"code,omitempty"`
	Deleted bool              `json:"deleted,omitempty"`
	Storage map[string]string `json:"storage,omitempty"`
}

type Expected struct {
	Status     uint64             `json:"status"`
	GasUsed    uint64             `json:"gasUsed"`
	ReturnData string             `json:"returnData,omitempty"`
	RetNote    string             `json:"returnDataNote,omitempty"`
	Logs       []LogJS            `json:"logs"`
	Post       map[string]*PostJS `json:"post"`
	RecStatus  uint64             `json:"receiptStatus"`
	RecGasUsed uint64             `json:"receiptGasUsed"`
}

func hx(b []byte) string { return "0x" + hex.EncodeToString(b) }
func h32(v *uint256.Int) string {
	b := v.Bytes32()
	return hx(b[:])
}
func fromHex(s string) []byte {
	b, _ := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	return b
}
func parseU256(s string) *uint256.Int {
	return new(uint256.Int).SetBytes(fromHex(s))
}

// ---- in-memory state: reader + writer, optional base reader ----

type memState struct {
	base  state.StateReader
	acc   map[types.Address]*account.StateAccount // nil value: deleted
	stor  map[types.Address]map[types.Hash]uint256.Int
	wiped map[types.Address]bool
	code  map[types.Hash][]byte
}

func newMem(base state.StateReader) *memState {
	return &memState{base: base, acc: map[types.Address]*account.StateAccount{},
		stor: map[types.Address]map[types.Hash]uint256.Int{}, wiped: map[types.Address]bool{}, code: map[types.Hash][]byte{}}
}

func (m *memState) ReadAccountData(a types.Address) (*account.StateAccount, error) {
	if v, ok := m.acc[a]; ok {
		if v == nil {
			return nil, nil
		}
		return v.SelfCopy(), nil
	}
	if m.base != nil {
		return m.base.ReadAccountData(a)
	}
	return nil, nil
}
func (m *memState) ReadAccountStorage(a types.Address, k *types.Hash) ([]byte, error) {
	if s, ok := m.stor[a]; ok {
		if v, ok := s[*k]; ok {
			if v.IsZero() {
				return nil, nil
			}
			return v.Bytes(), nil
		}
	}
	if m.wiped[a] || m.base == nil {
		return nil, nil
	}
	return m.base.ReadAccountStorage(a, k)
}
func (m *memState) ReadAccountCode(a types.Address, h types.Hash) ([]byte, error) {
	if c, ok := m.code[h]; ok {
		return c, nil
	}
	if m.base != nil {
		return m.base.ReadAccountCode(a, h)
	}
	return nil, nil
}
func (m *memState) ReadAccountCodeSize(a types.Address, h types.Hash) (int, error) {
	c, err := m.ReadAccountCode(a, h)
	return len(c), err
}
func (m *memState) UpdateAccountData(a types.Address, _, n *account.StateAccount) error {
	m.acc[a] = n.SelfCopy()
	return nil
}
func (m *memState) UpdateAccountCode(_ types.Address, h types.Hash, c []byte) error {
	m.code[h] = append([]byte(nil), c...)
	return nil
}
func (m *memState) DeleteAccount(a types.Address, _ *account.StateAccount) error {
	m.acc[a] = nil
	m.wiped[a] = true
	delete(m.stor, a)
	return nil
}
func (m *memState) WriteAccountStorage(a types.Address, k types.Hash, _, v uint256.Int) error {
	if m.stor[a] == nil {
		m.stor[a] = map[types.Hash]uint256.Int{}
	}
	m.stor[a][k] = v
	return nil
}
func (m *memState) CreateContract(types.Address) error { return nil }

// ---- recording reader ----

type recReader struct {
	in    state.StateReader
	acc   map[types.Address]*account.StateAccount
	stor  map[types.Address]map[types.Hash]uint256.Int
	code  map[types.Address][]byte
	order []types.Address
}

func newRec(in state.StateReader) *recReader {
	return &recReader{in: in, acc: map[types.Address]*account.StateAccount{},
		stor: map[types.Address]map[types.Hash]uint256.Int{}, code: map[types.Address][]byte{}}
}
func (r *recReader) ReadAccountData(a types.Address) (*account.StateAccount, error) {
	v, err := r.in.ReadAccountData(a)
	if _, seen := r.acc[a]; !seen && err == nil {
		r.acc[a] = v
		r.order = append(r.order, a)
	}
	return v, err
}
func (r *recReader) ReadAccountStorage(a types.Address, k *types.Hash) ([]byte, error) {
	v, err := r.in.ReadAccountStorage(a, k)
	if err == nil {
		if r.stor[a] == nil {
			r.stor[a] = map[types.Hash]uint256.Int{}
		}
		if _, seen := r.stor[a][*k]; !seen {
			var u uint256.Int
			u.SetBytes(v)
			r.stor[a][*k] = u
		}
	}
	return v, err
}
func (r *recReader) ReadAccountCode(a types.Address, h types.Hash) ([]byte, error) {
	c, err := r.in.ReadAccountCode(a, h)
	if err == nil && len(c) > 0 {
		r.code[a] = c
	}
	return c, err
}
func (r *recReader) ReadAccountCodeSize(a types.Address, h types.Hash) (int, error) {
	// make sure the code is captured: a size query depends on the bytes.
	c, err := r.ReadAccountCode(a, h)
	return len(c), err
}

// ---- diff writer (records the tx's net changes) ----

type diffWriter struct {
	acc   map[types.Address]*account.StateAccount
	del   map[types.Address]bool
	code  map[types.Address][]byte
	stor  map[types.Address]map[types.Hash][2]uint256.Int
	wipes []types.Address
}

func newDiff() *diffWriter {
	return &diffWriter{acc: map[types.Address]*account.StateAccount{}, del: map[types.Address]bool{},
		code: map[types.Address][]byte{}, stor: map[types.Address]map[types.Hash][2]uint256.Int{}}
}
func (d *diffWriter) UpdateAccountData(a types.Address, _, n *account.StateAccount) error {
	d.acc[a] = n.SelfCopy()
	delete(d.del, a)
	return nil
}
func (d *diffWriter) UpdateAccountCode(a types.Address, _ types.Hash, c []byte) error {
	d.code[a] = append([]byte(nil), c...)
	return nil
}
func (d *diffWriter) DeleteAccount(a types.Address, _ *account.StateAccount) error {
	d.del[a] = true
	delete(d.acc, a)
	return nil
}
func (d *diffWriter) WriteAccountStorage(a types.Address, k types.Hash, o, v uint256.Int) error {
	if d.stor[a] == nil {
		d.stor[a] = map[types.Hash][2]uint256.Int{}
	}
	if e, ok := d.stor[a][k]; ok {
		o = e[0]
	}
	d.stor[a][k] = [2]uint256.Int{o, v}
	return nil
}
func (d *diffWriter) CreateContract(a types.Address) error {
	d.wipes = append(d.wipes, a)
	return nil
}

func (d *diffWriter) post() map[string]*PostJS {
	out := map[string]*PostJS{}
	get := func(a types.Address) *PostJS {
		k := strings.ToLower(a.String())
		if out[k] == nil {
			out[k] = &PostJS{}
		}
		return out[k]
	}
	for a, v := range d.acc {
		p := get(a)
		p.Balance = h32(&v.Balance)
		n := v.Nonce
		p.Nonce = &n
	}
	for a := range d.del {
		get(a).Deleted = true
	}
	for a, c := range d.code {
		s := hx(c)
		get(a).Code = &s
	}
	for a, m := range d.stor {
		for k, e := range m {
			if e[0].Eq(&e[1]) {
				continue
			}
			p := get(a)
			if p.Storage == nil {
				p.Storage = map[string]string{}
			}
			p.Storage[hx(k[:])] = h32(&e[1])
		}
	}
	for k, p := range out {
		if p.Balance == "" && p.Nonce == nil && p.Code == nil && !p.Deleted && len(p.Storage) == 0 {
			delete(out, k)
		}
	}
	return out
}

func lower(a types.Address) string { return strings.ToLower(a.String()) }

// capture builds the sample for (block n, tx index idx) of the database view.
func capture(tx kv.Tx, cfg *params.ChainConfig, n uint64, idx int, genesisCfg, hotstuffFrom string) (*Sample, error) {
	blk, err := rawdb.ReadBlockByNumber(tx, n)
	if err != nil || blk == nil {
		return nil, fmt.Errorf("no block %d: %v", n, err)
	}
	hdr := rawdb.ReadHeaderByNumber(tx, n)
	recs := rawdb.ReadRawReceipts(tx, n)
	if idx >= len(blk.Transactions()) || idx >= len(recs) {
		return nil, fmt.Errorf("tx index %d out of range", idx)
	}
	hashes := map[uint64]types.Hash{}
	hashFn := func(m uint64) types.Hash {
		h, _ := rawdb.ReadCanonicalHash(tx, m)
		hashes[m] = h
		return h
	}
	mem := newMem(state.NewPlainState(tx, n))
	ibs := state.New(mem)
	pbr := rawdb.ParentBeaconRoot(tx, n)
	if err := internal.ProcessBeaconBlockRootWithWriter(&pbr, cfg, ibs, hdr, mem); err != nil {
		return nil, fmt.Errorf("beacon root: %w", err)
	}
	// ProcessPragueBlockStart finalizes through a no-op writer; replicate its
	// effect into mem by finalizing the remaining dirty state ourselves.
	if err := internal.ProcessPragueBlockStartWithWriter(cfg, ibs, hdr, mem); err != nil {
		return nil, fmt.Errorf("prague start: %w", err)
	}
	gp := new(common.GasPool).AddGas(hdr.GasLimit)
	var used uint64
	txs := blk.Transactions()
	for i := 0; i < idx; i++ {
		ibs.Prepare(txs[i].Hash(), blk.Hash(), i)
		rc, _, err := internal.ApplyTransaction(cfg, hashFn, nil, &hdr.Coinbase, gp, ibs, mem, hdr, txs[i], &used, vm2.Config{})
		if err != nil {
			return nil, fmt.Errorf("earlier tx %d: %w", i, err)
		}
		if rc.Status != recs[i].Status || rc.GasUsed != recs[i].GasUsed {
			return nil, fmt.Errorf("earlier tx %d does not reproduce its receipt", i)
		}
	}
	hashes = map[uint64]types.Hash{}
	t := txs[idx]
	execB, stateB := gp.AmsterdamCounters()
	usedB := used

	rec := newRec(mem)
	ibs2 := state.New(rec)
	dw := newDiff()
	ibs2.Prepare(t.Hash(), blk.Hash(), idx)
	rc, ret, err := internal.ApplyTransaction(cfg, hashFn, nil, &hdr.Coinbase, gp, ibs2, dw, hdr, t, &used, vm2.Config{})
	if err != nil {
		return nil, fmt.Errorf("target tx: %w", err)
	}
	if rc.Status != recs[idx].Status || rc.GasUsed != recs[idx].GasUsed {
		return nil, fmt.Errorf("target tx does not reproduce receipt: got st=%d gas=%d rec st=%d gas=%d", rc.Status, rc.GasUsed, recs[idx].Status, recs[idx].GasUsed)
	}

	// pre-state: every account / slot / code the tx read, plus the sender,
	// recipient, coinbase and the post-diff accounts.
	extra := []types.Address{hdr.Coinbase}
	if f := t.From(); f != nil {
		extra = append(extra, *f)
	}
	if to := t.To(); to != nil {
		extra = append(extra, *to)
	}
	for a := range dw.acc {
		extra = append(extra, a)
	}
	for a := range dw.del {
		extra = append(extra, a)
	}
	for _, a := range extra {
		if _, ok := rec.acc[a]; !ok {
			v, _ := mem.ReadAccountData(a)
			rec.acc[a] = v
		}
	}
	for a, m := range dw.stor {
		for k := range m {
			kk := k
			if _, ok := rec.stor[a][kk]; !ok {
				v, _ := mem.ReadAccountStorage(a, &kk)
				if rec.stor[a] == nil {
					rec.stor[a] = map[types.Hash]uint256.Int{}
				}
				var u uint256.Int
				u.SetBytes(v)
				rec.stor[a][kk] = u
			}
		}
	}
	s := &Sample{Format: "n42-status0-sample/1", Pre: map[string]*AccountJS{}}
	absent := []string{}
	for a, v := range rec.acc {
		if v == nil {
			absent = append(absent, lower(a))
			continue
		}
		aj := &AccountJS{Balance: h32(&v.Balance), Nonce: v.Nonce}
		if !v.IsEmptyCodeHash() {
			c := rec.code[a]
			if c == nil {
				c, _ = mem.ReadAccountCode(a, v.CodeHash)
			}
			if got := crypto.Keccak256Hash(c); got != v.CodeHash {
				return nil, fmt.Errorf("code of %s: hash mismatch (got %s want %s)", a, got, v.CodeHash)
			}
			aj.Code = hx(c)
		}
		s.Pre[lower(a)] = aj
	}
	for a, m := range rec.stor {
		aj := s.Pre[lower(a)]
		if aj == nil {
			// storage read on an account that does not exist: all zero, skip
			continue
		}
		for k, v := range m {
			if v.IsZero() {
				continue
			}
			if aj.Storage == nil {
				aj.Storage = map[string]string{}
			}
			aj.Storage[hx(k[:])] = h32(&v)
		}
	}
	sort.Strings(absent)
	s.Absent = absent

	enc, err := t.EthEncoded()
	if err != nil {
		return nil, err
	}
	s.Tx = TxJSON{Hash: t.Hash().Hex(), Type: t.Type(), Raw: hx(enc), Gas: t.Gas()}
	if f := t.From(); f != nil {
		s.Tx.Sender = lower(*f)
	}
	if to := t.To(); to != nil {
		s.Tx.To = lower(*to)
	}
	e := Env{Block: n, TxIndex: idx, Timestamp: hdr.Time, Coinbase: lower(hdr.Coinbase), GasLimit: hdr.GasLimit,
		Difficulty: "0x0", PrevRandao: hdr.MixDigest.Hex(), ParentHash: hdr.ParentHash.Hex(),
		ExcessBlobGas: hdr.ExcessBlobGas, BlobGasUsed: hdr.BlobGasUsed, SlotNumber: hdr.SlotNumber,
		ExecRemaining: hdr.GasLimit - execB, StateRemaining: hdr.GasLimit - stateB, AmsterdamExecGas: execB, AmsterdamStateGas: stateB, CumulativeBefore: usedB}
	if hdr.Difficulty != nil {
		e.Difficulty = h32(hdr.Difficulty)
	}
	if hdr.BaseFee != nil {
		e.BaseFee = h32(hdr.BaseFee)
	}
	if hdr.ParentBeaconRoot != nil {
		e.ParentBeaconRoot = hdr.ParentBeaconRoot.Hex()
	} else if pbr != (types.Hash{}) {
		e.ParentBeaconRoot = pbr.Hex()
	}
	if len(hashes) > 0 {
		e.BlockHashes = map[string]string{}
		for m, h := range hashes {
			e.BlockHashes[fmt.Sprint(m)] = h.Hex()
		}
	}
	s.Env = e
	if genesisCfg != "" {
		gc, err := genesisConfigJSON(genesisCfg, hotstuffFrom)
		if err != nil {
			return nil, err
		}
		s.Config = gc
	} else {
		s.Config, _ = json.Marshal(cfg)
	}
	s.Rules, _ = json.Marshal(cfg.RulesWithTimestamp(n, hdr.Time))
	var logs []LogJS
	for _, l := range rc.Logs {
		lj := LogJS{Address: lower(l.Address), Data: hx(l.Data), Topics: []string{}}
		for _, tp := range l.Topics {
			lj.Topics = append(lj.Topics, tp.Hex())
		}
		logs = append(logs, lj)
	}
	if logs == nil {
		logs = []LogJS{}
	}
	s.Expected = Expected{Status: rc.Status, GasUsed: rc.GasUsed, Logs: logs, Post: dw.post(),
		RecStatus: recs[idx].Status, RecGasUsed: recs[idx].GasUsed}
	if rc.Status == 1 {
		s.Expected.ReturnData = hx(ret)
	} else {
		s.Expected.RetNote = "returnData omitted on failure: not consensus-relevant (gov5 reports the unstored runtime code after a code-deposit OOG; the spec output of an exceptional halt is empty)"
	}
	if hotstuffFrom != "" {
		s.HotstuffNote = "hotstuff is the public V10 standard test set, not the replay chain's; it does not affect EVM execution of these samples"
	}
	s.Note = "pre = state immediately before the tx (after the block's earlier txs and system calls); " +
		"accounts in `absent` were read and do not exist; storage slots not listed read as zero"
	return s, nil
}

// verifySample re-executes the sample from the JSON content alone.
func verifySample(raw []byte) (string, error) {
	var s Sample
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	var cfg params.ChainConfig
	if err := json.Unmarshal(s.Config, &cfg); err != nil {
		return "", fmt.Errorf("config: %w", err)
	}
	params.NormalizeConsensus(&cfg)
	var haveRules bytes.Buffer
	_ = json.Compact(&haveRules, s.Rules)
	if wantRules, err := json.Marshal(cfg.RulesWithTimestamp(s.Env.Block, s.Env.Timestamp)); err != nil || !bytes.Equal(wantRules, haveRules.Bytes()) {
		return string(wantRules) + "\n" + string(s.Rules), fmt.Errorf("config does not reproduce the sample's rules")
	}
	m := newMem(nil)
	for ak, aj := range s.Pre {
		var a types.Address
		copy(a[:], fromHex(ak))
		acc := account.NewAccount()
		acc.Initialised = true
		acc.Balance = *parseU256(aj.Balance)
		acc.Nonce = aj.Nonce
		if aj.Code != "" {
			c := fromHex(aj.Code)
			acc.CodeHash = crypto.Keccak256Hash(c)
			m.code[acc.CodeHash] = c
		}
		m.acc[a] = &acc
		for sk, sv := range aj.Storage {
			var k types.Hash
			copy(k[:], fromHex(sk))
			if m.stor[a] == nil {
				m.stor[a] = map[types.Hash]uint256.Int{}
			}
			m.stor[a][k] = *parseU256(sv)
		}
	}
	t, err := transaction.DecodeEthereumTransaction(fromHex(s.Tx.Raw))
	if err != nil {
		return "", fmt.Errorf("tx decode: %w", err)
	}
	if t.Hash().Hex() != s.Tx.Hash {
		return "", fmt.Errorf("tx hash mismatch %s", t.Hash().Hex())
	}
	e := s.Env
	hdr := &block.Header{Number: uint256.NewInt(e.Block), Time: e.Timestamp, GasLimit: e.GasLimit,
		Difficulty: parseU256(e.Difficulty), ExcessBlobGas: e.ExcessBlobGas, BlobGasUsed: e.BlobGasUsed, SlotNumber: e.SlotNumber}
	copy(hdr.Coinbase[:], fromHex(e.Coinbase))
	copy(hdr.MixDigest[:], fromHex(e.PrevRandao))
	copy(hdr.ParentHash[:], fromHex(e.ParentHash))
	if e.BaseFee != "" {
		hdr.BaseFee = parseU256(e.BaseFee)
	}
	if e.ParentBeaconRoot != "" {
		var h types.Hash
		copy(h[:], fromHex(e.ParentBeaconRoot))
		hdr.ParentBeaconRoot = &h
	}
	hashFn := func(n uint64) types.Hash {
		var h types.Hash
		if v, ok := e.BlockHashes[fmt.Sprint(n)]; ok {
			copy(h[:], fromHex(v))
		}
		return h
	}
	rules := cfg.RulesWithTimestamp(e.Block, e.Timestamp)
	if e.ExecRemaining != e.GasLimit-e.AmsterdamExecGas || e.StateRemaining != e.GasLimit-e.AmsterdamStateGas {
		return "", fmt.Errorf("execRemaining/stateRemaining inconsistent with the before-meters")
	}
	gp := common.NewGasPool(e.GasLimit)
	if rules.IsGlamsterdam {
		if err := gp.ChargeGasAmsterdam(e.AmsterdamExecGas, e.AmsterdamStateGas); err != nil {
			return "", err
		}
	} else if err := gp.SubGas(e.GasLimit - e.ExecRemaining); err != nil {
		return "", err
	}
	used := e.CumulativeBefore
	ibs := state.New(m)
	dw := newDiff()
	ibs.Prepare(t.Hash(), types.Hash{}, e.TxIndex)
	rc, ret, err := internal.ApplyTransaction(&cfg, hashFn, nil, &hdr.Coinbase, gp, ibs, dw, hdr, t, &used, vm2.Config{})
	if err != nil {
		return "", fmt.Errorf("apply: %w", err)
	}
	var problems []string
	if rc.Status != s.Expected.Status {
		problems = append(problems, fmt.Sprintf("status %d != %d", rc.Status, s.Expected.Status))
	}
	if rc.GasUsed != s.Expected.GasUsed {
		problems = append(problems, fmt.Sprintf("gasUsed %d != %d", rc.GasUsed, s.Expected.GasUsed))
	}
	if s.Expected.ReturnData != "" && hx(ret) != s.Expected.ReturnData {
		problems = append(problems, "returnData differs")
	}
	gotLogs, _ := json.Marshal(func() []LogJS {
		out := []LogJS{}
		for _, l := range rc.Logs {
			lj := LogJS{Address: lower(l.Address), Data: hx(l.Data), Topics: []string{}}
			for _, tp := range l.Topics {
				lj.Topics = append(lj.Topics, tp.Hex())
			}
			out = append(out, lj)
		}
		return out
	}())
	wantLogs, _ := json.Marshal(s.Expected.Logs)
	if !bytes.Equal(gotLogs, wantLogs) {
		problems = append(problems, "logs differ")
	}
	gotPost, _ := json.Marshal(dw.post())
	wantPost, _ := json.Marshal(s.Expected.Post)
	if !bytes.Equal(gotPost, wantPost) {
		problems = append(problems, "post-state diff differs")
	}
	msg := fmt.Sprintf("status=%d gasUsed=%d (expected %d/%d) logs=%d post-accounts=%d", rc.Status, rc.GasUsed,
		s.Expected.Status, s.Expected.GasUsed, len(rc.Logs), len(dw.post()))
	if len(problems) > 0 {
		return msg, fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return msg, nil
}

func writeSample(path string, s *Sample) ([]byte, error) {
	b, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return nil, err
	}
	return b, os.WriteFile(path, b, 0o644)
}

var _ = big.NewInt

// genesisConfigJSON returns the `config` object of a Profile-1 genesis file
// (same keys and notation) without the hotstuff section: the consensus engine
// parameters (validator keys, committee seed) play no role in executing a tx.
func genesisConfigJSON(path, hotstuffFrom string) (json.RawMessage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var g struct {
		Config map[string]json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(raw, &g); err != nil || g.Config == nil {
		return nil, fmt.Errorf("genesis config: %v", err)
	}
	delete(g.Config, "hotstuff")
	if hotstuffFrom != "" {
		hraw, err := os.ReadFile(hotstuffFrom)
		if err != nil {
			return nil, err
		}
		var h struct {
			Config map[string]json.RawMessage `json:"config"`
		}
		if err := json.Unmarshal(hraw, &h); err != nil || h.Config["hotstuff"] == nil {
			return nil, fmt.Errorf("hotstuff source: %v", err)
		}
		g.Config["hotstuff"] = h.Config["hotstuff"]
	}
	return json.Marshal(g.Config)
}
