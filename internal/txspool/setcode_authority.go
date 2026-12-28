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
//
// setcode_authority.go — EIP-7702 (SetCode) authorization pool restrictions,
// ported from go-ethereum's legacypool. Without these limits a single
// authority address can be reserved by many in-flight SetCode transactions,
// and a delegated account can stack transactions — both pool-spam / griefing
// vectors that become invalid at block inclusion.

package txspool

import (
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/params"
)

// validateSetCodeStructure enforces the structural rules of an EIP-7702 SetCode
// transaction: it is only valid from Prague, may not be a contract creation
// (To must be set), and must carry at least one authorization. Non-SetCode txs
// pass through. Mirrors go-ethereum txpool validation (geth #35094). Keeps
// structurally-invalid SetCode txs — which the block validator rejects anyway —
// out of the pool, so they cannot occupy a slot or be propagated.
func validateSetCodeStructure(tx *transaction.Transaction, isPrague bool) error {
	if tx.Type() != transaction.SetCodeTxType {
		return nil
	}
	if !isPrague {
		return internal.ErrTxTypeNotSupported
	}
	if tx.To() == nil {
		return ErrSetCodeTxCreate
	}
	if len(tx.AuthList()) == 0 {
		return ErrSetCodeTxNoAuth
	}
	return nil
}

// validateProfile1SelfSponsored refuses, on a Profile-1 chain, a SetCode tx
// whose recovered authority list contains its own sender. The deferred
// includability check (authority_is_sender) refuses every block carrying one,
// so the pool must not admit it. Authorizations whose signature cannot be
// recovered are ignored, as at execution. Off Profile 1 it is a no-op.
func validateProfile1SelfSponsored(cfg *params.ChainConfig, tx *transaction.Transaction, from types.Address) error {
	if cfg == nil || !cfg.IsProfile1() || tx.Type() != transaction.SetCodeTxType {
		return nil
	}
	for _, a := range setCodeAuthorities(tx) {
		if a == from {
			return ErrSelfSponsoredSetCode
		}
	}
	return nil
}

// emptyCodeHash is keccak256(nil) — the code hash of a non-contract (and
// non-delegated) account. Matches common/account's unexported constant.
var emptyCodeHash = crypto.Keccak256Hash(nil)

// setCodeAuthorities returns the recovered authority addresses of an EIP-7702
// SetCode transaction. Non-SetCode transactions have no authorization list, so
// this returns nil for them. Authorizations whose signature cannot be recovered
// are skipped (they are rejected by full validation at inclusion time anyway).
func setCodeAuthorities(tx *transaction.Transaction) []types.Address {
	authList := tx.AuthList()
	if len(authList) == 0 {
		return nil
	}
	auths := make([]types.Address, 0, len(authList))
	for _, auth := range authList {
		if auth == nil {
			continue
		}
		addr, err := auth.RecoverSigner()
		if err != nil {
			continue
		}
		auths = append(auths, addr)
	}
	return auths
}

// validateAuth enforces the EIP-7702 authorization restrictions on a candidate
// transaction. Mirrors go-ethereum legacypool.validateAuth. The caller must
// hold pool.mu and should only invoke this once Prague (EIP-7702) is active.
func (pool *TxsPool) validateAuth(tx *transaction.Transaction) error {
	// Allow at most one in-flight tx for delegated accounts or those with a
	// pending authorization (sender side).
	if err := pool.checkDelegationLimit(tx); err != nil {
		return err
	}
	// For symmetry, an authority that already has an in-flight transaction
	// cannot be reserved by a new SetCode transaction (authority side).
	auths := setCodeAuthorities(tx)
	for _, auth := range auths {
		var count int
		if list := pool.pending[auth]; list != nil {
			count += list.Len()
		}
		if list := pool.queue[auth]; list != nil {
			count += list.Len()
		}
		if count > 1 {
			return ErrAuthorityReserved
		}
	}
	return nil
}

// checkDelegationLimit determines whether the tx sender is delegated (has 7702
// code) or has a pending delegation, and if so ensures the account keeps at
// most one in-flight executable transaction — no stacked or gapped nonces.
// Mirrors go-ethereum legacypool.checkDelegationLimit. Caller holds pool.mu.
func (pool *TxsPool) checkDelegationLimit(tx *transaction.Transaction) error {
	signer := transaction.LatestSignerForChainID(pool.chainconfig.ChainID)
	if tx.Type() == transaction.PostQuantumTxType {
		signer = transaction.NewFalconTransactionSigner(pool.chainconfig.ChainID)
	}
	from, err := transaction.Sender(signer, tx)
	if err != nil {
		return ErrInvalidSender
	}

	// Short circuit if the sender is neither delegated nor an in-flight authority.
	if !pool.isDelegated(from) && !pool.all.hasAuth(from) {
		return nil
	}
	pending := pool.pending[from]
	if pending == nil {
		// A delegated account may not introduce a gapped (non-executable) nonce.
		if pool.pendingNonces.get(from) != tx.Nonce() {
			return ErrOutOfOrderTxFromDelegated
		}
		return nil
	}
	// Replacement of the existing in-flight tx is allowed; stacking is not.
	if pending.Contains(tx.Nonce()) {
		return nil
	}
	return ErrInflightTxLimitReached
}

