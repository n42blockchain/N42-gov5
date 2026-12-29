// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package replay

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/types"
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
	for a, e := range env.rewards.Entries {
		pay(1, a, e.Wei.Dec())
	}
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
	require.Zero(t, st.P1Diag.Get("prelude_blocks"))
	require.EqualValues(t, 3, st.P1Diag.Get("prelude_inline_blocks"))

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
		require.ErrorContains(t, err, "prelude differs")
		_, err = env.run(t, p1xRun{dst: stopped, to: 12, funding: f})
	}
	require.NoError(t, err)
	require.Equal(t, p1xReadHead(t, whole).hash, p1xReadHead(t, stopped).hash)
	p1xAudit(t, whole, env.g)

	f.Payments[0].Block = 7
	_, _, _, err = f.transfers()
	require.ErrorContains(t, err, "ascending")
}
