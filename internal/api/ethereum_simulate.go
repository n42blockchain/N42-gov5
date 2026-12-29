// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// eth_simulateV1 as the Ethereum execution API defines it: whole blocks on top
// of a stored one, with their state roots. Nothing is stored.

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/account"
	avmtypes "github.com/n42blockchain/N42/common/avmtypes"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/internal/vm"
	"github.com/n42blockchain/N42/internal/vm/evmtypes"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

const (
	simulateSlotTime = 12
	// simulateRootWindow is how far below the head the base block may be: the
	// state trie is taken back block by block.
	simulateRootWindow = 128

	simNonceTooLow       = -38010
	simNonceTooHigh      = -38011
	simFeeCapTooLow      = -38012
	simIntrinsicGas      = -38013
	simInsufficientFunds = -38014
	simBlockGasLimit     = -38015
	simBlockNumber       = -38020
	simBlockTime         = -38021
	simSenderNotEOA      = -38024
	simInitCodeSize      = -38025
	simTooManyBlocks     = -38026
	simVMError           = -32015
)

var (
	// simTransferTopic is the ERC-20 Transfer event.
	simTransferTopic = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))
	// simTransferAddress emits the logs that traceTransfers adds.
	simTransferAddress = types.HexToAddress("0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")
)

type simRPCError struct {
	msg  string
	code int
}

func (e *simRPCError) Error() string  { return e.msg }
func (e *simRPCError) ErrorCode() int { return e.code }

func simErrorf(code int, format string, args ...interface{}) error {
	return &simRPCError{fmt.Sprintf(format, args...), code}
}

// EthereumSimulateAPI serves eth_simulateV1 on an Ethereum chain.
type EthereumSimulateAPI struct {
	api  *API
	head func(kv.Tx) uint64
}

// NewEthereumSimulateAPI returns the service; head reads the number of the block
// whose state a transaction holds.
func NewEthereumSimulateAPI(api *API, head func(kv.Tx) uint64) *EthereumSimulateAPI {
	return &EthereumSimulateAPI{api, head}
}

// SimulateArgs is the request of eth_simulateV1.
type SimulateArgs struct {
	BlockStateCalls        []SimulateBlock `json:"blockStateCalls"`
	TraceTransfers         bool            `json:"traceTransfers"`
	Validation             bool            `json:"validation"`
	ReturnFullTransactions bool            `json:"returnFullTransactions"`
}

// SimulateBlock is one block to simulate.
type SimulateBlock struct {
	BlockOverrides simBlockOverrides                    `json:"blockOverrides"`
	StateOverrides map[types.Address]simAccountOverride `json:"stateOverrides"`
	Calls          []TransactionArgs                    `json:"calls"`
}

type simBlockFields struct {
	Number        *hexutil.Uint64 `json:"number"`
	Difficulty    *hexutil.Big    `json:"difficulty"`
	Time          *hexutil.Uint64 `json:"time"`
	GasLimit      *hexutil.Uint64 `json:"gasLimit"`
	FeeRecipient  *types.Address  `json:"feeRecipient"`
	PrevRandao    *types.Hash     `json:"prevRandao"`
	BaseFeePerGas *hexutil.Big    `json:"baseFeePerGas"`
	BlobBaseFee   *hexutil.Big    `json:"blobBaseFee"`
	BeaconRoot    *types.Hash     `json:"beaconRoot"`
	Withdrawals   []*Withdrawal   `json:"withdrawals"`
}

type simBlockOverrides struct{ simBlockFields }

type simAccountFields struct {
	Nonce            *hexutil.Uint64           `json:"nonce"`
	Code             *hexutil.Bytes            `json:"code"`
	Balance          *hexutil.Big              `json:"balance"`
	State            map[types.Hash]types.Hash `json:"state"`
	StateDiff        map[types.Hash]types.Hash `json:"stateDiff"`
	MovePrecompileTo *types.Address            `json:"movePrecompileToAddress"`
}

type simAccountOverride struct{ simAccountFields }

// decodeKnown refuses a key that v does not have.
func decodeKnown(data []byte, v interface{}, what string) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

func (o *simBlockOverrides) UnmarshalJSON(data []byte) error {
	return decodeKnown(data, &o.simBlockFields, "block override")
}

