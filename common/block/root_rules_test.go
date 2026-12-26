package block

import (
	"sync"
	"testing"
)

func TestSetRootRules(t *testing.T) {
	eth, blake, deferred := UseEthereumTxRoot, TxRootBlake3Time, DeferredExecutionTime
	defer func() { UseEthereumTxRoot, TxRootBlake3Time, DeferredExecutionTime = eth, blake, deferred }()
	SetRootRules(true, 5, 7)
	if !UseEthereumTxRoot || TxRootBlake3Time != 5 || DeferredExecutionTime != 7 {
		t.Fatal("the rules were not set")
	}
	// Under the race detector: the same rules again beside a reader.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); SetRootRules(true, 5, 7) }()
	go func() { defer wg.Done(); DeferredAt(8); TxRootAt(nil, 6) }()
	wg.Wait()
	SetRootRules(false, 0, 0)
	if UseEthereumTxRoot || TxRootBlake3Time != 0 || DeferredExecutionTime != 0 {
		t.Fatal("the rules were not cleared")
	}
}
