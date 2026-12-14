package commitment

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/commitment/trie"
	"github.com/n42blockchain/N42/lib/rlp"
)

func TestStorageProofRetainsRootAndSeparatesAccounts(tester *testing.T) {
	for _, address := range []string{
		"0000000000000000000000000000000000000001",
		"0000000000000000000000000000000000000002",
	} {
		tester.Run(address, func(tester *testing.T) {
			context := context.Background()
			state := NewMockState(tester)
			patricia := NewHexPatriciaHashed(20, state)
			slot := make([]byte, 32)
			builder := NewUpdateBuilder().
				Balance("0000000000000000000000000000000000000001", 10).
				Storage("0000000000000000000000000000000000000001", hex.EncodeToString(slot), "01").
				Balance("0000000000000000000000000000000000000002", 20).
				Storage("0000000000000000000000000000000000000002", hex.EncodeToString(slot), "02")
			plainKeys, updates := builder.Build()
			require.NoError(tester, state.applyPlainUpdates(plainKeys, updates))
			process := WrapKeyUpdates(tester, ModeDirect, KeyToHexNibbleHash, plainKeys, updates)
			defer process.Close()
			root, err := patricia.Process(context, process, "storage-regression", nil, WarmupConfig{})
			require.NoError(tester, err)
			accountKey, err := hex.DecodeString(address)
			require.NoError(tester, err)
			witness := NewUpdates(ModeDirect, "", KeyToHexNibbleHash)
			defer witness.Close()
			witness.TouchPlainKey(string(accountKey), nil, witness.TouchAccount)
			witness.TouchPlainKey(string(append(append([]byte{}, accountKey...), slot...)), nil, witness.TouchStorage)
			proofTrie, witnessRoot, err := patricia.GenerateWitness(context, witness, nil, "storage-regression")
			require.NoError(tester, err)
			require.Equal(tester, root, witnessRoot)
			accountHash := crypto.Keccak256(accountKey)
			account, found := proofTrie.GetAccount(accountHash)
			require.True(tester, found)
			require.NotNil(tester, account)
			value := accountKey[len(accountKey)-1]
			slotHash := crypto.Keccak256(slot)
			leaf, err := rlp.EncodeToBytes([][]byte{append([]byte{0x20}, slotHash...), {value}})
			require.NoError(tester, err)
			require.Equal(tester, crypto.Keccak256Hash(leaf), account.Account.Root)
			require.NotEqual(tester, types.Hash{}, account.Account.Root)
			require.NotEqual(tester, trie.EmptyRoot, account.Account.Root)
			accountProof, err := proofTrie.Prove(accountHash, 0, false)
			require.NoError(tester, err)
			require.NotEmpty(tester, accountProof)
			require.Equal(tester, root, crypto.Keccak256(accountProof[0]))
			storageProof, err := proofTrie.ProveStorage(accountHash, slotHash)
			require.NoError(tester, err)
			require.Equal(tester, [][]byte{leaf}, storageProof)
		})
	}
}