func (o *simAccountOverride) UnmarshalJSON(data []byte) error {
	if err := decodeKnown(data, &o.simAccountFields, "state override"); err != nil {
		return err
	}
	if o.State != nil && o.StateDiff != nil {
		return errors.New("state override: account has both 'state' and 'stateDiff'")
	}
	return nil
}

// simState is the state of the simulated blocks: the changes so far on top of
// the base block's state. It is the state reader of the next block.
type simState struct {
	overlaySnapshotStateReader
	wiped map[types.Address]struct{} // accounts whose slots of the base state are gone
}

func (s *simState) ReadAccountStorage(address types.Address, key *types.Hash) ([]byte, error) {
	if _, gone := s.wiped[address]; gone {
		return append([]byte(nil), s.state.storage[address][*key]...), nil
	}
	return s.overlaySnapshotStateReader.ReadAccountStorage(address, key)
}

func (s *simState) wipe(addr types.Address) {
	s.wiped[addr] = struct{}{}
	delete(s.state.storage, addr)
}

func (s *simState) setSlot(addr types.Address, slot types.Hash, value []byte) {
	if s.state.storage[addr] == nil {
		s.state.storage[addr] = make(map[types.Hash][]byte)
	}
	s.state.storage[addr][slot] = value
}

// take adds the changes of a finished block.
func (s *simState) take(ibs *state.IntraBlockState) {
	accounts, storage := ibs.DirtyAccountData()
	for addr, data := range accounts {
		s.state.accounts[addr] = data
		if data == nil {
			s.wipe(addr)
		}
	}
	for addr, slots := range storage {
		for slot, value := range slots {
			s.setSlot(addr, slot, value)
		}
	}
	for h, code := range ibs.CodeHashes() {
		s.state.codes[h] = code
	}
}

// override changes accounts before a block runs, precompiles included.
func (s *simState) override(accounts map[types.Address]simAccountOverride, precompiles simPrecompiles) error {
	addrs := make([]types.Address, 0, len(accounts))
	for addr := range accounts {
		addrs = append(addrs, addr)
	}
	sort.Slice(addrs, func(i, j int) bool { return bytes.Compare(addrs[i][:], addrs[j][:]) < 0 })

	moved := make(map[types.Address]vm.PrecompiledContract)
	for _, addr := range addrs {
		to := accounts[addr].MovePrecompileTo
		if to == nil {
			continue
		}
		p, ok := precompiles[addr]
		if !ok {
			return fmt.Errorf("account %s is not a precompile", addr.Hex())
		}
		if _, ok := accounts[*to]; ok {
			return fmt.Errorf("account %s is already overridden", to.Hex())
		}
		moved[*to] = p
	}
	for _, addr := range addrs {
		o := accounts[addr]
		if o.MovePrecompileTo != nil || o.Code != nil {
			delete(precompiles, addr)
		}
		acc, err := s.ReadAccountData(addr)
		if err != nil {
			return err
		}
		if acc == nil {
			fresh := account.NewAccount()
			acc = &fresh
		}
		if o.Nonce != nil {
			acc.Nonce = uint64(*o.Nonce)
		}
		if o.Balance != nil {
			balance, err := uint256FromBig(o.Balance.ToInt())
			if err != nil {
				return &engineInvalidParamsError{msg: fmt.Sprintf("balance of %s: %v", addr.Hex(), err)}
			}
			acc.Balance = *balance
		}
		if o.Code != nil {
			acc.CodeHash = crypto.Keccak256Hash(*o.Code)
			s.state.codes[acc.CodeHash] = *o.Code
		}
		if o.Nonce != nil || o.Balance != nil || o.Code != nil {
			acc.Initialised = true
			s.state.accounts[addr] = acc.MarshalV2()
		}
		if o.State != nil {
			s.wipe(addr)
		}
		for _, slots := range []map[types.Hash]types.Hash{o.State, o.StateDiff} {
			for slot, value := range slots {
				s.setSlot(addr, slot, bytes.TrimLeft(value[:], "\x00"))
			}
		}
	}
	for addr, p := range moved {
		precompiles[addr] = p
	}
	return nil
}