// isDelegated reports whether addr currently holds an EIP-7702 delegation
// (i.e. has non-empty code). A missing/EOA account is not delegated.
func (pool *TxsPool) isDelegated(addr types.Address) bool {
	acc, err := pool.currentState.State(addr)
	if err != nil || acc == nil {
		return false
	}
	return acc.CodeHash != emptyCodeHash && acc.CodeHash != (types.Hash{})
}

// hasCode reports whether addr has any non-empty code in the pool's current
// state: a contract or an EIP-7702 delegation designator.
func (pool *TxsPool) hasCode(addr types.Address) bool {
	return pool.isDelegated(addr)
}

// maxAuthorityScanLag bounds how many blocks past the old head the reset
// reads bodies of to find new authorities; a longer lag falls back to a full
// sweep rather than reading every intermediate body.
const maxAuthorityScanLag = 4

// newBlockAuthorities returns the authorities of the SetCode transactions in
// the blocks that became canonical between oldBlock and newBlock, for the
// Profile 1 code eviction. fullSweep is true when the first reset has not yet
// swept the whole pool, or the new blocks cannot be enumerated cheaply.
// Off Profile 1 it returns (nil, false).
func (pool *TxsPool) newBlockAuthorities(oldBlock, newBlock block.IBlock) (map[types.Address]struct{}, bool) {
	if !pool.chainconfig.IsProfile1() {
		return nil, false
	}
	fullSweep := !pool.codeSwept
	out := make(map[types.Address]struct{})
	collect := func(b block.IBlock) {
		if b == nil || b.Body() == nil {
			return
		}
		for _, tx := range b.Body().Transactions() {
			if tx.Type() != transaction.SetCodeTxType {
				continue
			}
			for _, a := range setCodeAuthorities(tx) {
				out[a] = struct{}{}
			}
		}
	}
	collect(newBlock)
	if oldBlock == nil || newBlock.ParentHash() == oldBlock.Hash() || oldBlock.Hash() == newBlock.Hash() {
		return out, fullSweep
	}
	// Lagging or reorged head: walk the new branch down to the old head.
	oldNum, e1 := requireBlockNumber(oldBlock, "")
	newNum, e2 := requireBlockNumber(newBlock, "")
	if e1 != nil || e2 != nil || newNum.Uint64() <= oldNum.Uint64() ||
		newNum.Uint64()-oldNum.Uint64() > maxAuthorityScanLag {
		return out, true
	}
	cur := newBlock
	for cur.Hash() != oldBlock.Hash() {
		n, err := requireBlockNumber(cur, "")
		if err != nil || n.Uint64() <= oldNum.Uint64() {
			return out, true // not a linear extension (reorg)
		}
		parent, _ := pool.bc.GetBlockByHash(cur.ParentHash())
		if parent == nil {
			return out, true
		}
		if parent.Hash() != oldBlock.Hash() {
			collect(parent)
		}
		cur = parent
	}
	return out, fullSweep
}

// evictCodeSenders removes every pooled transaction (pending and queued) of
// an account that has code in the new canonical state. The candidates are
// authorities of SetCode txs in the newly applied blocks, or every pooled
// sender on the first reset / when the new blocks could not be enumerated.
// Caller holds pool.mu; Profile 1 only.
func (pool *TxsPool) evictCodeSenders(authorities map[types.Address]struct{}, fullSweep bool) {
	if !pool.chainconfig.IsProfile1() {
		return
	}
	var cands []types.Address
	if fullSweep {
		pool.codeSwept = true
		seen := make(map[types.Address]struct{}, len(pool.pending)+len(pool.queue))
		for a := range pool.pending {
			seen[a] = struct{}{}
		}
		for a := range pool.queue {
			seen[a] = struct{}{}
		}
		for a := range authorities {
			seen[a] = struct{}{}
		}
		for a := range seen {
			cands = append(cands, a)
		}
	} else {
		for a := range authorities {
			cands = append(cands, a)
		}
	}
	for _, addr := range cands {
		var hashes []types.Hash
		if l := pool.pending[addr]; l != nil {
			for _, tx := range l.Flatten() {
				hashes = append(hashes, tx.Hash())
			}
		}
		if l := pool.queue[addr]; l != nil {
			for _, tx := range l.Flatten() {
				hashes = append(hashes, tx.Hash())
			}
		}
		if len(hashes) == 0 || !pool.hasCode(addr) {
			continue
		}
		for _, h := range hashes {
			pool.removeTx(h, true)
		}
		log.Debug("Evicted pooled transactions of account with code", "addr", addr, "count", len(hashes))
	}
}
