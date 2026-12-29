package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"

	"github.com/c2h5oh/datasize"
	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/replay"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/lib/kv/mdbx"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/params"
)

// The lean form (--funding-out): the genesis holds the system contracts, the
// grant below and the funder. Every other coin is a transfer from the funder:
// the balances of the source's own genesis at once, rewards and tips in the
// block after the address's first credit. So every account exists from where
// it does in the source, which decides the gas of a call with value to it.

// sourceTips is what each of the source's three producers holds from tips at
// block 11,904,401, the last one the source has state for, with the block of
// the first credit. The source's body rewards don't list tips. The second one
// spent a coin and its fee in block 7,815,061; both are part of the sum.
var sourceTips = []struct {
	addr  types.Address
	wei   string
	first uint64
}{
	{types.HexToAddress("0xa2142AB3f25eAa9985F22C3f5B1fF9FA378dac21"), "1939683792043013996", 83},
	{types.HexToAddress("0xB2a2d10a0b374d7f536dd403e8C0bcBeD6837666"), "177908659646318384095", 746917},
	{types.HexToAddress("0x6E6d28153cFD8311494a765922bc0f38D30B6165"), "290824437068049720314", 5365941},
}

// sourceBlock is what the payments need of one source block.
type sourceBlock struct {
	number  uint64
	time    uint64
	txs     []*transaction.Transaction
	rewards []*block.Reward
}

// payer collects the payments: atOnce first, then every credit it is told of.
type payer struct {
	queue []types.Address                // due from the next block on, in order
	owed  map[types.Address]int          // payments due but not made
	sum   map[types.Address]*uint256.Int // rewards and tips
	out   []replay.P1Payment             // Wei empty: the whole sum of a reward or tip address
}

func byAddress(a, b types.Address) int { return bytes.Compare(a[:], b[:]) }

func newPayer(atOnce map[types.Address]*uint256.Int) *payer {
	p := &payer{owed: map[types.Address]int{}, sum: map[types.Address]*uint256.Int{}}
	for a := range atOnce {
		p.queue = append(p.queue, a)
		p.owed[a]++
	}
	slices.SortFunc(p.queue, byAddress)
	return p
}

// credit adds a reward or tip of block n; the first one of an address makes it due.
func (p *payer) credit(a types.Address, wei *uint256.Int, due *[]types.Address) error {
	s := p.sum[a]
	if s == nil {
		s = new(uint256.Int)
		p.sum[a] = s
		*due = append(*due, a)
	}
	if _, over := s.AddOverflow(s, wei); over {
		return fmt.Errorf("the credits of %s overflow 256 bits", a.Hex())
	}
	return nil
}

// block pays what is due in the room of block b, then takes its credits. A
// transaction that names an address still owed would run differently.
func (p *payer) block(b *sourceBlock, room int) error {
	for _, a := range p.queue[:min(room, len(p.queue))] {
		p.out = append(p.out, replay.P1Payment{Block: b.number, Address: a})
		if p.owed[a]--; p.owed[a] == 0 {
			delete(p.owed, a)
		}
	}
	p.queue = p.queue[min(room, len(p.queue)):]
	if len(p.owed) > 0 {
		for _, t := range b.txs {
			for _, a := range []*types.Address{t.From(), t.To()} {
				if a != nil && p.owed[*a] > 0 {
					return fmt.Errorf("source block %d uses %s before the funder can pay it", b.number, a.Hex())
				}
			}
		}
	}
	var due []types.Address
	for _, r := range b.rewards {
		if r.Amount != nil && !r.Amount.IsZero() {
			if err := p.credit(r.Address, r.Amount, &due); err != nil {
				return err
			}
		}
	}
	for _, t := range sourceTips {
		if t.first == b.number {
			if err := p.credit(t.addr, uint256.MustFromDecimal(t.wei), &due); err != nil {
				return err
			}
		}
	}
	slices.SortFunc(due, byAddress)
	for _, a := range due {
		p.queue = append(p.queue, a)
		p.owed[a]++
	}
	return nil
}