// changes returns the state changes in the form the trie takes them.
func (s *simState) changes() (commitment.StateChanges, error) {
	c := commitment.StateChanges{
		Accounts: make(map[types.Address]*account.StateAccount, len(s.state.accounts)),
		Storage:  make(map[types.Address]map[types.Hash]*uint256.Int, len(s.state.storage)),
		Wiped:    s.wiped,
	}
	for addr := range s.state.accounts {
		acc, err := s.ReadAccountData(addr)
		if err != nil {
			return c, err
		}
		c.Accounts[addr] = acc
	}
	for addr, slots := range s.state.storage {
		values := make(map[types.Hash]*uint256.Int, len(slots))
		for slot, value := range slots {
			values[slot] = new(uint256.Int).SetBytes(value)
		}
		c.Storage[addr] = values
	}
	return c, nil
}

// simPrecompiles is the precompile set of one simulated block.
type simPrecompiles map[types.Address]vm.PrecompiledContract

func (p simPrecompiles) Lookup(addr types.Address) (vm.PrecompiledContract, bool) {
	c, ok := p[addr]
	return c, ok
}

func (p simPrecompiles) ActivePrecompiles() []types.Address {
	addrs := make([]types.Address, 0, len(p))
	for a := range p {
		addrs = append(addrs, a)
	}
	return addrs
}

// simTransferLogs adds a log for each transfer of ether to the state's logs, so
// that they are undone with the call that made them.
type simTransferLogs struct {
	db     evmtypes.IntraBlockState
	number *uint256.Int
}

func (t *simTransferLogs) add(from, to types.Address, amount *uint256.Int) {
	if amount == nil || amount.IsZero() {
		return
	}
	data := amount.Bytes32()
	t.db.AddLog(&block.Log{
		Address:     simTransferAddress,
		Topics:      []types.Hash{simTransferTopic, types.BytesToHash(from[:]), types.BytesToHash(to[:])},
		Data:        data[:],
		BlockNumber: t.number,
	})
}

func (t *simTransferLogs) CaptureTxStart(uint64) {}
func (t *simTransferLogs) CaptureTxEnd(uint64)   {}
func (t *simTransferLogs) CaptureStart(vm.VMInterface, types.Address, types.Address, bool, []byte, uint64, *uint256.Int) {
}
func (t *simTransferLogs) CaptureEnd([]byte, uint64, error) {}

// CaptureEnter sees the one transfer that is not a call.
func (t *simTransferLogs) CaptureEnter(typ vm.OpCode, from, to types.Address, _ []byte, _ uint64, value *uint256.Int) {
	if typ == vm.SELFDESTRUCT {
		t.add(from, to, value)
	}
}
func (t *simTransferLogs) CaptureExit([]byte, uint64, error) {}
func (t *simTransferLogs) CaptureState(uint64, vm.OpCode, uint64, uint64, *vm.ScopeContext, []byte, int, error) {
}
func (t *simTransferLogs) CaptureFault(uint64, vm.OpCode, uint64, uint64, *vm.ScopeContext, int, error) {
}

type simCallError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
	Data    string `json:"data,omitempty"`
}

type simCallResult struct {
	ReturnData hexutil.Bytes   `json:"returnData"`
	Logs       []*avmtypes.Log `json:"logs"`
	GasUsed    hexutil.Uint64  `json:"gasUsed"`
	MaxUsedGas hexutil.Uint64  `json:"maxUsedGas"`
	Status     hexutil.Uint64  `json:"status"`
	Error      *simCallError   `json:"error,omitempty"`
}

type simulator struct {
	api      *API
	args     *SimulateArgs
	tx       kv.Tx
	base     *block.Header
	baseHash types.Hash
	head     uint64
	state    *simState
	headers  map[types.Hash]*block.Header // the simulated ones
	gasLeft  uint64                       // what the calls of the request may still use
}

