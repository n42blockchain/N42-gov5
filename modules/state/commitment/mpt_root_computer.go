// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// MPT branch-node stores and Erigon-style hashed state helpers.
// memBranchStore is an in-memory map[prefix]->node used for tests
// and transient builds; mdbxBranchStore wraps a kv.Tx against a
// named branch table for production persistence.
// Both implement the Get/Put contract expected by the HPH/Erigon
// trie loader integration used to produce standard Ethereum roots.

package commitment

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/types"
	libcommit "github.com/n42blockchain/N42/lib/commitment"
	"github.com/n42blockchain/N42/lib/common/empty"
	"github.com/n42blockchain/N42/lib/common/length"
	"github.com/n42blockchain/N42/lib/etl"
	"github.com/n42blockchain/N42/lib/kv"
	"github.com/n42blockchain/N42/log"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/state"
)

// --- Branch store (memory + MDBX) ---

// memBranchStore is the in-memory branch cache used by mptContext.
//
// Thread-safety: Get and Put are guarded by mu so multiple per-worker
// mptContexts (created by the concurrent factory below) can read from a
// shared store safely. The concurrent PutBranch path typically writes
// to a per-worker etl.Collector instead of this store — see
// concurrentMPTContextFactory — but Get still hits this shared store
// for lookups of branches created earlier in the block.
type memBranchStore struct {
	mu   sync.RWMutex
	data map[string][]byte
}

func newMemBranchStore() *memBranchStore {
	return &memBranchStore{data: make(map[string][]byte)}
}

func (s *memBranchStore) Get(prefix []byte) ([]byte, error) {
	s.mu.RLock()
	d, ok := s.data[string(prefix)]
	s.mu.RUnlock()
	if ok {
		return d, nil
	}
	return nil, nil
}

func (s *memBranchStore) Put(prefix []byte, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(data) == 0 {
		delete(s.data, string(prefix))
	} else {
		cp := make([]byte, len(data))
		copy(cp, data)
		s.data[string(prefix)] = cp
	}
}

// Reset drops the in-memory branch map. Caller must have already
// flushed entries to a persistent store (via MPTRootComputer.FlushBranches
// or ConcurrentMPTRootComputer.FlushBranches) before calling Reset, or
// branches will be lost. Used during bulk-rebuild flows that periodically
// drain mem to MDBX to bound memory.
func (s *memBranchStore) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = make(map[string][]byte)
}

func (s *memBranchStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.data)
}

// mdbxBranchStore reads persisted branch data from MDBX. Like
// PlainStateMPTReader it is NOT goroutine-safe when the underlying tx
// is shared. The concurrent MPT context factory creates one per worker
// via cloneWithTx.
type mdbxBranchStore struct {
	roTx       kv.Tx
	table      string
	historical bool
	blockNum   uint64
}

func newMDBXBranchStore(table string) *mdbxBranchStore {
	return &mdbxBranchStore{table: table}
}