// done returns the payments with their sums.
func (p *payer) done(atOnce map[types.Address]*uint256.Int) ([]replay.P1Payment, error) {
	if len(p.queue) > 0 {
		return nil, fmt.Errorf("%d addresses are still to be paid after the last source block, %s first", len(p.queue), p.queue[0].Hex())
	}
	paid := map[types.Address]bool{}
	for i := range p.out {
		a := p.out[i].Address
		wei := p.sum[a]
		if w := atOnce[a]; w != nil && !paid[a] {
			wei, paid[a] = w, true // the genesis part comes first
		}
		p.out[i].Wei = wei.Dec()
	}
	return p.out, nil
}

// leanAlloc splits the source's own genesis and the standard genesis into the
// lean alloc and what the funder pays at once. The only balance the standard
// genesis may bring is that of its dev faucet; none, or 0, means no transfer.
func leanAlloc(source, std conf.GenesisAlloc, faucet *types.Address, grant conf.GenesisAccount) (conf.GenesisAlloc, map[types.Address]*uint256.Int, error) {
	alloc, atOnce := conf.GenesisAlloc{hardForkGrant: grant}, map[types.Address]*uint256.Int{}
	for i, from := range []conf.GenesisAlloc{source, std} {
		for a, acc := range from {
			if len(acc.Code) > 0 || len(acc.Storage) > 0 || acc.Nonce != 0 {
				if i == 0 {
					return nil, nil, fmt.Errorf("the source's genesis account %s holds more than a balance", a.Hex())
				}
				alloc[a] = acc
				continue
			}
			bal, ok := new(big.Int).SetString(strings.TrimSpace(acc.Balance), 0)
			if acc.Balance == "" {
				bal, ok = new(big.Int), true
			}
			wei, over := uint256.FromBig(bal)
			if !ok || over || bal.Sign() < 0 {
				return nil, nil, fmt.Errorf("alloc %s: balance %q", a.Hex(), acc.Balance)
			}
			if i == 1 && (faucet == nil || a != *faucet) {
				return nil, nil, fmt.Errorf("the standard genesis gives %s a balance and it is not the dev faucet", a.Hex())
			}
			if wei.IsZero() {
				continue
			}
			if atOnce[a] != nil || a == hardForkGrant {
				return nil, nil, fmt.Errorf("%s has two balances", a.Hex())
			}
			atOnce[a] = wei
		}
	}
	return alloc, atOnce, nil
}

// leanFunding reads the source blocks 1..to and places every payment.
func leanFunding(source string, to uint64, cfg *params.ChainConfig, baseFee *uint256.Int, atOnce map[types.Address]*uint256.Int) (*replay.P1Funding, error) {
	room, err := replay.NewP1RoomBound(cfg, baseFee, params.TxGas)
	if err != nil {
		return nil, err
	}
	p := newPayer(atOnce)
	if err := readSource(source, to, func(b *sourceBlock) error {
		if cfg.IsGlamsterdam(b.time) {
			return fmt.Errorf("source block %d lies after amsterdamTime: a transfer there needs more gas", b.number)
		}
		n, err := room.Next(b.txs)
		if err != nil {
			return err
		}
		return p.block(b, n)
	}); err != nil {
		return nil, err
	}
	pay, err := p.done(atOnce)
	if err != nil {
		return nil, err
	}
	return &replay.P1Funding{Version: replay.P1FundingVersion, SourceTo: to, GasPerTx: params.TxGas, MaxFee: room.MaxFee().Dec(), Payments: pay}, nil
}

