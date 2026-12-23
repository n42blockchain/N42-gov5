// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	prometheus "github.com/n42blockchain/N42/common/metrics"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/common/fixedgas"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/changeset"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// ErrDeferredParentNotApplied: the parent is stored but not (yet) this
// node's applied head, so its post-state cannot be read for the
// includability check; retry after the next import.
var ErrDeferredParentNotApplied = errors.New("deferred execution: parent is not the applied head yet")

// ErrMinerParentNotApplied: a leader build's parent is no longer the applied
// head and its build is not on the miner tree -- typically a passive import
// applied another block on top of the parent while the build ran. The build
// is abandoned; consensus re-runs the leader gate (which aligns the applied
// head to the same parent) and builds again.
var ErrMinerParentNotApplied = errors.New("parent is not the applied head and its build is not on the tree")

// Refusals of the final includability rule, each its own sentinel so a
// caller tells them apart without reading the message. The floor and cap
// refusals also wrap execution's ErrFloorDataGas.
var (
	// ErrProfile1FloorGas: gas below the EIP-7623/7976 calldata floor.
	ErrProfile1FloorGas = errors.New("gas below the calldata floor")
	// ErrProfile1ExecutionGasCap: max(intrinsic, floor) above 2^24.
	ErrProfile1ExecutionGasCap = errors.New("intrinsic or floor gas above the transaction gas cap")
	// ErrProfile1AuthorityIsSender: an EIP-7702 authority that is also a
	// sender in the block.
	ErrProfile1AuthorityIsSender = errors.New("authority is a sender in the block")
)

// CheckGlamsterdamFloorAndCap applies the static Glamsterdam calldata-floor
// and execution-gas-cap rules of the includability check to a transaction
// with limit gas and intrinsic cost ig. The deferred vote check and the
// transaction pool share it so the pool refuses what a block never includes.
func CheckGlamsterdamFloorAndCap(from types.Address, to *types.Address, value *uint256.Int, data []byte, accessList transaction.AccessList, gas, ig uint64) error {
	floor, err := floorDataGasAmsterdam(from, to, value, data, accessList)
	if err != nil {
		return fmt.Errorf("floor data gas: %w", err)
	}
	if gas < floor {
		return fmt.Errorf("%w: %w: have %d, want %d", ErrProfile1FloorGas, ErrFloorDataGas, gas, floor)
	}
	if max(ig, floor) > fixedgas.MaxTxnGasLimit {
		return fmt.Errorf("%w: %w: intrinsic cost %d, floor %d", ErrProfile1ExecutionGasCap, ErrFloorDataGas, ig, floor)
	}
	return nil
}

