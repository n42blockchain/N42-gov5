// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.

package snapshotjoin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/holiman/uint256"

	"github.com/n42blockchain/N42/common/account"
	"github.com/n42blockchain/N42/common/block"
	"github.com/n42blockchain/N42/common/hash"
	"github.com/n42blockchain/N42/common/hexutil"
	"github.com/n42blockchain/N42/common/transaction"
	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/crypto"
	"github.com/n42blockchain/N42/internal/consensus/hotstuff"
	"github.com/n42blockchain/N42/lib/kv"
	log "github.com/n42blockchain/N42/lib/log/v3"
	"github.com/n42blockchain/N42/lib/qmdb"
	"github.com/n42blockchain/N42/lib/rlp"
	"github.com/n42blockchain/N42/modules"
	"github.com/n42blockchain/N42/modules/rawdb"
	"github.com/n42blockchain/N42/modules/state/commitment"
	"github.com/n42blockchain/N42/params"
)

// Result is what Import installed.
type Result struct {
	Pivot        uint64
	PivotHash    types.Hash
	Root         types.Hash
	Accounts     uint64
	Slots        uint64
	LiveLeaves   uint64
	AnchorView   uint64
	AnchorNumber uint64
	// FloorQ is CP1's q: the highest view of any verified certificate in
	// the bundle (the anchor QC and every QC embedded in a header above the
	// pivot). The node refuses a vote floor below VAT(q + 1).
	FloorQ  uint64
	Headers int
	// NextBlockStored says the bundle carried next-block.rlp and block P+1
	// is stored (header and body, not canonical, not executed); the node
	// executes it at start (InsertStoredNextBlock).
	NextBlockStored bool
	// Format is the name of the bundle's layout. Ignored names the parts the
	// layout does not know, NotChecked those it knows and Import only read.
	Format     string
	Ignored    []string
	NotChecked []string
}

// Remarks are the lines the operator is shown of an import: what was not
// checked, and when the stored tree was.
func (r *Result) Remarks() []string {
	var lines []string
	if len(r.Ignored) > 0 {
		lines = append(lines, fmt.Sprintf("bundle format %s: ignored and NOT checked: %s", r.Format, strings.Join(r.Ignored, ", ")))
	}
	if len(r.NotChecked) > 0 {
		lines = append(lines, fmt.Sprintf("bundle format %s: NOT checked: %s (block %d was not executed)", r.Format, strings.Join(r.NotChecked, ", "), r.Pivot+1))
	}
	return append(lines, "the stored tree was loaded again before the end of the import: its root and append position are the bundle's")
}

// stateTables are replaced wholesale by an import: the plain state, the
// bytecode and every QMDB table the genesis seeding wrote.
var stateTables = []string{
	modules.Account, modules.Storage, modules.Code,
	modules.QMDBEntries, modules.QMDBTwigs, modules.QMDBMeta, modules.QMDBIndex, modules.QMDBTwigLeaves,
	modules.QMDBDeathStamps, modules.QMDBBlockPos, modules.QMDBKeyVers, modules.QMDBTopBand, modules.QMDBUndoWindow,
	modules.ExecutedResult,
}

