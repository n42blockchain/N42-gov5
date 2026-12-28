package sync

import (
	"bytes"
	"context"
	"testing"

	"github.com/golang/snappy"
	"github.com/holiman/uint256"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pubsubpb "github.com/libp2p/go-libp2p-pubsub/pb"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/p2p"
)

type syncURecordingTxPool struct {
	added []*transaction.Transaction
	errs  []error
}

func (p *syncURecordingTxPool) AddRemotes(txs []*transaction.Transaction) []error {
	p.added = append(p.added, txs...)
	if p.errs != nil {
		return p.errs
	}
	return make([]error, len(txs))
}
func (p *syncURecordingTxPool) GetTx(types.Hash) *transaction.Transaction { return nil }

func newSignedTestTx(t *testing.T, nonce uint64) *transaction.Transaction {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	chainID := uint256.NewInt(94)
	to := types.Address{0x11, 0x22, 0x33}
	signer := transaction.LatestSignerForChainID(chainID.ToBig())
	tx, err := transaction.SignNewTx(key, signer, &transaction.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: uint256.NewInt(1),
		GasFeeCap: uint256.NewInt(1e10),
		Gas:       21000,
		To:        &to,
		Value:     uint256.NewInt(1e18),
	})
	if err != nil {
		t.Fatalf("SignNewTx: %v", err)
	}
	return tx
}

// TestTxSubscriberAcceptsSingleTransaction covers txSubscriber's single
// path and the pool-accepted counting branch.
func TestTxSubscriberAcceptsSingleTransaction(t *testing.T) {
	tx := newSignedTestTx(t, 1)

	pool := &syncURecordingTxPool{}
	svc := &Service{cfg: &config{txPool: pool}}

	if err := svc.txSubscriber(context.Background(), []*transaction.Transaction{tx}); err != nil {
		t.Fatalf("txSubscriber: %v", err)
	}
	if len(pool.added) != 1 || pool.added[0].Hash() != tx.Hash() {
		t.Fatalf("expected the decoded tx to reach AddRemotes, got %v", pool.added)
	}
}

// TestTxSubscriberIgnoresWrongDataType covers the type-assertion guard.
func TestTxSubscriberIgnoresWrongDataType(t *testing.T) {
	svc := &Service{cfg: &config{txPool: &syncURecordingTxPool{}}}
	if err := svc.txSubscriber(context.Background(), "not-raw-bytes"); err != nil {
		t.Fatalf("txSubscriber() on wrong type = %v, want nil", err)
	}
}

// The topic check hands the decoded transactions on, rejects what does not
// decode and ignores a transaction type this node does not know.
func TestValidateTransactions(t *testing.T) {
	svc := &Service{cfg: &config{p2p: newFakeP2P(t)}}
	raw := func(nonce uint64) []byte {
		b, err := transaction.EncodeEthereumTransaction(newSignedTestTx(t, nonce))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	batch := func(raws ...[]byte) []byte {
		b, err := encodeTxBatch(raws)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	good, unknown := batch(raw(1), raw(2)), []byte{0x44, 0xc0}
	for _, c := range []struct {
		name string
		data []byte
		want pubsub.ValidationResult
		txs  int
	}{
		{"one transaction", raw(3), pubsub.ValidationAccept, 1},
		{"batch", good, pubsub.ValidationAccept, 2},
		{"truncated batch", good[:len(good)-1], pubsub.ValidationReject, 0},
		{"garbage", bytes.Repeat([]byte{0xff}, 16), pubsub.ValidationReject, 0},
		{"byte string", []byte{0x90}, pubsub.ValidationReject, 0},
		{"garbage in a batch", batch(raw(4), []byte{0x02, 0x01}), pubsub.ValidationReject, 0},
		{"single message over the cap", make([]byte, txBatchMaxBytes+1), pubsub.ValidationIgnore, 0},
		{"unknown type", unknown, pubsub.ValidationIgnore, 0},
		{"unknown type among good ones", batch(raw(5), unknown, raw(6)), pubsub.ValidationIgnore, 0},
	} {
		topic := svc.addDigestToTopic(p2p.TransactionTopicFormat, [4]byte{}) + svc.cfg.p2p.Encoding().ProtocolSuffix()
		msg := &pubsub.Message{Message: &pubsubpb.Message{Topic: &topic, Data: snappy.Encode(nil, c.data)}}
		got, err := svc.validateTransactions(context.Background(), "", msg)
		txs, _ := msg.ValidatorData.([]*transaction.Transaction)
		if err != nil || got != c.want || len(txs) != c.txs {
			t.Errorf("%s: %v with %d transactions, err %v; want %v with %d", c.name, got, len(txs), err, c.want, c.txs)
		}
	}
	topic := svc.addDigestToTopic(p2p.TransactionTopicFormat, [4]byte{}) + svc.cfg.p2p.Encoding().ProtocolSuffix()
	if got, _ := svc.validateTransactions(context.Background(), "", &pubsub.Message{Message: &pubsubpb.Message{Topic: &topic, Data: good}}); got != pubsub.ValidationReject {
		t.Errorf("not Snappy: %v", got)
	}
}

// TestTxSubscriberLogsRejectedTransactions covers the per-tx rejection
// branch when the pool returns an error for an accepted-into-pool call.
func TestTxSubscriberLogsRejectedTransactions(t *testing.T) {
	tx := newSignedTestTx(t, 2)
	pool := &syncURecordingTxPool{errs: []error{context.DeadlineExceeded}}
	svc := &Service{cfg: &config{txPool: pool}}

	if err := svc.txSubscriber(context.Background(), []*transaction.Transaction{tx}); err != nil {
		t.Fatalf("txSubscriber: %v", err)
	}
	if len(pool.added) != 1 {
		t.Fatalf("expected the tx to still reach AddRemotes, got %v", pool.added)
	}
}