// CheckDeferredBlock is the follower's vote check under deferred execution,
// run when a proposed block arrives and before it executes: the header's
// execution fields are this node's result of the parent, and the block's
// transactions are includable against that post-state (sender recovered,
// nonces contiguous from the state, worst-case cost within the balance,
// intrinsic gas within the gas limit, block gas within the header's
// limit) -- the rule that keeps execution from ever failing a committed
// block. Returns checked=false when the block is before the fork, and when
// it is already applied here but cannot be re-checked
// (ErrAppliedBlockUnchecked); retry
// asks the caller to run the check again once the parent is applied.
func (bc *BlockChain) CheckDeferredBlock(blk block.IBlock) (checked, retry bool, err error) {
	hdr, ok := blk.Header().(*block.Header)
	if !ok || bc.chainConfig == nil || !bc.chainConfig.IsDeferredExecution(hdr.Time) {
		return false, false, nil
	}
	number := hdr.Number.Uint64()
	if number == 0 {
		return false, false, nil
	}
	// Profile 1 (A13, E6, AM19, AM23): the static header rules and the
	// vote-time clock bound come first, also for a block already executed
	// here -- import checks everything but the clock.
	profile1 := bc.chainConfig.IsProfile1()
	if profile1 {
		if retry, err := bc.profile1VoteHeaderCheck(hdr); err != nil {
			return true, retry, err
		}
	}
	// The header/body binding stage (deferred_binding.go): the body checked
	// below is the one the header commits to. Before the applied-block
	// shortcut too: that one matches the header's hash, not the body.
	if reason, err := checkDeferredBinding(bc.chainConfig, hdr, blk); err != nil {
		if profile1 {
			err = profile1DeferredRefusal(reason, err)
		}
		return true, false, err
	}
	// Already executed here (a catch-up range import or the gossip copy landed
	// first): the state the includability check would read is this block's own
	// post-state, where its transactions read as nonces already used. Nothing
	// to check -- a block this node imported has passed full validation, so the
	// vote may proceed (35zzq: a follower one block behind imported 13654279
	// from the range fetch, then the direct push arrived and the check failed
	// it, "nonce 0, state expects 4096", and the round was aborted).
	if bc.HasAppliedBlock(blk.Hash(), number) {
		return bc.checkAppliedBlock(hdr, blk)
	}
	// Vote on availability (P2a, N42_VOTE_ON_AVAILABILITY=1): a frame block
	// is voted on once its static header fields, its frame list and every
	// frame check out; nothing waits for the parent's execution.
	if block.VoteOnAvailability() {
		// A frame block, or an empty block (nothing to execute-check: the
		// lag build of a block with no frames, S92).
		if body, ok := blk.Body().(*block.Body); ok && (body.IsFrameBody() || len(body.Txs) == 0) {
			retry, err := bc.checkAvailability(blk, hdr, body)
			return true, retry, err
		}
	}
	tx, err := bc.ChainDB.BeginRo(context.Background())
	if err != nil {
		return true, true, err
	}
	defer tx.Rollback()
	parent := rawdb.ReadHeader(tx, hdr.ParentHash, number-1)
	if parent == nil {
		return true, true, fmt.Errorf("%w: parent %x of block %d not stored", ErrDeferredResultUnknown, hdr.ParentHash[:8], number)
	}
	if err := checkDeferredHeader(bc.chainConfig, tx, hdr, parent); err != nil {
		retry := errors.Is(err, ErrDeferredResultUnknown)
		if profile1 && !retry {
			err = profile1DeferredRefusal("deferred_result", err)
		}
		return true, retry, err
	}
	// Senders and the stateless rules first, outside the tree's readers lock.
	// A block decoded from the wire carries no sender -- the import's hint
	// pass sets From later -- so the check recovers them itself, through the
	// per-object memo and the process-wide sender cache (which the import
	// then hits), and never writes or reads the From field the import
	// writes: the check can run beside the import of a child without a race.
	// A frame body is includable by construction: its transactions run
	// under the skip rule (frame_exec.go), so a stale nonce or an unfunded
	// sender is a skip receipt, not an invalid block. What remains to check
	// is that the frames resolve and that their gas limits fit the block.
	var plan []*deferredSender
	if body, ok := blk.Body().(*block.Body); ok && body.IsFrameBody() {
		if err := bc.ResolveFrames(blk); err != nil {
			return true, true, err
		}
		var gas uint64
		for _, t := range body.Txs {
			gas += t.Gas()
			if gas > hdr.GasLimit {
				return true, false, fmt.Errorf("deferred execution: frame block %d exceeds its gas limit", number)
			}
		}
	} else {
		plan, err = deferredTxPlan(bc.chainConfig, hdr, blk.Transactions())
		if err != nil {
			if profile1 {
				err = profile1DeferredRefusal("includability", err)
			}
			return true, false, err
		}
	}
	// The applied-head check and the state reads below must see one state:
	// the tree's readers lock keeps the import from moving the applied head
	// (and the tree) between them.
	// The span's permit is taken before the lock and the sender workers open
	// their transactions under it: waiting for a permit while holding the
	// lock deadlocks against readers that hold permits and queue for it.
	var span *commitment.ReadSpan
	if bc.qmdbEnabled && bc.qmdbRootComputer != nil {
		var err error
		if span, err = bc.qmdbRootComputer.BeginReadSpan(context.Background(), bc.ChainDB); err != nil {
			return true, true, err
		}
		defer span.End()
	}
	if !bc.AppliedHeadIsExactly(parent.Hash(), number-1) {
		return true, true, ErrDeferredParentNotApplied
	}
	// The applied marker moves AFTER the tree takes a block's appends, so the
	// marker naming the parent is not proof that the tree is at the parent's
	// post-state: an import in flight can already have written its rows. Under
	// deferred execution the header carries that post-state (header N holds
	// N-1's root), so the tree's root is the exact test.
	if bc.qmdbEnabled && bc.qmdbRootComputer != nil {
		// At depth k > 1 the header carries an older root; the parent's own
		// is this node's stored result of it.
		want := hdr.Root
		if block.DeferredDepthAt(number) > 1 {
			pr, perr := ExecutedResultOfHeader(bc.chainConfig, tx, parent)
			if perr != nil {
				return true, true, perr
			}
			want = pr.Root
		}
		if got := bc.qmdbRootComputer.RootLocked(); got != want {
			return true, true, fmt.Errorf("%w: the tree is at %x, the parent's post-state is %x",
				ErrDeferredParentNotApplied, got[:6], want[:6])
		}
	}
	if err := bc.checkSenderStatesWith(number, plan, span, nil); err != nil {
		if profile1 {
			err = profile1DeferredRefusal("includability", err)
		}
		return true, false, err
	}
	return true, false, nil
}

