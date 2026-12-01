// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package internal

import (
	"errors"
	"fmt"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// ErrDeferredNotIncludable: the transaction fails a rule of the deferred-
// execution vote check (CheckDeferredBlock) after the transactions the
// builder already took, so a block carrying it would be refused by every
// follower. The builder skips the sender for the block.
var ErrDeferredNotIncludable = errors.New("not includable under deferred execution")

// DeferredIncludability is the builder's incremental form of the follower's
// deferred-execution vote check (deferredTxPlan + checkSenderStates): it
// applies the same rules, through the same functions, one transaction at a
// time in block order, so a block assembled from the transactions it
// accepted passes CheckDeferredBlock's includability check. Rules that
// execution enforces differently (EIP-8037 two-dimension gas, a balance
// that the block's own transactions refund or credit mid-block, an
// authority nonce bumped by an EIP-7702 authorization) cannot be relied on:
// the vote check sums DECLARED gas limits, charges every transaction its
// worst case against the parent's balance plus the credit received before
// the sender's first transaction, and takes nonces from the parent.
//
// A nil *DeferredIncludability (a chain without deferred execution) accepts
// everything.
type DeferredIncludability struct {
	rules    *deferredTxRules
	signer   transaction.Signer
	reader   state.StateReader
	noCredit bool
	count    int // transactions taken; the next one's index
	incoming map[types.Address]*uint256.Int
	senders  map[types.Address]*deferredBuildSender
	journal  []func()
	gasCost  uint256.Int
}

type deferredBuildSender struct {
	nonce   uint64
	balance uint256.Int
	cost    uint256.Int
}

// DeferredAdmit is a transaction Check accepted, to be passed to Take once
// the builder has included it.
type DeferredAdmit struct {
	from types.Address
	tx   *transaction.Transaction
	kind deferredTxKind
	st   deferredBuildSender
}

// NewDeferredIncludability returns the checker for a block with header hdr
// built on the parent post-state reader reads, or nil when the block is not
// under deferred execution (the vote check does not run there).
func NewDeferredIncludability(config *params.ChainConfig, hdr *block.Header, reader state.StateReader) *DeferredIncludability {
	if config == nil || hdr == nil || hdr.Number == nil || !config.IsDeferredExecution(hdr.Time) || hdr.Number.Uint64() == 0 {
		return nil
	}
	return &DeferredIncludability{
		rules:    newDeferredTxRules(config, hdr),
		signer:   transaction.MakeSignerWithTimestamp(config, hdr.Number.ToBig(), hdr.Time),
		reader:   reader,
		incoming: make(map[types.Address]*uint256.Int),
		senders:  make(map[types.Address]*deferredBuildSender),
	}
}

// SetNoCredit makes the checker ignore value paid to a sender earlier in the
// block. For a builder that may drop accepted transactions afterwards (the
// parallel fill): a credit from a dropped transaction would otherwise vouch
// for a balance the block does not provide.
func (c *DeferredIncludability) SetNoCredit() {
	if c != nil {
		c.noCredit = true
	}
}

// Check reports whether t, after the transactions taken so far, keeps the
// block includable. The error wraps ErrGasLimitReached (declared gas over the
// header limit), ErrFeeCapTooLow (fee cap under the base fee),
// ErrNonceTooLow / ErrNonceTooHigh (nonce against the parent plus the
// sender's taken transactions) or ErrDeferredNotIncludable.
func (c *DeferredIncludability) Check(t *transaction.Transaction) (*DeferredAdmit, error) {
	if c == nil {
		return nil, nil
	}
	r := c.rules
	number := r.number
	if err := CheckProfile1TxType(r.config, t.Type()); err != nil {
		return nil, fmt.Errorf("%w: deferred execution: block %d tx %d: %v", ErrDeferredNotIncludable, number, c.count, err)
	}
	from, err := transaction.Sender(c.signer, t)
	if err != nil {
		return nil, fmt.Errorf("%w: deferred execution: block %d tx %d sender: %v", ErrDeferredNotIncludable, number, c.count, err)
	}
	gasOver := t.Gas() > r.gasLimit-r.blockGas
	kind, err := r.check(c.count, t, from)
	if err != nil {
		switch {
		case gasOver:
			return nil, fmt.Errorf("%w: %v", ErrGasLimitReached, err)
		case errors.Is(err, ErrFeeCapTooLow):
			// Priced out by the base fee: the builder's priceOut case.
			return nil, fmt.Errorf("%w: %v", ErrFeeCapTooLow, err)
		}
		return nil, fmt.Errorf("%w: %v", ErrDeferredNotIncludable, err)
	}
	a := &DeferredAdmit{from: from, tx: t, kind: kind}
	if prev := c.senders[from]; prev != nil {
		a.st = *prev
	} else {
		nonce, balance, err := deferredSenderAccount(number, from, c.reader)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrDeferredNotIncludable, err)
		}
		a.st.nonce = nonce
		a.st.balance.Set(balance)
		if credit := c.incoming[from]; credit != nil && !c.noCredit {
			if _, over := a.st.balance.AddOverflow(&a.st.balance, credit); over {
				a.st.balance.SetAllOne()
			}
		}
	}
	switch {
	case t.Nonce() < a.st.nonce:
		return nil, fmt.Errorf("%w: deferred execution: sender %x nonce %d, expected %d", ErrNonceTooLow, from[:4], t.Nonce(), a.st.nonce)
	case t.Nonce() > a.st.nonce:
		return nil, fmt.Errorf("%w: deferred execution: sender %x nonce %d, expected %d", ErrNonceTooHigh, from[:4], t.Nonce(), a.st.nonce)
	}
	if err := deferredSenderTx(number, from, t, &a.st.nonce, &a.st.cost, &c.gasCost); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDeferredNotIncludable, err)
	}
	if err := deferredSenderCovers(number, from, &a.st.cost, &a.st.balance); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDeferredNotIncludable, err)
	}
	return a, nil
}

