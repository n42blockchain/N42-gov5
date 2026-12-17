package internal

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/modules/state"
	"github.com/n42blockchain/N42/params"
)

// Block-level ecrecover fixture (cross-client divergence check). One block on
// a Profile-1 test genesis (chain id 4242, every fork at 0, so Prague and the
// Glamsterdam rules selected by amsterdamTime apply) with four transactions:
//
//	0 baseline: call an existing empty-code account with the ecrecover input
//	1 (a)      : call an EOA whose code is the EIP-7702 designator 0xef0100 || 0x01
//	2 (b)      : call an EOA delegated to a contract that STATICCALLs 0x01
//	3 (c)      : call a plain contract that STATICCALLs 0x01
//
// N42_UPDATE_ECREC_BLOCK=1 rewrites testdata/corpus/ecrecover-state/block-fixture.json.
// All keys are deterministic TEST keys (keccak of fixed strings).

const (
	ecrecBlockFile    = "../testdata/corpus/ecrecover-state/block-fixture.json"
	ecrecBlockUpdate  = "N42_UPDATE_ECREC_BLOCK"
	ecrecBlockSchema  = "n42-ecrecover-block-1"
	ecrecBlockChainID = 4242
	ecrecBlockSeed    = "n42-ecrecover-block-1/"
)

// STATICCALL(gas, 0x01, calldata[0:128], ret 0x80..0xa0) then record
// slot0 = RETURNDATASIZE, slot1 = mload(0x80), slot2 = GAS, slot3 = success.
const ecrecBlockProgHex = "60806000600037" + // CALLDATACOPY(0, 0, 0x80)
	"602060806080600060015afa" + // STATICCALL(GAS, 1, 0, 0x80, 0x80, 0x20)
	"600355" + // slot3 = success
	"3d600055" + // slot0 = RETURNDATASIZE
	"608051600155" + // slot1 = mload(0x80)
	"5a600255" + // slot2 = GAS (gas left)
	"00"

type ecrecBlockTx struct {
	Name string        `json:"name"`
	From types.Address `json:"from"`
	To   types.Address `json:"to"`
	Hash types.Hash    `json:"hash"`
	Raw  hexutil.Bytes `json:"raw"`
}

type ecrecBlockReceipt struct {
	Name              string        `json:"name"`
	Status            uint64        `json:"status"`
	GasUsed           uint64        `json:"gasUsed"`
	CumulativeGasUsed uint64        `json:"cumulativeGasUsed"`
	Logs              int           `json:"logs"`
	ReturnData        hexutil.Bytes `json:"returnData"`
}

type ecrecBlockDoc struct {
	Schema      string                       `json:"schema"`
	Note        string                       `json:"note"`
	Genesis     json.RawMessage              `json:"genesis"`
	GenesisHash types.Hash                   `json:"genesisHash"`
	GenesisRoot types.Hash                   `json:"genesisStateRoot"`
	Header      v3Header                     `json:"header"`
	Input       hexutil.Bytes                `json:"ecrecoverInput"`
	Signer      types.Address                `json:"signer"`
	Txs         []ecrecBlockTx               `json:"transactions"`
	Receipts    []ecrecBlockReceipt          `json:"expectedReceipts"`
	StateRoot   types.Hash                   `json:"expectedStateRoot"`
	ReceiptRoot types.Hash                   `json:"expectedReceiptsRoot"`
	BlockGas    uint64                       `json:"expectedBlockGasUsed"`
	Storage     map[string]map[string]string `json:"expectedStorage"`
	Rationale   []string                     `json:"rationale"`
}

func ecrecBlockKey(t *testing.T, label string) (addr types.Address, k []byte) {
	t.Helper()
	k = crypto.Keccak256([]byte(ecrecBlockSeed + label))
	pk, err := crypto.ToECDSA(k)
	if err != nil {
		t.Fatal(err)
	}
	return crypto.PubkeyToAddress(pk.PublicKey), k
}

func ecrecBlockLabelAddr(label string) types.Address {
	return types.BytesToAddress(crypto.Keccak256([]byte(ecrecBlockSeed + label))[12:])
}

// ecrecBlockGenesis returns the Profile-1 standard genesis with the chain id
// 4242, the fixture alloc and extraData = the Profile-1 config digest.
func ecrecBlockGenesis(t *testing.T, alloc map[types.Address]conf.GenesisAccount) ([]byte, *conf.Genesis) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(profile1Dir, profile1StandardFile))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	m["config"].(map[string]any)["chainId"] = json.Number("4242")
	am := m["alloc"].(map[string]any)
	for a, acct := range alloc {
		o := map[string]any{"balance": acct.Balance}
		if acct.Nonce != 0 {
			o["nonce"] = hexutil.EncodeUint64(acct.Nonce)
		}
		if len(acct.Code) > 0 {
			o["code"] = hexutil.Encode(acct.Code)
		}
		am[a.Hex()] = o
	}
	load := func() (*conf.Genesis, []byte) {
		b, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		g := new(conf.Genesis)
		if err := json.Unmarshal(b, g); err != nil {
			t.Fatalf("genesis refused: %v", err)
		}
		return g, b
	}
	g, _ := load()
	digest, _, err := g.Profile1ConfigDigest()
	if err != nil {
		t.Fatal(err)
	}
	m["extraData"] = digest.Hex()
	g, b := load()
	if !g.Config.IsProfile1() || g.Config.ChainID.Cmp(big.NewInt(ecrecBlockChainID)) != 0 {
		t.Fatalf("not the expected Profile-1 chain: %v", g.Config.ChainID)
	}
	return b, g
}