// Import installs the bundle in dir into tx, a fresh profile-1 database that
// holds only the genesis of (cfg, genesisHash). Every check runs before the
// caller commits; any error leaves tx to be rolled back:
//
//   - the anchor's QC verifies in the H2-v4 commit domain against the
//     genesis validator set, its headers are a parent-hash chain from the
//     QC's block down through P+1 and P, and a chain starting at block 1
//     extends this genesis;
//   - the header files are the anchor's headers P and P+1, and block P's
//     body matches its header;
//   - the portable snapshot is bound to this chain and genesis, labelled
//     (P, hash(P)), and rebuilds to header(P+1).Root (k = 1);
//   - the JSONL's root line is header(P+1).Root, every row is a live leaf
//     with the same bytes, rows ascend by address, no slot is listed twice,
//     and every live leaf, an empty account's included, is a row;
//   - what the manifest says of the root, the anchor, the tree and the row
//     counts is what the files hold, and qmdb_next_slot is there;
//   - under ManifestFormat2 also: the QC names P+1 itself, both blocks carry
//     nothing a root does not bind, codes.bin holds the codes of the live
//     accounts and no other, and state.jsonl has the strict form (strictRow).
//
// It then writes the plain state and code from the JSONL, the QMDB forest,
// headers max(P-255,1)..P as canonical, block P as the head (head, header,
// committed and applied markers), and P's executed result taken from
// header(P+1) so the deferred check of P+1 passes. When the bundle carries
// next-block.rlp, block P+1 is checked against header(P+1) before any write
// and stored (not canonical, not executed); the node executes it at start
// (InsertStoredNextBlock). Other blocks above P come by range sync. The anchor's
// certificate and its headers above P are kept in one record (storeAnchor).
func Import(tx kv.RwTx, cfg *params.ChainConfig, genesisHash types.Hash, dir string, logger log.Logger) (*Result, error) {
	if logger == nil {
		logger = log.New()
	}
	started := time.Now()
	if err := requireFreshDatabase(tx, genesisHash); err != nil {
		return nil, err
	}
	b, err := ReadBundle(dir, cfg.IsProfile1())
	if err != nil {
		return nil, err
	}
	id, err := IdentityFor(cfg, genesisHash)
	if err != nil {
		return nil, err
	}
	if cfg.StateScheme != string(params.StateCommitmentPresetQMDB) {
		return nil, fmt.Errorf("the chain commits with %q, the bundle carries a QMDB forest", cfg.StateScheme)
	}
	m := b.Manifest
	format2 := m.Format == ManifestFormat2
	if m.ChainID != id.ChainID || !strings.EqualFold(m.GenesisHash, genesisHash.Hex()) {
		return nil, fmt.Errorf("wrong chain: the bundle is for chain %d genesis %s, this datadir is chain %d genesis %s", m.ChainID, m.GenesisHash, id.ChainID, genesisHash.Hex())
	}

	// Headers and the anchor.
	pivotHdr, err := decodeHeader(b.Header, FileHeader)
	if err != nil {
		return nil, err
	}
	nextHdr, err := decodeHeader(b.NextHeader, FileNextHeader)
	if err != nil {
		return nil, err
	}
	pivot, pivotHash := pivotHdr.Number.Uint64(), pivotHdr.Hash()
	if pivot == 0 {
		return nil, errors.New("the pivot is the genesis block; nothing to import")
	}
	if m.PivotNumber != pivot || !strings.EqualFold(m.PivotHash, pivotHash.Hex()) {
		return nil, fmt.Errorf("manifest pivot %d %s is not %s's block %d %s", m.PivotNumber, m.PivotHash, FileHeader, pivot, pivotHash.Hex())
	}
	anchor, err := DecodeAnchor(b.Anchor)
	if err != nil {
		return nil, err
	}
	aPivot, aPost, err := id.VerifyAnchor(anchor, pivot, 1)
	if err != nil {
		return nil, err
	}
	if aPivot.Hash() != pivotHash {
		return nil, fmt.Errorf("%s is block %d %x, the certified chain has %x there", FileHeader, pivot, pivotHash, aPivot.Hash())
	}
	if nextHdr.Hash() != aPost.Hash() {
		return nil, fmt.Errorf("%s is %x, the certified chain has block %d %x", FileNextHeader, nextHdr.Hash(), pivot+1, aPost.Hash())
	}
	if !cfg.IsDeferredExecution(nextHdr.Time) {
		return nil, fmt.Errorf("block %d is not under deferred execution; the k = 1 label does not apply", pivot+1)
	}
	if a := anchor.Headers[0].Number.Uint64(); format2 && a != pivot+1 {
		return nil, fmt.Errorf("%s names block %d, %s wants block %d", FileAnchor, a, ManifestFormat2, pivot+1)
	}
	root := nextHdr.Root
	for _, h := range anchor.Headers {
		if h.Difficulty != nil && !h.Difficulty.IsZero() {
			return nil, fmt.Errorf("block %d has difficulty %s; profile 1 requires 0", h.Number.Uint64(), h.Difficulty)
		}
	}

	if err := checkManifestHeaders(m, anchor, root); err != nil {
		return nil, err
	}

	// Block P.
	blk := new(block.Block)
	if err := rlp.DecodeBytes(b.Block, blk); err != nil {
		return nil, fmt.Errorf("%s: %w", FileBlock, err)
	}
	if blk.Hash() != pivotHash {
		return nil, fmt.Errorf("%s is block %x, the pivot is %x", FileBlock, blk.Hash(), pivotHash)
	}
	if got := hash.DeriveShaErigon(transaction.EthTransactions(blk.Transactions())); got != pivotHdr.TxHash {
		return nil, fmt.Errorf("%s: transactions root %x, header %x", FileBlock, got, pivotHdr.TxHash)
	}
	if body, ok := blk.Body().(*block.Body); ok && pivotHdr.WithdrawalsHash != nil {
		if got := hash.DeriveSha(block.Rewards(body.Rewards)); got != *pivotHdr.WithdrawalsHash {
			return nil, fmt.Errorf("%s: rewards root %x, header withdrawalsRoot %x", FileBlock, got, *pivotHdr.WithdrawalsHash)
		}
	}

	if format2 {
		if err := checkBlock(cfg, blk, pivotHdr, FileBlock, FileHeader); err != nil {
			return nil, err
		}
	}

	// Block P+1, when the bundle carries it: bound to header(P+1) before
	// anything is written.
	var nextBlk *block.Block
	if b.NextBlock != nil {
		if nextBlk, err = DecodeNextBlock(cfg, b.NextBlock, nextHdr); err != nil {
			return nil, err
		}
	}

	// The forest.
	if err := checkPortableFormat(cfg, b.QMDB); err != nil {
		return nil, fmt.Errorf("%s: %w", FileQMDB, err)
	}
	tree, verification, err := qmdb.ImportPortableSnapshot(b.QMDB, id.ChainID, qmdb.Hash(genesisHash))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", FileQMDB, err)
	}
	md := verification.Metadata
	if md.BlockNumber != pivot || md.BlockHash != qmdb.Hash(pivotHash) {
		return nil, fmt.Errorf("%s is labelled block %d %x, the pivot is %d %x", FileQMDB, md.BlockNumber, md.BlockHash, pivot, pivotHash)
	}
	if tree.Root() != qmdb.Hash(root) {
		return nil, fmt.Errorf("%s rebuilds to root %x, header(%d).Root is %x (state after block %d)", FileQMDB, tree.Root(), pivot+1, root, pivot)
	}
	if err := checkNextSlot(m, tree); err != nil {
		return nil, err
	}
	if err := m.compare("qmdb_live_leaves", m.LiveLeaves, uint64(tree.LiveCount())); err != nil {
		return nil, err
	}

	if format2 {
		if err := checkCodes(b.Codes, tree); err != nil {
			return nil, err
		}
	}

	// Replace the genesis state.
	for _, table := range stateTables {
		if err := tx.ClearBucket(table); err != nil {
			return nil, fmt.Errorf("clear %s: %w", table, err)
		}
	}

	// The JSONL: checked row by row against the forest and written.
	rows, err := importState(tx, tree, root, dir, m)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(m.compare("accounts", m.Accounts, rows.accounts), m.compare("storage_slots", m.StorageSlots, rows.slots)); err != nil {
		return nil, err
	}
	if format2 {
		if err := errors.Join(
			m.compare("empty_accounts", m.EmptyAccounts, rows.empty),
			m.compare("empty_accounts_with_storage", m.EmptyWithStorage, rows.emptyWithStorage),
			m.compare("retained_empty", m.RetainedEmpty, rows.retainedEmpty),
		); err != nil {
			return nil, err
		}
	}

	// The forest, persisted as the node reloads it.
	tree.SetLeafStore(qmdb.LeafStoreFromGetter(tx))
	if _, _, err := tree.FlushTo(tx, 0); err != nil {
		return nil, fmt.Errorf("persist the QMDB forest: %w", err)
	}
	tree.CommitFlush()
	reload := commitment.NewQMDBRootComputer()
	reload.SetCold(tx)
	if err := reload.LoadFrom(tx); err != nil {
		return nil, fmt.Errorf("reload the persisted QMDB forest: %w", err)
	}
	if got := reload.Root(); got != root {
		return nil, fmt.Errorf("the persisted QMDB forest reloads to %x, want %x", got, root)
	}
	if got := reload.Tree().NextSlot(); got != md.NextSlot {
		return nil, fmt.Errorf("the persisted QMDB forest reloads with append position %d, want %d", got, md.NextSlot)
	}
	if err := reload.Tree().VerifyPersistedValues(tx); err != nil {
		return nil, fmt.Errorf("the persisted QMDB forest: %w", err)
	}
	reload.SetCold(nil)

	// The chain: headers low..P canonical, block P the head.
	zero := uint256.NewInt(0)
	written := 0
	for _, h := range anchor.Headers {
		n := h.Number.Uint64()
		if n > pivot {
			continue
		}
		rawdb.WriteHeader(tx, h)
		if err := rawdb.WriteCanonicalHash(tx, h.Hash(), n); err != nil {
			return nil, err
		}
		if err := rawdb.WriteTd(tx, h.Hash(), n, zero); err != nil {
			return nil, err
		}
		written++
	}
	if err := rawdb.WriteBlock(tx, blk); err != nil {
		return nil, fmt.Errorf("write block %d: %w", pivot, err)
	}
	// Block P+1 is stored only: no canonical hash, no td, no head or
	// applied marker. A canonical P+1 would read as known to InsertChain
	// and never execute, and RPC would serve it by number unexecuted.
	if nextBlk != nil {
		if err := rawdb.WriteBlock(tx, nextBlk); err != nil {
			return nil, fmt.Errorf("write block %d: %w", pivot+1, err)
		}
	}
	rawdb.WriteHeadBlockHash(tx, pivotHash)
	if err := rawdb.WriteHeadHeaderHash(tx, pivotHash); err != nil {
		return nil, err
	}
	if err := rawdb.WriteHotStuffCommittedHead(tx, pivotHash); err != nil {
		return nil, err
	}
	if err := rawdb.WriteQMDBApplied(tx, pivot, pivotHash); err != nil {
		return nil, err
	}
	// CP1 section 7: what history this node holds, for n42_lowestAvailableBlock.
	if err := rawdb.WriteSnapshotPivot(tx, pivot, nextHdr.Hash()); err != nil {
		return nil, err
	}
	// SYNC §5.3.1: the executed result of P is what header(P+1) carries.
	rh := rawdb.EmptyRequestsHash
	if nextHdr.RequestsHash != nil {
		rh = *nextHdr.RequestsHash
	}
	if err := rawdb.WriteExecutedResult(tx, pivotHash, rawdb.ExecutedResult{
		Root: nextHdr.Root, ReceiptHash: nextHdr.ReceiptHash, Bloom: nextHdr.Bloom, GasUsed: nextHdr.GasUsed, RequestsHash: rh,
	}); err != nil {
		return nil, err
	}
	// CP1 section 6: q, the bound under the node's first vote floor.
	q := BundleFloorView(id, anchor, pivot)
	if err := hotstuff.WriteCP1AnchorView(tx, q); err != nil {
		return nil, fmt.Errorf("record the CP1 anchor view: %w", err)
	}
	if err := storeAnchor(tx, anchor, pivot); err != nil {
		return nil, fmt.Errorf("store the anchor certificate: %w", err)
	}
	res := &Result{
		FloorQ: q,
		Pivot:  pivot, PivotHash: pivotHash, Root: root, Accounts: rows.accounts, Slots: rows.slots,
		LiveLeaves: uint64(tree.LiveCount()), AnchorView: anchor.QC.View, AnchorNumber: anchor.Headers[0].Number.Uint64(), Headers: written,
		NextBlockStored: nextBlk != nil, Format: m.Format, Ignored: b.Ignored,
	}
	if format2 {
		res.NotChecked = []string{"next_state_root"}
	}
	logger.Info("snapshot bundle verified and installed", "pivot", pivot, "hash", pivotHash, "postStateRoot", root,
		"format", m.Format, "accounts", rows.accounts, "storageSlots", rows.slots, "liveLeaves", res.LiveLeaves, "anchorView", res.AnchorView,
		"anchorBlock", res.AnchorNumber, "floorQ", q, "minVoteFloor", uint64(hotstuff.CP1MinFloor(q, hotstuff.EnterRuleForChain(cfg))), "headers", written, "nextBlockStored", res.NextBlockStored, "elapsed", time.Since(started).Round(time.Millisecond))
	return res, nil
}

