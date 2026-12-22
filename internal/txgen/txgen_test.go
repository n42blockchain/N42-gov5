package txgen

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/holiman/uint256"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/params"
)

type fundingTestPool struct {
	faucet       types.Address
	fundingCount int
}

func (p *fundingTestPool) Stop() error         { return nil }
func (p *fundingTestPool) Has(types.Hash) bool { return false }
func (p *fundingTestPool) Pending(bool) map[types.Address][]*transaction.Transaction {
	return nil
}
func (p *fundingTestPool) GetTransaction() ([]*transaction.Transaction, error) { return nil, nil }
func (p *fundingTestPool) GetTx(types.Hash) *transaction.Transaction           { return nil }
func (p *fundingTestPool) AddRemotes(txs []*transaction.Transaction) []error {
	return make([]error, len(txs))
}
func (p *fundingTestPool) AddLocal(tx *transaction.Transaction) error {
	if from := tx.From(); from != nil && *from == p.faucet {
		p.fundingCount++
		return nil
	}
	return errors.New("insufficient funds for gas * price + value")
}
func (p *fundingTestPool) AddLocals(txs []*transaction.Transaction) []error {
	errs := make([]error, len(txs))
	for i, tx := range txs {
		errs[i] = p.AddLocal(tx)
	}
	return errs
}
func (p *fundingTestPool) Stats() (int, int, int, int) { return 0, 0, 0, 0 }
func (p *fundingTestPool) Nonce(types.Address) uint64  { return 0 }
func (p *fundingTestPool) Content() (map[types.Address][]*transaction.Transaction, map[types.Address][]*transaction.Transaction) {
	return nil, nil
}

func TestPendingFundingDoesNotTriggerDuplicateFaucetBatch(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	faucet := crypto.PubkeyToAddress(key.PublicKey)
	pool := &fundingTestPool{faucet: faucet}
	g := New(context.Background(), &Config{
		Enabled:        true,
		MaxTxsPerBlock: 1,
		Interval:       time.Second,
		GasPrice:       1,
		GasLimit:       21_000,
		FaucetAmount:   1_000_000,
		CoinbaseKey:    hex.EncodeToString(crypto.FromECDSA(key)),
	}, pool, uint256.NewInt(94), faucet, nil)

	g.fundTestAccounts()
	if pool.fundingCount != len(g.accounts) {
		t.Fatalf("funding submissions = %d, want %d", pool.fundingCount, len(g.accounts))
	}

	// The faucet transactions are accepted but deliberately not reflected in
	// account balances. This is the startup window that used to clear funded
	// and submit another ten faucet transactions on every tick.
	g.generateAndSubmitTxs()
	if !g.funded.Load() {
		t.Fatal("pending faucet batch was mistaken for depleted accounts")
	}
	g.fundTestAccounts()
	if pool.fundingCount != len(g.accounts) {
		t.Fatalf("duplicate funding batch submitted: got %d funding txs", pool.fundingCount)
	}
}

// A funding transfer creates its recipient, which under Profile 1
// (EIP-8037) owes new-account state gas on top of the 21,000 intrinsic; a
// 21,000-gas funding transfer runs out of gas and delivers nothing.
func TestFundingTransferCoversNewAccountStateGas(t *testing.T) {
	need := params.TxGas + params.StateBytesPerNewAccount*params.CostPerStateByteEIP8037
	if FundingGasLimit < need {
		t.Fatalf("FundingGasLimit %d < %d", FundingGasLimit, need)
	}
	g := New(context.Background(), &Config{GasLimit: 21_000, GasPrice: 1, FaucetAmount: 1}, &fundingTestPool{}, uint256.NewInt(94), types.Address{1}, nil)
	if gas := g.createFundingTx(types.Address{2}, 0).Gas(); gas != FundingGasLimit {
		t.Fatalf("funding gas %d, want %d", gas, FundingGasLimit)
	}
}

// With a head balance reader, a submitted funding batch is not funded until
// every test account's head balance has risen: the accounts spend only in a
// block after their funding landed. No second batch goes out meanwhile.
func TestFundingWaitsForBalancesToLand(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	faucet := crypto.PubkeyToAddress(key.PublicKey)
	pool := &fundingTestPool{faucet: faucet}
	g := New(context.Background(), &Config{
		Enabled: true, MaxTxsPerBlock: 1, Interval: time.Second, GasPrice: 1,
		GasLimit: 21_000, FaucetAmount: 1_000_000,
		CoinbaseKey: hex.EncodeToString(crypto.FromECDSA(key)),
	}, pool, uint256.NewInt(94), faucet, nil)
	head := map[types.Address]*uint256.Int{}
	g.SetBalanceReader(func(a types.Address) *uint256.Int {
		if b := head[a]; b != nil {
			return b.Clone()
		}
		return uint256.NewInt(0)
	})

	g.fundTestAccounts()
	if pool.fundingCount != len(g.accounts) || g.funded.Load() || !g.waitingForFunding() {
		t.Fatalf("after submit: %d funding txs, funded %v, waiting %v", pool.fundingCount, g.funded.Load(), g.waitingForFunding())
	}
	g.fundTestAccounts()
	if pool.fundingCount != len(g.accounts) {
		t.Fatalf("a second batch went out while the first waits: %d", pool.fundingCount)
	}
	// All but the last account landed.
	for _, a := range g.accounts[:len(g.accounts)-1] {
		head[a.address] = uint256.NewInt(1_000_000)
	}
	if g.fundingLanded() {
		t.Fatal("funded before the last account's funding landed")
	}
	head[g.accounts[len(g.accounts)-1].address] = uint256.NewInt(1_000_000)
	if !g.fundingLanded() || g.waitingForFunding() {
		t.Fatal("not funded after every account's funding landed")
	}

	// A re-funding counts from the balances at its submission: accounts
	// that still hold something are not funded until they rise again.
	pool.fundingCount = 0
	g.fundTestAccounts()
	if pool.fundingCount != len(g.accounts) || g.fundingLanded() {
		t.Fatalf("re-funding: %d txs, landed before any balance rose", pool.fundingCount)
	}
	for _, a := range g.accounts {
		head[a.address] = uint256.NewInt(2_000_000)
	}
	if !g.fundingLanded() {
		t.Fatal("re-funding not landed after balances rose")
	}
}