// SimulateV1 runs the blocks of the request on top of a stored block.
func (s *EthereumSimulateAPI) SimulateV1(ctx context.Context, args SimulateArgs, at *jsonrpc.BlockNumberOrHash) ([]map[string]interface{}, error) {
	if len(args.BlockStateCalls) == 0 {
		return nil, &engineInvalidParamsError{msg: "empty input"}
	}
	if len(args.BlockStateCalls) > maxSimulateBlocks {
		return nil, simErrorf(simTooManyBlocks, "too many blocks")
	}
	calls := 0
	for i := range args.BlockStateCalls {
		calls += len(args.BlockStateCalls[i].Calls)
	}
	if calls > maxSimulateCalls {
		return nil, &engineInvalidParamsError{msg: fmt.Sprintf("too many calls: %d (max %d)", calls, maxSimulateCalls)}
	}
	ctx, cancel := context.WithTimeout(ctx, simulateTimeout)
	defer cancel()

	sel := jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber)
	if at != nil {
		sel = *at
	}
	blk, err := NewRawAPI(s.api).block(sel)
	if err != nil || blk == nil {
		return nil, errors.New("header not found")
	}
	ibs, tx, err := s.api.stateAfter(ctx, blk.Hash())
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	base := blockHeader(blk)
	sim := &simulator{
		api: s.api, args: &args, tx: tx, base: base, head: s.head(tx),
		baseHash: rpcBlockHash(blk, s.api.GetChainConfig()),
		headers:  make(map[types.Hash]*block.Header),
		gasLeft:  s.api.RPCGasCap(),
		state: &simState{
			overlaySnapshotStateReader: overlaySnapshotStateReader{
				base: ibs.GetStateReader(),
				state: &engineStateOverlay{
					accounts: make(map[types.Address][]byte),
					storage:  make(map[types.Address]map[types.Hash][]byte),
					codes:    make(map[types.Hash][]byte),
				},
			},
			wiped: make(map[types.Address]struct{}),
		},
	}
	if sim.gasLeft == 0 {
		sim.gasLeft = ^uint64(0)
	}
	// The trie must have the base block's root, or the simulated ones are wrong.
	root, err := sim.root(ctx)
	if err != nil {
		return nil, err
	}
	if root != base.Root {
		return nil, fmt.Errorf("%w: have %x, want %x", commitment.ErrProofRoot, root, base.Root)
	}
	blocks, err := sim.fillGaps()
	if err != nil {
		return nil, err
	}
	results := make([]map[string]interface{}, len(blocks))
	parent, parentHash := base, sim.baseHash
	for i := range blocks {
		if results[i], parent, err = sim.block(ctx, &blocks[i], parent, parentHash); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, fmt.Errorf("simulation stopped after %v: %w", simulateTimeout, cerr)
			}
			return nil, err
		}
		parentHash = ethCompatibleHeaderHash(parent, s.api.GetChainConfig())
		sim.headers[parentHash] = parent
	}
	return results, nil
}

// root returns the state root with the changes so far.
func (sim *simulator) root(ctx context.Context) (types.Hash, error) {
	n := uint256ToUint64OrZero(sim.base.Number)
	if n > sim.head || sim.head-n > simulateRootWindow {
		return types.Hash{}, fmt.Errorf("eth_simulateV1 on block %d: it goes back %d blocks from the head %d", n, simulateRootWindow, sim.head)
	}
	changes, err := sim.state.changes()
	if err != nil {
		return types.Hash{}, err
	}
	return commitment.RootMPT(ctx, sim.tx, n, sim.head, changes)
}

// fillGaps gives each block its number and time and adds the blocks between.
func (sim *simulator) fillGaps() ([]SimulateBlock, error) {
	var (
		blocks []SimulateBlock
		base   = uint256ToUint64OrZero(sim.base.Number)
		number = base
		now    = sim.base.Time
	)
	for _, b := range sim.args.BlockStateCalls {
		o := &b.BlockOverrides
		if o.Number == nil {
			next := hexutil.Uint64(number + 1)
			o.Number = &next
		}
		if uint64(*o.Number) <= number {
			return nil, simErrorf(simBlockNumber, "block numbers must be in order: %d <= %d", uint64(*o.Number), number)
		}
		if uint64(*o.Number)-base > maxSimulateBlocks {
			return nil, simErrorf(simTooManyBlocks, "too many blocks")
		}
		for number+1 < uint64(*o.Number) {
			number, now = number+1, now+simulateSlotTime
			n, t := hexutil.Uint64(number), hexutil.Uint64(now)
			blocks = append(blocks, SimulateBlock{BlockOverrides: simBlockOverrides{simBlockFields{Number: &n, Time: &t}}})
		}
		number++
		if o.Time == nil {
			next := hexutil.Uint64(now + simulateSlotTime)
			o.Time = &next
		}
		if uint64(*o.Time) <= now {
			return nil, simErrorf(simBlockTime, "block timestamps must be in order: %d <= %d", uint64(*o.Time), now)
		}
		now = uint64(*o.Time)
		blocks = append(blocks, b)
	}
	return blocks, nil
}