func (s *mdbxBranchStore) Get(prefix []byte) ([]byte, error) {
	if s.roTx == nil {
		return nil, nil
	}
	key := prefix
	if s.historical {
		key = historicalMPTBranchKey(s.blockNum, prefix)
	}
	data, err := s.roTx.GetOne(s.table, key)
	if err != nil || data == nil {
		return nil, err
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, nil
}

func (s *mdbxBranchStore) SetReadTx(tx kv.Tx) { s.roTx = tx }

// cloneWithTx returns a new mdbxBranchStore bound to a different tx,
// preserving the table name. Used by the concurrent MPT context factory
// so each worker goroutine reads through its own MDBX RoTx.
// If s is nil, returns nil — matches the "no persistence" mode of
// MPTRootComputer (see NewMPTRootComputer vs NewPersistentMPTRootComputer).
func (s *mdbxBranchStore) cloneWithTx(tx kv.Tx) *mdbxBranchStore {
	if s == nil {
		return nil
	}
	return &mdbxBranchStore{roTx: tx, table: s.table, historical: s.historical, blockNum: s.blockNum}
}

// --- PlainState reader ---

// PlainStateMPTReader reads Account/Storage rows from PlainState. It is
// NOT goroutine-safe when backed by an MDBX kv.Tx because the erigon
// mdbx-go binding is not thread-safe at the tx level. For concurrent
// use, construct one reader per goroutine via Clone(newTx).
type PlainStateMPTReader struct {
	tx kv.Tx
}

type mptStateReader interface {
	ReadAccountData(types.Address) (*account.StateAccount, error)
	ReadAccountStorage(types.Address, types.Hash) ([]byte, error)
}

func NewPlainStateMPTReader(tx kv.Tx) *PlainStateMPTReader {
	return &PlainStateMPTReader{tx: tx}
}

// Clone returns a new reader with the same semantics but bound to a
// different kv.Tx. Used by the concurrent MPT context factory so each
// worker goroutine has its own independent MDBX RoTx.
func (r *PlainStateMPTReader) Clone(tx kv.Tx) *PlainStateMPTReader {
	return &PlainStateMPTReader{tx: tx}
}

func (r *PlainStateMPTReader) ReadAccountData(addr types.Address) (*account.StateAccount, error) {
	data, err := r.tx.GetOne(modules.Account, addr[:])
	if err != nil || data == nil {
		return nil, err
	}
	var acct account.StateAccount
	if err := acct.DecodeForStorage(data); err != nil {
		return nil, err
	}
	if acct.CodeHash == (types.Hash{}) {
		acct.CodeHash = empty.CodeHash
	}
	return &acct, nil
}

func (r *PlainStateMPTReader) ReadAccountStorage(addr types.Address, slot types.Hash) ([]byte, error) {
	key := modules.PlainGenerateCompositeStorageKey(addr[:], slot[:])
	data, err := r.tx.GetOne(modules.Storage, key)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (r *PlainStateMPTReader) ReadAllStorage(addr types.Address) (map[types.Hash]*uint256.Int, error) {
	prefix := addr[:]

	c, err := r.tx.Cursor(modules.Storage)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	result := make(map[types.Hash]*uint256.Int)
	for k, v, err := c.Seek(prefix); k != nil; k, v, err = c.Next() {
		if err != nil {
			return nil, err
		}
		if len(k) < 20 || !bytes.Equal(k[:20], prefix) {
			break
		}
		if len(k) != 52 {
			continue
		}
		var slot types.Hash
		copy(slot[:], k[20:52])
		val := new(uint256.Int)
		if len(v) > 0 {
			val.SetBytes(v)
		}
		if !val.IsZero() {
			result[slot] = val
		}
	}
	return result, nil
}

type StateReaderMPTReader struct {
	reader state.StateReader
}

func NewStateReaderMPTReader(reader state.StateReader) *StateReaderMPTReader {
	return &StateReaderMPTReader{reader: reader}
}

func (r *StateReaderMPTReader) ReadAccountData(addr types.Address) (*account.StateAccount, error) {
	if r == nil || r.reader == nil {
		return nil, nil
	}
	return r.reader.ReadAccountData(addr)
}

func (r *StateReaderMPTReader) ReadAccountStorage(addr types.Address, slot types.Hash) ([]byte, error) {
	if r == nil || r.reader == nil {
		return nil, nil
	}
	return r.reader.ReadAccountStorage(addr, &slot)
}

// --- Persistence helpers ---

const (
	historicalMPTRootPrefix      = "root:"
	historicalMPTTrieStatePrefix = "trie_state:"
	historicalMPTBranchPrefix    = "hist_branch:"
)

func WriteMPTRoot(tx kv.RwTx, root types.Hash) error {
	return tx.Put(modules.MPTRoot, []byte("root"), root[:])
}

func ReadMPTRoot(tx kv.Tx) (types.Hash, error) {
	data, err := tx.GetOne(modules.MPTRoot, []byte("root"))
	if err != nil {
		return types.Hash{}, err
	}
	if data == nil || len(data) < 32 {
		return types.Hash{}, nil
	}
	var h types.Hash
	copy(h[:], data[:32])
	return h, nil
}

func WriteMPTTrieState(tx kv.RwTx, blockNum uint64, trieState []byte) error {
	buf := make([]byte, 12+len(trieState))
	binary.BigEndian.PutUint64(buf[0:8], blockNum)
	binary.BigEndian.PutUint32(buf[8:12], uint32(len(trieState)))
	copy(buf[12:], trieState)
	return tx.Put(modules.MPTRoot, []byte("trie_state"), buf)
}

func ReadMPTTrieState(tx kv.Tx) (blockNum uint64, trieState []byte, err error) {
	data, err := tx.GetOne(modules.MPTRoot, []byte("trie_state"))
	if err != nil {
		return 0, nil, err
	}
	if data == nil || len(data) < 12 {
		return 0, nil, nil
	}
	blockNum = binary.BigEndian.Uint64(data[0:8])
	stateLen := binary.BigEndian.Uint32(data[8:12])
	if uint32(len(data)-12) < stateLen {
		return 0, nil, fmt.Errorf("mpt trie state truncated")
	}
	trieState = make([]byte, stateLen)
	copy(trieState, data[12:12+stateLen])
	return blockNum, trieState, nil
}

func historicalMPTRootKey(blockNum uint64) []byte {
	key := make([]byte, len(historicalMPTRootPrefix)+8)
	copy(key, historicalMPTRootPrefix)
	binary.BigEndian.PutUint64(key[len(historicalMPTRootPrefix):], blockNum)
	return key
}

func historicalMPTTrieStateKey(blockNum uint64) []byte {
	key := make([]byte, len(historicalMPTTrieStatePrefix)+8)
	copy(key, historicalMPTTrieStatePrefix)
	binary.BigEndian.PutUint64(key[len(historicalMPTTrieStatePrefix):], blockNum)
	return key
}

func historicalMPTBranchKey(blockNum uint64, prefix []byte) []byte {
	key := make([]byte, len(historicalMPTBranchPrefix)+8+len(prefix))
	copy(key, historicalMPTBranchPrefix)
	binary.BigEndian.PutUint64(key[len(historicalMPTBranchPrefix):], blockNum)
	copy(key[len(historicalMPTBranchPrefix)+8:], prefix)
	return key
}

func WriteHistoricalMPTRoot(tx kv.RwTx, blockNum uint64, root types.Hash) error {
	return tx.Put(modules.MPTRoot, historicalMPTRootKey(blockNum), root[:])
}

func ReadHistoricalMPTRoot(tx kv.Tx, blockNum uint64) (types.Hash, error) {
	data, err := tx.GetOne(modules.MPTRoot, historicalMPTRootKey(blockNum))
	if err != nil {
		return types.Hash{}, err
	}
	if len(data) != 32 {
		return types.Hash{}, nil
	}
	var root types.Hash
	copy(root[:], data[:32])
	return root, nil
}

func WriteHistoricalMPTTrieState(tx kv.RwTx, blockNum uint64, trieState []byte) error {
	cp := make([]byte, len(trieState))
	copy(cp, trieState)
	return tx.Put(modules.MPTRoot, historicalMPTTrieStateKey(blockNum), cp)
}

func ReadHistoricalMPTTrieState(tx kv.Tx, blockNum uint64) ([]byte, error) {
	data, err := tx.GetOne(modules.MPTRoot, historicalMPTTrieStateKey(blockNum))
	if err != nil || data == nil {
		return nil, err
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, nil
}

// --- Bulk-rebuild resume checkpoint ---
//
// Stored under MPTRoot["bulk_resume"] as:
//   [keyLen:4 BE][lastAccKey][stateLen:4 BE][trieState]
//
// "lastAccKey" is the last fully-processed Account-table key from the
// PlainState walk; "trieState" is the serialized HPH root trie state
// (mounts are reset between chunks, so root-only is sufficient). Used
// by compute-root --concurrent to resume mid-walk after a crash or
// interrupt without re-walking processed accounts.

func WriteBulkCheckpoint(tx kv.RwTx, lastAccKey, trieState []byte) error {
	keyLen := uint32(len(lastAccKey))
	stateLen := uint32(len(trieState))
	buf := make([]byte, 4+keyLen+4+stateLen)
	binary.BigEndian.PutUint32(buf[0:4], keyLen)
	copy(buf[4:4+keyLen], lastAccKey)
	binary.BigEndian.PutUint32(buf[4+keyLen:8+keyLen], stateLen)
	copy(buf[8+keyLen:], trieState)
	return tx.Put(modules.MPTRoot, []byte("bulk_resume"), buf)
}

func ReadBulkCheckpoint(tx kv.Tx) (lastAccKey, trieState []byte, err error) {
	data, err := tx.GetOne(modules.MPTRoot, []byte("bulk_resume"))
	if err != nil || data == nil {
		return nil, nil, err
	}
	if len(data) < 8 {
		return nil, nil, fmt.Errorf("bulk checkpoint header truncated")
	}
	keyLen := binary.BigEndian.Uint32(data[0:4])
	if uint32(len(data)) < 4+keyLen+4 {
		return nil, nil, fmt.Errorf("bulk checkpoint key truncated")
	}
	lastAccKey = make([]byte, keyLen)
	copy(lastAccKey, data[4:4+keyLen])
	stateLen := binary.BigEndian.Uint32(data[4+keyLen : 8+keyLen])
	if uint32(len(data)) < 8+keyLen+stateLen {
		return nil, nil, fmt.Errorf("bulk checkpoint state truncated")
	}
	trieState = make([]byte, stateLen)
	copy(trieState, data[8+keyLen:8+keyLen+stateLen])
	return lastAccKey, trieState, nil
}

func DeleteBulkCheckpoint(tx kv.RwTx) error {
	return tx.Delete(modules.MPTRoot, []byte("bulk_resume"))
}

// --- PatriciaContext implementation ---

// mptContext implements libcommit.PatriciaContext backed by mem/MDBX branch store
// and PlainState account/storage reader.
//
// When `collector` is non-nil (set by the concurrent factory), PutBranch
// writes go to the per-worker collector instead of the shared mem store.
// After the parallel phase the main goroutine drains all collectors and
// replays them into the real mem (see NewConcurrentMPTRootComputer).
// For sequential use, `collector` is nil and PutBranch writes directly
// to mem as before.
type mptContext struct {
	mem       *memBranchStore
	persist   *mdbxBranchStore
	reader    mptStateReader
	collector *etl.Collector // non-nil only in concurrent-worker mode
}

func (c *mptContext) Branch(prefix []byte) ([]byte, kv.Step, error) {
	// Goroutine-safe read from mem (mutex-protected).
	if d, err := c.mem.Get(prefix); err != nil {
		return nil, 0, err
	} else if d != nil {
		return d, 0, nil
	}
	if c.persist != nil {
		data, err := c.persist.Get(prefix)
		return data, 0, err
	}
	return nil, 0, nil
}

func (c *mptContext) PutBranch(prefix []byte, data []byte, prevData []byte) error {
	// Concurrent path: write to per-worker collector. Main thread will
	// drain and merge into mem after ParallelHashSort completes.
	if c.collector != nil {
		return c.collector.Collect(prefix, data)
	}
	// Sequential path: write directly to mem.
	if len(data) == 0 {
		c.mem.Put(prefix, nil)
	} else {
		c.mem.Put(prefix, data)
	}
	return nil
}

func (c *mptContext) Account(plainKey []byte) (*libcommit.Update, error) {
	if c.reader == nil || len(plainKey) < 20 {
		return &libcommit.Update{Flags: libcommit.DeleteUpdate}, nil
	}
	var addr types.Address
	copy(addr[:], plainKey[:20])
	acct, err := c.reader.ReadAccountData(addr)
	if err != nil {
		return nil, err
	}
	if acct == nil {
		return &libcommit.Update{Flags: libcommit.DeleteUpdate}, nil
	}
	u := &libcommit.Update{
		Flags:    libcommit.BalanceUpdate | libcommit.NonceUpdate | libcommit.CodeUpdate,
		Nonce:    acct.Nonce,
		CodeHash: acct.CodeHash,
	}
	u.Balance.Set(&acct.Balance)
	if acct.CodeHash == (types.Hash{}) || acct.CodeHash == empty.CodeHash {
		u.CodeHash = empty.CodeHash
	}
	return u, nil
}

func (c *mptContext) Storage(plainKey []byte) (*libcommit.Update, error) {
	if c.reader == nil || len(plainKey) < 52 {
		return &libcommit.Update{Flags: libcommit.DeleteUpdate}, nil
	}
	var addr types.Address
	copy(addr[:], plainKey[:20])
	var slot types.Hash
	copy(slot[:], plainKey[20:52])
	val, err := c.reader.ReadAccountStorage(addr, slot)
	if err != nil {
		return nil, err
	}
	if len(val) == 0 {
		return &libcommit.Update{Flags: libcommit.DeleteUpdate}, nil
	}
	u := &libcommit.Update{
		Flags:      libcommit.StorageUpdate,
		StorageLen: int8(len(val)),
	}
	copy(u.Storage[:], val)
	return u, nil
}

func (c *mptContext) TxNum() uint64 { return 0 }

// --- MPTRootComputer ---

type MPTRootComputer struct {
	trie    *libcommit.HexPatriciaHashed
	ctx     *mptContext
	mem     *memBranchStore
	persist *mdbxBranchStore
	updates *libcommit.Updates // reused across ComputeRoot calls
	hasher  func([]byte) []byte
}

func NewMPTRootComputer() *MPTRootComputer {
	return newMPTRootComputer(nil)
}

func NewPersistentMPTRootComputer() *MPTRootComputer {
	persist := newMDBXBranchStore(modules.MPTBranch)
	return newMPTRootComputer(persist)
}

func NewHistoricalMPTRootComputer(blockNum uint64) *MPTRootComputer {
	persist := newMDBXBranchStore(modules.MPTBranch)
	persist.historical = true
	persist.blockNum = blockNum
	return newMPTRootComputer(persist)
}

func newMPTRootComputer(persist *mdbxBranchStore) *MPTRootComputer {
	mem := newMemBranchStore()
	ctx := &mptContext{mem: mem, persist: persist}
	m := &MPTRootComputer{
		mem:     mem,
		persist: persist,
		ctx:     ctx,
		trie:    libcommit.NewHexPatriciaHashed(int16(length.Addr), ctx),
	}
	// Reuse a single keccak hasher across calls (closure captures it).
	m.hasher = makeSharedHasher()
	return m
}

// makeSharedHasher returns a hasher closure suitable for libcommit.Updates.
// The closure captures a single keccak state and rehashes; callers that
// need goroutine-local hashers must construct their own via this helper.
//
// It returns the canonical libcommit.KeyToHexNibbleHash: the output is
// byte-identical to the previous closure for account (20-byte) and storage
// (20+32-byte) keys, it is stateless (safe for goroutine-local reuse), and
// libcommit.Updates recognises it and serves the keccak(address) prefix of
// consecutive storage keys of the same account from a single-entry cache.
func makeSharedHasher() func([]byte) []byte {
	return libcommit.KeyToHexNibbleHash
}

func (m *MPTRootComputer) SetStateReader(r mptStateReader) {
	m.ctx.reader = r
}

func (m *MPTRootComputer) SetReadTx(tx kv.Tx) {
	if m.persist != nil {
		m.persist.SetReadTx(tx)
	}
}

func (m *MPTRootComputer) Trie() *libcommit.HexPatriciaHashed {
	return m.trie
}

func (m *MPTRootComputer) BranchCount() int {
	return m.mem.Len()
}

func (m *MPTRootComputer) branchBytes(historical bool, blockNum uint64) int {
	m.mem.mu.RLock()
	defer m.mem.mu.RUnlock()
	total := 0
	for k, v := range m.mem.data {
		keyLen := len(k)
		if historical {
			keyLen = len(historicalMPTBranchKey(blockNum, []byte(k)))
		}
		total += keyLen + len(v)
	}
	return total
}

func (m *MPTRootComputer) ResetTrie() {
	m.trie.Reset()
}

func (m *MPTRootComputer) RootScheme() state.RootScheme {
	return state.RootSchemeEthereumMPT
}

func (m *MPTRootComputer) FlushBranches(tx kv.RwTx) error {
	// Sorted write — see ConcurrentMPTRootComputer.FlushBranches for the
	// rationale (random map-order Put degenerates into one random B-tree
	// page read per entry; sorted order gives sequential page locality).
	keys := make([]string, 0, len(m.mem.data))
	for k := range m.mem.data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := m.mem.data[k]
		if len(v) == 0 {
			if err := tx.Delete(modules.MPTBranch, []byte(k)); err != nil {
				return err
			}
		} else {
			if err := tx.Put(modules.MPTBranch, []byte(k), v); err != nil {
				return err
			}
		}
	}
	// Do NOT clear mem.data — HPH needs branch data for subsequent
	// unfold operations across batch boundaries.
	return nil
}

func (m *MPTRootComputer) FlushHistoricalBranches(tx kv.RwTx, blockNum uint64) error {
	keys := make([]string, 0, len(m.mem.data))
	for k := range m.mem.data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := m.mem.data[k]
		key := historicalMPTBranchKey(blockNum, []byte(k))
		if len(v) == 0 {
			if err := tx.Delete(modules.MPTBranch, key); err != nil {
				return err
			}
			continue
		}
		if err := tx.Put(modules.MPTBranch, key, v); err != nil {
			return err
		}
	}
	return nil
}

func (m *MPTRootComputer) EncodeTrieState() ([]byte, error) {
	return m.trie.EncodeCurrentState(nil)
}

func (m *MPTRootComputer) RestoreTrieState(trieState []byte) error {
	if len(trieState) == 0 {
		return nil
	}
	return m.trie.SetState(trieState)
}

func (m *MPTRootComputer) SaveCheckpoint(tx kv.RwTx, blockNum uint64, root types.Hash) error {
	if ParisHistoryEnabled() {
		totalStart := time.Now()
		// Zeth 会用 parent block 的 stateRoot 校验 eth_getProof；这里从 PlainState
		// 重建完整 Ethereum MPT，保证 RPC header root 和 proof 使用同一棵 trie。
		rebuildStart := time.Now()
		rebuilt, rebuiltRoot, trieState, err := rebuildMPTFromPlainState(tx)
		if err != nil {
			return fmt.Errorf("rebuild historical mpt: %w", err)
		}
		rebuildElapsed := time.Since(rebuildStart)
		branchNodes := rebuilt.BranchCount()
		branchBytes := rebuilt.branchBytes(false, blockNum)
		historicalBranchBytes := rebuilt.branchBytes(true, blockNum)

		persistStart := time.Now()
		if err := rebuilt.FlushBranches(tx); err != nil {
			return fmt.Errorf("flush rebuilt branches: %w", err)
		}
		if err := WriteMPTRoot(tx, rebuiltRoot); err != nil {
			return fmt.Errorf("write root: %w", err)
		}
		if err := WriteMPTTrieState(tx, blockNum, trieState); err != nil {
			return fmt.Errorf("write trie state: %w", err)
		}
		if err := WriteHistoricalMPTRoot(tx, blockNum, rebuiltRoot); err != nil {
			return fmt.Errorf("write historical root: %w", err)
		}
		if err := WriteHistoricalMPTTrieState(tx, blockNum, trieState); err != nil {
			return fmt.Errorf("write historical trie state: %w", err)
		}
		if err := rebuilt.FlushHistoricalBranches(tx, blockNum); err != nil {
			return fmt.Errorf("flush historical branches: %w", err)
		}
		persistElapsed := time.Since(persistStart)

		// 论文实验指标：记录historical MPT从PlainState重建和持久化的成本，字节为key+value的近似口径。
		log.Info("[N42_ZK_METRIC] historical_mpt_rebuild",
			"block", blockNum,
			"root", rebuiltRoot.Hex(),
			"rebuild_ms", float64(rebuildElapsed.Microseconds())/1000.0,
			"persist_ms", float64(persistElapsed.Microseconds())/1000.0,
			"total_ms", float64(time.Since(totalStart).Microseconds())/1000.0,
			"branch_nodes", branchNodes,
			"branch_bytes_est", branchBytes,
			"historical_branch_bytes_est", historicalBranchBytes,
			"trie_state_bytes", len(trieState),
			"history_bytes_est", historicalBranchBytes+len(trieState)+32,
		)
		return nil
	}

	if err := m.FlushBranches(tx); err != nil {
		return fmt.Errorf("flush branches: %w", err)
	}
	if rootBytes, err := m.trie.RootHash(); err == nil && len(rootBytes) >= 32 {
		copy(root[:], rootBytes[:32])
	}
	if err := WriteMPTRoot(tx, root); err != nil {
		return fmt.Errorf("write root: %w", err)
	}
	trieState, err := m.EncodeTrieState()
	if err != nil {
		return fmt.Errorf("encode trie state: %w", err)
	}
	if err := WriteMPTTrieState(tx, blockNum, trieState); err != nil {
		return fmt.Errorf("write trie state: %w", err)
	}
	return nil
}

func rebuildMPTFromPlainState(tx kv.Tx) (*MPTRootComputer, types.Hash, []byte, error) {
	accounts, err := readAllPlainAccounts(tx)
	if err != nil {
		return nil, types.Hash{}, nil, err
	}
	storage, err := readAllPlainStorage(tx)
	if err != nil {
		return nil, types.Hash{}, nil, err
	}

	rebuilt := NewMPTRootComputer()
	rebuilt.SetStateReader(NewPlainStateMPTReader(tx))
	root, err := rebuilt.ComputeRoot(accounts, storage)
	if err != nil {
		return nil, types.Hash{}, nil, err
	}
	trieState, err := rebuilt.EncodeTrieState()
	if err != nil {
		return nil, types.Hash{}, nil, err
	}
	return rebuilt, root, trieState, nil
}

func readAllPlainAccounts(tx kv.Tx) (map[types.Address]*account.StateAccount, error) {
	c, err := tx.Cursor(modules.Account)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	accounts := make(map[types.Address]*account.StateAccount)
	for k, v, err := c.First(); k != nil || err != nil; k, v, err = c.Next() {
		if err != nil {
			return nil, err
		}
		if len(k) != types.AddressLength {
			return nil, fmt.Errorf("invalid Paris account key length %d", len(k))
		}
		var addr types.Address
		copy(addr[:], k)
		acct := account.NewAccount()
		if err := acct.DecodeForStorage(v); err != nil {
			return nil, err
		}
		if acct.CodeHash == (types.Hash{}) {
			acct.CodeHash = empty.CodeHash
		}
		accounts[addr] = &acct
	}
	return accounts, nil
}

func readAllPlainStorage(tx kv.Tx) (map[types.Address]map[types.Hash]*uint256.Int, error) {
	c, err := tx.Cursor(modules.Storage)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	storage := make(map[types.Address]map[types.Hash]*uint256.Int)
	for k, v, err := c.First(); k != nil || err != nil; k, v, err = c.Next() {
		if err != nil {
			return nil, err
		}
		if len(k) != types.AddressLength+types.HashLength || len(v) > 32 {
			return nil, fmt.Errorf("invalid Paris storage row lengths %d/%d", len(k), len(v))
		}
		val := new(uint256.Int)
		if len(v) > 0 {
			val.SetBytes(v)
		}
		if val.IsZero() {
			continue
		}
		var addr types.Address
		var slot types.Hash
		copy(addr[:], k[:types.AddressLength])
		copy(slot[:], k[types.AddressLength:])
		if storage[addr] == nil {
			storage[addr] = make(map[types.Hash]*uint256.Int)
		}
		storage[addr][slot] = val
	}
	return storage, nil
}

// --- ComputeRoot using Erigon's Process() API ---

// ComputeRoot computes the MPT state root from dirty accounts+storage.
// Uses Erigon's HexPatriciaHashed Process() which achieves O(dirty) per call
// via stateHash memoization and PatriciaContext lazy loading.
func (m *MPTRootComputer) ComputeRoot(
	accounts map[types.Address]*account.StateAccount,
	storage map[types.Address]map[types.Hash]*uint256.Int,
) (types.Hash, error) {
	// Build Updates for HPH Process() using ModeUpdate (btree, no ETL alloc).
	// TouchPlainKey with TouchAccount/TouchStorage callbacks that decode
	// the encoded account/storage bytes and set Update fields.
	if m.updates == nil {
		m.updates = libcommit.NewUpdates(libcommit.ModeUpdate, "", m.hasher)
	} else {
		m.updates.Reset()
	}

	for addr, acct := range accounts {
		pk := string(addr.Bytes())
		if acct == nil || isAccountEmpty(acct) {
			m.updates.TouchPlainKey(pk, nil, m.updates.TouchAccount)
			continue
		}
		enc := acct.MarshalV2()
		m.updates.TouchPlainKey(pk, enc, m.updates.TouchAccount)
	}

	for addr, slots := range storage {
		for slot, val := range slots {
			var pk [52]byte
			copy(pk[:20], addr[:])
			copy(pk[20:], slot[:])
			if val == nil || val.IsZero() {
				m.updates.TouchPlainKey(string(pk[:]), nil, m.updates.TouchStorage)
			} else {
				b := val.Bytes32()
				start := 0
				for start < 31 && b[start] == 0 {
					start++
				}
				m.updates.TouchPlainKey(string(pk[:]), b[start:], m.updates.TouchStorage)
			}
		}
	}

	if m.updates.Size() == 0 {
		root, err := m.trie.RootHash()
		if err != nil {
			return types.Hash{}, err
		}
		var h types.Hash
		copy(h[:], root)
		return h, nil
	}

	root, err := m.trie.Process(context.Background(), m.updates, "", nil, libcommit.WarmupConfig{})
	if err != nil {
		return types.Hash{}, err
	}

	var h types.Hash
	copy(h[:], root)
	return h, nil
}

// ParisPlainState enumerates the same small private chain used for the full MPT rebuild.
func ParisPlainState(tx kv.Tx) (map[types.Address]*account.StateAccount, map[types.Address]map[types.Hash]*uint256.Int, error) {
	a, e := readAllPlainAccounts(tx)
	if e != nil {
		return nil, nil, e
	}
	s, e := readAllPlainStorage(tx)
	return a, s, e
}

// PlainRoot is read-only. No unverified state is installed in a live trie.
func PlainRoot(tx kv.Tx) (types.Hash, error) {
	_, root, _, e := rebuildMPTFromPlainState(tx)
	return root, e
}

// Only the dedicated single-chain zkdev executable opts into historical
// rebuilds. Environment variables alone must never alter normal node writes.
var parisHistory atomic.Bool

func EnableParisHistory()       { parisHistory.Store(true) }
func ParisHistoryEnabled() bool { return parisHistory.Load() }
