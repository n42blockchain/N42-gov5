// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// Mixed fleet: a v1.4 member joins through Timeouts sent by v1.3 members.
// testdata/v13_pin_timeout_vectors.json holds three profile-1 Timeouts
// produced by the pin 9d2c521a itself (its engine's sendTimeout and
// EncodeConsensusMsg, deterministic keys, chain identity p1TestIdentity,
// each sender in its own view with a lock QC(5)): senders 1, 2, 3 at views
// 12, 14, 13. The pin signs base(4, view) with the same
// H2V4TimeoutSigningMessage the JC verifies against (interop_v4.go and
// types.go are unchanged since the pin), so the bytes match and a JC forms.

package hotstuff

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto/bls"
	"github.com/n42blockchain/N42/crypto/bls/common"
)

// detTestSetup is newTestSetup with fixed keys: key i from the 32 bytes
// 0xA0 + i (the seeds the pin vectors were made with).
func detTestSetup(t *testing.T, n int) *testSetup {
	t.Helper()
	keys := make([]common.SecretKey, n)
	pubs := make([]common.PublicKey, n)
	vals := make([]ValidatorInfo, n)
	for i := 0; i < n; i++ {
		var ikm [32]byte
		for j := range ikm {
			ikm[j] = byte(0xA0 + i)
		}
		sk, err := bls.SecretKeyFromRandom32Byte(ikm)
		if err != nil {
			t.Fatal(err)
		}
		keys[i], pubs[i] = sk, sk.PublicKey()
		var addr types.Address
		addr[0] = byte(i + 1)
		vals[i] = ValidatorInfo{Address: addr, PublicKey: pubs[i]}
	}
	f := uint32((n - 1) / 3)
	return &testSetup{keys: keys, pubKeys: pubs, validators: vals, vs: NewValidatorSet(vals, f), f: f}
}

type pinTimeoutVectors struct {
	Pubkeys []string `json:"pubkeys"`
	Vectors []struct {
		Sender  int    `json:"sender"`
		View    uint64 `json:"view"`
		Msg     string `json:"msg"`
		Signing string `json:"signing"`
	} `json:"vectors"`
}

func TestJoinLivenessMixedFleetPinTimeouts(t *testing.T) {
	raw := readPinned(t, "testdata/v13_pin_timeout_vectors.json",
		"91e9bca64e03ba7d6831440b61960beb7f93a358a1196b092fb21c1aaeda6d44")
	var vec pinTimeoutVectors
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatal(err)
	}
	setup := detTestSetup(t, 7)
	for i, pk := range setup.pubKeys {
		if hex.EncodeToString(pk.Marshal()) != vec.Pubkeys[i] {
			t.Fatalf("key %d differs from the pin vectors' key", i)
		}
	}
	lockHash := types.Hash{0x05}
	lock := p1QC(t, setup.keys, setup.vs, 5, lockHash, H2V4VoteSigningMessage(p1TestIdentity, 5, lockHash), 0, 1, 2, 3, 4)

	joiner, out := newP1Engine(t, setup, 0)
	signedUpTo(joiner, 5)
	for _, v := range vec.Vectors {
		pinBytes, _ := hex.DecodeString(v.Msg)
		// Same signed bytes: the branch's base(4, view) is the pin's.
		if got := hex.EncodeToString(H2V4TimeoutSigningMessage(p1TestIdentity, ViewNumber(v.View))); got != v.Signing {
			t.Fatalf("view %d: signing message %s, pin %s", v.View, got, v.Signing)
		}
		// The branch decodes the pin's wire bytes (strict decode included)
		// and re-encodes them byte for byte.
		msg, err := DecodeConsensusMsg(pinBytes)
		if err != nil {
			t.Fatalf("sender %d: branch refuses the pin's Timeout: %v", v.Sender, err)
		}
		if re, err := EncodeConsensusMsg(msg); err != nil || !bytes.Equal(re, pinBytes) {
			t.Fatalf("sender %d: re-encode differs (%v)", v.Sender, err)
		}
		// A branch member in the same state sends the very same bytes.
		member, mout := newP1Engine(t, setup, v.Sender)
		member.RestoreState(ViewNumber(v.View), lock, GenesisQC(), 0)
		signedUpTo(member, 5)
		member.mu.Lock()
		err = member.sendTimeout(ViewNumber(v.View), "vector")
		member.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		var own []byte
		for _, o := range drainOutputs(mout) {
			if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
				if own, err = EncodeConsensusMsg(o.Message); err != nil {
					t.Fatal(err)
				}
			}
		}
		if !bytes.Equal(own, pinBytes) {
			t.Fatalf("sender %d: branch Timeout bytes differ from the pin's\nbranch %x\npin    %x", v.Sender, own, pinBytes)
		}
		if err := p1Deliver(joiner, MsgTimeout, msg.Payload); err != nil {
			t.Fatalf("deliver pin Timeout of %d: %v", v.Sender, err)
		}
	}
	// f + 1 = 3 senders at 12, 14, 13: join 12 on a JC of view 11.
	if got := joiner.CurrentView(); got != 12 {
		t.Fatalf("v1.4 joiner at view %d after the pin Timeouts, want 12", got)
	}
	sent := false
	for _, o := range drainOutputs(out) {
		if o.Type == OutputBroadcast && o.Message != nil && o.Message.Type == MsgTimeout {
			tm := o.Message.Payload.(*TimeoutMessage)
			sent = sent || (tm.Sender == 0 && tm.View == 12)
		}
	}
	if !sent {
		t.Fatal("joiner did not send Timeout(12)")
	}
	joiner.mu.Lock()
	jc := joiner.joinCert.Clone()
	joiner.mu.Unlock()
	if jc == nil || jc.View() != 11 {
		t.Fatalf("JC %+v, want one of view 11", jc)
	}
	b, err := EncodeJC(jc)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := DecodeJC(b, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyJC(p1TestIdentity, setup.vs, dec); err != nil {
		t.Fatalf("JC from the pin's Timeouts does not verify: %v", err)
	}
	nonce := types.Hash{0x12}
	body, err := joiner.BuildViewReport(nonce)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := VerifyViewReport(body, nonce, 1, p1TestIdentity, setup.vs, joiner.EnterRule())
	if err != nil || rep.Kind != ViewReportKindJC || rep.CertView != 11 || rep.VM != 12 {
		t.Fatalf("report %+v err %v, want kind 4, view 11, v_m 12", rep, err)
	}
}
