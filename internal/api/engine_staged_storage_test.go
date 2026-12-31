// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package api

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"testing"
	"unicode"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/params"
)

// With call data, slot = word 0 and value = word 1; without, SELFDESTRUCT.
var slotContract = []byte{0x36, 0x60, 6, 0x57, 0x33, 0xff, 0x5b, 0x60, 32, 0x35, 0x60, 0, 0x35, 0x55, 0x00}

// slotContractInit returns slotContract; slotFactory runs it with CREATE2 and
// call data word 0 as the salt, so a destroyed contract can come back.
var slotContractInit = append(append([]byte{0x6e}, slotContract...), 0x60, 0, 0x52, 0x60, 15, 0x60, 17, 0xf3)
var slotFactory = append(append([]byte{0x77}, slotContractInit...), 0x60, 0, 0x52, 0x60, 0, 0x35, 0x60, 24, 0x60, 8, 0x60, 0, 0xf5, 0x00)

// contractChain drives an engine over blocks that make and destroy contracts.
type contractChain struct {
	*branchNode
	cfg     *params.ChainConfig
	rnd     *rand.Rand
	keys    []*ecdsa.PrivateKey
	time    uint64
	factory types.Address
}

func newContractChain(t *testing.T, seed int64) *contractChain {
	t.Helper()
	modules.N42Init()
	prevTables := kv.ChaindataTablesCfg
	kv.ChaindataTablesCfg = modules.N42TableCfg
	t.Cleanup(func() { kv.ChaindataTablesCfg = prevTables })
	zero := big.NewInt(0)
	c := &contractChain{rnd: rand.New(rand.NewSource(seed)), factory: types.Address{0xfa}, time: 1000}
	c.cfg = &params.ChainConfig{
		ChainID: big.NewInt(1), Consensus: params.Faker, HomesteadBlock: zero, TangerineWhistleBlock: zero,
		SpuriousDragonBlock: zero, ByzantiumBlock: zero, ConstantinopleBlock: zero, PetersburgBlock: zero,
		IstanbulBlock: zero, BerlinBlock: zero, LondonBlock: zero,
	}
	alloc := conf.GenesisAlloc{c.factory: {Balance: "0x0", Nonce: 1, Code: slotFactory}}
	for i := 0; i < 4; i++ {
		key, err := crypto.ToECDSA(crypto.Keccak256([]byte{byte(i), 0x77}))
		require.NoError(t, err)
		c.keys = append(c.keys, key)
		alloc[crypto.PubkeyToAddress(key.PublicKey)] = conf.GenesisAccount{Balance: "0x3635c9adc5dea00000"}
	}
	for i := 0; i < 300; i++ {
		alloc[types.BytesToAddress(crypto.Keccak256([]byte{byte(i), byte(i >> 8)})[12:])] = conf.GenesisAccount{Balance: "0x1"}
	}
	c.branchNode = newBranchNode(t, c.cfg, alloc, true)
	return c
}

func (c *contractChain) contract(salt byte) types.Address {
	return crypto.CreateAddress2(c.factory, types.BytesToHash([]byte{salt}), crypto.Keccak256(slotContractInit))
}

// run executes blocks of single letters, separated by spaces, and returns the
// first bad status: c creates the contract, s and u set slot 1 and 2, z empties
// slot 1, d destroys the contract; C, S and D do so with a second contract.
// With restart, every parent is the head and nothing is known of staged writes.
func (c *contractChain) run(t *testing.T, blocks string, restart bool) string {
	t.Helper()
	c.time += 12
	head, from := c.genesis, crypto.PubkeyToAddress(c.keys[0].PublicKey)
	nonce := uint64(0)
	for _, ops := range strings.Split(blocks, " ") {
		var txs []*transaction.Transaction
		for _, op := range ops {
			salt := byte(1)
			if unicode.IsUpper(op) {
				salt = 2
			}
			to, data := c.contract(salt), make([]byte, 64)
			data[31], data[63] = 1, 9
			switch unicode.ToLower(op) {
			case 'c':
				to, data = c.factory, types.BytesToHash([]byte{salt}).Bytes()
			case 'u':
				data[31] = 2
			case 'z':
				data[63] = 0
			case 'd':
				data = nil
			}
			tx, err := transaction.SignTx(transaction.NewTransaction(nonce, from, &to, uint256.NewInt(0), 300_000, uint256.NewInt(2_000_000_000), data),
				transaction.NewLondonSigner(c.cfg.ChainID), c.keys[0])
			require.NoError(t, err)
			nonce++
			txs = append(txs, tx)
		}
		if restart {
			resp, err := c.engine.ForkchoiceUpdatedV1(context.Background(), &ForkchoiceStateV1{HeadBlockHash: head}, nil)
			require.NoError(t, err)
			require.Equal(t, PayloadStatusValid, resp.PayloadStatus.Status)
			clear(c.api.engineOverlay.stateByHash)
		}
		c.pool.pending = map[types.Address][]*transaction.Transaction{from: txs}
		c.time += 12
		payload := c.fetch(t, c.start(t, head, c.time, 1))
		require.Len(t, payload.Transactions, len(txs))
		status, err := c.engine.NewPayloadV1(context.Background(), payload)
		require.NoError(t, err)
		if status.Status != PayloadStatusValid {
			return fmt.Sprintf("block %d: %s", payload.BlockNumber, statusString(status))
		}
		head = payload.BlockHash
	}
	return ""
}

// A block on a staged parent executes on the staged writes. They carry that a
// destroyed contract's storage is gone, also when the contract is back.
func TestStagedParentCarriesWipedStorage(t *testing.T) {
	c := newContractChain(t, 1)
	for _, blocks := range []string{"cs dc ", "CS D C ", "csu d cu s", "c su dcu dc  "} {
		require.Empty(t, c.run(t, blocks, false), "%q", blocks)
		require.Empty(t, c.run(t, blocks, true), "%q after a restart", blocks)
	}
	for i := 0; i < 150; i++ {
		blocks := make([]byte, 18)
		for k := range blocks {
			blocks[k] = "ccssuzddCSD   "[c.rnd.Intn(14)]
		}
		require.Empty(t, c.run(t, string(blocks), i%3 == 0), "%q", blocks)
	}
}