// BundleFloorView is CP1's q: the highest view of any verified certificate
// in the bundle -- the anchor's commit QC (already verified) and every
// commit QC embedded in a header above the pivot that verifies against the
// genesis set. A QC that does not verify adds nothing.
func BundleFloorView(id *Identity, a *Anchor, pivot uint64) uint64 {
	q := a.QC.View
	for _, h := range a.Headers {
		if h.Number == nil || h.Number.Uint64() <= pivot {
			continue
		}
		qc, err := hotstuff.ExtractHeaderQC(h.Extra)
		if err != nil || qc == nil || qc.View <= q {
			continue
		}
		if id.VerifyQC(qc) == nil {
			q = qc.View
		}
	}
	return q
}

// requireFreshDatabase refuses a database that holds anything beyond the
// genesis of genesisHash: a block above genesis, a chain head other than the
// genesis, or an applied QMDB marker above block 0. Nothing is written
// before this check.
func requireFreshDatabase(tx kv.Getter, genesisHash types.Hash) error {
	if g, err := rawdb.ReadCanonicalHash(tx, 0); err != nil {
		return err
	} else if g != genesisHash {
		return fmt.Errorf("the datadir has no genesis %x to install over (canonical block 0 is %x)", genesisHash, g)
	}
	if h, err := rawdb.ReadCanonicalHash(tx, 1); err != nil {
		return err
	} else if h != (types.Hash{}) {
		return fmt.Errorf("the datadir is not empty: it already holds block 1 (%x); a snapshot install needs a fresh datadir", h)
	}
	if h := rawdb.ReadHeadBlockHash(tx); h != (types.Hash{}) && h != genesisHash {
		return fmt.Errorf("the datadir is not empty: its head block is %x, not the genesis", h)
	}
	if n, _, ok, err := rawdb.ReadQMDBApplied(tx); err != nil {
		return err
	} else if ok && n != 0 {
		return fmt.Errorf("the datadir is not empty: QMDB is applied at block %d", n)
	}
	return nil
}

