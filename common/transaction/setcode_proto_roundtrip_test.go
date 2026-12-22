package transaction

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

func signedSetCodeTxForProto(t *testing.T) *Transaction {
	t.Helper()
	var list AuthorizationList
	for i := 0; i < 2; i++ {
		k, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		auth := &Authorization{
			ChainID: *uint256.NewInt(1),
			Address: types.HexToAddress("0x00000000000000000000000000000000000000ff"),
			Nonce:   uint64(i + 3),
		}
		sh := auth.SigningHash()
		sig, err := crypto.Sign(sh[:], k)
		if err != nil {
			t.Fatal(err)
		}
		auth.R = new(uint256.Int).SetBytes(sig[:32])
		auth.S = new(uint256.Int).SetBytes(sig[32:64])
		auth.V = uint256.NewInt(uint64(sig[64]))
		list = append(list, auth)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	to := types.HexToAddress("0x00000000000000000000000000000000000000aa")
	tx, err := SignNewTx(key, LatestSignerForChainID(big.NewInt(1)), &SetCodeTx{
		ChainID:   uint256.NewInt(1),
		Nonce:     9,
		GasTipCap: uint256.NewInt(2),
		GasFeeCap: uint256.NewInt(11),
		Gas:       300_000,
		To:        &to,
		Value:     uint256.NewInt(5),
		Data:      []byte{1, 2, 3},
		AuthList:  list,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

// A SetCode tx must survive the native protobuf Marshal/Unmarshal used by the
// pool journal and the body codec fallback, with identical hash, authorization
// list and signature.
func TestSetCodeTxProtoRoundTrip(t *testing.T) {
	orig := signedSetCodeTxForProto(t)
	enc, err := orig.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var got Transaction
	if err := got.Unmarshal(enc); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if got.Hash() != orig.Hash() {
		t.Fatalf("hash %s, want %s", got.Hash(), orig.Hash())
	}
	if got.Type() != SetCodeTxType {
		t.Fatalf("type %d", got.Type())
	}
	ga, oa := got.AuthList(), orig.AuthList()
	if len(ga) != 2 || len(oa) != 2 {
		t.Fatalf("auth list len %d / %d", len(ga), len(oa))
	}
	for i := range oa {
		if ga[i].ChainID != oa[i].ChainID || ga[i].Address != oa[i].Address || ga[i].Nonce != oa[i].Nonce ||
			ga[i].V.Cmp(oa[i].V) != 0 || ga[i].R.Cmp(oa[i].R) != 0 || ga[i].S.Cmp(oa[i].S) != 0 {
			t.Fatalf("authorization %d differs", i)
		}
	}
	gv, gr, gs := got.RawSignatureValues()
	ov, or, os := orig.RawSignatureValues()
	if gv.Cmp(ov) != 0 || gr.Cmp(or) != 0 || gs.Cmp(os) != 0 {
		t.Fatal("signature values differ")
	}
	if got.Nonce() != orig.Nonce() || got.Gas() != orig.Gas() || got.Value().Cmp(orig.Value()) != 0 {
		t.Fatal("body fields differ")
	}
	// Sender recovery must match too.
	signer := LatestSignerForChainID(big.NewInt(1))
	a1, err1 := Sender(signer, orig)
	a2, err2 := Sender(signer, &got)
	if err1 != nil || err2 != nil || a1 != a2 {
		t.Fatalf("sender %v/%v vs %v/%v", a1, err1, a2, err2)
	}
}

func TestSetCodeTxProtoRejectsMissingEncoding(t *testing.T) {
	orig := signedSetCodeTxForProto(t)
	pb, err := orig.toProtoFields()
	if err != nil {
		t.Fatal(err)
	}
	pb.Sign = nil
	if _, err := txDataFromProtoMessage(pb); err == nil {
		t.Fatal("expected error for set-code proto without canonical encoding")
	}
}