// deferredSender is one sender's transactions in block order.
type deferredSender struct {
	addr types.Address
	txs  []*transaction.Transaction
}

// deferredTxPlan recovers every transaction's sender (across goroutines),
// applies the rules that need no state -- block gas, blob transactions, fee
// cap against the base fee and the tip, intrinsic gas under the block
// timestamp's fork rules -- and groups the transactions by sender in first
// appearance order.
func deferredTxPlan(config *params.ChainConfig, hdr *block.Header, txs []*transaction.Transaction) ([]*deferredSender, error) {
	if len(txs) == 0 {
		return nil, nil
	}
	number := hdr.Number.Uint64()
	if config.IsProfile1() {
		// Standard Profile 1 admits types 0, 1, 2 and 4 only (C1-C4), and
		// a legacy transaction only with a chain id; a refused one is not
		// includable, checked before any sender is recovered.
		for i, t := range txs {
			if t == nil {
				continue // reported below
			}
			// tx_decode first: a fee field past 128 bits.
			if err := CheckProfile1FeeWidth(config, t); err != nil {
				return nil, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, err)
			}
			if err := CheckProfile1TxType(config, t.Type()); err != nil {
				return nil, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, err)
			}
			if err := CheckProfile1Protected(config, t); err != nil {
				return nil, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, err)
			}
		}
	}
	signer := transaction.MakeSignerWithTimestamp(config, hdr.Number.ToBig(), hdr.Time)
	senders := make([]types.Address, len(txs))
	var (
		errMu  sync.Mutex
		errAt  = -1
		errVal error
	)
	fail := func(i int, err error) {
		errMu.Lock()
		if errAt < 0 || i < errAt {
			errAt, errVal = i, err
		}
		errMu.Unlock()
	}
	workers := senderRecoveryFanout()
	if len(txs) < senderRecoveryMinTxs || workers < 2 {
		workers = 1
	}
	if workers > len(txs) {
		workers = len(txs)
	}
	chunk := (len(txs) + workers - 1) / workers
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		lo, hi := w*chunk, (w+1)*chunk
		if hi > len(txs) {
			hi = len(txs)
		}
		if lo >= hi {
			break
		}
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				t := txs[i]
				if t == nil {
					fail(i, fmt.Errorf("deferred execution: block %d tx %d is nil", number, i))
					return
				}
				addr, err := transaction.Sender(signer, t)
				if err != nil {
					fail(i, fmt.Errorf("deferred execution: block %d tx %d sender: %w", number, i, err))
					return
				}
				senders[i] = addr
			}
		}(lo, hi)
	}
	wg.Wait()
	if errVal != nil {
		return nil, errVal
	}

	r := newDeferredTxRules(config, hdr)
	bySender := make(map[types.Address]*deferredSender, len(txs)/8+1)
	var plan []*deferredSender
	for i, t := range txs {
		from := senders[i]
		kind, err := r.check(i, t, from)
		if err != nil {
			return nil, err
		}
		r.take(t, from, kind)
		st := bySender[from]
		if st == nil {
			st = &deferredSender{addr: from}
			bySender[from] = st
			plan = append(plan, st)
		}
		st.txs = append(st.txs, t)
	}
	return plan, nil
}