func buildEcrecBlockDoc(t *testing.T) (*ecrecBlockDoc, []*block.Receipt, [][]byte) {
	t.Helper()
	sender, senderKeyBytes := ecrecBlockKey(t, "sender")
	signer, signerKey := ecrecBlockKey(t, "signer")
	sk, _ := crypto.ToECDSA(senderKeyBytes)
	sigKey, _ := crypto.ToECDSA(signerKey)

	hash := crypto.Keccak256([]byte(ecrecBlockSeed + "msg"))
	sig, err := crypto.Sign(hash, sigKey)
	if err != nil {
		t.Fatal(err)
	}
	input := make([]byte, 128)
	copy(input[0:32], hash)
	input[63] = sig[64] + 27
	copy(input[64:128], sig[0:64])

	prog, _ := hex.DecodeString(ecrecBlockProgHex)
	one := types.BytesToAddress([]byte{1})
	empty := ecrecBlockLabelAddr("empty-eoa")
	deleg1 := ecrecBlockLabelAddr("delegated-to-0x01")
	deleg2 := ecrecBlockLabelAddr("delegated-to-contract")
	delegate := ecrecBlockLabelAddr("delegate-contract")
	plain := ecrecBlockLabelAddr("plain-contract")
	desig := func(a types.Address) []byte { return append([]byte{0xef, 0x01, 0x00}, a[:]...) }
	alloc := map[types.Address]conf.GenesisAccount{
		sender:   {Balance: "0x56bc75e2d63100000"},
		empty:    {Balance: "0x1"},
		deleg1:   {Balance: "0x1", Code: desig(one)},
		deleg2:   {Balance: "0x1", Code: desig(delegate)},
		delegate: {Balance: "0x0", Nonce: 1, Code: prog},
		plain:    {Balance: "0x0", Nonce: 1, Code: prog},
	}
	gjson, g := ecrecBlockGenesis(t, alloc)
	genesis, _, err := (&GenesisBlock{GenesisConfig: g}).ToBlock()
	if err != nil {
		t.Fatal(err)
	}
	r, groot := newV3RunnerFrom(t, g)
	r.key, r.sender = sk, sender

	var txs []*transaction.Transaction
	var meta []ecrecBlockTx
	for _, c := range []struct {
		name string
		to   types.Address
	}{
		{"baseline: call empty-code EOA", empty},
		{"(a) call EOA delegated to 0x01 (precompile)", deleg1},
		{"(b) call EOA delegated to a contract that STATICCALLs 0x01", deleg2},
		{"(c) call plain contract that STATICCALLs 0x01", plain},
	} {
		to := c.to
		tx := r.sign(&to, uint256.NewInt(0), 1_000_000, input)
		enc, err := transaction.EncodeEthereumTransaction(tx)
		if err != nil {
			t.Fatal(err)
		}
		txs = append(txs, tx)
		meta = append(meta, ecrecBlockTx{Name: c.name, From: sender, To: to, Hash: tx.Hash(), Raw: enc})
	}
	blk := r.run("ecrecover-block", "ecrecover across delegation and contract call paths", types.Hash{}, txs)

	doc := &ecrecBlockDoc{
		Schema:      ecrecBlockSchema,
		Genesis:     gjson,
		GenesisHash: genesis.Hash(),
		GenesisRoot: groot,
		Header:      blk.Header,
		Input:       input,
		Signer:      signer,
		Txs:         meta,
		StateRoot:   blk.StateRoot,
		ReceiptRoot: ReceiptsRootFor(r.cfg, blk.Header.Number, r.lastReceipts),
		BlockGas:    HeaderGasUsed(r.cfg, r.lastHeader, r.lastGP, r.lastReceipts[len(r.lastReceipts)-1].CumulativeGasUsed),
		Storage:     map[string]map[string]string{},
	}
	for i, rc := range r.lastReceipts {
		doc.Receipts = append(doc.Receipts, ecrecBlockReceipt{
			Name: meta[i].Name, Status: rc.Status, GasUsed: rc.GasUsed, CumulativeGasUsed: rc.CumulativeGasUsed,
			Logs: len(rc.Logs), ReturnData: r.lastReturns[i],
		})
	}
	post := state.New(state.NewPlainStateReader(r.tx))
	for _, a := range []types.Address{deleg2, plain, deleg1, empty} {
		slots := map[string]string{}
		for i := 0; i < 4; i++ {
			key := types.BytesToHash([]byte{byte(i)})
			var v uint256.Int
			post.GetState(a, &key, &v)
			if !v.IsZero() {
				slots[key.Hex()] = types.Hash(v.Bytes32()).Hex()
			}
		}
		doc.Storage[a.Hex()] = slots
	}
	doc.Note = "Profile-1 test genesis (n42Profile 1, chainId 4242, every fork incl. pragueTime/osakaTime/amsterdamTime at 0; " +
		"amsterdamTime maps onto gov5's Glamsterdam rules, so EIP-2780/8037 gas accounting applies). One block on top of the genesis, " +
		"executed as a Profile-1 import does: 4788/2935 block start, the transactions, 7002/7251 block end, A8 reward, QMDB state root. " +
		"Test keys only (keccak256 of fixed strings). Every transaction sends the same 128-byte valid ecrecover input as calldata."
	return doc, r.lastReceipts, r.lastReturns
}

