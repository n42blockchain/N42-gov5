// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

// The payments of a funding file start the source blocks they name; a run
// stopped between two of them reaches the same head, and another file or none
// is refused on the target.
func TestP1Funding(t *testing.T) {
	env := p1xEnvAmsterdamAt(t, 1<<40)
	f := &P1Funding{Version: 1, SourceTo: 12, GasPerTx: 21_000, MaxFee: "2000000000"}
	pay := func(n uint64, a types.Address, wei string) {
		f.Payments = append(f.Payments, P1Payment{Block: n, Address: a, Wei: wei})
	}
	f.Payments = append(f.Payments, env.funding.Payments...)
	pay(5, types.Address{0xe5}, "7")
	pay(9, types.Address{0xe5}, "8")
	path := filepath.Join(t.TempDir(), "f.json")
	enc, err := json.Marshal(f)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, enc, 0o644))
	f, err = ReadP1Funding(path)
	require.NoError(t, err)

	target := t.TempDir()
	st, err := env.run(t, p1xRun{dst: target, to: 6, funding: f})
	require.NoError(t, err)
	require.Zero(t, st.TxFailed.Load())
	require.EqualValues(t, 4, st.P1Diag.Get("funding_txs"))
	require.EqualValues(t, 3, st.P1Diag.Get("funding_blocks"))

	whole := t.TempDir()
	_, err = env.run(t, p1xRun{dst: whole, to: 12, funding: f})
	stopped := t.TempDir()
	if err == nil {
		_, err = env.run(t, p1xRun{dst: stopped, to: 7, funding: f})
		require.NoError(t, err)
		other := *f
		other.Payments = append([]P1Payment(nil), f.Payments...)
		other.Payments[len(other.Payments)-1].Block--
		_, err = env.run(t, p1xRun{dst: p1xCopy(t, stopped), to: 12, funding: &other})
		require.ErrorContains(t, err, "funding differs")
		_, err = env.run(t, p1xRun{dst: stopped, to: 12, funding: f})
	}
	require.NoError(t, err)
	require.Equal(t, p1xReadHead(t, whole).hash, p1xReadHead(t, stopped).hash)
	p1xAudit(t, whole, env.g)

	f.Payments[0].Block = 7
	_, _, _, err = f.transfers()
	require.ErrorContains(t, err, "ascending")
}

// The digest binds every part of the funding.
func TestP1FundingDigest(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	base := func() *P1Funding {
		return &P1Funding{Version: 1, SourceTo: 12, GasPerTx: 21_000, MaxFee: "14", Payments: []P1Payment{{Block: 7, Address: types.Address{1}, Wei: "5"}, {Block: 7, Address: types.Address{2}, Wei: "6"}}}
	}
	digest := func(f *P1Funding) types.Hash {
		_, d, err := f.sign(big.NewInt(94), key)
		require.NoError(t, err)
		return d
	}
	want := digest(base())
	require.Equal(t, want, digest(base()))
	for name, change := range map[string]func(f *P1Funding){
		"sourceTo": func(f *P1Funding) { f.SourceTo++ },
		"gas":      func(f *P1Funding) { f.GasPerTx++ },
		"fee":      func(f *P1Funding) { f.MaxFee = "15" },
		"block":    func(f *P1Funding) { f.Payments[1].Block++ },
		"address":  func(f *P1Funding) { f.Payments[1].Address[0]++ },
		"wei":      func(f *P1Funding) { f.Payments[1].Wei = "7" },
		"count":    func(f *P1Funding) { f.Payments = f.Payments[:1] },
	} {
		f := base()
		change(f)
		require.NotEqual(t, want, digest(f), name)
	}

	in, _, err := base().sign(big.NewInt(94), key)
	require.NoError(t, err)
	require.Len(t, in[7], 2)
	for i, tx := range in[7] {
		require.EqualValues(t, i, tx.Nonce())
		require.EqualValues(t, 21_000, tx.Gas())
		require.EqualValues(t, 1, tx.GasTipCap().Uint64())
		require.EqualValues(t, 14, tx.GasFeeCap().Uint64())
		require.EqualValues(t, 5+i, tx.Value().Uint64())
		from, err := transaction.Sender(transaction.LatestSignerForChainID(big.NewInt(94)), tx)
		require.NoError(t, err)
		require.Equal(t, crypto.PubkeyToAddress(key.PublicKey), from)
	}
	f := base()
	f.Payments[0].Address = crypto.PubkeyToAddress(key.PublicKey)
	_, _, err = f.sign(big.NewInt(94), key)
	require.ErrorContains(t, err, "paid itself")
}
