package evmsdk_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/n42blockchain/N42/cmd/evmsdk"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal/mobileverify"
)

const phoneVectorsSHA256 = "fdf8ca69e8d3a5a186a5701617e7808528eb62d725c740ef3af1363a7fa22871"

type receiptVector struct {
	ID           string `json:"id"`
	SecretKeyHex string `json:"secret_key_hex"`
	PublicKeyHex string `json:"public_key_hex"`
	BlockHash    string `json:"block_hash"`
	BlockNumber  uint64 `json:"block_number"`
	ReceiptsRoot string `json:"receipts_root"`
	DST          string `json:"dst"`
	MessageHex   string `json:"message_hex"`
	SignatureHex string `json:"signature_hex"`
}

func rvHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The cross-client Profile-1 receipt vector: both gov5 copies of the 72-byte
// message (phone SDK and node) and the blst POP signer must reproduce it.
func TestReceiptVectorV1(t *testing.T) {
	raw, err := os.ReadFile("../../internal/lcproof/testdata/light_client_phone_v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != phoneVectorsSHA256 {
		t.Fatalf("vector file sha256 %x, want %s", sum, phoneVectorsSHA256)
	}
	var f struct {
		ReceiptVectors []receiptVector `json:"receipt_vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.ReceiptVectors) == 0 {
		t.Fatal("no receipt_vectors")
	}
	for _, v := range f.ReceiptVectors {
		t.Run(v.ID, func(t *testing.T) {
			if v.DST != "BLS_SIG_BLS12381G2_XMD:SHA-256_SSWU_RO_POP_" {
				t.Fatalf("dst %q", v.DST)
			}
			hash := types.BytesToHash(rvHex(t, v.BlockHash))
			root := types.BytesToHash(rvHex(t, v.ReceiptsRoot))
			want := rvHex(t, v.MessageHex)
			sdk := evmsdk.BuildSigningMessage(hash, v.BlockNumber, root)
			node := mobileverify.SigningMessage(hash, v.BlockNumber, root)
			if !bytes.Equal(sdk, want) || !bytes.Equal(node, want) {
				t.Fatalf("message mismatch:\n sdk  %x\n node %x\n want %x", sdk, node, want)
			}
			sk, err := bls.SecretKeyFromBytes(rvHex(t, v.SecretKeyHex))
			if err != nil {
				t.Fatal(err)
			}
			if pk := sk.PublicKey().Marshal(); !bytes.Equal(pk, rvHex(t, v.PublicKeyHex)) {
				t.Fatalf("public key %x, want %s", pk, v.PublicKeyHex)
			}
			sig := sk.Sign(want).Marshal()
			if !bytes.Equal(sig, rvHex(t, v.SignatureHex)) {
				t.Fatalf("signature %x, want %s", sig, v.SignatureHex)
			}
			var r evmsdk.VerificationReceipt
			r.BlockHash, r.BlockNumber, r.ComputedReceiptsRoot = hash, v.BlockNumber, root
			copy(r.VerifierPubkey[:], rvHex(t, v.PublicKeyHex))
			copy(r.Signature[:], sig)
			if err := r.VerifySignature(); err != nil {
				t.Fatalf("VerifySignature: %v", err)
			}
		})
	}
}
