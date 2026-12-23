package hotstuff

import (
	"errors"
	"testing"
)

// The early check judges a message as the engine does, without e.mu, and only
// a signature that verified is remembered.
func TestVerifySenderEarly(t *testing.T) {
	setup := newTestSetup(t, 4)
	e := &ConsensusEngine{good: newGoodChecks()}
	vote := vtfVote(setup, e, 4, 1, repeatedHash(0x03))
	if known, err := e.verifySenderEarly(vote); known || err != nil {
		t.Fatalf("no fixed set: known %v, err %v; want nothing checked", known, err)
	}
	e.SetProfile1(setup.vs)
	e.mu.Lock() // the engine is busy
	defer e.mu.Unlock()

	forged := vtfVote(setup, e, 4, 1, repeatedHash(0x03))
	forged.Payload.(*Vote).Voter = 2 // signed by 1
	for i := 0; i < 2; i++ {
		var bad *InvalidSignatureError
		if _, err := e.verifySenderEarly(forged); !errors.As(err, &bad) || bad.ValidatorIndex != 2 {
			t.Fatalf("false signature, time %d: %v", i, err)
		}
	}
	if len(e.good.have) != 0 {
		t.Fatal("a failed check was remembered")
	}

	before := pairingChecks.Load()
	for i := 0; i < 2; i++ {
		if known, err := e.verifySenderEarly(vote); !known || err != nil {
			t.Fatalf("true vote: known %v, err %v", known, err)
		}
	}
	if err := e.verifySender(vote); err != nil {
		t.Fatalf("the engine after the early check: %v", err)
	}
	if n := pairingChecks.Load() - before; n != 1 {
		t.Errorf("%d pairing checks for one signature, want 1", n)
	}

	// The same signature under another view or block is another check.
	moved := vtfVote(setup, e, 4, 1, repeatedHash(0x03))
	moved.Payload.(*Vote).BlockHash = repeatedHash(0x04)
	if _, err := e.verifySenderEarly(moved); err == nil {
		t.Error("a signature was accepted for another block")
	}
	outside := vtfVote(setup, e, 4, 1, repeatedHash(0x03))
	outside.Payload.(*Vote).Voter = 4
	if _, err := e.verifySenderEarly(outside); err == nil {
		t.Error("a sender outside the set was accepted")
	}
	if _, err := e.verifySenderEarly(&ConsensusMsg{Type: MsgDecide, Payload: &Decide{View: 4}}); !errors.Is(err, errNoSender) {
		t.Errorf("a Decide names no sender: %v", err)
	}
}

// A certificate is looked at only behind a true signature; one the message
// stands on refuses it, one that rides along is dropped alone.
func TestCheckMessageEarly(t *testing.T) {
	setup := newTestSetup(t, 4)
	e := &ConsensusEngine{good: newGoodChecks(), certCache: newVerifiedCertCache(0)}
	e.EnableH2V4(p1TestIdentity)
	e.SetProfile1(setup.vs)
	e.mu.Lock()
	defer e.mu.Unlock()

	junkQC := vtfFullQC(setup, 3)
	for i := range junkQC.Signers {
		junkQC.Signers[i] = true
	}
	junkQC.AggregateSignature = setup.keys[0].Sign([]byte("another message")).Marshal()
	junkTC := &TimeoutCertificate{View: 3, AggregateSignature: junkQC.AggregateSignature, Signers: junkQC.Signers}
	timeout := func(key int) *ConsensusMsg {
		return &ConsensusMsg{Type: MsgTimeout, Payload: &TimeoutMessage{View: 4, HighQC: junkQC, Sender: 1,
			Signature: setup.keys[key].Sign(e.timeoutSigningMessage(4)).Marshal()}}
	}

	before := pairingChecks.Load()
	if _, v := e.checkMessageEarly(timeout(2)); v.refuse == nil {
		t.Error("a Timeout with a false signature passed")
	}
	if n := pairingChecks.Load() - before; n != 1 {
		t.Errorf("%d pairing checks behind a false signature, want its own only", n)
	}
	if _, v := e.checkMessageEarly(timeout(1)); v.refuse == nil {
		t.Error("a Timeout on a false high QC passed")
	}

	vote := vtfVote(setup, e, 4, 1, repeatedHash(0x03))
	vote.Payload.(*Vote).HighTC = junkTC
	known, v := e.checkMessageEarly(vote)
	if !known || v.refuse != nil || v.loose == nil || !v.failed() {
		t.Errorf("vote with a false HighTC: known %v, %+v; want it to count without", known, v)
	}
	if vote.Payload.(*Vote).HighTC != nil {
		t.Error("the false HighTC is still on the vote")
	}
}
