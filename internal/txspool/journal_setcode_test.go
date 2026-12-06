package txspool

import (
	"context"
	"testing"

	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/modules"
)

// journalDBChain keeps the validation stub's head and adds a journal DB.
type journalDBChain struct {
	*txpoolChainStub
	db kv.RwDB
}

func (c *journalDBChain) DB() kv.RwDB { return c.db }

// A pooled type-4 transaction is flushed to the journal and read back with the
// same hash and authorization list.
func TestJournalRoundTripSetCode(t *testing.T) {
	db := newJournalTestDB(t)
	ctx := context.Background()
	pool := newJournalTestPool(ctx, db)

	skey, sender := generateTestKey()
	akey, _ := generateTestKey()
	tx := p1SetCodeTx(t, skey, 0, akey, akey)
	tx.SetFrom(sender)

	pool.pending[sender] = journalTestList(t, true, tx)
	if err := pool.flushToDB(); err != nil {
		t.Fatalf("flushToDB: %v", err)
	}
	txs, err := loadPersistedTransactions(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(txs) != 1 {
		t.Fatalf("reloaded %d txs, want 1 (type-4 dropped as unreadable)", len(txs))
	}
	if txs[0].Hash() != tx.Hash() || txs[0].Type() != transaction.SetCodeTxType || len(txs[0].AuthList()) != 2 {
		t.Fatalf("reloaded tx differs: hash %s type %d auths %d", txs[0].Hash(), txs[0].Type(), len(txs[0].AuthList()))
	}
}

// On a Profile-1 pool a self-sponsored type-4 written straight into the
// journal (bypassing admission) is refused on reload; a sponsored one is
// restored.
func TestJournalReloadRefusesSelfSponsoredSetCodeOnProfile1(t *testing.T) {
	profile1, _ := profile1PoolConfigs()
	skey, sender := generateTestKey()
	akey, _ := generateTestKey()
	self := p1SetCodeTx(t, skey, 0, skey)
	sponsored := p1SetCodeTx(t, skey, 1, akey)

	db := newJournalTestDB(t)
	ctx := context.Background()
	if err := db.Update(ctx, func(dbTx kv.RwTx) error {
		for _, tx := range []*transaction.Transaction{self, sponsored} {
			enc, err := tx.Marshal()
			if err != nil {
				return err
			}
			if err := dbTx.Put(modules.TxPoolJournal, tx.Hash().Bytes(), enc); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	pool := p1SelfSponsoredPool(profile1, sender)
	pool.bc = &journalDBChain{txpoolChainStub: pool.bc.(*txpoolChainStub), db: db}
	stubScheduler(t, pool)
	if n := pool.loadFromDB(); n != 1 {
		t.Fatalf("loadFromDB accepted %d, want 1", n)
	}
	if pool.Has(self.Hash()) {
		t.Fatal("self-sponsored type-4 restored from journal on Profile 1")
	}
	if !pool.Has(sponsored.Hash()) {
		t.Fatal("sponsored type-4 not restored")
	}
}