// checkManifestHeaders compares the manifest's statements about the root and the
// anchor with the verified headers and certificate.
func checkManifestHeaders(m *Manifest, a *Anchor, root types.Hash) error {
	return errors.Join(
		m.compareHash("post_state_root", m.PostStateRoot, root),
		m.compare("deferred_depth", m.DeferredDepth, 1),
		m.compare("anchor_qc_view", m.AnchorQCView, a.QC.View),
		m.compare("anchor_block_number", m.AnchorNumber, a.Headers[0].Number.Uint64()),
		m.compareHash("anchor_block_hash", m.AnchorHash, a.QC.BlockHash),
		m.compare("anchor_lowest_header", m.AnchorLow, a.Headers[len(a.Headers)-1].Number.Uint64()),
	)
}

func decodeHeader(data []byte, name string) (*block.Header, error) {
	// Raw canonical RLP only (CP1): a hex text file is refused.
	if text := bytes.TrimSpace(data); bytes.HasPrefix(text, []byte("0x")) || bytes.HasPrefix(text, []byte("0X")) {
		return nil, fmt.Errorf("%s: hex-encoded header; the bundle carries raw canonical RLP only", name)
	}
	h := new(block.Header)
	if err := rlp.DecodeBytes(data, h); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if enc, err := rlp.EncodeToBytes(h); err != nil || !bytes.Equal(enc, data) {
		return nil, fmt.Errorf("%s: not canonical RLP (it does not re-encode to the same bytes)", name)
	}
	if h.Number == nil || !h.Number.IsUint64() {
		return nil, fmt.Errorf("%s: header without a number", name)
	}
	return h, nil
}

