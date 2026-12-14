package internal

import (
	"errors"
	"fmt"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/misc"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

// EnableStrictParis is set before any service starts. Normal sync must
// never call Process or the legacy nil-state fast path on this instance.
func (bc *BlockChain) EnableStrictParis() { bc.strictParis = true }

// parisTD reads uncommitted difficulty without pre-populating the chain cache.
type parisTD struct{ tx kv.Tx }

func (d parisTD) GetTd(h types.Hash, n *uint256.Int) *uint256.Int {
	td, e := rawdb.ReadTd(d.tx, h, n.Uint64())
	if e != nil {
		return nil
	}
	return td
}

// CommitParis atomically publishes the already staged state, checkpoint,
// receipts and canonical indexes. The caller owns rollback until Commit.
// This is the final write stage, never an RPC accepting a verification flag.
func (bc *BlockChain) CommitParis(tx kv.RwTx, b *block.Block, rs block.Receipts, verify func() error) error {
	bc.lock.Lock()
	defer bc.lock.Unlock()
	if !commitment.ParisHistoryEnabled() || bc.insertStopped() || bc.ctx.Err() != nil || !bc.mptEnabled || bc.strictParis != (verify != nil) {
		return errors.New("mode or shutdown")
	}
	p := bc.CurrentBlock()
	h := b.Header().(*block.Header)
	n := h.Number.Uint64()
	if n != p.Number64().Uint64()+1 || b.ParentHash() != p.Hash() || rawdb.ReadHeadBlockHash(tx) != p.Hash() {
		return errors.New("stale parent")
	}
	if h.UncleHash != hash.EmptyUncleHash || h.Difficulty.Cmp(bc.engine.CalcDifficulty(bc, h.Time, p.Header())) != 0 ||
		h.Time <= p.Time() || h.Time > uint64(time.Now().Unix())+15 || h.GasLimit != p.GasLimit() || h.GasUsed > h.GasLimit ||
		len(h.Extra) != 0 || h.Nonce.Uint64() != 0 || h.MixDigest != (types.Hash{}) || h.WithdrawalsHash != nil || h.ExcessBlobGas != nil || h.BlobGasUsed != nil || h.ParentBeaconRoot != nil || h.RequestsHash != nil ||
		h.SlotNumber != nil || h.BlockAccessListHash != nil || h.MobileRegistryRoot != nil {
		return errors.New("native Paris header")
	}
	fee, _ := uint256.FromBig(misc.CalcBaseFee(bc.chainConfig, p.Header().(*block.Header)))
	if !fee.Eq(h.BaseFee) {
		return errors.New("base fee")
	}
	if e := bc.engine.VerifyHeader(bc, h, true); e != nil {
		return e
	}
	if e := bc.engine.VerifyUncles(bc, b); e != nil {
		return e
	}
	if e := bc.validator.ValidateBody(b); e != nil {
		return e
	}
	var gas uint64
	if len(rs) > 0 {
		gas = rs[len(rs)-1].CumulativeGasUsed
	}
	if len(rs) != len(b.Transactions()) {
		return errors.New("receipt count")
	}
	if e := bc.validator.ValidateState(b, nil, rs, gas); e != nil {
		return e
	}
	root, e := commitment.ReadHistoricalMPTRoot(tx, n)
	if e != nil || root != b.StateRoot() {
		return fmt.Errorf("state root mismatch %s", root)
	}
	if verify != nil {
		if e := verify(); e != nil {
			return e
		}
	}
	td, e := rawdb.ReadTd(tx, p.Hash(), n-1)
	if e != nil || td == nil {
		return errors.New("parent TD")
	}
	td = new(uint256.Int).Add(td, h.Difficulty)
	if e = rawdb.WriteTd(tx, b.Hash(), n, td); e != nil {
		return e
	}
	adopt, e := NewForkChoice(parisTD{tx}, nil).ReorgNeeded(p.Header(), h)
	if e != nil || !adopt {
		return errors.New("fork choice")
	}
	if e = writeBlockRecords(tx, b, rs); e != nil {
		return e
	}
	for _, t := range b.Transactions() {
		if e = tx.Put(modules.TxLookup, t.Hash().Bytes(), h.Number.Bytes()); e != nil {
			return e
		}
	}
	if e = rawdb.WriteCanonicalHash(tx, b.Hash(), n); e != nil {
		return e
	}
	if e = rawdb.WriteHeadHeaderHash(tx, b.Hash()); e != nil {
		return e
	}
	if e = tx.Put(modules.HeadBlockKey, []byte(modules.HeadBlockKey), b.Hash().Bytes()); e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	bc.tdCache.Add(b.Hash(), td)
	bc.currentBlock.Store(b)
	return nil
}

func writeBlockRecords(tx kv.RwTx, concreteBlock *block.Block, receipts block.Receipts) error {
	blockNumber := concreteBlock.Number64()
	if len(receipts) > 0 {
		if err := rawdb.AppendReceipts(tx, blockNumber.Uint64(), receipts); err != nil {
			return err
		}
		if err := rawdb.WriteLogIndex(tx, blockNumber.Uint64(), receipts); err != nil {
			return err
		}
	}
	if err := rawdb.WriteBlock(tx, concreteBlock); err != nil {
		return err
	}

	return nil
}
