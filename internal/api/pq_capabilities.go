package api

import (
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/params"
)

// PQAPI answers n42_getPQCapabilities. Unlike the rest of the n42 namespace it
// is offered on every endpoint: a wallet asks before it sends anything.
type PQAPI struct{ api *API }

// GetPQCapabilities lets wallets distinguish a configured Falcon transaction
// network from a legacy endpoint. No transaction or signing material is sent.
func (s *PQAPI) GetPQCapabilities() map[string]interface{} {
	out := map[string]interface{}{"protocol": "n42-pq-v1", "transactionType": "0x05", "algorithm": "Falcon-512",
		"signatureEncoding": "padded-666", "publicKeyMode": 0, "enabled": false,
		"signatureGas": hexutil.EncodeUint64(params.TxPQSignatureGas)}
	if s == nil || s.api == nil || s.api.GetChainConfig() == nil {
		return out
	}
	cfg := s.api.GetChainConfig()
	if cfg.ChainID != nil {
		out["chainId"] = "0x" + cfg.ChainID.Text(16)
	}
	if s.api.BlockChain() == nil {
		return out
	}
	head := s.api.BlockChain().CurrentBlock()
	if head != nil && head.Number64() != nil {
		out["enabled"] = cfg.IsPQTx(head.Number64().Uint64() + 1) // valid in the next block
	}
	return out
}