// jsonRow is one JSONL account line as reth's init-state reads it.
type jsonRow struct {
	Address types.Address   `json:"address"`
	Balance json.RawMessage `json:"balance"`
	Nonce   json.RawMessage `json:"nonce"`
	Code    hexutil.Bytes   `json:"code"`
	Storage rowStorage      `json:"storage"`
}

// rowStorage is a row's storage by decoded slot. A slot listed twice, also in
// two spellings or in two "storage" objects, is refused: each copy would count
// as a matched leaf and pay for a missing row in the coverage rule.
type rowStorage map[types.Hash]types.Hash

func (s *rowStorage) UnmarshalJSON(data []byte) error { return s.read(data, false) }

// read reads a "storage" object. strict wants every value in the form of a key,
// and none of zero: a zero slot is no leaf.
func (s *rowStorage) read(data []byte, strict bool) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	open, err := dec.Token()
	if err != nil {
		return err
	}
	if open == nil && !strict {
		return nil // null: no storage
	}
	if open != json.Delim('{') {
		return errors.New("storage is not an object")
	}
	if *s == nil {
		*s = rowStorage{}
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return err
		}
		key := k.(string) // an object key is always a string
		slot, err := parseSlotKey(key)
		if err != nil {
			return fmt.Errorf("storage key %q: %w", key, err)
		}
		v, err := dec.Token()
		if err != nil {
			return err
		}
		text, ok := v.(string)
		if !ok {
			return fmt.Errorf("storage value of slot %s is not a string", slot.Hex())
		}
		parse := parseHash32
		if strict {
			parse = parseSlotKey
		}
		value, err := parse(text)
		if err != nil {
			return fmt.Errorf("storage value %q: %w", text, err)
		}
		if strict && value == (types.Hash{}) {
			return fmt.Errorf("storage slot %s has the value zero", slot.Hex())
		}
		if _, dup := (*s)[slot]; dup {
			return fmt.Errorf("storage slot %s is listed twice", slot.Hex())
		}
		(*s)[slot] = value
	}
	return nil
}

