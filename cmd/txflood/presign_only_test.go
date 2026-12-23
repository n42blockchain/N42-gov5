package main

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
)

func TestCorpusCheckAndAlloc(t *testing.T) {
	const senders, perTx, recipients, base = 7, 300, 50, 100
	signer := transaction.NewLondonSigner(big.NewInt(1220))
	addrs := make([]types.Address, senders)
	for i := range addrs {
		addrs[i] = crypto.PubkeyToAddress(deriveKey(i).PublicKey)
	}
	gk, _ := crypto.GenerateKey()
	path := filepath.Join(t.TempDir(), "corpus-0.bin")
	write := func(swap int64, chain *big.Int) {
		sg := transaction.NewLondonSigner(chain)
		fr := &frameRun{peers: []string{"x"}, key: gk, total: senders * perTx, workers: 2, rawAt: func(i int64) []byte {
			if i == swap {
				i += senders // the same sender's next nonce
			}
			s, j := senderNonceAt(i, senders, perTx, true)
			to := deriveRecipient(recipientIndex(s, j, senders, perTx, recipients, base, true))
			tx, err := transaction.SignTx(transaction.NewTx(&transaction.LegacyTx{Nonce: uint64(j), GasPrice: uint256.NewInt(5), Gas: 21000,
				To: &to, Value: uint256.NewInt(1), From: &addrs[s]}), sg, deriveKey(s))
			if err != nil {
				t.Error(err)
			}
			raw, err := transaction.EncodeEthereumTransaction(tx)
			if err != nil {
				t.Error(err)
			}
			return raw
		}}
		if err := fr.writeCorpus(path); err != nil {
			t.Fatal(err)
		}
	}
	sh := corpusShape{signer: signer, senders: addrs, perTx: perTx, recipients: recipients, base: base, gas: 21000, gasPrice: 5, workers: 4, window: 60}
	write(-1, big.NewInt(1220))
	res, err := checkCorpus(path, sh)
	if err != nil {
		t.Fatal(err)
	}
	if res.txs != senders*perTx || res.distinctFrom != senders || res.distinctTo != recipients || res.minWindowTo != recipients {
		t.Fatalf("%+v", res)
	}
	write(701, big.NewInt(1220))
	if _, err := checkCorpus(path, sh); err == nil {
		t.Fatal("a gap in a sender's nonces was not found")
	}
	write(-1, big.NewInt(1221))
	if _, err := checkCorpus(path, sh); err == nil {
		t.Fatal("a corpus signed for another chain was not found")
	}

	out := filepath.Join(t.TempDir(), "alloc.json")
	if err := writeAlloc(out, addrs, base, recipients); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(out)
	var alloc map[string]struct{ Balance string }
	if err := json.Unmarshal(raw, &alloc); err != nil || len(alloc) != senders+recipients {
		t.Fatalf("%d accounts, err %v", len(alloc), err)
	}
}