// header makes the header of a simulated block, without what execution gives.
func (sim *simulator) header(o *simBlockFields, parent *block.Header, parentHash types.Hash) (*block.Header, error) {
	cfg := sim.api.GetChainConfig()
	number, now := uint64(*o.Number), uint64(*o.Time)
	h := &block.Header{
		ParentHash: parentHash,
		UncleHash:  hash.EmptyUncleHash,
		Coinbase:   parent.Coinbase,
		Difficulty: new(uint256.Int),
		Number:     uint256.NewInt(number),
		GasLimit:   parent.GasLimit,
		Time:       now,
	}
	merged := cfg.IsParisAt(number, now) || parent.Difficulty == nil || parent.Difficulty.IsZero()
	if !merged {
		h.Difficulty.Set(parent.Difficulty)
	}
	if o.Difficulty != nil {
		if merged {
			return nil, &engineInvalidParamsError{msg: fmt.Sprintf("block %d: difficulty override is not allowed after the merge", number)}
		}
		d, err := uint256FromBig(o.Difficulty.ToInt())
		if err != nil {
			return nil, &engineInvalidParamsError{msg: fmt.Sprintf("difficulty: %v", err)}
		}
		h.Difficulty = d
	}
	if o.GasLimit != nil {
		h.GasLimit = uint64(*o.GasLimit)
	}
	if o.FeeRecipient != nil {
		h.Coinbase = *o.FeeRecipient
	}
	if o.PrevRandao != nil {
		h.MixDigest = *o.PrevRandao
	}
	if cfg.IsLondon(number) {
		h.BaseFee = new(uint256.Int)
		fee := new(big.Int)
		if o.BaseFeePerGas != nil {
			fee = o.BaseFeePerGas.ToInt()
		} else if sim.args.Validation {
			fee = misc.CalcBaseFee(cfg, parent)
		}
		var err error
		if h.BaseFee, err = uint256FromBig(fee); err != nil {
			return nil, &engineInvalidParamsError{msg: fmt.Sprintf("baseFeePerGas: %v", err)}
		}
	}
	if o.Withdrawals != nil && !cfg.IsShanghaiAt(number, now) {
		return nil, &engineInvalidParamsError{msg: fmt.Sprintf("block %d: withdrawals before Shanghai", number)}
	}
	beaconRoot := o.BeaconRoot
	if cfg.IsCancunAt(number, now) {
		if beaconRoot == nil {
			beaconRoot = new(types.Hash)
		}
	} else if beaconRoot != nil {
		return nil, &engineInvalidParamsError{msg: fmt.Sprintf("block %d: beaconRoot before Cancun", number)}
	}
	prepareStatefulPayloadHeader(cfg, parent, h, o.Withdrawals, beaconRoot)
	if cfg.UsesEIP7928AccessList(now) {
		slot := uint64(0)
		if parent.SlotNumber != nil {
			slot = *parent.SlotNumber + 1
		}
		h.SlotNumber = &slot
	}
	return h, nil
}

// ancestor finds the header with that hash for BLOCKHASH.
func (sim *simulator) ancestor(h types.Hash, number uint64) *block.Header {
	if header := sim.headers[h]; header != nil {
		return header
	}
	if h == sim.baseHash {
		return sim.base
	}
	return sim.api.ancestorHeaderIn(sim.tx)(h, number)
}