// strictRow reads an account line of ManifestFormat2: only the keys of jsonRow,
// none twice, "address" there, and every value a string in the exporters' form
// ("storage" an object). A missing balance or nonce is 0.
func strictRow(line []byte) (*jsonRow, error) {
	row := new(jsonRow)
	hasAddress := false
	err := objectFields(line, func(name string, value json.RawMessage) error {
		if name == "storage" {
			return row.Storage.read(value, true)
		}
		var text *string
		if err := json.Unmarshal(value, &text); err != nil || text == nil {
			return fmt.Errorf("%s is not a string", name)
		}
		switch name {
		case "address":
			raw, err := hexutil.Decode(*text)
			if err != nil || len(raw) != types.AddressLength || (*text)[1] != 'x' {
				return fmt.Errorf("address %q is not 0x and 40 hex digits", *text)
			}
			row.Address, hasAddress = types.BytesToAddress(raw), true
		case "balance", "nonce":
			if len(*text) < 3 || (*text)[:2] != "0x" {
				return fmt.Errorf("%s %q is not a hex quantity", name, *text)
			}
			if name == "nonce" {
				row.Nonce = value
			} else {
				row.Balance = value
			}
		case "code":
			raw, err := hexutil.Decode(*text)
			if err != nil || (*text)[1] != 'x' {
				return errors.New("code is not 0x and hex digits, two a byte")
			}
			row.Code = raw
		default:
			return fmt.Errorf("unknown key %q", name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !hasAddress {
		return nil, errors.New("no address")
	}
	return row, nil
}

// strictRoot reads the first line of ManifestFormat2: {"root": R} and no other
// key.
func strictRoot(line []byte) (types.Hash, error) {
	var root *types.Hash
	err := objectFields(line, func(name string, value json.RawMessage) error {
		var text string
		if err := json.Unmarshal(value, &text); err != nil || name != "root" {
			return fmt.Errorf("unexpected key or value %q", name)
		}
		h, err := parseSlotKey(text)
		root = &h
		return err
	})
	if err == nil && root == nil {
		err = errors.New("no root")
	}
	if err != nil {
		return types.Hash{}, err
	}
	return *root, nil
}

// strictLines is bufio.ScanLines that wants a newline at the end of the last
// line and keeps every other byte.
func strictLines(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return 0, nil, errors.New("the last line has no newline")
	}
	return 0, nil, nil
}

// maxStateLine is the longest line of state.jsonl, without its newline: an
// account with all its storage is one line. The exporter refuses a longer one.
const maxStateLine = 64 << 20

// stateRows are the counts of the account lines of state.jsonl.
type stateRows struct {
	accounts, slots uint64
	// empty are the rows of accounts without nonce, balance and code,
	// emptyWithStorage those of them with a slot; retainedEmpty are the live
	// leaves of such accounts that have no row.
	empty, emptyWithStorage, retainedEmpty uint64
}

// parseSlotKey reads a storage key: 0x and exactly 64 hex digits, the form
// every exporter writes.
func parseSlotKey(s string) (types.Hash, error) {
	if len(s) != 2+2*types.HashLength || s[:2] != "0x" {
		return types.Hash{}, errors.New("not 0x and 64 hex digits")
	}
	return parseHash32(s)
}

// importState streams the JSONL: every row authenticated by tree and written
// as plain state, then the coverage rule. It checks the file against the
// manifest digest at the end.
func importState(tx kv.RwTx, tree *qmdb.Tree, root types.Hash, dir string, m *Manifest) (rows stateRows, err error) {
	f, err := os.Open(filepath.Join(dir, FileState))
	if err != nil {
		return rows, fmt.Errorf("bundle file: %w", err)
	}
	defer f.Close()
	digest := newSHA256Reader(f)
	scanner := bufio.NewScanner(digest)
	scanner.Buffer(make([]byte, 1<<20), maxStateLine+1)
	strict := m.Format == ManifestFormat2
	if strict {
		scanner.Split(strictLines)
	}
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return rows, fmt.Errorf("%s: %w", FileState, err)
		}
		return rows, fmt.Errorf("%s is empty", FileState)
	}
	var first struct {
		Root *types.Hash `json:"root"`
	}
	if strict {
		r, err := strictRoot(scanner.Bytes())
		if err != nil {
			return rows, fmt.Errorf("%s: the first line must be {\"root\": ...}: %w", FileState, err)
		}
		first.Root = &r
	} else if err := json.Unmarshal(scanner.Bytes(), &first); err != nil || first.Root == nil {
		return rows, fmt.Errorf("%s: the first line must be {\"root\": ...}", FileState)
	}
	if *first.Root != root {
		return rows, fmt.Errorf("%s root line %x is not header(P+1).Root %x", FileState, *first.Root, root)
	}
	var (
		matched uint64
		last    *types.Address
		line    = 1
	)
	for scanner.Scan() {
		line++
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			if strict {
				return rows, fmt.Errorf("%s line %d is empty", FileState, line)
			}
			continue
		}
		row := new(jsonRow)
		if strict {
			if row, err = strictRow(raw); err != nil {
				return rows, fmt.Errorf("%s line %d: %w", FileState, line, err)
			}
		} else {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(row); err != nil {
				return rows, fmt.Errorf("%s line %d: %w", FileState, line, err)
			}
		}
		if last != nil && bytes.Compare(last[:], row.Address[:]) >= 0 {
			return rows, fmt.Errorf("%s line %d: address %s is not above %s (rows must ascend strictly)", FileState, line, row.Address, *last)
		}
		addr := row.Address
		last = &addr
		balance, err := parseQuantity(row.Balance)
		if err != nil {
			return rows, fmt.Errorf("%s line %d: balance: %w", FileState, line, err)
		}
		nonce, err := parseQuantity(row.Nonce)
		if err != nil || !nonce.IsUint64() {
			return rows, fmt.Errorf("%s line %d: nonce: %v", FileState, line, err)
		}
		acct := account.NewAccount()
		acct.Nonce = nonce.Uint64()
		acct.Balance = *balance
		if len(row.Code) > 0 {
			acct.CodeHash = crypto.Keccak256Hash(row.Code)
		}
		leaf := commitment.EncodeAccountValue(&acct)
		if err := VerifyExportValue(tree, qmdb.Hash(commitment.AccountKeyHash(addr)), leaf); err != nil {
			return rows, fmt.Errorf("%s line %d: account %s is not authenticated by the QMDB root: it is not a live leaf with these bytes", FileState, line, addr)
		}
		matched++
		if bytes.Equal(leaf, emptyAccountLeaf) {
			rows.empty++
			if len(row.Storage) > 0 {
				rows.emptyWithStorage++
			}
		}
		if err := tx.Put(modules.Account, addr[:], leaf); err != nil {
			return rows, err
		}
		if len(row.Code) > 0 {
			if err := tx.Put(modules.Code, acct.CodeHash[:], row.Code); err != nil {
				return rows, err
			}
		}
		for slot, value := range row.Storage {
			key := qmdb.Hash(commitment.StorageKeyHash(addr, slot))
			if value == (types.Hash{}) {
				// A zero slot is no leaf (D5); reth's dump may still list it.
				if _, ok, err := tree.GetChecked(key); err != nil || ok {
					return rows, fmt.Errorf("%s line %d: storage %s %s is zero in the dump but live in the QMDB tree", FileState, line, addr, slot)
				}
				continue
			}
			if err := VerifyExportValue(tree, key, value[:]); err != nil {
				return rows, fmt.Errorf("%s line %d: storage %s %s is not authenticated by the QMDB root", FileState, line, addr, slot)
			}
			matched++
			rows.slots++
			trimmed := new(uint256.Int).SetBytes(value[:]).Bytes()
			if err := tx.Put(modules.Storage, modules.PlainGenerateCompositeStorageKey(addr.Bytes(), slot.Bytes()), trimmed); err != nil {
				return rows, err
			}
		}
		rows.accounts++
	}
	if err := scanner.Err(); err != nil {
		return rows, fmt.Errorf("%s: %w", FileState, err)
	}
	if want, ok := m.Files[FileState]; !ok || digest.hex() != want {
		return rows, fmt.Errorf("bundle file %s: sha256 %s, manifest %s (damaged copy)", FileState, digest.hex(), want)
	}
	var emptyLeaves uint64
	if err := tree.WalkLive(func(_ uint64, _ qmdb.Hash, value []byte) error {
		if bytes.Equal(value, emptyAccountLeaf) {
			emptyLeaves++
		}
		return nil
	}); err != nil {
		return rows, fmt.Errorf("count the empty-account leaves: %w", err)
	}
	if err := checkCoverage(uint64(tree.LiveCount()), emptyLeaves, matched, rows.empty); err != nil {
		return rows, fmt.Errorf("%s does not cover the QMDB tree: %w", FileState, err)
	}
	// The root cannot show whether the source had a row for an empty leaf,
	// and a missing row changes execution when the account is touched. No
	// profile-1 block leaves such a leaf without a row (n42-rs refuses too).
	rows.retainedEmpty = emptyLeaves - rows.empty
	if rows.retainedEmpty != 0 {
		return rows, fmt.Errorf("%d of %d empty-account leaves have no row in %s: the bundle must not be used, export it again from a checked source", rows.retainedEmpty, emptyLeaves, FileState)
	}
	return rows, nil
}

