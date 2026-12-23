// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package hotstuff

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/internal/p2p"
)

// The two files hold view reports with a certificate of each kind, one built by
// gov5 (b7bce74f) and one by n42-26. Each reply is read from its wire frame,
// verified and compared with the values of its file.
func TestViewReportFiles(t *testing.T) {
	for _, c := range []struct {
		file, sha256 string
		self         ValidatorIndex // reports about itself in no entry
		sameFrame    bool           // the frames are byte for byte ours
	}{
		{"gov5_view_reports.json", "dd080d10a49321b133997c5e9f4d3eb19f51de3dfe18959657a6b7707e555ef1", 3, true},
		{"n42_26_view_reports.json", "9c7c5971af1129849d393bde570d3eb9714403f3e0e371cb73bb5b367b918851", 0, false},
	} {
		t.Run(c.file, func(t *testing.T) {
			dec := json.NewDecoder(bytes.NewReader(readPinned(t, "testdata/"+c.file, c.sha256)))
			dec.DisallowUnknownFields()
			var file struct {
				Source       string          `json:"source"`
				ChainID      uint64          `json:"chain_id"`
				GenesisHash  hexutil.Bytes   `json:"genesis_hash"`
				PublicKeys   []hexutil.Bytes `json:"pubkeys"`
				Nonce        hexutil.Bytes   `json:"nonce"`
				RequestFrame hexutil.Bytes   `json:"framed_request"`
				Entries      []struct {
					Name     string        `json:"name"`
					Member   uint32        `json:"member"`
					Kind     byte          `json:"cert_kind"`
					CertView uint64        `json:"cert_view"`
					Enter    uint64        `json:"enter"`
					VM       uint64        `json:"v_m"`
					Tenure   uint64        `json:"leader_tenure"`
					Body     hexutil.Bytes `json:"response_body"`
					Frame    hexutil.Bytes `json:"framed_response"`
				} `json:"entries"`
			}
			if err := dec.Decode(&file); err != nil {
				t.Fatal(err)
			}
			if len(file.Entries) != 6 || len(file.PublicKeys) != 4 {
				t.Fatalf("%d entries, %d keys, want 6 and 4", len(file.Entries), len(file.PublicKeys))
			}
			id := H2V4ChainIdentity{ChainID: file.ChainID, GenesisHash: types.BytesToHash(file.GenesisHash)}
			var validators []ValidatorInfo
			for i, raw := range file.PublicKeys {
				key, err := bls.PublicKeyFromBytes(raw)
				if err != nil {
					t.Fatal(err)
				}
				validators = append(validators, ValidatorInfo{Address: types.Address{byte(i + 1)}, PublicKey: key})
			}
			vs := NewValidatorSet(validators, 1)

			nonce := types.BytesToHash(file.Nonce)
			if got, err := p2p.ReadViewReportRequest(bytes.NewReader(file.RequestFrame)); err != nil || got != nonce {
				t.Fatalf("request nonce %x, %v", got, err)
			}
			frame := func(write func(*bytes.Buffer) error, want []byte) {
				t.Helper()
				var b bytes.Buffer
				if err := write(&b); err != nil {
					t.Fatal(err)
				}
				if c.sameFrame && !bytes.Equal(b.Bytes(), want) {
					t.Fatalf("our frame %x, want %x", b.Bytes(), want)
				}
			}
			frame(func(b *bytes.Buffer) error { return p2p.WriteViewReportRequest(b, nonce) }, file.RequestFrame)

			kinds := map[byte]bool{}
			for _, en := range file.Entries {
				body, err := p2p.ReadViewReportResponse(bytes.NewReader(en.Frame))
				if err != nil || !bytes.Equal(body, en.Body) {
					t.Fatalf("%s: body %x, %v", en.Name, body, err)
				}
				frame(func(b *bytes.Buffer) error { return p2p.WriteViewReportResponse(b, body) }, en.Frame)
				rule := EnterRule{Tenure: en.Tenure, Rotate: en.Tenure > 1}
				rep, err := VerifyViewReport(body, nonce, c.self, id, vs, rule)
				if err != nil {
					t.Fatalf("%s: %v", en.Name, err)
				}
				if rep.Member != ValidatorIndex(en.Member) || rep.Kind != en.Kind || rep.CertView != en.CertView || rep.Enter != en.Enter || rep.VM != en.VM {
					t.Fatalf("%s: member %d kind %d view %d enter %d v_m %d, want %+v", en.Name, rep.Member, rep.Kind, rep.CertView, rep.Enter, rep.VM, en)
				}
				kinds[rep.Kind] = true

				// Not for another request, chain or member's key.
				if _, err := VerifyViewReport(body, types.Hash{1}, c.self, id, vs, rule); err == nil {
					t.Fatalf("%s: taken for another nonce", en.Name)
				}
				other := id
				other.ChainID++
				if _, err := VerifyViewReport(body, nonce, c.self, other, vs, rule); err == nil {
					t.Fatalf("%s: taken for another chain", en.Name)
				}
				changed := bytes.Clone(body)
				changed[1] ^= 3 // the member
				if _, err := VerifyViewReport(changed, nonce, ValidatorIndex(9), id, vs, rule); err == nil {
					t.Fatalf("%s: taken from another member", en.Name)
				}
			}
			if len(kinds) != 4 {
				t.Fatalf("certificate kinds %v, want 4", kinds)
			}
		})
	}
}