func (sim *simulator) block(ctx context.Context, b *SimulateBlock, parent *block.Header, parentHash types.Hash) (map[string]interface{}, *block.Header, error) {
	cfg, engine := sim.api.GetChainConfig(), sim.api.engine
	o := &b.BlockOverrides.simBlockFields
	header, err := sim.header(o, parent, parentHash)
	if err != nil {
		return nil, nil, err
	}
	number := header.Number.Uint64()

	blockCtx := internal.NewCheckedEVMBlockContext(header, sim.ancestor, engine, cfg)
	if o.BlobBaseFee != nil {
		if blockCtx.BlobBaseFee, err = uint256FromBig(o.BlobBaseFee.ToInt()); err != nil {
			return nil, nil, &engineInvalidParamsError{msg: fmt.Sprintf("blobBaseFee: %v", err)}
		}
		blockCtx.BlobFeeGiven = true
	}
	vmConfig := vm.Config{NoBaseFee: !sim.args.Validation, NoTxGasCap: true}
	evm := vm.NewEVM(blockCtx, evmtypes.TxContext{}, nil, cfg, vmConfig)
	precompiles := make(simPrecompiles)
	for _, addr := range vm.ActivePrecompiles(evm.ChainRules()) {
		if p, ok := evm.Precompile(addr); ok {
			precompiles[addr] = p
		}
	}
	if err := sim.state.override(b.StateOverrides, precompiles); err != nil {
		return nil, nil, err
	}
	ibs := state.New(sim.state)
	ibs.BeginWriteCodes()
	specBAL := cfg.UsesEIP7928AccessList(header.Time)
	if specBAL {
		ibs.EnableBlockAccessList()
	} else if sim.args.TraceTransfers {
		// From Amsterdam on the protocol itself logs the transfers.
		logs := &simTransferLogs{db: ibs, number: header.Number}
		transfer := blockCtx.Transfer
		blockCtx.Transfer = func(db evmtypes.IntraBlockState, from, to types.Address, amount *uint256.Int, bailout bool) {
			transfer(db, from, to, amount, bailout)
			logs.add(from, to, amount)
		}
		vmConfig.Debug, vmConfig.Tracer = true, logs
	}
	evm = vm.NewEVMWithPrecompiles(blockCtx, evmtypes.TxContext{}, ibs, cfg, vmConfig, precompiles)
	defer context.AfterFunc(ctx, evm.Cancel)()

	if err := internal.ProcessExecutionBlockStart(header.ParentBeaconRoot, cfg, ibs, header, engine); err != nil {
		return nil, nil, err
	}
	var (
		pool     = new(common.GasPool).AddGas(header.GasLimit)
		txs      = make([]*transaction.Transaction, len(b.Calls))
		receipts = make(block.Receipts, len(b.Calls))
		results  = make([]simCallResult, len(b.Calls))
		logs     = make([][]*block.Log, len(b.Calls))
		seen     = make(map[types.Hash]int) // logs per transaction hash
		used     uint64
	)
	for i := range b.Calls {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		call := b.Calls[i]
		if err := sim.prepareCall(&call, ibs, header, internal.HeaderGasUsed(cfg, header, pool, used)); err != nil {
			return nil, nil, err
		}
		if txs[i], err = simulatedTransaction(&call); err != nil {
			return nil, nil, &engineInvalidParamsError{msg: err.Error()}
		}
		h := txs[i].Hash()
		ibs.SetBlockAccessIndex(uint64(i) + 1)
		ibs.Prepare(h, types.Hash{}, i)
		res, err := sim.call(&call, evm, ibs, pool)
		if err != nil {
			return nil, nil, err
		}
		if err := ibs.FinalizeTx(evm.ChainRules(), state.NewNoopWriter()); err != nil {
			return nil, nil, err
		}
		used += res.UsedGas
		sim.gasLeft -= min(sim.gasLeft, res.UsedGas)

		logs[i] = ibs.GetLogs(h)[seen[h]:]
		seen[h] += len(logs[i])
		results[i] = simResult(res)
		receipt := &block.Receipt{
			Type: txs[i].Type(), Status: uint64(results[i].Status), CumulativeGasUsed: used, GasUsed: res.UsedGas,
			TxHash: h, BlockNumber: header.Number, TransactionIndex: uint(i),
		}
		for _, l := range logs[i] {
			if l.Address != simTransferAddress {
				receipt.Logs = append(receipt.Logs, l)
			}
		}
		receipt.Bloom = block.CreateBloom(block.Receipts{receipt})
		receipts[i] = receipt
	}
	header.GasUsed = internal.HeaderGasUsed(cfg, header, pool, used)
	setStatefulPayloadBlobGasUsed(header, txs)
	ibs.SetBlockAccessIndex(uint64(len(txs)) + 1)
	applyExecutionWithdrawals(ibs, o.Withdrawals)
	if err := finalizeExecutionStateChanges(cfg, header, ibs); err != nil {
		return nil, nil, err
	}
	requests, err := processEthereumBlockEnd(receipts, cfg, ibs, header, engine)
	if err != nil {
		return nil, nil, err
	}
	setStatefulPayloadRequestsHash(cfg, header, requests)
	if specBAL {
		list, err := ibs.BlockAccessList().Encode()
		if err != nil {
			return nil, nil, fmt.Errorf("encode block access list: %w", err)
		}
		h := crypto.Keccak256Hash(list)
		header.BlockAccessListHash = &h
	}
	if _, _, err := engine.Finalize(sim.api.BlockChain(), header, ibs, txs, nil); err != nil {
		return nil, nil, err
	}
	if err := finalizeExecutionStateChanges(cfg, header, ibs); err != nil {
		return nil, nil, err
	}
	if err := stateReadError(ibs); err != nil {
		return nil, nil, err
	}
	sim.state.take(ibs)
	if header.Root, err = sim.root(ctx); err != nil {
		return nil, nil, err
	}
	if err := populateEthereumExecutionPayloadHeader(header, txs, receipts); err != nil {
		return nil, nil, err
	}

	blk := block.NewBlock(header, txs)
	blockHash := ethCompatibleHeaderHash(header, cfg)
	fields, err := RPCMarshalBlock(blk, sim.api.BlockChain(), cfg, true, sim.args.ReturnFullTransactions, &blockHash)
	if err != nil {
		return nil, nil, err
	}
	if list, ok := fields["transactions"].([]interface{}); ok {
		for i := range list {
			if t, ok := list[i].(*RPCTransaction); ok { // it has no signature to tell
				t.From = *avmtypes.FromastAddress(ptrTo(b.Calls[i].from()))
			}
		}
	}
	body := &ethereumBody{}
	if header.WithdrawalsHash != nil {
		body.withdrawals = append([]*Withdrawal{}, o.Withdrawals...)
		fields["withdrawals"] = body.withdrawals
	}
	fields["uncles"] = []types.Hash{}
	raw, err := sim.api.encodeEthereumBlock(blk, body)
	if err != nil {
		return nil, nil, err
	}
	fields["size"] = hexutil.Uint64(len(raw))
	for i := range results {
		for _, l := range logs[i] {
			l.BlockHash, l.BlockNumber = blockHash, uint256.NewInt(number)
		}
		if results[i].Logs = rpcLogs(logs[i], header.Time); results[i].Logs == nil {
			results[i].Logs = []*avmtypes.Log{}
		}
	}
	fields["calls"] = results
	return fields, header, nil
}