// parseQuantity reads a JSON quantity: a "0x" hex string, a decimal string
// or a JSON number.
func parseQuantity(raw json.RawMessage) (*uint256.Int, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return uint256.NewInt(0), nil
	}
	text := string(raw)
	if s, err := strconv.Unquote(text); err == nil {
		text = s
	}
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "0x") || strings.HasPrefix(text, "0X") {
		return uint256.FromHex(normalizeHex(text))
	}
	return uint256.FromDecimal(text)
}

// normalizeHex strips leading zeros (uint256.FromHex refuses them).
func normalizeHex(s string) string {
	digits := strings.TrimLeft(s[2:], "0")
	if digits == "" {
		digits = "0"
	}
	return "0x" + digits
}

func parseHash32(s string) (types.Hash, error) {
	raw, err := hexutil.Decode(s)
	if err != nil {
		return types.Hash{}, err
	}
	if len(raw) > 32 {
		return types.Hash{}, fmt.Errorf("%d bytes", len(raw))
	}
	return types.BytesToHash(raw), nil
}

// checkPortableFormat refuses, on profile 1, a portable snapshot that is not
// the v2 tombstone layout (CP1).
func checkPortableFormat(cfg *params.ChainConfig, encoded []byte) error {
	if !cfg.IsProfile1() {
		return nil
	}
	f, ok := qmdb.DetectPortableFormat(encoded)
	if !ok {
		return errors.New("not a QMDB portable snapshot (unknown magic)")
	}
	if f != qmdb.PortableFormatTombstone {
		return fmt.Errorf("portable snapshot format is %s (version byte %d); profile 1 requires the tombstone layout (version byte %d)", f, byte(f), byte(qmdb.PortableFormatTombstone))
	}
	return nil
}

// checkNextSlot requires the manifest's append position and compares it with
// the one of the tree the records build. The root binds it only up to the
// padding of the last twig.
func checkNextSlot(m *Manifest, tree *qmdb.Tree) error {
	const field = "qmdb_next_slot"
	if !m.has(field) {
		return fmt.Errorf("%s: %s is missing; %s has %d", FileManifest, field, FileQMDB, tree.NextSlot())
	}
	return m.compare(field, m.NextSlot, tree.NextSlot())
}
