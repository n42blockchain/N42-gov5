// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// GossipSub validator and subscriber for mempool transactions:
// validateTransactions decodes the standard Ethereum encoding, txSubscriber
// adds the transactions to the txPool via AddRemotes.

package sync

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/golang/snappy"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/log"
)

// txGossipReceived counts transactions accepted from gossip (diagnostic; the
// first and every 500th are logged at Info so a dead pipeline is visible).
var txGossipReceived atomic.Uint64

// validateTransactions decodes a transaction message for txSubscriber: what does
// not decode is rejected, a transaction type unknown here is ignored. The
// signatures are left to the pool.
func (s *Service) validateTransactions(_ context.Context, _ peer.ID, msg *pubsub.Message) (pubsub.ValidationResult, error) {
	// Bound the decompressed size before decoding. A corrupt snappy header is a
	// reject; a declared size over the batch cap is an ignore, not a reject,
	// because a peer may legitimately send one transaction larger than a batch
	// as a single raw message (some clients accept transactions well above the
	// cap), and such a message must not count against the sender.
	n, err := snappy.DecodedLen(msg.Data)
	if err != nil {
		return pubsub.ValidationReject, nil
	}
	if n > txBatchMaxBytes {
		return pubsub.ValidationIgnore, nil
	}
	m, err := s.decodePubsubMessage(msg)
	if err != nil {
		return pubsub.ValidationReject, nil
	}
	raw, ok := m.(*rawSSZBytes)
	if !ok {
		return pubsub.ValidationReject, nil
	}
	txs, err := decodeTxBatch(raw.data)
	if errors.Is(err, errNotABatch) {
		txs = make([]*transaction.Transaction, 1)
		txs[0], err = transaction.DecodeEthereumTransaction(raw.data)
	}
	if err != nil {
		log.Debug("Gossiped transactions don't decode", "err", err)
		if errors.Is(err, transaction.ErrTxTypeNotSupported) {
			return pubsub.ValidationIgnore, nil
		}
		return pubsub.ValidationReject, nil
	}
	msg.ValidatorData = txs
	return pubsub.ValidationAccept, nil
}

// txSubscriber handles the transactions validateTransactions decoded.
//
// A message is either a batch (txBatchMarker framing, see tx_batch_wire.go) or
// one transaction in the standard Ethereum encoding (legacy RLP or an EIP-2718
// typed envelope) — the single form remains accepted for peers publishing
// mid-rolling-upgrade. Neither encoding carries a sender field, so the sender
// is whatever the signature recovers to and a peer cannot assert one; the pool
// recovers it during validation, and a batch lets that recovery fan out across
// the pool's pre-warm workers instead of running once per message.
func (s *Service) txSubscriber(ctx context.Context, data any) error {
	txs, ok := data.([]*transaction.Transaction)
	if !ok {
		return nil
	}

	errs := s.cfg.txPool.AddRemotes(txs)
	accepted := uint64(0)
	for i, err := range errs {
		if err == nil {
			accepted++
		} else if i < len(txs) {
			log.Debug("Gossiped transaction rejected by pool", "hash", txs[i].Hash(), "err", err)
		}
	}
	if accepted > 0 {
		before := txGossipReceived.Add(accepted) - accepted
		if before == 0 || before/500 != (before+accepted)/500 {
			log.Info("tx gossip: receiving", "received", before+accepted)
		}
	}
	return nil
}
