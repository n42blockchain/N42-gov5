package internal

import (
	"context"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/blspool"
	"github.com/n42blockchain/N42/internal/consensus"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// P1LogChainForTest is a profile-1 node (hotstuff, QMDB, deferred execution
// at depth 1) for tests outside this package: a real BlockChain over its own
// MDBX directory that imports profile-1 blocks through InsertChain.
type P1LogChainForTest struct {
	t       *testing.T
	DB      kv.RwDB
	Chain   *BlockChain
	Config  *params.ChainConfig
	Blocks  []*block.Block // Blocks[i] is block i+1
	Sender  types.Address
	b       *p1Builder
	node    *p1Node
	genesis *block.Block
	hs      *hotstuff.HotStuff
	parent  *block.Header
	carried rawdb.ExecutedResult
}

// NewP1LogChainForTest opens the genesis of the profile-1 v1 test chain.
func NewP1LogChainForTest(t *testing.T) *P1LogChainForTest {
	t.Helper()
	saved := block.UseEthereumTxRoot
	t.Cleanup(func() { block.UseEthereumTxRoot = saved })
	modules.N42Init()
	prevCfg := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevCfg })

	g := cupGenesis(t)
	cfg := g.Config
	db := openP1DB(t, t.TempDir())
	var genesis *block.Block
	if err := db.Update(context.Background(), func(tx kv.RwTx) error {
		var err error
		if genesis, _, err = (&GenesisBlock{GenesisConfig: g}).Write(tx); err != nil {
			return err
		}
		return rawdb.WriteChainConfig(tx, genesis.Hash(), cfg)
	}); err != nil {
		t.Fatal(err)
	}
	hs := hotstuff.New(cfg.HotStuff, cfg)
	cp := cfg.HotStuff.CommitteePool
	seed, err := hexutil.Decode(cp.SeedHex)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := blspool.NewSimulatedPool(blspool.PoolConfig{Seed: [32]byte(seed), PoolSize: cp.PoolSize, CommitteeSize: cp.CommitteeSize, RampBlocks: cp.RampBlocks})
	if err != nil {
		t.Fatal(err)
	}
	hs.SetCommitteeEvidence(pool, nil)
	hs.SetRewardFunc(func(*params.ChainConfig, *state.IntraBlockState, *block.Header, consensus.N42ChainHeaderReader) ([]*block.Reward, map[types.Address]*uint256.Int, error) {
		return nil, nil, nil
	})
	key, sender := v3Key(t)
	b := &p1Builder{t: t, cfg: cfg, hs: hs, pool: pool, sks: v1SecretKeys(t),
		identity: hotstuff.H2V4ChainIdentity{ChainID: cfg.ChainID.Uint64(), GenesisHash: genesis.Hash()},
		key:      key, signer: transaction.LatestSignerForChainID(cfg.ChainID)}
	node := startP1Node(t, db, genesis, cfg, hs)
	// BlockChain.Start starts the commit-time log announcer; this fixture
	// does not run Start (its background loops), so start the announcer
	// alone, before the first commit as Start does.
	node.bc.startCommitLogs()
	parent := genesis.Header().(*block.Header)
	carried := rawdb.ExecutedResult{Root: parent.Root, ReceiptHash: parent.ReceiptHash, Bloom: parent.Bloom, GasUsed: parent.GasUsed, RequestsHash: *parent.RequestsHash}
	return &P1LogChainForTest{t: t, DB: db, Chain: node.bc, Config: cfg, Sender: sender,
		b: b, node: node, genesis: genesis, hs: hs, parent: parent, carried: carried}
}

// Restart closes the chain and opens a new BlockChain over the same
// database, running the full BlockChain.Start (start-up repairs included).
func (c *P1LogChainForTest) Restart() {
	c.t.Helper()
	if err := c.Chain.Close(); err != nil {
		c.t.Fatalf("close: %v", err)
	}
	node := startP1Node(c.t, c.DB, c.genesis, c.Config, c.hs)
	if err := node.bc.Start(); err != nil {
		c.t.Fatalf("start: %v", err)
	}
	c.node, c.Chain = node, node.bc
}

// Sign signs a transaction from Sender with the next nonce.
func (c *P1LogChainForTest) Sign(to *types.Address, value uint64, data []byte) *transaction.Transaction {
	return c.b.sign(to, value, data)
}

// Add seals the next block with txs, imports it and commits its parent (the
// block carries the parent's commit QC), returning the new block and its
// executed result.
func (c *P1LogChainForTest) Add(txs ...*transaction.Transaction) (*block.Block, rawdb.ExecutedResult) {
	c.t.Helper()
	blk := c.b.child(c.parent, c.carried, txs)
	c.carried = c.node.insert(c.t, blk)
	c.parent = blk.Header().(*block.Header)
	if n := len(c.Blocks); n > 0 {
		if err := c.Chain.CommitToCanonical(c.Blocks[n-1].Hash()); err != nil {
			c.t.Fatalf("commit block %d: %v", n, err)
		}
	}
	c.Blocks = append(c.Blocks, blk)
	return blk, c.carried
}

// CommitTip makes the newest block canonical before a child carries its
// commit QC (as a commit QC delivered by gossip would).
func (c *P1LogChainForTest) CommitTip() {
	c.t.Helper()
	if err := c.Chain.CommitToCanonical(c.Blocks[len(c.Blocks)-1].Hash()); err != nil {
		c.t.Fatalf("commit tip: %v", err)
	}
}

// AddUncommitted seals and imports the next block without committing its
// parent: a run of these is a range a later Commit makes canonical at once.
func (c *P1LogChainForTest) AddUncommitted(txs ...*transaction.Transaction) *block.Block {
	c.t.Helper()
	blk := c.b.child(c.parent, c.carried, txs)
	c.carried = c.node.insert(c.t, blk)
	c.parent = blk.Header().(*block.Header)
	c.Blocks = append(c.Blocks, blk)
	return blk
}

// Commit makes block n (1-based) and its uncommitted ancestors canonical.
func (c *P1LogChainForTest) Commit(n int) {
	c.t.Helper()
	if err := c.Chain.CommitToCanonical(c.Blocks[n-1].Hash()); err != nil {
		c.t.Fatalf("commit block %d: %v", n, err)
	}
}