// deferredTxRules applies, in block order, the per-transaction rules of the
// deferred-execution includability check that need no state: block gas by
// declared gas limits, blob refusal, fee cap against the base fee and the
// tip, the Profile-1 set-code shape and init-code bound, and intrinsic gas
// under the block timestamp's fork rules. The follower's vote check
// (deferredTxPlan) and the builder (DeferredIncludability) share it, so a
// block the builder assembles passes the vote check by construction.
type deferredTxRules struct {
	config   *params.ChainConfig
	number   uint64
	gasLimit uint64
	baseFee  *uint256.Int
	rules    *params.Rules
	// blockGas is the declared gas of the transactions accepted so far; the
	// caller adds a transaction's gas once it takes it (take).
	blockGas uint64
	// senders and authorities are the senders and the recovered EIP-7702
	// authorities of the transactions accepted so far (the authority rule).
	senders     map[types.Address]struct{}
	authorities map[types.Address]struct{}
}

func newDeferredTxRules(config *params.ChainConfig, hdr *block.Header) *deferredTxRules {
	number := hdr.Number.Uint64()
	return &deferredTxRules{
		config:   config,
		number:   number,
		gasLimit: hdr.GasLimit,
		baseFee:  hdr.BaseFee,
		rules:    config.RulesWithTimestamp(number, hdr.Time),

		senders:     make(map[types.Address]struct{}),
		authorities: make(map[types.Address]struct{}),
	}
}

// take records an accepted transaction: its declared gas, its sender and
// its authorities.
func (r *deferredTxRules) take(t *transaction.Transaction, from types.Address, kind deferredTxKind) {
	r.blockGas += t.Gas()
	r.senders[from] = struct{}{}
	for _, a := range kind.authorities {
		r.authorities[a] = struct{}{}
	}
}

// deferredTxKind is what check learned about an accepted transaction that
// take records.
type deferredTxKind struct {
	// authorities are the recovered authorities of a set-code transaction's
	// authorization list (see deferredAuthorities).
	authorities []types.Address
}

// deferredAuthorities recovers the authority of every authorization in
// list. An authorization whose signature does not recover is skipped, as
// execution skips it (applyAuthorizationsAmsterdam,
// state_transition_amsterdam.go: RecoverSigner error -> continue), so it
// can move no nonce or code. Every other authorization counts, including
// ones execution would skip for a wrong chain id, a wrong nonce or a nonce
// overflow: the rule is decided without state, so it does not ask whether
// the authorization would apply.
func deferredAuthorities(list transaction.AuthorizationList) []types.Address {
	if len(list) == 0 {
		return nil
	}
	out := make([]types.Address, 0, len(list))
	for _, auth := range list {
		if auth == nil {
			continue
		}
		a, err := auth.RecoverSigner()
		if err != nil {
			continue
		}
		out = append(out, a)
	}
	return out
}

