package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/internal/frame"
)

// allocSenderWei (100 ETH) funds every sender of a -presign-only corpus for
// its whole run.
const allocSenderWei = "0x56bc75e2d63100000"

// writeAlloc writes the genesis allocation of one generator's accounts as a
// JSON object, address -> {"balance"}: a corpus signed for nonce 0 needs its
// senders funded, and a transfer of 21,000 gas its recipient in existence.
func writeAlloc(path string, senders []types.Address, base, recipients int) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	sep := "{\n"
	put := func(a types.Address, wei string) {
		fmt.Fprintf(w, "%s\"0x%x\":{\"balance\":\"%s\"}", sep, a[:], wei)
		sep = ",\n"
	}
	for _, a := range senders {
		put(a, allocSenderWei)
	}
	for i := 0; i < recipients; i++ {
		put(deriveRecipient(base+i), "0x1")
	}
	fmt.Fprint(w, "\n}\n")
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// corpusShape is what a -presign-only corpus must consist of.
type corpusShape struct {
	signer            transaction.Signer
	senders           []types.Address
	perTx             int
	recipients, base  int
	gas, gasPrice     uint64
	workers           int
	window            int // consecutive transactions whose recipients are counted; 0: 6,791
	txs, distinctFrom int // results
	distinctTo        int
	minWindowTo       int
}

type checkedFrame struct {
	first    int64 // run index of the frame's first transaction
	n        int
	raw      []byte
	from, to []types.Address
	err      error
	done     chan struct{}
}

// runCorpusCheck reads the corpus at path and compares every transaction with
// its place in the run: the recovered sender (sender 0, 1, .. in turn), its
// nonce (from 0, no gap), recipient, value, gas and price. The distinct
// senders and recipients are counted from what the file holds. It returns the
// process's exit code.
func runCorpusCheck(path string, sh corpusShape) int {
	res, err := checkCorpus(path, sh)
	if err != nil {
		fmt.Fprintf(os.Stderr, "check-corpus: FAILED: %v\n", err)
		return 1
	}
	fmt.Printf("check-corpus: OK %s: %d txs, every signature recovered, %d senders, %d recipients, at least %d recipients in any aligned %d txs\n",
		path, res.txs, res.distinctFrom, res.distinctTo, res.minWindowTo, res.window)
	return 0
}

func checkCorpus(path string, sh corpusShape) (corpusShape, error) {
	if sh.window == 0 {
		sh.window = 6791
	}
	c, err := openCorpus(path)
	if err != nil {
		return sh, err
	}
	defer c.f.Close()
	if err := c.check(1, false, int64(len(sh.senders)*sh.perTx)); err != nil {
		return sh, err
	}
	jobs := make(chan *checkedFrame, 2*sh.workers)
	order := make(chan *checkedFrame, 2*sh.workers)
	stop := make(chan struct{})
	defer close(stop)
	var wg sync.WaitGroup
	for i := 0; i < max(1, sh.workers); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range jobs {
				f.err = sh.checkFrame(f)
				f.raw = nil
				close(f.done)
			}
		}()
	}
	go func() {
		defer close(order)
		defer close(jobs)
		var next int64
		for k := uint64(0); k < c.h.Frames; k++ {
			f := &checkedFrame{first: next, done: make(chan struct{})}
			var hd [8]byte
			_, err := io.ReadFull(c.r, hd[:])
			if err == nil {
				f.n = int(binary.LittleEndian.Uint32(hd[4:]))
				if n := binary.LittleEndian.Uint32(hd[:]); n > frame.MaxFrameSize {
					err = fmt.Errorf("frame of %d bytes", n)
				} else {
					f.raw = make([]byte, n)
					_, err = io.ReadFull(c.r, f.raw)
				}
			}
			if err != nil {
				f.err = fmt.Errorf("frame %d: %w", k, err)
				close(f.done)
				select {
				case order <- f:
				case <-stop:
				}
				return
			}
			next += int64(f.n)
			select {
			case jobs <- f:
			case <-stop:
				return
			}
			select {
			case order <- f:
			case <-stop:
				return
			}
		}
	}()
	froms, tos := map[types.Address]bool{}, map[types.Address]bool{}
	inWindow := map[types.Address]bool{}
	left := sh.window
	sh.minWindowTo = -1
	for f := range order {
		<-f.done
		if f.err != nil {
			return sh, f.err
		}
		for i := range f.from {
			froms[f.from[i]], tos[f.to[i]], inWindow[f.to[i]] = true, true, true
			sh.txs++
			if left--; left == 0 {
				if sh.minWindowTo < 0 || len(inWindow) < sh.minWindowTo {
					sh.minWindowTo = len(inWindow)
				}
				clear(inWindow)
				left = sh.window
			}
		}
	}
	if want := len(sh.senders) * sh.perTx; sh.txs != want {
		return sh, fmt.Errorf("%d transactions, want %d", sh.txs, want)
	}
	if n, _ := c.r.Read(make([]byte, 1)); n != 0 {
		return sh, fmt.Errorf("bytes behind the last frame")
	}
	sh.distinctFrom, sh.distinctTo = len(froms), len(tos)
	return sh, nil
}

func (sh *corpusShape) checkFrame(f *checkedFrame) error {
	txs, bad, err := frame.DecodeTxs(f.raw)
	if err != nil || bad != 0 || len(txs) != f.n {
		return fmt.Errorf("frame at tx %d: %d of %d transactions, %d undecodable, err %v", f.first, len(txs), f.n, bad, err)
	}
	one := uint256.NewInt(1)
	for k, tx := range txs {
		i := f.first + int64(k)
		s, j := int(i%int64(len(sh.senders))), i/int64(len(sh.senders))
		from, err := transaction.Sender(sh.signer, tx)
		if err != nil {
			return fmt.Errorf("tx %d: %w", i, err)
		}
		want := deriveRecipient(sh.base + int(i%int64(sh.recipients)))
		switch {
		case from != sh.senders[s]:
			return fmt.Errorf("tx %d: sender %x, want sender %d %x", i, from, s, sh.senders[s])
		case tx.Nonce() != uint64(j):
			return fmt.Errorf("tx %d: nonce %d, want %d", i, tx.Nonce(), j)
		case tx.To() == nil || *tx.To() != want:
			return fmt.Errorf("tx %d: recipient %v, want %x", i, tx.To(), want)
		case tx.Gas() != sh.gas || !tx.GasPrice().Eq(uint256.NewInt(sh.gasPrice)) || !tx.Value().Eq(one) || len(tx.Data()) != 0:
			return fmt.Errorf("tx %d: gas %d price %v value %v data %d bytes", i, tx.Gas(), tx.GasPrice(), tx.Value(), len(tx.Data()))
		}
		f.from, f.to = append(f.from, from), append(f.to, want)
	}
	return nil
}
