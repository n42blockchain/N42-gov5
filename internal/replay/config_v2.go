// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// ConfigV2 struct tuning the replay-v2 engine. Holds source and target
// DB paths, block range, BatchSize, commitment tree flags (EnableJMT,
// EnableLtHash, TreeType), gap-filling thresholds, EraE export
// options, MPT verification toggle and structured log destinations.

package replay

import (
	"crypto/ecdsa"

	"github.com/n42blockchain/N42/common/types"
	"github.com/n42blockchain/N42/conf"
	blscommon "github.com/n42blockchain/N42/crypto/bls/common"
	"github.com/n42blockchain/N42/params"
)

// ConfigV2 configures the replay-v2 engine.
type ConfigV2 struct {
	SourcePath  string
	TargetPath  string
	ChainConfig *params.ChainConfig
	ChainName   string // chain name for GenesisByChainName (genesis alloc + consensus + state scheme); empty = mainnet_v2
	FromBlock   uint64
	ToBlock     uint64
	BatchSize   int

	EnableJMT    bool
	EnableLtHash bool
	DisableGC    bool
	TreeType     string // "jmt" or "bmt"

	// QMDBUndoWindow (qmdb tree only): per-block undo records are kept for the
	// last N blocks so eth_getProof can serve membership proofs at recent
	// heights (the QMDB root is history-dependent — see lib/qmdb/undo.go).
	// 0 disables recording.
	QMDBUndoWindow int

	// QMDBHistory (qmdb tree only): journal the FULL-history layer (per-slot
	// death stamps, per-key versions, per-block cursor, top band) so
	// ProofAtHeight can serve membership proofs at ANY height. Forces archival
	// entry-row retention. See lib/qmdb/history.go.
	QMDBHistory bool

	// VerifyPlainQMDB (qmdb tree only): at the end of the run, check the
	// target's plain state against the QMDB tree with the snapshot
	// exporter's authentication (snapshotjoin.VerifyPlainQMDB) and fail the
	// run on any mismatch. The replay-v2 command turns it on for
	// --p1-genesis runs unless --verify-plain-qmdb says otherwise.
	VerifyPlainQMDB bool

	FillGaps     bool
	GapPeriod    uint64
	GapTolerance uint64
	GapMaxBlocks uint64 // cap on synthetic empty blocks per gap (0 = unlimited); guards OOM on a huge gap (startup/outage)
	VirtualTd    bool   // skip all-zero TD rows; ReadTd synthesizes 0 for known headers (marker in DatabaseInfo)

	ExportEraE      bool
	EraESegmentSize uint64
	SnapshotAtEnd   bool

	SkipAddresses map[types.Address]bool

	VerifyMPT bool // per-block: rebuild MPT from PlainState and verify root

	// AutoTopup (diagnostic): when a tx fails with "insufficient funds", credit
	// the sender the exact deficit (want-have) and retry, so the tx executes
	// instead of being skipped (no nonce cascade). The cumulative credit per
	// sender is the MINIMUM genesis balance that address needs for the chain to
	// replay cleanly under this fork schedule. Written to TopupDumpFile.
	AutoTopup     bool
	TopupDumpFile string

	LogFile     string // structured log output file (empty = stderr only)
	StatsFile   string // stats JSON output file (updated every batch)
	LeafJournal string // leaf change journal file (empty = disabled)
	ProgressFn  func(current, total uint64, bps float64)

	// BLS re-seal simulation (mobile-voter consensus). When BLSReseal is true,
	// each block's consensus proof is a CommitteeSize-member BLS aggregate QC
	// sampled from a PoolSize mobile-voter pool that ramps from one committee at
	// genesis up to PoolSize over RampBlocks blocks. The QC is written to the
	// ConsensusEvidence MDBX table and committed into the header via
	// ParentBeaconRoot (Blake3 of the parent evidence), which is also fed to the
	// EVM through the EIP-4788 beacon-roots contract.
	BLSReseal        bool
	BLSSeed          [32]byte
	BLSPoolSize      int
	BLSCommitteeSize int
	BLSRampBlocks    uint64

	// Profile1Genesis, when set, re-derives every replayed block to the mixed
	// production standard, profile 1 (profile1.go): the target genesis and
	// chain config come from it (n42Profile 1), the committee evidence from
	// its hotstuff.committeePool, and Profile1Keys are the BLS secret keys of
	// its hotstuff.validators in list order (header seals and CommitQCs).
	Profile1Genesis *conf.Genesis
	Profile1Keys    []blscommon.SecretKey
	// Profile1SourceRewards credits each source block's body rewards
	// (historic APoS rewards) in its profile-1 block and lists them in the
	// body, after the dev block reward. Off: they are dropped.
	Profile1SourceRewards bool
	// Profile1TxRules, when set, is the chain config the source
	// transactions execute under instead of the profile-1 config
	// (diagnostic: measures which outcome changes the profile-1 fork rules
	// cause). Headers, system calls and rewards stay profile 1.
	Profile1TxRules *params.ChainConfig
	// Profile1RepairOut, when set, runs a genesis alloc repair pass
	// (engine_v2_p1repair.go): fixable failures are repaired by a state
	// injection before the transaction and the summed credits are written
	// to this file as an alloc delta for replay-p1-genesis --extra-alloc.
	Profile1RepairOut string
	// Profile1PreludeDeltas and Profile1PreludeKey, when the key is set, put
	// prelude blocks between the genesis and the first source block
	// (engine_v2_p1prelude.go): signed transfers from the funder key credit
	// every delta address with its summed delta. The key is secret.
	Profile1PreludeDeltas []*P1AllocDelta
	Profile1PreludeKey    *ecdsa.PrivateKey
	// Profile1PreludeInline pays them at the start of the earliest source
	// blocks with room instead; prelude blocks take only what would come
	// too late there.
	Profile1PreludeInline bool
	// Profile1Extend extends a reserve-mode target past its funded source
	// head (engine_v2_p1extend.go): extension blocks after the head pay the
	// source rewards of the new range and Profile1ExtendCredits (repair
	// credits of the range, from a probe run) from the prelude funder
	// (Profile1PreludeKey), then the range replays unchanged.
	Profile1Extend        bool
	Profile1ExtendCredits []*P1AllocDelta
	// Profile1ProbeOut is where an extension probe (Profile1Extend with
	// Profile1RepairOut, on a copy of the target) writes its result once
	// its range is replayed (P1ProbeResult). Profile1ExtendProbe is the
	// result an append (Profile1Extend without Profile1RepairOut) must
	// match: same range, source, rules, credit set and transfers, no new
	// credits; the append's head must reach the probe's head hash.
	Profile1ProbeOut    string
	Profile1ExtendProbe *P1ProbeResult
	// Profile1TailBundle, when set, writes the snapshot bundle of the
	// replayed head H into this directory once the run has committed its
	// range (engine_v2_p1tail.go): one empty tail block H+1 is appended and
	// committed so that header(H+1) and its CommitQC anchor the bundle. The
	// target's head becomes H+1.
	Profile1TailBundle string

	// WriteBlockWitness writes each block's execution witness (state-read
	// stream) to the BlockWitness table. Off by default: the table is about
	// half of a replayed target and only the archive tools (n42-ancient,
	// n42-ancient-seal) read it.
	WriteBlockWitness bool
}

// DefaultConfigV2 returns a ConfigV2 with sensible defaults.
func DefaultConfigV2() ConfigV2 {
	return ConfigV2{
		BatchSize:       10000,
		EnableJMT:       true,
		EnableLtHash:    true,
		DisableGC:       true,
		TreeType:        "mpt",
		QMDBUndoWindow:  64,
		FillGaps:        true,
		GapPeriod:       8,
		GapTolerance:    15,
		GapMaxBlocks:    10000, // bound a single gap's fill so a multi-day outage/startup gap cannot OOM one batch
		EraESegmentSize: 8192,
		SnapshotAtEnd:   true,
		SkipAddresses:   DefaultSkipAddresses,
	}
}