// check applies the stateless rules to transaction i (sender from) after
// the transactions accepted so far. It does not add the transaction's gas.
func (r *deferredTxRules) check(i int, t *transaction.Transaction, from types.Address) (deferredTxKind, error) {
	number, config, rules := r.number, r.config, r.rules
	if t.Gas() > r.gasLimit-r.blockGas {
		return deferredTxKind{}, fmt.Errorf("deferred execution: block %d exceeds its gas limit at tx %d", number, i)
	}
	if len(t.BlobHashes()) > 0 {
		// Blob fees and their balance charge are not modelled here.
		return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: blob transactions are not includable under deferred execution", number, i)
	}
	feeCap, tip := t.GasFeeCap(), t.GasTipCap()
	if feeCap == nil {
		feeCap = t.GasPrice()
	}
	if tip == nil {
		tip = feeCap
	}
	if feeCap == nil {
		return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d has no fee cap", number, i)
	}
	if err := CheckEip1559TxGasFeeCap(from, feeCap, tip, r.baseFee, false); err != nil {
		return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, err)
	}
	create := t.To() == nil
	value := t.Value()
	hasValue := value != nil && !value.IsZero()
	selfTransfer := !create && *t.To() == from
	if config.IsProfile1() && t.Type() == transaction.SetCodeTxType {
		// Profile 1 holds a set-code transaction to the EIP-7702 shape
		// in execution (C3); one execution refuses is not includable.
		if create {
			return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, ErrSetCodeTxCreate)
		}
		if len(t.AuthList()) == 0 {
			return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, ErrEmptyAuthList)
		}
	}
	if err := CheckProfile1InitCode(config, rules.IsGlamsterdam, create, len(t.Data())); err != nil {
		return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, err)
	}
	ig, err := IntrinsicGas(t.Data(), t.AccessList(), t.AuthList(), create, rules.IsHomestead, rules.IsIstanbul, rules.IsShanghai, rules.IsPrague, rules.IsGlamsterdam, hasValue, selfTransfer)
	if err != nil {
		return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, err)
	}
	if ig > t.Gas() {
		return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: intrinsic gas %d exceeds gas limit %d", number, i, ig, t.Gas())
	}
	if rules.IsGlamsterdam {
		// The EIP-7623/7976 calldata floor and the cap on the intrinsic
		// cost and the floor, as execution applies them
		// (transitionAmsterdam, same helper).
		if err := CheckGlamsterdamFloorAndCap(from, t.To(), value, t.Data(), t.AccessList(), t.Gas(), ig); err != nil {
			return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: %w", number, i, err)
		}
	}
	// Authority rule: no authority of an authorization in the block is also
	// a sender in the block, in either order and self-sponsored included.
	// An authorization moves its authority's nonce and code at execution,
	// which the per-sender check against the parent cannot model.
	if _, ok := r.authorities[from]; ok {
		return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: %w: sender %x is an authority of an earlier authorization", number, i, ErrProfile1AuthorityIsSender, from[:4])
	}
	auths := deferredAuthorities(t.AuthList())
	for _, a := range auths {
		if _, ok := r.senders[a]; ok || a == from {
			return deferredTxKind{}, fmt.Errorf("deferred execution: block %d tx %d: %w: authority %x is a sender in the block", number, i, ErrProfile1AuthorityIsSender, a[:4])
		}
	}
	return deferredTxKind{authorities: auths}, nil
}

// checkSenderStates verifies each sender's nonces and worst-case cost
// against the applied head's post-state (the parent), reading the senders
// across goroutines with their own read transactions. The caller holds the
// tree's readers lock.
func (bc *BlockChain) checkSenderStates(number uint64, plan []*deferredSender) error {
	return bc.checkSenderStatesWith(number, plan, nil, nil)
}

