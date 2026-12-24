// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package sync

import (
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	gosync "sync"
	"testing"

	"github.com/holiman/uint256"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/p2p/encoder"
	"github.com/n42blockchain/N42/lib/rlp"
)

// TestBodyMemory measures what the bound of all pots costs in memory. It fills every
// pot with decoded blocks, then decodes as many more at one time as may be (maxBodyWork),
// and prints the live heap, the heap in use and the peak of the process (VmHWM). It
// runs only with N42_BODY_MEMORY=1; the sizes are
//
//	N42_BODY_MEMORY_BLOCK_MB  a full block (4)
//	N42_BODY_MEMORY_TOTAL_MB  the bound of all pots (maxBodyBytes)
//	N42_BODY_MEMORY_TX_DATA   bytes of data in each transaction (0: plain transfers)
//
// The peak counts from the end of the preparation.
func TestBodyMemory(t *testing.T) {
	if os.Getenv("N42_BODY_MEMORY") != "1" {
		t.Skip("set N42_BODY_MEMORY=1")
	}
	env := func(name string, def uint64) uint64 {
		v := os.Getenv("N42_BODY_MEMORY_" + name)
		if v == "" {
			return def
		}
		n, err := strconv.ParseUint(v, 10, 32)
		require.NoError(t, err, name)
		return n
	}
	full := env("BLOCK_MB", 4) << 20
	total := env("TOTAL_MB", maxBodyBytes>>20) << 20
	savedGossip, savedChunk := encoder.MaxGossipSize, encoder.MaxBlockChunkSize
	defer func() { encoder.MaxGossipSize, encoder.MaxBlockChunkSize = savedGossip, savedChunk }()
	encoder.MaxGossipSize, encoder.MaxBlockChunkSize = max(full, savedGossip), full

	report := func(when string) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		inUse := m.HeapInuse
		runtime.GC()
		runtime.ReadMemStats(&m)
		peak := "unknown"
		if status, err := os.ReadFile("/proc/self/status"); err == nil {
			for line := range strings.Lines(string(status)) {
				if v, ok := strings.CutPrefix(line, "VmHWM:"); ok {
					peak = strings.TrimSpace(v)
				}
			}
		}
		fmt.Printf("%-34s live heap %6d MiB, heap in use %6d MiB, VmHWM %s\n", when, m.HeapAlloc>>20, inUse>>20, peak)
	}

	x := newBoundNet(t)
	x.s.bodies.total = total
	wire, txs := fullBlockWire(t, x, int(full), int(env("TX_DATA", 0)))
	fmt.Printf("block %d MiB with %d transactions, %d MiB on the wire; bound of all pots %d MiB; GOGC %q, GOMEMLIMIT %q\n",
		full>>20, txs, len(wire)>>20, total>>20, os.Getenv("GOGC"), os.Getenv("GOMEMLIMIT"))
	debug.FreeOSMemory()
	_ = os.WriteFile("/proc/self/clear_refs", []byte("5"), 0) // the peak counts from here
	report("one block, encoded:")

	decode := func() (*block.Block, []byte) {
		msg := slices.Clone(wire) // each comes in a message of its own
		raw := &rawSSZBytes{}
		require.NoError(t, x.s.cfg.p2p.Encoding().DecodeGossip(msg, raw))
		b := new(block.Block)
		require.NoError(t, rlp.DecodeBytes(raw.data, b))
		return b, msg
	}
	var held []*block.Block
	var counted uint64
	for _, pot := range []bodyPot{potMembers, potOthers, potPushes, potLeader, potFetched} {
		n, peers := 0, 4 // as many leaders can have a view near enough
		for i := range 4 * peers {
			c := &bodyCharge{pid: peer.ID(fmt.Sprint("peer ", i%peers)), pot: pot, hash: types.Hash{byte(pot), byte(i)}}
			if x.s.bodies.take(c, full, x.s.bodyFacts()) {
				b, _ := decode()
				held = append(held, b)
				counted += full
				n++
			}
		}
		report(fmt.Sprintf("pot %d, %d blocks:", pot, n))
	}
	require.LessOrEqual(t, counted, total)

	const atOnce = maxBodyWork
	var wg gosync.WaitGroup
	more, msgs := make([]*block.Block, atOnce), make([][]byte, atOnce)
	for i := range atOnce {
		wg.Go(func() { more[i], msgs[i] = decode() })
	}
	wg.Wait()
	report(fmt.Sprintf("and %d decoded at one time:", atOnce))
	runtime.KeepAlive(held)
	runtime.KeepAlive(more)
	runtime.KeepAlive(msgs)
}

// fullBlockWire is a block of about size bytes, as the topic carries it, and the
// number of its transactions.
func fullBlockWire(t *testing.T, x *boundNet, size, data int) ([]byte, int) {
	t.Helper()
	to, rnd := types.Address{1}, rand.New(rand.NewSource(1))
	payload := make([]byte, data)
	_, _ = rnd.Read(payload)
	tx := func(i int) *transaction.Transaction {
		r := make([]byte, 32) // doesn't compress, as a signature
		_, _ = rnd.Read(r)
		r[0] |= 0x80
		sig := new(uint256.Int).SetBytes(r)
		return transaction.NewTx(&transaction.LegacyTx{Nonce: uint64(i), GasPrice: uint256.NewInt(1e9), Gas: 21000, To: &to,
			Value: uint256.NewInt(1e18), Data: payload, V: uint256.NewInt(27), R: sig, S: sig})
	}
	encode := func(n int) ([]byte, int) {
		var txs []*transaction.Transaction
		for i := range n {
			txs = append(txs, tx(i))
		}
		enc, err := rlp.EncodeToBytes(block.NewBlock(family(1)[0].Header(), txs))
		require.NoError(t, err)
		return enc, n
	}
	some, _ := encode(300)
	more, _ := encode(310)
	enc, txs := encode((size - 4096) / ((len(more)-len(some))/10 + 4))
	require.LessOrEqual(t, len(enc), size)
	require.Greater(t, len(enc), size*8/10)
	return (&gossipGate{t: t, s: x.s}).wire(enc), txs
}
