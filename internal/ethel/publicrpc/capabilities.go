// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// eth_capabilities: which blocks and states this node can answer for, so that a
// router sends it only the queries it can serve.

package publicrpc

import (
	"context"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/ethel/rpccaps"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules/rawdb"
)

// CapabilitiesAPI serves eth_capabilities.
type CapabilitiesAPI struct{ svc *Service }

type capabilityHead struct {
	Number hexutil.Uint64 `json:"number"`
	Hash   types.Hash     `json:"hash"`
}

type capability struct {
	Disabled    bool            `json:"disabled"`
	OldestBlock *hexutil.Uint64 `json:"oldestBlock,omitempty"`
}

type capabilities struct {
	Head        capabilityHead `json:"head"`
	State       capability     `json:"state"`
	Tx          capability     `json:"tx"`
	Logs        capability     `json:"logs"`
	Receipts    capability     `json:"receipts"`
	Blocks      capability     `json:"blocks"`
	StateProofs capability     `json:"stateproofs"`
}

// Capabilities implements eth_capabilities.
func (c CapabilitiesAPI) Capabilities(ctx context.Context) (*capabilities, error) {
	var out capabilities
	err := c.svc.db.View(ctx, func(tx kv.Tx) error {
		bounds, _, err := rawdb.ReadSnapshotBounds(tx)
		if err != nil {
			return err
		}
		head := headBlockNumber(tx)
		hash, err := rawdb.ReadCanonicalHash(tx, head)
		if err != nil {
			return err
		}
		out.Head = capabilityHead{hexutil.Uint64(head), hash}

		from := func(method string, oldest uint64) capability {
			if rpccaps.Serviceable(c.svc.cfg.Mode, method, rpccaps.Historical) == rpccaps.No {
				if rpccaps.Serviceable(c.svc.cfg.Mode, method, rpccaps.Latest) == rpccaps.No {
					return capability{Disabled: true}
				}
				oldest = head
			}
			return capability{OldestBlock: (*hexutil.Uint64)(&oldest)}
		}
		out.State = from("eth_getBalance", bounds.StateFrom)
		out.Blocks = from("eth_getBlockTransactionCountByNumber", bounds.Number)
		out.Tx = from("eth_getTransactionByHash", bounds.Number)
		out.Receipts = from("eth_getTransactionReceipt", bounds.Number)
		out.Logs = from("eth_getLogs", bounds.Number)
		out.StateProofs = from("eth_getProof", bounds.StateFrom)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}
