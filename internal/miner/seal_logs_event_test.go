package miner

import (
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/internal/consensus"
	event "github.com/n42blockchain/N42/modules/event/v2"
	"github.com/n42blockchain/N42/params"
)

// mnTLogCreate signs a contract creation whose constructor emits LOG0.
func (f *mnTChainFixture) mnTLogCreate(tb testing.TB, senderIdx int) *transaction.Transaction {
	tb.Helper()
	from := f.Senders[senderIdx]
	nonce := f.nonces[from]
	f.nonces[from] = nonce + 1
	signed, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{
		ChainID:   uint256.MustFromBig(f.Config.ChainID),
		Nonce:     nonce,
		GasTipCap: uint256.NewInt(2_000_000_000),
		GasFeeCap: uint256.NewInt(1_000_000_000_000),
		Gas:       500_000,
		Value:     uint256.NewInt(0),
		Data:      []byte{0x60, 0x00, 0x60, 0x00, 0xa0, 0x00}, // PUSH1 0, PUSH1 0, LOG0, STOP
	}), f.Signer, f.SenderKeys[senderIdx])
	require.NoError(tb, err)
	return signed
}

// sealLogsEvents seals one block holding a log on a chain of the given
// consensus and returns how many NewLogsEvent the seal produced, and whether
// its head event calls the block a candidate. The engine
// type decides (internal.LogsEventAtCommit), so the chain runs an engine of
// that type, not just a config naming it.
func sealLogsEvents(t *testing.T, ctype params.ConsensusType) (n int, candidate bool) {
	var engine consensus.Engine = mnTFakerEngine{}
	if ctype == params.HotStuffConsensus {
		engine = leadHSEngine{}
	}
	f := mnTNewChainFixtureWithEngine(t, engine, func(cfg *params.ChainConfig, _ conf.GenesisAlloc) { cfg.Consensus = ctype })
	ch := make(chan common.NewLogsEvent, 4)
	sub, err := event.GlobalEvent.Subscribe(ch)
	require.NoError(t, err)
	defer sub.Unsubscribe()
	heads := make(chan common.ChainHighestBlock, 4)
	headSub, err := event.GlobalEvent.Subscribe(heads)
	require.NoError(t, err)
	defer headSub.Unsubscribe()

	w := mnTBareWorker(t, f, &mnTStubTxsPool{pending: mnTByAddr(f.Senders[0], f.mnTLogCreate(t, 0))})
	w.coinbase = f.Coinbase
	tk := mnTSealOneBlock(t, w, f)
	require.Len(t, tk.block.Transactions(), 1)
	w.mu.Lock()
	w.pendingTasks[w.engine.SealHash(tk.block.Header())] = tk
	w.mu.Unlock()
	w.handleSealed(tk.block)

	seen := false
	timeout := time.After(300 * time.Millisecond)
	for {
		select {
		case ev := <-ch:
			if len(ev.Logs) > 0 && ev.Logs[0].BlockNumber.Uint64() == tk.block.Number64().Uint64() {
				n++
			}
		case ev := <-heads:
			if ev.Block.Hash() == tk.block.Hash() {
				seen, candidate = true, ev.Candidate
			}
		case <-timeout:
			require.True(t, seen, "no head event for the sealed block")
			return n, candidate
		}
	}
}

// On HotStuff a sealed block is only a candidate: the leader announces no
// logs for it at seal time (it may never commit; a committed block's logs
// are announced by the chain's commit path). Other chains keep announcing
// at seal time. The head event of the seal says the same.
func TestSealedBlockLogsEvent(t *testing.T) {
	if n, candidate := sealLogsEvents(t, params.HotStuffConsensus); n != 0 || !candidate {
		t.Errorf("HotStuff leader announced %d log events for a sealed, uncommitted block, candidate %v", n, candidate)
	}
	if n, candidate := sealLogsEvents(t, params.Faker); n != 1 || candidate {
		t.Errorf("non-HotStuff seal announced %d log events, want 1; candidate %v", n, candidate)
	}
}