// Take records an accepted transaction the builder included. a must come
// from this checker's Check with nothing taken in between.
func (c *DeferredIncludability) Take(a *DeferredAdmit) {
	if c == nil || a == nil {
		return
	}
	prevGas, prevCount := c.rules.blockGas, c.count
	prevSender, had := c.senders[a.from]
	st := a.st
	c.senders[a.from] = &st
	c.rules.blockGas += a.tx.Gas()
	c.count++
	var undoCredit func()
	if !a.kind.create && a.kind.hasValue && !a.kind.selfTransfer {
		to := *a.tx.To()
		if old := c.incoming[to]; old != nil {
			saved := *old
			undoCredit = func() { c.incoming[to].Set(&saved) }
		} else {
			undoCredit = func() { delete(c.incoming, to) }
		}
	}
	deferredRecordCredit(c.incoming, a.tx, a.from, a.kind)
	c.journal = append(c.journal, func() {
		if undoCredit != nil {
			undoCredit()
		}
		c.rules.blockGas, c.count = prevGas, prevCount
		if had {
			c.senders[a.from] = prevSender
		} else {
			delete(c.senders, a.from)
		}
	})
}

// Snapshot returns a mark RevertToSnapshot rolls the taken transactions back
// to (the builder's atomic bundles).
func (c *DeferredIncludability) Snapshot() int {
	if c == nil {
		return 0
	}
	return len(c.journal)
}

// RevertToSnapshot forgets the transactions taken after mark.
func (c *DeferredIncludability) RevertToSnapshot(mark int) {
	if c == nil {
		return
	}
	for i := len(c.journal) - 1; i >= mark; i-- {
		c.journal[i]()
	}
	c.journal = c.journal[:mark]
}

// CheckDeferredTxs runs the follower vote check's transaction rules
// (deferredTxPlan, then every sender's nonces and worst-case cost) over txs
// for the block hdr against reader, the parent's post-state. It is what
// CheckDeferredBlock applies after its header checks, without the chain's
// applied-head bookkeeping: the builder's post-check and the tests use it.
func CheckDeferredTxs(config *params.ChainConfig, hdr *block.Header, txs []*transaction.Transaction, reader state.StateReader) error {
	plan, err := deferredTxPlan(config, hdr, txs)
	if err != nil {
		return err
	}
	number := hdr.Number.Uint64()
	cost, gasCost := new(uint256.Int), new(uint256.Int)
	for _, st := range plan {
		if err := checkDeferredSender(number, st, reader, cost, gasCost); err != nil {
			return err
		}
	}
	return nil
}
