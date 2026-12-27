package params

import (
	"math/big"
	"testing"

	"github.com/holiman/uint256"
)

func TestBlobScheduleDefaultsFollowForks(t *testing.T) {
	cfg := &ChainConfig{
		PragueTime: big.NewInt(10),
		OsakaTime:  big.NewInt(20),
		BPO1Time:   big.NewInt(30),
		BPO2Time:   big.NewInt(40),
		BPO3Time:   big.NewInt(50),
		BPO4Time:   big.NewInt(60),
		BPO5Time:   big.NewInt(70),
	}

	if got := cfg.BlobMaxBlobsPerBlock(0); got != 6 {
		t.Fatalf("BlobMaxBlobsPerBlock(0) = %d, want 6", got)
	}
	if got := cfg.BlobMaxBlobsPerBlock(10); got != 9 {
		t.Fatalf("BlobMaxBlobsPerBlock(10) = %d, want 9", got)
	}
	if got := cfg.BlobMaxBlobsPerBlock(20); got != 9 {
		t.Fatalf("BlobMaxBlobsPerBlock(20) = %d, want 9", got)
	}
	if got := cfg.BlobMaxBlobsPerBlock(30); got != 15 {
		t.Fatalf("BlobMaxBlobsPerBlock(30) = %d, want 15", got)
	}
	if got := cfg.BlobMaxBlobsPerBlock(40); got != 21 {
		t.Fatalf("BlobMaxBlobsPerBlock(40) = %d, want 21", got)
	}
	if got := cfg.BlobMaxBlobsPerBlock(50); got != 32 {
		t.Fatalf("BlobMaxBlobsPerBlock(50) = %d, want 32", got)
	}
	if got := cfg.BlobMaxBlobsPerBlock(60); got != 21 {
		t.Fatalf("BlobMaxBlobsPerBlock(60) = %d, want 21", got)
	}
	if got := cfg.BlobMaxBlobsPerBlock(70); got != 21 {
		t.Fatalf("BlobMaxBlobsPerBlock(70) = %d, want 21", got)
	}
}

func TestBlobScheduleOverridesAndBPOFallback(t *testing.T) {
	cfg := &ChainConfig{
		PragueTime: big.NewInt(0),
		OsakaTime:  big.NewInt(0),
		BPO1Time:   big.NewInt(15),
		BlobSchedule: &BlobSchedule{
			BPO1: &BlobConfig{
				Target:                uint64Ptr(12),
				Max:                   uint64Ptr(18),
				BaseFeeUpdateFraction: uint64Ptr(999),
			},
		},
	}

	if got := cfg.BlobTargetBlobsPerBlock(15); got != 12 {
		t.Fatalf("BlobTargetBlobsPerBlock(15) = %d, want 12", got)
	}
	if got := cfg.BlobMaxBlobsPerBlock(15); got != 18 {
		t.Fatalf("BlobMaxBlobsPerBlock(15) = %d, want 18", got)
	}
	if got := cfg.BlobBaseFeeUpdateFraction(15); got != 999 {
		t.Fatalf("BlobBaseFeeUpdateFraction(15) = %d, want 999", got)
	}
}

func TestCalcExcessBlobGasUsesActiveTarget(t *testing.T) {
	cfg := &ChainConfig{
		PragueTime: big.NewInt(0),
		OsakaTime:  big.NewInt(20),
	}

	parentExcess := uint64(0)
	parentBlobGasUsed := uint64(9 * BlobTxBlobGasPerBlob)

	if got := cfg.CalcExcessBlobGas(parentExcess, parentBlobGasUsed, 10); got != 3*BlobTxBlobGasPerBlob {
		t.Fatalf("CalcExcessBlobGas(prague) = %d, want %d", got, 3*BlobTxBlobGasPerBlob)
	}
	if got := cfg.CalcExcessBlobGas(parentExcess, parentBlobGasUsed, 20); got != 3*BlobTxBlobGasPerBlob {
		t.Fatalf("CalcExcessBlobGas(osaka) = %d, want %d", got, 3*BlobTxBlobGasPerBlob)
	}
}

func TestCalcExcessBlobGasWithBaseFeeUsesOsakaReservePriceFormula(t *testing.T) {
	cfg := &ChainConfig{
		PragueTime: big.NewInt(0),
		OsakaTime:  big.NewInt(20),
	}

	parentExcess := uint64(6 * BlobTxBlobGasPerBlob)
	parentBlobGasUsed := uint64(0)
	parentBaseFee := uint256.NewInt(108)

	if got := cfg.CalcExcessBlobGasWithBaseFee(parentExcess, parentBlobGasUsed, parentBaseFee, 20); got != parentExcess {
		t.Fatalf("CalcExcessBlobGasWithBaseFee(osaka reserve active) = %d, want %d", got, parentExcess)
	}
}

func TestCalcExcessBlobGasWithBaseFeeActivatesReserveBeforeRoundedReservePriceIncreases(t *testing.T) {
	cfg := &ChainConfig{
		PragueTime: big.NewInt(0),
		OsakaTime:  big.NewInt(20),
	}

	parentExcess := uint64(6 * BlobTxBlobGasPerBlob)
	parentBlobGasUsed := uint64(0)
	parentBaseFee := uint256.NewInt(18)

	if got := cfg.CalcExcessBlobGasWithBaseFee(parentExcess, parentBlobGasUsed, parentBaseFee, 20); got != parentExcess {
		t.Fatalf("CalcExcessBlobGasWithBaseFee(osaka reserve threshold) = %d, want %d", got, parentExcess)
	}
}

func TestCalcExcessBlobGasWithBaseFeeKeepsBelowTargetAtZero(t *testing.T) {
	cfg := &ChainConfig{
		PragueTime: big.NewInt(0),
		OsakaTime:  big.NewInt(20),
	}

	parentExcess := uint64(3 * BlobTxBlobGasPerBlob)
	parentBlobGasUsed := uint64(0)
	parentBaseFee := uint256.NewInt(108)

	if got := cfg.CalcExcessBlobGasWithBaseFee(parentExcess, parentBlobGasUsed, parentBaseFee, 20); got != 0 {
		t.Fatalf("CalcExcessBlobGasWithBaseFee(osaka reserve active below target) = %d, want 0", got)
	}
}

func TestBlobScheduleAfterAmsterdam(t *testing.T) {
	blobs := func(n uint64) *BlobConfig { return &BlobConfig{Target: &n, Max: &n, BaseFeeUpdateFraction: &n} }
	cfg := &ChainConfig{
		LondonBlock: new(big.Int), CancunTime: new(big.Int), PragueTime: new(big.Int), OsakaTime: new(big.Int),
		BPO2Time: big.NewInt(10), GlamsterdamTime: big.NewInt(20), BPO3Time: big.NewInt(30),
		BlobSchedule: &BlobSchedule{Osaka: blobs(1), BPO2: blobs(2), Amsterdam: blobs(3), BPO3: blobs(4)},
	}
	for at, want := range map[uint64]uint64{5: 1, 15: 2, 25: 3, 30: 4, 99: 4} {
		if got := cfg.BlobMaxBlobsPerBlock(at); got != want {
			t.Errorf("time %d: %d blobs, want %d", at, got, want)
		}
	}
	cfg.BPO3Time = big.NewInt(15) // before Amsterdam: Amsterdam's own values hold from 20
	for at, want := range map[uint64]uint64{15: 4, 20: 3, 99: 3} {
		if got := cfg.BlobMaxBlobsPerBlock(at); got != want {
			t.Errorf("BPO3 before Amsterdam, time %d: %d blobs, want %d", at, got, want)
		}
	}
}
