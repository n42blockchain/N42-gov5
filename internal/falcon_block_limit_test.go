package internal

import (
	"encoding/json"
	"math/big"
	"os"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/crypto/falcon"
)

type falconBlockVector struct {
	About string            `json:"about"`
	Cases []falconBlockCase `json:"cases"`
}

type falconBlockCase struct {
	Name         string   `json:"name"`
	GasLimit     uint64   `json:"gasLimit"`
	Transactions []string `json:"transactions"`
	Valid        bool     `json:"valid"`
}

// Standard PQ-1, amendment 6: floor(gas limit / 80,000) transactions of type
// 0x05 are valid in a block, one more is not, at the vote and at import; the
// leader stops at the number and still takes other types.
func TestFalconBlockLimitVector(t *testing.T) {
	const path = "testdata/profile1/pq/block-limit.json"
	if os.Getenv("N42_WRITE_FIXTURES") == "1" {
		writeFalconBlockVector(t, path)
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var v falconBlockVector
	require.NoError(t, json.Unmarshal(raw, &v))
	require.Len(t, v.Cases, 2)

	cfg := *profile1RulesTestConfig()
	cfg.PQTxBlock = big.NewInt(0)
	signer := transaction.NewFalconTransactionSigner(cfg.ChainID)
	for _, c := range v.Cases {
		var txs []*transaction.Transaction
		reader := &glamMapReader{accounts: map[types.Address]*account.StateAccount{}}
		rich := func(a types.Address) {
			acc := account.NewAccount()
			acc.Initialised = true
			acc.Balance.Set(uint256.NewInt(1e18))
			acc.CodeHash = crypto.Keccak256Hash(nil)
			reader.accounts[a] = &acc
		}
		for _, s := range c.Transactions {
			tx, err := transaction.DecodeEthereumTransaction(hexutil.MustDecode(s))
			require.NoError(t, err)
			from, err := transaction.Sender(signer, tx)
			require.NoError(t, err)
			rich(from)
			txs = append(txs, tx)
		}
		limit := c.GasLimit / 80_000
		require.Equal(t, c.Valid, uint64(len(txs)) == limit, c.Name)

		slot := uint64(1)
		header := &block.Header{Number: uint256.NewInt(1), Time: 1000, GasLimit: c.GasLimit, BaseFee: uint256.NewInt(7), Difficulty: uint256.NewInt(0), SlotNumber: &slot}
		check := func(err error) {
			t.Helper()
			if c.Valid {
				require.NoError(t, err, c.Name)
			} else {
				require.ErrorIs(t, err, ErrTooManyPQTxs, c.Name)
			}
		}
		_, err := deferredTxPlan(&cfg, header, txs)
		check(err)
		header.TxHash = block.TxRootOf(block.NewBlock(header, txs), header.Time)
		check((&BlockValidator{config: &cfg}).validateBodyTxs(block.NewBlock(header, txs), 1))

		// The leader: everything up to the number, then only another type;
		// a bundle taken back frees its place.
		b := NewDeferredIncludability(&cfg, header, reader)
		require.NotNil(t, b)
		for i, tx := range txs {
			adm, err := b.Check(tx)
			if uint64(i) >= limit {
				require.ErrorIs(t, err, ErrDeferredNotIncludable)
				continue
			}
			require.NoError(t, err)
			mark := b.Snapshot()
			b.Take(adm)
			b.RevertToSnapshot(mark)
			b.Take(adm)
		}
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		rich(crypto.PubkeyToAddress(key.PublicKey))
		to := types.Address{0xbe}
		other, err := transaction.SignTx(transaction.NewTx(&transaction.DynamicFeeTx{ChainID: uint256.MustFromBig(cfg.ChainID), GasTipCap: uint256.NewInt(1), GasFeeCap: uint256.NewInt(100), Gas: 21000, To: &to, Value: uint256.NewInt(1)}), transaction.LatestSignerForChainID(cfg.ChainID), key)
		require.NoError(t, err)
		_, err = b.Check(other)
		require.NoError(t, err)
	}
}

func writeFalconBlockVector(t *testing.T, path string) {
	v := falconBlockVector{About: "Standard PQ-1, amendment 6: a Profile 1 block with these transactions (chain id 1, base fee 7, each sender with 1 ether and nonce 0, rules of Amsterdam) holds as many of type 0x05 as its gas limit allows, or one more. Only the number decides. Public test keys, never fund them."}
	var all []string
	for i := byte(1); i <= 4; i++ {
		seed := make([]byte, falcon.SeedSize)
		seed[0] = i
		pk, sk, err := falcon.NewKeyFromSeed(seed)
		require.NoError(t, err)
		p := &transaction.PostQuantumTx{ChainID: uint256.NewInt(1), GasTipCap: uint256.NewInt(2), GasFeeCap: uint256.NewInt(100), Gas: 21000, To: &types.Address{0xee}, Value: uint256.NewInt(1), PubKeyData: pk.Bytes()}
		require.NoError(t, transaction.SignPQTransaction(p, sk))
		enc, err := transaction.EncodeEthereumTransaction(transaction.NewTx(p))
		require.NoError(t, err)
		all = append(all, hexutil.Encode(enc))
	}
	v.Cases = []falconBlockCase{
		{"exactly the number: 3 at 319,999 gas", 319_999, all[:3], true},
		{"one more: 4 at 319,999 gas", 319_999, all, false},
	}
	out, err := json.MarshalIndent(v, "", " ")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll("testdata/profile1/pq", 0o755))
	require.NoError(t, os.WriteFile(path, append(out, '\n'), 0o644))
}