// checkSenderStatesWith is checkSenderStates with the read transactions taken
// from span when it is set, and the senders read through parent when that is
// set (a reader safe for concurrent use).
func (bc *BlockChain) checkSenderStatesWith(number uint64, plan []*deferredSender, span *commitment.ReadSpan, parent state.StateReader) error {
	if len(plan) == 0 {
		return nil
	}
	workers := 16
	if workers > len(plan) {
		workers = len(plan)
	}
	mode := commitment.QMDBStateReadMode()
	useQMDB := mode != commitment.QMDBReadOff && bc.qmdbEnabled && bc.qmdbRootComputer != nil
	errs := make([]error, workers)
	per := (len(plan) + workers - 1) / workers
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		lo, hi := w*per, (w+1)*per
		if hi > len(plan) {
			hi = len(plan)
		}
		if lo >= hi {
			break
		}
		wg.Add(1)
		go func(w, lo, hi int) {
			defer wg.Done()
			var rtx kv.Tx
			var err error
			if span != nil {
				rtx, err = span.BeginRo(context.Background())
			} else {
				rtx, err = bc.ChainDB.BeginRo(context.Background())
			}
			if err != nil {
				errs[w] = err
				return
			}
			defer rtx.Rollback()
			var reader state.StateReader = state.NewPlainStateReader(rtx)
			if useQMDB {
				reader = commitment.NewQMDBStateReader(commitment.NewLookupSourceLocked(bc.qmdbRootComputer, rtx), reader, mode)
			}
			if parent != nil {
				reader = parent
			}
			cost := new(uint256.Int)
			gasCost := new(uint256.Int)
			for i := lo; i < hi; i++ {
				if err := checkDeferredSender(number, plan[i], reader, cost, gasCost); err != nil {
					errs[w] = err
					return
				}
			}
		}(w, lo, hi)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// checkDeferredSender verifies one sender's nonces and worst-case cost
// against reader (the parent's post-state). cost and gasCost are scratch.
func checkDeferredSender(number uint64, st *deferredSender, reader state.StateReader, cost, gasCost *uint256.Int) error {
	from := st.addr
	nonce, balance, err := deferredSenderAccount(number, from, reader)
	if err != nil {
		return err
	}
	cost.Clear()
	for _, t := range st.txs {
		if err := deferredSenderTx(number, from, t, &nonce, cost, gasCost); err != nil {
			return err
		}
	}
	return deferredSenderCovers(number, from, cost, balance)
}

// deferredSenderAccount reads a sender's nonce and balance from the parent's
// post-state and refuses a sender with code (EIP-3607).
func deferredSenderAccount(number uint64, from types.Address, reader state.StateReader) (uint64, *uint256.Int, error) {
	acc, err := reader.ReadAccountData(from)
	if err != nil {
		return 0, nil, err
	}
	var nonce uint64
	balance := new(uint256.Int)
	if acc != nil {
		nonce = acc.Nonce
		balance.Set(&acc.Balance)
		// EIP-3607: a sender with code cannot originate.
		if acc.CodeHash != (types.Hash{}) && acc.CodeHash != crypto.EmptyCodeHash {
			return 0, nil, fmt.Errorf("deferred execution: block %d sender %x has code", number, from[:4])
		}
	}
	return nonce, balance, nil
}

// deferredSenderTx checks a sender's next transaction against its expected
// nonce, advances the nonce and adds the transaction's worst-case cost
// (gasLimit * feeCap + value) to cost.
func deferredSenderTx(number uint64, from types.Address, t *transaction.Transaction, nonce *uint64, cost, gasCost *uint256.Int) error {
	if t.Nonce() != *nonce {
		return fmt.Errorf("deferred execution: block %d sender %x nonce %d, state expects %d", number, from[:4], t.Nonce(), *nonce)
	}
	if *nonce == ^uint64(0) {
		return fmt.Errorf("deferred execution: block %d sender %x nonce at its maximum", number, from[:4])
	}
	*nonce++
	feeCap := t.GasFeeCap()
	if feeCap == nil {
		feeCap = t.GasPrice()
	}
	gasCost.SetUint64(t.Gas())
	if feeCap != nil {
		if _, over := gasCost.MulOverflow(gasCost, feeCap); over {
			return fmt.Errorf("deferred execution: block %d sender %x gas cost overflows", number, from[:4])
		}
	}
	if _, over := cost.AddOverflow(cost, gasCost); over {
		return fmt.Errorf("deferred execution: block %d sender %x cost overflows", number, from[:4])
	}
	if v := t.Value(); v != nil {
		if _, over := cost.AddOverflow(cost, v); over {
			return fmt.Errorf("deferred execution: block %d sender %x cost overflows", number, from[:4])
		}
	}
	return nil
}

// deferredSenderCovers refuses a sender whose worst-case cost exceeds its
// balance in the parent's post-state. Value the block pays the sender is
// not counted: whether execution delivers it (a transfer that runs out of
// state gas, a reverting delegate, a halted set-code transaction) is not
// decidable without execution.
func deferredSenderCovers(number uint64, from types.Address, cost, balance *uint256.Int) error {
	if cost.Gt(balance) {
		return fmt.Errorf("deferred execution: block %d sender %x worst-case cost %s exceeds balance %s", number, from[:4], cost.Hex(), balance.Hex())
	}
	return nil
}

// checkAppliedBlock runs the transaction rules of the vote check on a block
// this node has already applied. Its post-state reads the block's own
// transactions as spent, so the senders are read as they were before the
// block, from the block's account changeset (every sender changed in the
// block: its nonce moved). Passing such a block on the header rules alone
// let a block refused before its import pass once imported (after the
// refusal left the verdict memory). A node that keeps no changeset for the
// block (a snapshot join's pivot and the headers below it) or has pruned it
// cannot tell: the block is returned NOT checked (checked=false with
// ErrAppliedBlockUnchecked), so no verdict is recorded and no pre-import vote
// is unlocked. The node already imported the block, so nothing is lost.
func (bc *BlockChain) checkAppliedBlock(hdr *block.Header, blk block.IBlock) (checked, retry bool, err error) {
	profile1 := bc.chainConfig.IsProfile1()
	refuse := func(err error) (bool, bool, error) {
		if profile1 {
			err = profile1DeferredRefusal("includability", err)
		}
		return true, false, err
	}
	plan, err := deferredTxPlan(bc.chainConfig, hdr, blk.Transactions())
	if err != nil {
		return refuse(err)
	}
	if len(plan) == 0 {
		return true, false, nil
	}
	number := hdr.Number.Uint64()
	tx, err := bc.ChainDB.BeginRo(context.Background())
	if err != nil {
		return true, true, err
	}
	defer tx.Rollback()
	senders := make([]types.Address, len(plan))
	for i, st := range plan {
		senders[i] = st.addr
	}
	// Below the prune horizon the rows are gone or half-deleted: the pruner
	// raises the horizon before it deletes anything.
	if below, ok, err := rawdb.ReadStatePrunedBelow(tx); err != nil {
		return true, true, err
	} else if ok && number < below {
		return appliedBlockUnchecked("applied_pruned", number, blk,
			fmt.Errorf("%w: block %d is below the prune horizon %d", ErrAppliedBlockUnchecked, number, below))
	}
	parent, known, err := preBlockAccounts(tx, number, senders)
	if err != nil {
		return true, true, err
	}
	if !known {
		return appliedBlockUnchecked("applied_no_changeset", number, blk,
			fmt.Errorf("%w: no changeset kept for block %d", ErrAppliedBlockUnchecked, number))
	}
	if err := bc.checkSenderStatesWith(number, plan, nil, parent); err != nil {
		return refuse(err)
	}
	return true, false, nil
}

// ErrAppliedBlockUnchecked: the block is applied here, but this node holds no
// pre-block state for its senders (no changeset kept, or pruned), so its
// transactions cannot be checked. Returned with checked=false: not a pass and
// not a refusal.
var ErrAppliedBlockUnchecked = errors.New("deferred execution: applied block cannot be re-checked")

// appliedBlockUnchecked logs and counts an applied block left unchecked and
// returns it as not checked.
func appliedBlockUnchecked(reason string, number uint64, blk block.IBlock, err error) (bool, bool, error) {
	prometheus.GetOrCreateCounter(fmt.Sprintf(`n42_blocks_unchecked_total{reason=%q}`, reason)).Inc()
	log.Warn("deferred check: applied block left unchecked, no pre-import vote", "reason", reason,
		"number", number, "hash", blk.Hash().Hex()[:12], "err", err)
	return false, false, err
}

// preBlockReader serves the accounts as they were before a block, read from
// the block's changeset; safe for concurrent use. Only ReadAccountData is
// served.
type preBlockReader struct {
	state.StateReader
	accounts map[types.Address]*account.StateAccount
	number   uint64
}

func (r *preBlockReader) ReadAccountData(addr types.Address) (*account.StateAccount, error) {
	acc, ok := r.accounts[addr]
	if !ok {
		return nil, fmt.Errorf("deferred execution: block %d sender %x is not in the block's changeset", r.number, addr[:4])
	}
	return acc, nil
}

// preBlockAccounts reads addrs as they were before block number from its
// account changeset (canonical rows, or the staged row of a range catch-up).
// known=false when the block has no changeset rows at all. An address the
// changeset does not hold is left out (the reader then refuses it: a sender
// always changes).
func preBlockAccounts(tx kv.Tx, number uint64, addrs []types.Address) (state.StateReader, bool, error) {
	out := &preBlockReader{accounts: make(map[types.Address]*account.StateAccount, len(addrs)), number: number}
	decode := func(addr types.Address, enc []byte) error {
		if len(enc) == 0 {
			out.accounts[addr] = nil // absent before the block
			return nil
		}
		var a account.StateAccount
		if err := a.DecodeForStorage(enc); err != nil {
			return fmt.Errorf("block %d changeset account %x: %w", number, addr[:4], err)
		}
		out.accounts[addr] = &a
		return nil
	}
	key := modules.EncodeBlockNumber(number)
	if blob, err := tx.GetOne(modules.ChangeSetStaged, key); err == nil && blob != nil {
		accounts, _, err := changeset.DecodeStagedBlock(bytes.Clone(blob))
		if err != nil {
			return nil, false, fmt.Errorf("block %d staged changeset: %w", number, err)
		}
		want := make(map[types.Address]struct{}, len(addrs))
		for _, a := range addrs {
			want[a] = struct{}{}
		}
		for _, c := range accounts.Changes {
			addr := types.BytesToAddress(c.Key)
			if _, ok := want[addr]; ok {
				if err := decode(addr, c.Value); err != nil {
					return nil, false, err
				}
			}
		}
		return out, true, nil
	}
	if changeset.Packed() {
		n := binary.BigEndian.Uint64(key)
		if has, err := changeset.HasPacked(tx, n); err != nil || !has {
			return nil, false, err
		}
		for _, addr := range addrs {
			v, ok, err := changeset.FindAccountPacked(tx, n, addr[:])
			if err != nil {
				return nil, false, err
			}
			if ok {
				if err := decode(addr, v); err != nil {
					return nil, false, err
				}
			}
		}
		return out, true, nil
	}
	c, err := tx.CursorDupSort(modules.AccountChangeSet)
	if err != nil {
		return nil, false, err
	}
	defer c.Close()
	k, _, err := c.SeekExact(key)
	if err != nil {
		return nil, false, err
	}
	if k == nil {
		return nil, false, nil
	}
	for _, addr := range addrs {
		v, err := c.SeekBothRange(key, addr[:])
		if err != nil {
			return nil, false, err
		}
		if v == nil || !bytes.HasPrefix(v, addr[:]) {
			continue
		}
		if err := decode(addr, v[types.AddressLength:]); err != nil {
			return nil, false, err
		}
	}
	return out, true, nil
}
