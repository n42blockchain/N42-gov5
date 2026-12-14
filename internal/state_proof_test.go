package internal

import (
	"errors"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/lib/ethmpt"
	"github.com/n42blockchain/N42/lib/jmt"
	"github.com/n42blockchain/N42/lib/kv/memdb"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rpc/jsonrpc"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/modules/state/commitment"
)

func newTestJMTCommitment() *commitment.JMTCommitment {
	store := jmt.NewMemStore()
	tree := jmt.New(store)
	return commitment.NewJMTCommitment(tree)
}

func TestStateProofDescriptorDefaultsToHashOnly(t *testing.T) {
	bc := &BlockChain{}

	desc := bc.StateProofDescriptor()
	if desc.Backend != StateProofBackendHashOnly {
		t.Fatalf("expected hash-only backend, got %q", desc.Backend)
	}
	if desc.HeaderStateRootScheme != state.RootSchemeLegacyKeccak {
		t.Fatalf("expected legacy-keccak header root scheme, got %q", desc.HeaderStateRootScheme)
	}
	if desc.ProofRootScheme != state.RootSchemeUnknown {
		t.Fatalf("expected unknown proof root scheme, got %q", desc.ProofRootScheme)
	}
	if desc.StorageHash != StorageHashSemanticsQueryTupleKeccak {
		t.Fatalf("expected query-tuple-keccak storage hash semantics, got %q", desc.StorageHash)
	}
}

func TestJMTProofDescriptorSeparatesProofAndHeaderSchemes(t *testing.T) {
	bc := &BlockChain{}
	jmtCommit := newTestJMTCommitment()

	bc.SetJMTCommitment(jmtCommit)
	desc := bc.StateProofDescriptor()
	if desc.Backend != StateProofBackendJMT {
		t.Fatalf("expected jmt backend, got %q", desc.Backend)
	}
	if desc.ProofRootScheme != state.RootSchemeJMTBlake3 {
		t.Fatalf("expected jmt proof root scheme, got %q", desc.ProofRootScheme)
	}
	if desc.HeaderStateRootScheme != state.RootSchemeLegacyKeccak {
		t.Fatalf("expected legacy header scheme before JMT block processing, got %q", desc.HeaderStateRootScheme)
	}

	bc.SetRootComputer(commitment.NewJMTRootComputer(jmtCommit))
	bc.EnableJMTForBlockProcessing()
	desc = bc.StateProofDescriptor()
	if desc.HeaderStateRootScheme != state.RootSchemeJMTBlake3 {
		t.Fatalf("expected jmt header scheme once block processing is enabled, got %q", desc.HeaderStateRootScheme)
	}
}

func TestQMDBProofDescriptorReportsQMDBHeaderScheme(t *testing.T) {
	bc := &BlockChain{}
	bc.SetQMDBRootComputer(commitment.NewQMDBRootComputer())
	bc.SetStateProofProvider(NewQMDBStateProofProvider(nil))

	desc := bc.StateProofDescriptor()
	if desc.Backend != StateProofBackendQMDB {
		t.Fatalf("expected QMDB backend, got %q", desc.Backend)
	}
	if desc.HeaderStateRootScheme != state.RootSchemeQMDB {
		t.Fatalf("expected QMDB header root scheme, got %q", desc.HeaderStateRootScheme)
	}
}

func TestJMTStateProofProviderStorageHashMatchesCurrentQueryTupleScheme(t *testing.T) {
	provider := NewJMTStateProofProvider(newTestJMTCommitment())
	slots := []types.Hash{
		types.HexToHash("0x1"),
		types.HexToHash("0x2"),
	}
	values := []*uint256.Int{
		uint256.NewInt(0x11),
		uint256.NewInt(0x22),
	}

	got, err := provider.StorageHash(nil, types.Address{}, slots, values, jsonrpc.BlockNumberOrHash{})
	if err != nil {
		t.Fatalf("StorageHash failed: %v", err)
	}

	var expectedData []byte
	for i, slot := range slots {
		expectedData = append(expectedData, slot.Bytes()...)
		word := values[i].Bytes32()
		expectedData = append(expectedData, word[:]...)
	}
	want := crypto.Keccak256Hash(expectedData)
	if got != want {
		t.Fatalf("unexpected storage hash: got %s want %s", got, want)
	}
}