// readSource gives every source block 1..to to each, in order. Parts of the
// range are read side by side.
func readSource(dir string, to uint64, each func(*sourceBlock) error) error {
	const workers, part = 24, 5000
	if to == 0 {
		return errors.New("--source-to is required")
	}
	modules.N42Init()
	kv.ChaindataTablesCfg = modules.N42TableCfg
	db, err := mdbx.NewMDBX(log.New()).Path(dir + "/chaindata").Label(kv.ChainDB).
		MapSize(2 * datasize.TB).Readonly().Accede().Open(context.Background())
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.View(context.Background(), func(tx kv.Tx) error {
		// The last canonical block: a copied source can lack the head pointer.
		c, err := tx.Cursor(modules.HeaderCanonical)
		if err != nil {
			return err
		}
		defer c.Close()
		k, h, err := c.Last()
		if err != nil {
			return err
		}
		if len(k) != 8 || len(h) != types.HashLength {
			return fmt.Errorf("the source's last canonical block does not read: key %x", k)
		}
		fmt.Printf("source head: block %d 0x%x\n", binary.BigEndian.Uint64(k), h)
		return nil
	}); err != nil {
		return err
	}
	type result struct {
		blocks []sourceBlock
		err    error
	}
	read := func(from uint64) (r result) {
		r.err = db.View(context.Background(), func(tx kv.Tx) error {
			for n := from; n <= min(to, from+part-1); n++ {
				blk, err := rawdb.ReadBlockByNumber(tx, n)
				if err != nil || blk == nil {
					return fmt.Errorf("source block %d missing: %v", n, err)
				}
				bd, ok := blk.Body().(*block.Body)
				if !ok || bd == nil {
					return fmt.Errorf("source block %d has no body", n)
				}
				if _, err := bd.Unread(); err != nil {
					return fmt.Errorf("rewards of source block %d: %w", n, err)
				}
				r.blocks = append(r.blocks, sourceBlock{number: n, time: blk.Time(), txs: blk.Transactions(), rewards: bd.Rewards})
			}
			return nil
		})
		return r
	}
	var open []chan result
	next := uint64(1)
	defer func() { // no reader outlives the database
		for _, c := range open {
			<-c
		}
	}()
	for next <= to || len(open) > 0 {
		for next <= to && len(open) < workers {
			c := make(chan result, 1)
			go func(from uint64) { c <- read(from) }(next)
			open = append(open, c)
			next += part
		}
		r := <-open[0]
		open = open[1:]
		if r.err != nil {
			return r.err
		}
		for i := range r.blocks {
			if err := each(&r.blocks[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// writeLean fills alloc for the lean form and writes the funding file.
func writeLean(path, source string, to uint64, keyPath string, original conf.GenesisAlloc, grant conf.GenesisAccount, std *conf.Genesis, cfg *params.ChainConfig) (conf.GenesisAlloc, error) {
	key, err := crypto.LoadECDSA(keyPath)
	if err != nil {
		return nil, fmt.Errorf("--prelude-funder-key %s: not a 64-hex secp256k1 key", keyPath)
	}
	funder := crypto.PubkeyToAddress(key.PublicKey)
	alloc, atOnce, err := leanAlloc(original, std.Alloc, cfg.HotStuff.DevFaucetAddress, grant)
	if err != nil {
		return nil, err
	}
	f, err := leanFunding(source, to, cfg, std.BaseFee, atOnce)
	if err != nil {
		return nil, err
	}
	for _, p := range f.Payments {
		if p.Address == funder {
			return nil, fmt.Errorf("the funder %s is to be paid itself", funder.Hex())
		}
	}
	need, err := f.Need()
	if err != nil {
		return nil, err
	}
	if _, ok := alloc[funder]; ok {
		return nil, fmt.Errorf("the funder %s is in the alloc already", funder.Hex())
	}
	alloc[funder] = conf.GenesisAccount{Balance: need.Dec()}
	enc, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, enc, 0o644); err != nil {
		return nil, err
	}
	fmt.Printf("lean genesis: %d accounts, %d paid at once, funder %s: %d transfers in source blocks %d..%d, balance %s wei\n",
		len(alloc), len(atOnce), funder.Hex(), len(f.Payments), f.Payments[0].Block, f.Payments[len(f.Payments)-1].Block, need.Dec())
	return alloc, nil
}
