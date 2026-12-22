package internal

import (
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
)

// deployProbe runs one contract-creation transaction on the Profile-1
// standard genesis. The initcode is PUSH3 n, PUSH0, RETURN: it returns n
// zero bytes of memory as the runtime code, so cost does not depend on the
// code content. It reports the receipt status, the receipt gasUsed and the
// block's execution and state gas.
func deployProbe(t *testing.T, n int, gas uint64) (ok bool, used, exec, stateGas uint64) {
	t.Helper()
	_, sender := v3Key(t)
	r, _ := newV3Runner(t, map[types.Address]conf.GenesisAccount{sender: {Balance: v3SenderBalanceWei}})
	initcode := []byte{0x62, byte(n >> 16), byte(n >> 8), byte(n), 0x5f, 0xf3}
	r.run("deploy", "", types.Hash{}, []*transaction.Transaction{r.sign(nil, uint256.NewInt(0), gas, initcode)})
	rc := r.lastReceipts[0]
	exec, stateGas = r.lastGP.AmsterdamCounters()
	return rc.Status == 1, rc.GasUsed, exec, stateGas
}

// TestProfile1DeploySizeBoundary pins the largest contract one transaction
// can deploy on Profile 1 (Amsterdam at genesis): the EIP-8037 code deposit
// costs 1530 state gas per byte, and the EIP-7954 cap is 65536 bytes.
func TestProfile1DeploySizeBoundary(t *testing.T) {
	const cap24 = uint64(1) << 24
	const big = uint64(200_000_000)

	// The new-account charge and the per-byte deposit, from one-byte and
	// two-byte deployments.
	_, _, _, s1 := deployProbe(t, 1, big)
	_, _, _, s2 := deployProbe(t, 2, big)
	if d := s2 - s1; d != 1530 {
		t.Fatalf("code deposit %d state gas per byte, want 1530", d)
	}
	if acct := s1 - 1530; acct != 183_600 {
		t.Fatalf("new-account state gas %d, want 183600", acct)
	}

	cases := []struct {
		n         int
		gas       uint64
		ok        bool
		used      uint64 // the receipt gasUsed
		stateGas  uint64
		execution uint64
	}{
		{10_827, cap24, true, 16_776_276, 16_748_910, 27_366},
		{10_828, cap24, false, cap24, 0, cap24},
		{16_384, big, true, 25_280_319, 25_251_120, 29_199},
		{24_576, big, true, 37_817_023, 37_784_880, 32_143},
		{65_536, big, true, 100_504_383, 100_453_680, 50_703},
		{65_537, big, false, cap24, 0, cap24},
	}
	for _, c := range cases {
		ok, used, exec, st := deployProbe(t, c.n, c.gas)
		t.Logf("N=%d gas=%d ok=%v gasUsed=%d exec=%d state=%d", c.n, c.gas, ok, used, exec, st)
		if ok != c.ok {
			t.Errorf("N=%d gas=%d: success=%v, want %v", c.n, c.gas, ok, c.ok)
		}
		if st != c.stateGas {
			t.Errorf("N=%d gas=%d: state gas %d, want %d", c.n, c.gas, st, c.stateGas)
		}
		if c.used != 0 && used != c.used {
			t.Errorf("N=%d gas=%d: gasUsed %d, want %d", c.n, c.gas, used, c.used)
		}
		if c.execution != 0 && exec != c.execution {
			t.Errorf("N=%d gas=%d: exec gas %d, want %d", c.n, c.gas, exec, c.execution)
		}
	}
}