func ptrTo[T any](v T) *T { return &v }

// prepareCall fills what the call leaves open and checks what the state
// transition does not check for a call.
func (sim *simulator) prepareCall(call *TransactionArgs, ibs *state.IntraBlockState, header *block.Header, used uint64) error {
	cfg := sim.api.GetChainConfig()
	if len(call.BlobHashes) == 0 {
		call.BlobFeeCap = nil
	}
	if err := call.checkEthereumCall(cfg, header); err != nil {
		return &engineInvalidParamsError{msg: err.Error()}
	}
	if call.GasPrice != nil && (call.MaxFeePerGas != nil || call.MaxPriorityFeePerGas != nil) {
		return &engineInvalidParamsError{msg: "both gasPrice and (maxFeePerGas or maxPriorityFeePerGas) specified"}
	}
	from := call.from()
	nonce := ibs.GetNonce(from)
	if call.Nonce == nil {
		n := hexutil.Uint64(nonce)
		call.Nonce = &n
	}
	switch given := uint64(*call.Nonce); {
	case sim.args.Validation && given < nonce:
		return simErrorf(simNonceTooLow, "err: %v: address %s, tx: %d state: %d", internal.ErrNonceTooLow, from.Hex(), given, nonce)
	case sim.args.Validation && given > nonce:
		return simErrorf(simNonceTooHigh, "err: %v: address %s, tx: %d state: %d", internal.ErrNonceTooHigh, from.Hex(), given, nonce)
	case nonce+1 < nonce:
		return simErrorf(-32603, "%v: address %s, nonce: %d", internal.ErrNonceMax, from.Hex(), nonce)
	}
	left := header.GasLimit - min(used, header.GasLimit)
	if call.Gas == nil {
		g := hexutil.Uint64(left)
		call.Gas = &g
	}
	if uint64(*call.Gas) > left {
		return simErrorf(simBlockGasLimit, "block gas limit reached: %d + %d > %d", used, uint64(*call.Gas), header.GasLimit)
	}
	if uint64(*call.Gas) > sim.gasLeft {
		g := hexutil.Uint64(sim.gasLeft)
		call.Gas = &g
	}
	if call.Value == nil {
		call.Value = new(hexutil.Big)
	}
	if call.ChainID == nil {
		call.ChainID = (*hexutil.Big)(cfg.ChainID)
	} else if call.ChainID.ToInt().Cmp(cfg.ChainID) != 0 {
		return &engineInvalidParamsError{msg: fmt.Sprintf("chainId does not match node's (have=%v, want=%v)", call.ChainID, cfg.ChainID)}
	}
	if call.GasPrice == nil {
		if header.BaseFee == nil {
			call.GasPrice = new(hexutil.Big)
		} else {
			if call.MaxFeePerGas == nil {
				call.MaxFeePerGas = new(hexutil.Big)
			}
			if call.MaxPriorityFeePerGas == nil {
				call.MaxPriorityFeePerGas = new(hexutil.Big)
			}
		}
	}
	if call.BlobHashes != nil && call.BlobFeeCap == nil {
		call.BlobFeeCap = new(hexutil.Big)
	}
	return nil
}