func TestEthereumMPTStateProofProviderAccountProofLatest(t *testing.T) {
	db := memdb.NewTestDB(t)
	tx := memdb.BeginRw(t, db)
	defer tx.Rollback()

	var addr types.Address
	addr[19] = 0x42
	acct := account.NewAccount()
	acct.Initialised = true
	acct.Nonce = 7
	acct.Balance.SetUint64(12345)
	if err := tx.Put(modules.Account, addr[:], acct.MarshalV2()); err != nil {
		t.Fatalf("seed account: %v", err)
	}

	rc := commitment.NewMPTRootComputer()
	rc.SetStateReader(commitment.NewPlainStateMPTReader(tx))
	root, err := rc.ComputeRoot(map[types.Address]*account.StateAccount{addr: &acct}, nil)
	if err != nil {
		t.Fatalf("ComputeRoot: %v", err)
	}

	provider := NewEthereumMPTStateProofProvider(rc)
	proofHex, err := provider.AccountProof(tx, addr, jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.LatestBlockNumber))
	if err != nil {
		t.Fatalf("AccountProof: %v", err)
	}
	if len(proofHex) == 0 {
		t.Fatal("AccountProof returned no proof nodes")
	}

	proof, err := ethmpt.DecodeHexProof(proofHex)
	if err != nil {
		t.Fatalf("DecodeHexProof: %v", err)
	}
	accountRLP, err := ethmpt.VerifyAccountProof(root, addr, proof)
	if err != nil {
		t.Fatalf("VerifyAccountProof: %v", err)
	}
	decoded, err := ethmpt.DecodeStateAccount(accountRLP)
	if err != nil {
		t.Fatalf("DecodeStateAccount: %v", err)
	}
	if decoded.Nonce != acct.Nonce || decoded.Balance.Cmp(&acct.Balance) != 0 {
		t.Fatalf("decoded account mismatch: nonce=%d balance=%s", decoded.Nonce, decoded.Balance)
	}

	if _, err := provider.AccountProof(tx, addr, jsonrpc.BlockNumberOrHashWithNumber(jsonrpc.BlockNumber(1))); !errors.Is(err, ErrHistoricalMPTProofNotImplemented) {
		t.Fatalf("expected historical proof error, got %v", err)
	}
}

func TestEthereumMPTStateProofProviderFailsClosed(t *testing.T) {
	provider := NewEthereumMPTStateProofProvider()
	desc := provider.Descriptor()

	if desc.Backend != StateProofBackendEthereumMPT {
		t.Fatalf("expected ethereum-mpt backend, got %q", desc.Backend)
	}
	if desc.ProofRootScheme != state.RootSchemeEthereumMPT {
		t.Fatalf("expected ethereum-mpt proof root scheme, got %q", desc.ProofRootScheme)
	}
	if desc.Semantics != StateProofSemanticsCanonicalEIP1186 {
		t.Fatalf("expected canonical-eip1186 semantics, got %q", desc.Semantics)
	}
	if desc.StorageHash != StorageHashSemanticsCanonicalTrieRoot {
		t.Fatalf("expected canonical trie-root storage hash semantics, got %q", desc.StorageHash)
	}

	if _, err := provider.AccountProof(nil, types.Address{}, jsonrpc.BlockNumberOrHash{}); !errors.Is(err, ErrCanonicalStateProofNotImplemented) {
		t.Fatalf("expected canonical-not-implemented error from AccountProof, got %v", err)
	}
	if _, err := provider.StorageProof(nil, types.Address{}, types.Hash{}, jsonrpc.BlockNumberOrHash{}); !errors.Is(err, ErrCanonicalStateProofNotImplemented) {
		t.Fatalf("expected canonical-not-implemented error from StorageProof, got %v", err)
	}
	if _, err := provider.StorageHash(nil, types.Address{}, nil, nil, jsonrpc.BlockNumberOrHash{}); !errors.Is(err, ErrCanonicalStateProofNotImplemented) {
		t.Fatalf("expected canonical-not-implemented error from StorageHash, got %v", err)
	}
}
