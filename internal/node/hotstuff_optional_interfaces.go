// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package node

import (
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/internal/miner"
	n42sync "github.com/n42blockchain/N42/internal/sync"
	"github.com/n42blockchain/N42/internal/syncanchor"
)

// These interfaces are found by type assertion at run time: a renamed method
// would switch the feature off without a word.
var (
	_ n42sync.PassedBlockNotifier     = (*hotstuff.Service)(nil)
	_ n42sync.CommittedHeaderNotifier = (*hotstuff.Service)(nil)
	_ n42sync.CommittedBlockHolder    = (*hotstuff.Service)(nil)
	_ n42sync.CertifiedRangeTaker     = (*hotstuff.Service)(nil)
	_ n42sync.CertifiedRangeTaker     = (*hotstuff.DecideFollower)(nil)
	_ n42sync.BlockNamer              = (*hotstuff.Service)(nil)
	_ n42sync.BlockNamer              = (*hotstuff.DecideFollower)(nil)
	_ n42sync.AppliedBlockListener    = (*hotstuff.DecideFollower)(nil)
	_ n42sync.ExecutedBlockCommitter  = (*hotstuff.DecideFollower)(nil)
	_ syncanchor.Verifier             = (*hotstuff.DecideFollower)(nil)
	_ hotstuff.CommitLineageChecker   = (*miner.Miner)(nil)

	_ interface {
		CatchUpToHash(types.Hash)
		CatchUpToParent(types.Hash)
	} = (*n42sync.Service)(nil)
)
