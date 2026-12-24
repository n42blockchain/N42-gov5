package sync

import (
	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p"
)

type Option func(s *Service) error

func WithP2P(p2p p2p.P2P) Option {
	return func(s *Service) error {
		s.cfg.p2p = p2p
		return nil
	}
}

func WithChainService(chain common.IBlockChain) Option {
	return func(s *Service) error {
		s.cfg.chain = chain
		return nil
	}
}

func WithInitialSync(initialSync Checker) Option {
	return func(s *Service) error {
		s.cfg.initialSync = initialSync
		return nil
	}
}

// WithOverrideGenesisHash overrides the genesis hash used for fork digest
// calculation. Used in compat mode where the actual genesis hash differs
// from the legacy value due to Header struct changes.
func WithOverrideGenesisHash(h types.Hash) Option {
	return func(s *Service) error {
		s.cfg.overrideGenesisHash = &h
		return nil
	}
}

// WithEarliestBlock sets a function that returns the earliest available block
// number. P2P range requests for blocks before this number are rejected.
func WithEarliestBlock(fn func() uint64) Option {
	return func(s *Service) error {
		s.cfg.earliestBlock = fn
		return nil
	}
}

// BlockImportNotifier is called after a gossip block is imported into the chain.
// Used by HotStuff to learn that a proposed block is now locally available.
type BlockImportNotifier interface {
	NotifyBlockImported(hash types.Hash, txHash types.Hash)
	// NotifyBlockChecked: deferred execution -- the block passed the
	// pre-execution check (DeferredBlockChecker) and can be voted for once
	// its parent is imported.
	NotifyBlockChecked(hash types.Hash, parent types.Hash)
	// NotifyBlockRejected: the block failed validation on import; withdraw
	// any pre-import vote evidence for it.
	NotifyBlockRejected(hash types.Hash)
	// NotifyBlockHeaderKnown (S31): the block-push receive path has decoded
	// (or peeked) this block's header -- its parent hash is known, well
	// before the (possibly 160k-transaction) body finishes decoding or
	// CheckDeferredBlock runs. Lets a two-phase Round 1 prepare vote
	// evaluate the extends-rule immediately; Round 2's own execution
	// guarantee (NotifyBlockChecked/NotifyBlockImported) is unaffected.
	NotifyBlockHeaderKnown(hash types.Hash, parent types.Hash, number uint64)
}

// PassedBlockNotifier is implemented by a notifier that wants to hear again,
// with the header, that an applied block passed the check earlier. Its own
// records of checked blocks are bounded, so it may have dropped this one.
type PassedBlockNotifier interface {
	NotifyBlockPassedEarlier(header block.IHeader)
}

// CommittedHeaderNotifier is implemented by a notifier that takes the header of a
// block at or below the committed head which it asked for by hash.
type CommittedHeaderNotifier interface {
	NotifyCommittedHeader(header block.IHeader)
}

// CommittedBlockHolder is implemented by a notifier that takes the header of a block above
// the committed head that was fetched for a verified commit. hold: the block is not
// imported now. follow: the blocks up to it are asked for as a range.
type CommittedBlockHolder interface {
	HoldCommittedBlock(header block.IHeader) (hold, follow bool)
}

// CertifiedRangeTaker is implemented by a notifier that is told the blocks of a range, by
// rising height, whose last one is at or below a block that a verified commit certificate
// names. It is told before any of them is imported. The chain's execute gate compares each
// block with the commits known; for these a difference is two commits on two chains. anchor
// is the block that the certificate names, zero if that is not known.
type CertifiedRangeTaker interface {
	NoteCertifiedRange(hashes []types.Hash, anchor types.Hash)
}

// DeferredBlockChecker is implemented by the chain under deferred
// execution: checked is false before the fork; retry asks for the check to
// run again once the block's parent is applied.
type DeferredBlockChecker interface {
	CheckDeferredBlock(blk block.IBlock) (checked, retry bool, err error)
}

// WithBlockImportNotifier sets a notifier called after gossip blocks are imported.
func WithBlockImportNotifier(n BlockImportNotifier) Option {
	return func(s *Service) error {
		s.cfg.blockImportNotifier = n
		return nil
	}
}

// WithTxPool enables transaction gossip subscription. Received transactions
// are added to the pool via AddRemotes.
func WithTxPool(pool TxPool) Option {
	return func(s *Service) error {
		s.cfg.txPool = pool
		s.cfg.txGossipEnabled = pool != nil
		return nil
	}
}

// WithStateServing lets the node give the state of a committed block to
// joining nodes (rpc_statesync.go). Without it those protocols aren't registered.
func WithStateServing() Option {
	return func(s *Service) error {
		s.cfg.serveState = true
		return nil
	}
}
