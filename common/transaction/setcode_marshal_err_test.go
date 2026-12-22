package transaction

import (
	"errors"
	"testing"

	"github.com/holiman/uint256"
)

// A SetCode transaction whose canonical encoding fails must make Marshal
// return the error instead of writing an empty sign field that decode refuses.
// RLP encoding of a SetCode tx cannot fail for any constructible value (a nil
// authorization encodes as an empty list), so the failure is injected.
func TestSetCodeMarshalReportsEncodeError(t *testing.T) {
	tx := NewTx(&SetCodeTx{
		ChainID:  uint256.NewInt(1),
		Gas:      21000,
		AuthList: AuthorizationList{{ChainID: *uint256.NewInt(1)}},
	})
	if _, err := tx.Marshal(); err != nil {
		t.Fatalf("healthy Marshal: %v", err)
	}
	orig := encodeSetCodeForProto
	t.Cleanup(func() { encodeSetCodeForProto = orig })
	encodeSetCodeForProto = func(*Transaction) ([]byte, error) { return nil, errors.New("boom") }

	if _, err := tx.Marshal(); err == nil {
		t.Fatal("Marshal swallowed the encode error")
	}
	if _, err := tx.MarshalV2(); err == nil {
		t.Fatal("MarshalV2 swallowed the encode error")
	}
	if pb := tx.ToProtoMessage(); pb == nil {
		t.Fatal("ToProtoMessage must still return a message")
	}
}