// simulatedTransaction returns the unsigned transaction that stands for the call.
func simulatedTransaction(args *TransactionArgs) (*transaction.Transaction, error) {
	if args.BlobHashes == nil || args.GasPrice != nil || args.AuthorizationList != nil {
		return args.toTransaction()
	}
	if args.To == nil {
		return nil, transaction.ErrBlobTxCreate
	}
	tx := &transaction.BlobTx{
		Nonce:      uint64(*args.Nonce),
		Gas:        uint64(*args.Gas),
		To:         *avmtypes.ToastAddress(args.To),
		Data:       args.data(),
		BlobHashes: args.BlobHashes,
	}
	if args.AccessList != nil {
		tx.AccessList = avmtypes.ToastAccessList(*args.AccessList)
	}
	for _, f := range []struct {
		dst **uint256.Int
		src *hexutil.Big
	}{
		{&tx.ChainID, args.ChainID}, {&tx.GasFeeCap, args.MaxFeePerGas}, {&tx.GasTipCap, args.MaxPriorityFeePerGas},
		{&tx.Value, args.Value}, {&tx.BlobFeeCap, args.BlobFeeCap},
	} {
		var err error
		if *f.dst, err = uint256FromBig(f.src.ToInt()); err != nil {
			return nil, err
		}
	}
	return transaction.NewTx(tx), nil
}

// call runs one call.
func (sim *simulator) call(call *TransactionArgs, evm *vm.EVM, ibs *state.IntraBlockState, pool *common.GasPool) (*internal.ExecutionResult, error) {
	var baseFee *big.Int
	if evm.ChainRules().IsLondon {
		baseFee = evm.Context().BaseFee.ToBig()
	}
	msg, err := call.ToMessage(0, baseFee)
	if err != nil {
		return nil, &engineInvalidParamsError{msg: err.Error()}
	}
	msg.SetIsFree(!sim.args.Validation)
	evm.Reset(internal.NewEVMTxContext(&msg), ibs)
	res, err := applyMessage(evm, &msg, pool, ibs)
	if err != nil {
		code := -32603
		for _, c := range []struct {
			err  error
			code int
		}{
			{internal.ErrFeeCapTooLow, simFeeCapTooLow},
			{internal.ErrIntrinsicGas, simIntrinsicGas},
			{internal.ErrFloorDataGas, simIntrinsicGas},
			{internal.ErrInsufficientFunds, simInsufficientFunds},
			{internal.ErrInsufficientFundsForTransfer, simInsufficientFunds},
			{internal.ErrGasLimitReached, simBlockGasLimit},
			{internal.ErrSenderNoEOA, simSenderNotEOA},
			{internal.ErrMaxInitCodeSizeExceeded, simInitCodeSize},
		} {
			if errors.Is(err, c.err) {
				code = c.code
				break
			}
		}
		return nil, simErrorf(code, "err: %v (supplied gas %d)", err, msg.Gas())
	}
	if evm.Cancelled() {
		return nil, context.DeadlineExceeded
	}
	return res, nil
}

func simResult(res *internal.ExecutionResult) simCallResult {
	r := simCallResult{ReturnData: res.Return(), GasUsed: hexutil.Uint64(res.UsedGas), MaxUsedGas: hexutil.Uint64(res.MaxUsedGas)}
	switch {
	case !res.Failed():
		r.Status = hexutil.Uint64(block.ReceiptStatusSuccessful)
	case errors.Is(res.Err, vm.ErrExecutionReverted):
		e := newRevertError(res)
		r.Error = &simCallError{Message: e.Error(), Code: e.ErrorCode(), Data: e.reason}
	default:
		r.Error = &simCallError{Message: res.Err.Error(), Code: simVMError}
	}
	return r
}