func TestEcrecoverBlockFixture(t *testing.T) {
	doc, receipts, returns := buildEcrecBlockDoc(t)
	_ = returns

	// Independent expectations (EIP-7702 / precompile spec), not read off the output.
	for i, rc := range doc.Receipts {
		if rc.Status != block.ReceiptStatusSuccessful || rc.Logs != 0 {
			t.Errorf("tx %d %s: status %d logs %d", i, rc.Name, rc.Status, rc.Logs)
		}
	}
	// Top-level calls return nothing: an empty or delegated-to-precompile target
	// runs empty code, and the contracts STOP.
	for i, rd := range doc.Receipts {
		if len(rd.ReturnData) != 0 {
			t.Errorf("tx %d: return data %x, want empty", i, []byte(rd.ReturnData))
		}
	}
	base, a, b, c := doc.Receipts[0].GasUsed, doc.Receipts[1].GasUsed, doc.Receipts[2].GasUsed, doc.Receipts[3].GasUsed
	// EIP-7623/7976 calldata floor under EIP-2780: base 12000 + recipient
	// touch 3000 + 128 calldata bytes x 4 tokens x 16 gas = 23192. The
	// baseline and (a) execute almost nothing, so both pay exactly the floor;
	// it hides (a)'s 100-gas warm access to the delegation target 0x01.
	// That the precompile is NOT run is shown by the empty return data above
	// (the designator resolves to 0x01's code, which is empty).
	floor := params.TxBaseCostEIP2780 + params.TxColdAccountEIP2780 + uint64(len(doc.Input))*4*16
	if base != floor || a != floor {
		t.Errorf("baseline %d, (a) %d: want both at the calldata floor %d", base, a, floor)
	}
	// (b) executes the same code as (c) in the delegated account, plus the
	// EIP-2780 runtime access to the delegation target. The delegate contract
	// is not in the access list, so it is a cold access under EIP-8038 (3000).
	// The charge comes before the first frame, so (b)'s leftover gas (slot 2)
	// is 3000 lower as well.
	if b != c+params.ColdAccountAccessEIP8038 {
		t.Errorf("(b) gas %d, want (c) %d + %d cold delegation access", b, c, params.ColdAccountAccessEIP8038)
	}
	rootSlots := doc.Storage
	d2, pl := rootSlots[doc.Txs[2].To.Hex()], rootSlots[doc.Txs[3].To.Hex()]
	zero := types.Hash{}.Hex()
	_ = zero
	wantSigner := types.Hash(types.LeftPadBytes(doc.Signer[:], 32)).Hex()
	one := types.BytesToHash([]byte{1}).Hex()
	for name, s := range map[string]map[string]string{"(b)": d2, "(c)": pl} {
		if s[types.BytesToHash([]byte{0}).Hex()] != types.BytesToHash([]byte{32}).Hex() {
			t.Errorf("%s RETURNDATASIZE %v, want 32", name, s)
		}
		if s[one] != wantSigner {
			t.Errorf("%s recovered word %s, want signer %s", name, s[one], wantSigner)
		}
		if s[types.BytesToHash([]byte{3}).Hex()] != one {
			t.Errorf("%s STATICCALL success flag %v", name, s)
		}
	}
	if len(doc.Storage[doc.Txs[1].To.Hex()]) != 0 || len(doc.Storage[doc.Txs[0].To.Hex()]) != 0 {
		t.Error("(a) or baseline wrote storage")
	}
	gl := func(m map[string]string) uint64 {
		return new(uint256.Int).SetBytes(types.HexToHash(m[types.BytesToHash([]byte{2}).Hex()]).Bytes()).Uint64()
	}
	if gl(d2)+params.ColdAccountAccessEIP8038 != gl(pl) {
		t.Errorf("gas left (b) %d + %d != (c) %d", gl(d2), params.ColdAccountAccessEIP8038, gl(pl))
	}
	_ = receipts

	got, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if os.Getenv(ecrecBlockUpdate) == "1" {
		if err := os.WriteFile(ecrecBlockFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(ecrecBlockFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("regenerated block fixture differs from %s; rerun with %s=1", ecrecBlockFile, ecrecBlockUpdate)
	}
	t.Logf("stateRoot %s receiptsRoot %s blockGas %d gas base/a/b/c = %d/%d/%d/%d", doc.StateRoot, doc.ReceiptRoot, doc.BlockGas, base, a, b, c)
}
