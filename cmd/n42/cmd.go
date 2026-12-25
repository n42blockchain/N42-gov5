// Copyright 2022-2026 The N42 Authors
// This file is part of the N42 library.
//
// The N42 library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The N42 library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the N42 library. If not, see <http://www.gnu.org/licenses/>.
//
// Shared CLI command registry and network flag definitions.
// Declares the rootCmd slice that every subcommand file appends to
// in its init(), plus the common network / bootstrap / static-peer
// urfave/cli flag groups (privateKey, listenAddress, bootstraps,
// p2pStaticPeers, p2pBootstrapNode, p2pDenyList) consumed by
// node startup.

package main

import (
	"github.com/n42blockchain/N42/conf"
	"github.com/n42blockchain/N42/params/networkname"
	"github.com/urfave/cli/v2"
)

var (
	privateKey    string
	listenAddress = cli.NewStringSlice()
	bootstraps    = cli.NewStringSlice()
	cfgFile       string

	p2pStaticPeers   = cli.NewStringSlice()
	p2pBootstrapNode = cli.NewStringSlice()
	p2pDenyList      = cli.NewStringSlice()
)

var rootCmd []*cli.Command

var networkFlags = []cli.Flag{
	&cli.StringSliceFlag{
		Name:        "p2p.listen",
		Usage:       "P2P 监听地址",
		Category:    "P2P NETWORK",
		Value:       cli.NewStringSlice(),
		Destination: listenAddress,
	},

	&cli.StringSliceFlag{
		Name:        "p2p.bootstrap",
		Usage:       "引导节点信息",
		Category:    "P2P NETWORK",
		Value:       cli.NewStringSlice(),
		Destination: bootstraps,
	},

	&cli.StringFlag{
		Name:        "p2p.key",
		Usage:       "已废弃且被忽略 (私钥会暴露在进程命令行中); 网络私钥请用 --p2p.priv-key <文件>",
		Category:    "P2P NETWORK",
		Value:       "",
		Destination: &DefaultConfig.NetworkCfg.LocalPeerKey,
	},
}

var nodeFlg = []cli.Flag{
	&cli.IntFlag{
		Name: "ingest.hardcap", Usage: "二进制入口暂停接收时的 pending 交易数", Category: "NODE",
		Value: conf.DefaultIngestCfg().HardCap, Destination: &DefaultConfig.IngestCfg.HardCap,
	},
	&cli.StringFlag{
		Name:        "node.key",
		Usage:       "已废弃且被忽略 (私钥会暴露在进程命令行中)",
		Category:    "NODE",
		Value:       "",
		Destination: &DefaultConfig.NodeCfg.NodePrivate,
	},
	// Reachable through the parallel_evm config key already; the flag exists so
	// a benchmark fleet, which is launched with command-line arguments only,
	// can measure the path. It earned its keep immediately: the first round
	// ever run with it HALTED THE CHAIN (see internal/node/node.go for the
	// measurement and the failing block). Keep the flag -- a path that cannot
	// be exercised cannot be found to be broken -- and keep it loud.
	&cli.BoolFlag{
		Name:        "parallel-evm",
		Usage:       "已知在负载下产生共识分歧, 会使链停止 (2026-09-02 实测: 所有 worker 共用一个 MDBX 游标, 读取有数据竞争). 仅用于调试该路径本身, 勿用于任何区块有意义的链",
		Category:    "NODE",
		Value:       false,
		Destination: &DefaultConfig.NodeCfg.ParallelEVM,
	},
	&cli.BoolFlag{
		Name:     "txlookup.repair",
		Usage:    "At startup, fill transaction-lookup rows that canonical blocks are missing (scans only blocks above the last completed repair; long scans run in the background)",
		Category: "NODE",
		Value:    true,
		Action: func(_ *cli.Context, on bool) error {
			DefaultConfig.NodeCfg.TxLookupRepairOff = !on
			return nil
		},
	},
	&cli.BoolFlag{
		Name:        "state.qmdb-history",
		Usage:       "Keep the QMDB full-history journal so eth_getProof serves verifiable proofs at any height from the journal start (QMDB chains; more disk; see docs/QMDB_HISTORICAL_PROOFS.md)",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.QMDBHistory,
	},
	&cli.BoolFlag{
		Name:        "sync.catchup-pipeline",
		Usage:       "Range catch-up below a verified CommitQC (anchor gate, enforce): write block N while block N+1 executes (QMDB chains; import notices still follow each durable write in order)",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.CatchUpPipeline,
	},
	&cli.IntFlag{
		Name:        "sync.catchup-pipeline-batch",
		Usage:       "With --sync.catchup-pipeline: write this many catch-up blocks in one transaction, their import notices after its commit (1 = one block per transaction; max 64)",
		Value:       1,
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.CatchUpPipelineBatch,
	},
	&cli.BoolFlag{
		Name:        "sync.catchup-coalesce-commit",
		Usage:       "With --sync.catchup-pipeline: canonicalize the blocks of one catch-up batch with one commit (the newest block's header QC) instead of one per block",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.CatchUpCoalesceCommit,
	},
	&cli.BoolFlag{
		Name:        "state.qmdb-history.reseed",
		Usage:       "With --state.qmdb-history: discard a journal that cannot continue (node ran without the flag) and start a new one at the current head instead of refusing to start",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.QMDBHistoryReseed,
	},
	&cli.StringFlag{
		Name:        "prune.mode",
		Usage:       "History pruning: archive (keep everything, default) or full (keep --prune.retention recent blocks of changesets/history; older state queries are refused)",
		Category:    "NODE",
		Destination: (*string)(&DefaultConfig.PruneCfg.Mode),
	},
	&cli.Uint64Flag{
		Name:        "prune.retention",
		Usage:       "Blocks of state history kept in full prune mode (default 90000; at least max(undo window, 512) + 128, the changesets unwinds need)",
		Category:    "NODE",
		Destination: &DefaultConfig.PruneCfg.BlockRetention,
	},
	&cli.Uint64Flag{
		Name:     "consensus.vote-floor",
		Usage:    "AM43 operator vote floor: this validator key signed nothing above this view; casts no vote at or below it (never lowers a journalled floor); give it with the latest record of this member itself, or with the common start state of all members, never with an older copy of one member's data directory: that counts as a lost record, and the member gets a new data directory; without a vote record a Profile-1 validator signs nothing, with a floor above 0 too, until it holds a commit above the floor that the other members made, and the record keeps the floor; remove the flag after the first start, also for a floor above 0; after the alarm that the vote floor does not count any more, work the floor out again before you give it (docs/CHAIN94_OPERATOR_HANDOFF.md, \"A floor for a lost record\"); 0 = this key never signed anything on this genesis, not even a Timeout: every validator of a brand-new chain needs it at its first start; never start all members of a genesis on which they have signed with empty datadirs, whatever the floor: see docs/CHAIN94_OPERATOR_HANDOFF.md; without a vote record a floor must be above the view of every stored block; needs --engine.miner",
		Category: "NODE",
		Action: func(_ *cli.Context, v uint64) error {
			DefaultConfig.NodeCfg.ConsensusVoteFloor = &v
			return nil
		},
	},
	&cli.StringFlag{
		Name:        "consensus.first-start-head",
		Usage:       "<number>:<hash> of the replayed head that ALL members of a Profile-1 chain start from, together with --consensus.vote-floor above 0: the member signs from the start, locked on the CommitQC of that head, instead of waiting for a commit. You state by it: every member starts from this head or from a state derived from this run, or the conditions for members that go on hold (docs/CHAIN94_OPERATOR_HANDOFF.md, section 2); whatever any key signed above it before is void, and no directory that holds it is ever started again; the floor is above every view in which any of the keys signed anything, in any run. Needs the unused output of a replay of this version; works once for a data directory, remove both flags afterwards; command line only; it is for one start of a key, not one for each copy: never put a copy of the output back for a key that has started, that member is lost and gets a new data directory with a floor alone; needs --engine.miner",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.ConsensusFirstStartHead,
	},
	&cli.StringFlag{
		Name: "consensus.void-views",
		Usage: "<number>:<hash>:<L>:<F>: the views above L up to F have no block and no certificate on this Profile-1 chain. " +
			"<number>:<hash> is the head that the chain goes on from, L the view of its CommitQC, F the vote floor of the members. " +
			"Certificates, votes and blocks of these views are refused by whatever road they come. Every node of the chain gets the same value: members, followers, late members, seeds. " +
			"The data directory keeps it, so it holds without the flag from then on, and a start with another value is refused; command line only",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.ConsensusVoidViews,
	},
	&cli.BoolFlag{
		Name: "consensus.floor-from-reports",
		Usage: "Let a Profile-1 validator without a vote record take its vote floor from the view reports of 2f+1 other members. " +
			"Without the flag it signs nothing until the operator gives a floor (--consensus.vote-floor). " +
			"For test networks; command line only, needed again at each start; no effect without --engine.miner",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.ConsensusFloorFromReports,
	},
	&cli.StringFlag{
		Name:        "consensus.floor-entry",
		Usage:       "Floor-entry prototype (default off): off walks up to --consensus.vote-floor by timeout certificates; direct enters the operator floor at start without a certificate; fixed-base keeps the walk with no timer back-off below the floor",
		Category:    "NODE",
		Value:       "off",
		Destination: &DefaultConfig.NodeCfg.ConsensusFloorEntry,
	},
	&cli.StringSliceFlag{
		Name: "consensus.member-peers",
		Usage: "Consensus member peer ids (bare ids or multiaddrs ending in /p2p/<id>, each optionally prefixed with " +
			"the member's validator index, e.g. 3=<id>; repeat or comma-separate). Non-empty turns the consensus member " +
			"gate on: /hotstuff_direct and consensus_msg input from any other peer is ignored before decode, and a " +
			"flooding peer is disconnected. On a Profile-1 validator the ids are also on the connection allowlist " +
			"(see --p2p.allow-peers), and it does not start without them (see --consensus.no-member-list). " +
			"Elsewhere default empty (gate off)",
		Category: "NODE",
		Action: func(_ *cli.Context, v []string) error {
			DefaultConfig.NodeCfg.ConsensusMemberPeers = v
			return nil
		},
	},
	&cli.BoolFlag{
		Name: "consensus.no-member-list",
		Usage: "TEST NETWORKS ONLY: let a Profile-1 validator start without --consensus.member-peers. Any peer can then " +
			"connect to it and send it consensus messages to check. All connected peers beyond the first 64 share one " +
			"place for messages that name this validator's key while it waits for a commit above its vote floor: too " +
			"many of them there end the floor, and the validator goes on waiting",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.ConsensusNoMemberList,
	},
	&cli.Float64Flag{
		Name:        "consensus.peer-rate",
		Usage:       "Member gate: /hotstuff_direct messages per second accepted from one peer (0 = default 1024)",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.ConsensusPeerRate,
	},
	&cli.Float64Flag{
		Name:        "consensus.peer-burst",
		Usage:       "Member gate: per-peer /hotstuff_direct message bucket depth (0 = default 4096)",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.ConsensusPeerBurst,
	},
	&cli.DurationFlag{
		Name:        "consensus.nonmember-deny",
		Usage:       "Member gate: how long a non-member cut off for flooding a direct stream is refused (0 = default 2m)",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.ConsensusNonMemberDeny,
	},
	&cli.Uint64Flag{
		Name:        "state.qmdb-undo-window",
		Usage:       "Recent blocks whose QMDB undo records are kept (recent-heights eth_getProof and sibling-switch reach); default and minimum 256, maximum 8192",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.QMDBUndoWindow,
	},
	&cli.BoolFlag{
		Name:        "sync.serve-state",
		Usage:       "Give the state of a committed block to joining nodes (Profile 1 on QMDB). From the first request on it keeps up to two copies of the whole state in memory, and needs more while it builds one. Refused with --engine.miner. Not covered, and served without it: the older ranges get_account_range, get_storage_range, get_code, get_snapshot_info, get_snapshot_account_range, get_snapshot_storage_range and get_changeset_range",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.SyncServeState,
	},
	&cli.BoolFlag{
		Name:        "sync.defer-history",
		Usage:       "During anchor-enforced range catch-up, defer changesets and history index to a background backfill (historical state refused until it completes)",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.SyncDeferHistory,
	},
	&cli.Uint64Flag{
		Name:        "sync.history-backfill-rate",
		Usage:       "Cap the deferred-history backfill at this many blocks per second per phase (restore, then index), to bound its IO; 0 = unthrottled",
		Category:    "NODE",
		Destination: &DefaultConfig.NodeCfg.SyncHistoryBackfillRate,
	},
}

var rpcFlags = []cli.Flag{
	&cli.StringFlag{
		Name:        "ipcpath",
		Usage:       "IPC socket 文件名",
		Category:    "IPC",
		Value:       DefaultConfig.NodeCfg.IPCPath,
		Destination: &DefaultConfig.NodeCfg.IPCPath,
	},
	&cli.BoolFlag{
		Name:        "http",
		Usage:       "启用 HTTP JSON-RPC 服务",
		Category:    "HTTP-RPC",
		Value:       false,
		Destination: &DefaultConfig.NodeCfg.HTTP,
	},
	&cli.StringFlag{
		Name:        "http.addr",
		Usage:       "HTTP-RPC 监听地址 (默认 127.0.0.1 仅本地访问)",
		Category:    "HTTP-RPC",
		Value:       "127.0.0.1",
		Destination: &DefaultConfig.NodeCfg.HTTPHost,
	},
	&cli.StringFlag{
		Name:        "http.port",
		Usage:       "HTTP-RPC 监听端口",
		Category:    "HTTP-RPC",
		Value:       "8545",
		Destination: &DefaultConfig.NodeCfg.HTTPPort,
	},
	&cli.StringFlag{
		Name:        "http.api",
		Usage:       "HTTP-RPC 开放的 API 模块 (eth,web3,net,debug,txpool)",
		Category:    "HTTP-RPC",
		Value:       "eth,web3,net",
		Destination: &DefaultConfig.NodeCfg.HTTPApi,
	},
	&cli.Uint64Flag{
		Name:        "rpc.maxgasprice",
		Usage:       "Native transaction RPC gas price ceiling in wei (0 retains the 1000 gwei default)",
		Category:    "HTTP-RPC",
		Destination: &DefaultConfig.NodeCfg.RPCMaxGasPrice,
	},
	&cli.IntFlag{
		Name:        "rpc.maxfilters",
		Usage:       "Maximum polling filters (eth_newFilter, eth_newBlockFilter, eth_newPendingTransactionFilter) installed at once (0 retains the 10000 default)",
		Category:    "HTTP-RPC",
		Destination: &DefaultConfig.NodeCfg.RPCMaxFilters,
	},
	&cli.StringFlag{
		Name:        "http.corsdomain",
		Usage:       "允许跨域请求的域名 (逗号分隔，* 表示所有)",
		Category:    "HTTP-RPC",
		Value:       "",
		Destination: &DefaultConfig.NodeCfg.HTTPCors,
	},
	&cli.BoolFlag{
		Name:        "ws",
		Usage:       "启用 WebSocket JSON-RPC 服务",
		Category:    "WS-RPC",
		Value:       false,
		Destination: &DefaultConfig.NodeCfg.WS,
	},
	&cli.StringFlag{
		Name:        "ws.addr",
		Usage:       "WebSocket-RPC 监听地址",
		Category:    "WS-RPC",
		Value:       "127.0.0.1",
		Destination: &DefaultConfig.NodeCfg.WSHost,
	},
	&cli.StringFlag{
		Name:        "ws.port",
		Usage:       "WebSocket-RPC 监听端口",
		Category:    "WS-RPC",
		Value:       "8546",
		Destination: &DefaultConfig.NodeCfg.WSPort,
	},
	&cli.StringFlag{
		Name:        "ws.api",
		Usage:       "WebSocket-RPC 开放的 API 模块",
		Category:    "WS-RPC",
		Value:       "eth,web3,net",
		Destination: &DefaultConfig.NodeCfg.WSApi,
	},
	&cli.StringFlag{
		Name:        "ws.origins",
		Usage:       "允许 WebSocket 连接的来源域名",
		Category:    "WS-RPC",
		Value:       "",
		Destination: &DefaultConfig.NodeCfg.WSOrigins,
	},
}

var consensusFlag = []cli.Flag{
	&cli.BoolFlag{
		Name:        "engine.miner",
		Usage:       "启用挖矿/验证",
		Category:    "MINER",
		Value:       false,
		Destination: &DefaultConfig.NodeCfg.Miner,
	},
	&cli.StringFlag{
		Name:        "engine.etherbase",
		Usage:       "挖矿奖励接收地址 (0x开头的以太坊地址)",
		Category:    "MINER",
		Value:       "",
		Destination: &DefaultConfig.Miner.Etherbase,
	},
	&cli.BoolFlag{
		Name:        "mobileverify",
		Usage:       "启用移动端证明流水线 (n42 原生链; 见 docs/mobile-attestation-design.md)",
		Category:    "MINER",
		Value:       false,
		Destination: &DefaultConfig.MobileVerifyCfg.Enabled,
	},
	// PacketWindow is the SERVING retention, not a consensus quantity: the
	// leader stamps Header.MobileRegistryRoot from mobileAnchorRoot() in
	// internal/miner/worker.go, and PacketCache only answers the phone-facing
	// query path (mobileverify/packetservice.go). Shrinking it reduces how far
	// back a phone can fetch a proof packet; it does not change a header.
	//
	// It is exposed because the retention is large and had no lever. A heap
	// profile of a bench node measured 796 MB live in PacketCache at the default
	// 256 blocks -- 5.6 GB across seven nodes -- and on this chain the feature
	// cannot be switched off (mobileAnchorTime makes it mandatory on a miner),
	// so the window is the only way to bookend that memory. A peer client's
	// equivalent -- an RPC block cache cut from 256 to 4 -- moved their windows
	// from ~119k to ~191k TPS by giving the page cache back.
	//
	// What the right production window is remains an open question this flag
	// does not answer; it makes it askable.
	&cli.Uint64Flag{
		Name:        "mobileverify.packet-window",
		Usage:       "保留最近多少个块的移动端证明包 (仅影响手机端可回溯范围, 不影响区块头; 默认 256)",
		Category:    "MINER",
		Value:       0,
		Destination: &DefaultConfig.MobileVerifyCfg.PacketWindow,
	},
	&cli.StringFlag{
		Name:        "mobileverify.http",
		Usage:       "移动端证明 HTTP 监听地址 (空则关闭手机端 HTTP 面, 仍走 gossip/缓存)",
		Category:    "MINER",
		Value:       "",
		Destination: &DefaultConfig.MobileVerifyCfg.HTTPAddr,
	},
	&cli.IntFlag{
		Name:        "mobileverify.pow-bits",
		Usage:       "移动端注册工作量证明难度 (前导零bit; 0=关; ~20≈手机亚秒级; 抗Sybil无需质押)",
		Category:    "MINER",
		Value:       0,
		Destination: &DefaultConfig.MobileVerifyCfg.RegisterPoWBits,
	},
	&cli.BoolFlag{
		Name:        "coprocessor",
		Usage:       "启用分布式计算 coprocessor (n42 原生链生产默认开启, --coprocessor=false 可关; eth-el 默认关)",
		Category:    "MINER",
		Value:       false,
		Destination: &DefaultConfig.CoprocessorCfg.Enabled,
	},
	&cli.Uint64Flag{
		Name:        "block-interval-ms",
		Usage:       "出块间隔节流 (毫秒, 无长程漂移; 默认 2000=2秒一块; 设 0 关闭限制即飞速出块)",
		Category:    "MINER",
		Value:       2000,
		Destination: &DefaultConfig.Miner.BlockIntervalMs,
	},
}

var configFlag = []cli.Flag{
	&cli.StringFlag{
		Name:        "config",
		Aliases:     []string{"c", "blockchain"},
		Usage:       "配置文件路径 (TOML 或 YAML 格式)",
		Category:    "CONFIG",
		Destination: &cfgFile,
	},
}

// Transaction pool sizing and retention. Before these existed the pool read
// a package-level default that no configuration path could reach.
var txpoolFlags = []cli.Flag{
	&cli.Uint64Flag{
		Name:        "txpool.globalslots",
		Usage:       "交易池可执行交易总容量 (默认 5120 装不下一个高 gas 上限的块; Profile 1 链默认 16384, 按 32 KiB 的 slot 计)",
		Category:    "TXPOOL",
		Value:       conf.DefaultTxPoolConfig().GlobalSlots,
		Destination: &DefaultConfig.TxPoolCfg.GlobalSlots,
	},
	&cli.Uint64Flag{
		Name:        "txpool.globalqueue",
		Usage:       "交易池未来 nonce 交易总容量 (Profile 1 链默认 8192, 按 32 KiB 的 slot 计)",
		Category:    "TXPOOL",
		Value:       conf.DefaultTxPoolConfig().GlobalQueue,
		Destination: &DefaultConfig.TxPoolCfg.GlobalQueue,
	},
	&cli.Uint64Flag{
		Name:        "txpool.accountslots",
		Usage:       "单账户可执行交易容量 (Profile 1 链按 32 KiB 的 slot 计)",
		Category:    "TXPOOL",
		Value:       conf.DefaultTxPoolConfig().AccountSlots,
		Destination: &DefaultConfig.TxPoolCfg.AccountSlots,
	},
	&cli.Uint64Flag{
		Name:        "txpool.accountqueue",
		Usage:       "单账户未来 nonce 交易容量 (Profile 1 链默认 1024, 按 32 KiB 的 slot 计)",
		Category:    "TXPOOL",
		Value:       conf.DefaultTxPoolConfig().AccountQueue,
		Destination: &DefaultConfig.TxPoolCfg.AccountQueue,
	},
	&cli.Uint64Flag{
		Name:        "txpool.pendingbytes",
		Usage:       "可执行交易的总字节上限, 按编码后大小计 (0=链的默认: Profile 1 链 64 MiB, 其他链不限; 一个满块本身可达 64 MiB)",
		Category:    "TXPOOL",
		Value:       conf.DefaultTxPoolConfig().PendingBytes,
		Destination: &DefaultConfig.TxPoolCfg.PendingBytes,
	},
	&cli.Uint64Flag{
		Name:        "txpool.queuebytes",
		Usage:       "未来 nonce 交易的总字节上限, 按编码后大小计, 单账户最多占 1/16 (0=链的默认: Profile 1 链 64 MiB, 其他链不限)",
		Category:    "TXPOOL",
		Value:       conf.DefaultTxPoolConfig().QueueBytes,
		Destination: &DefaultConfig.TxPoolCfg.QueueBytes,
	},
	&cli.DurationFlag{
		Name:        "txpool.lifetime",
		Usage:       "账户静默多久后丢弃其排队交易 (0=不老化; 这是排队交易唯一的回收路径)",
		Category:    "TXPOOL",
		Value:       conf.DefaultTxPoolConfig().Lifetime,
		Destination: &DefaultConfig.TxPoolCfg.Lifetime,
	},
}

var pprofCfg = []cli.Flag{
	&cli.BoolFlag{
		Name:        "pprof",
		Usage:       "启用 pprof HTTP 性能分析服务",
		Category:    "DEBUG",
		Value:       false,
		Destination: &DefaultConfig.PprofCfg.Pprof,
	},
	&cli.IntFlag{
		Name:        "pprof.port",
		Usage:       "pprof HTTP 服务端口",
		Category:    "DEBUG",
		Value:       6060,
		Destination: &DefaultConfig.PprofCfg.Port,
	},
	&cli.BoolFlag{
		Name:        "pprof.block",
		Usage:       "启用阻塞分析",
		Category:    "DEBUG",
		Value:       false,
		Destination: &DefaultConfig.PprofCfg.TraceBlock,
	},
	&cli.BoolFlag{
		Name:        "pprof.mutex",
		Usage:       "启用互斥锁分析",
		Category:    "DEBUG",
		Value:       false,
		Destination: &DefaultConfig.PprofCfg.TraceMutex,
	},
	&cli.IntFlag{
		Name:        "pprof.mutex.fraction",
		Usage:       "互斥锁分析采样率 (1/N; 1=全量,开销大)",
		Category:    "DEBUG",
		Value:       conf.DefaultMutexFraction,
		Destination: &DefaultConfig.PprofCfg.MutexFraction,
	},
	&cli.IntFlag{
		Name:        "pprof.block.rate",
		Usage:       "阻塞分析采样间隔 (纳秒; 1=全量,开销大)",
		Category:    "DEBUG",
		Value:       conf.DefaultBlockRateNanos,
		Destination: &DefaultConfig.PprofCfg.BlockRateNanos,
	},
	&cli.IntFlag{
		Name:        "pprof.maxcpu",
		Usage:       "使用的 CPU 核心数 (0=全部)",
		Category:    "DEBUG",
		Value:       0,
		Destination: &DefaultConfig.PprofCfg.MaxCpu,
	},
}

var loggerFlag = []cli.Flag{
	&cli.StringFlag{
		Name:        "log.level",
		Aliases:     []string{"verbosity"},
		Usage:       "日志级别 (trace, debug, info, warn, error, fatal)",
		Category:    "LOGGING",
		Value:       "info",
		Destination: &DefaultConfig.LoggerCfg.Level,
	},
	&cli.StringFlag{
		Name:        "log.file",
		Aliases:     []string{"log.name"},
		Usage:       "日志文件名 (留空仅输出到控制台)",
		Category:    "LOGGING",
		Value:       "",
		Destination: &DefaultConfig.LoggerCfg.LogFile,
	},
	&cli.IntFlag{
		Name:        "log.maxsize",
		Aliases:     []string{"log.maxSize"},
		Usage:       "单个日志文件最大大小 (MB)，超过自动切分",
		Category:    "LOGGING",
		Value:       100,
		Destination: &DefaultConfig.LoggerCfg.MaxSize,
	},
	&cli.IntFlag{
		Name:        "log.maxbackups",
		Aliases:     []string{"log.maxBackups"},
		Usage:       "保留的旧日志文件数量 (0=不限)",
		Category:    "LOGGING",
		Value:       10,
		Destination: &DefaultConfig.LoggerCfg.MaxBackups,
	},
	&cli.IntFlag{
		Name:        "log.maxage",
		Aliases:     []string{"log.maxAge"},
		Usage:       "日志文件保留天数 (0=不限)",
		Category:    "LOGGING",
		Value:       30,
		Destination: &DefaultConfig.LoggerCfg.MaxAge,
	},
	&cli.BoolFlag{
		Name:        "log.compress",
		Usage:       "压缩旧日志文件 (节省约 90% 空间)",
		Category:    "LOGGING",
		Value:       true,
		Destination: &DefaultConfig.LoggerCfg.Compress,
	},
	&cli.IntFlag{
		Name:        "log.totalsize",
		Usage:       "日志文件总大小上限 (MB)，超过自动删除最旧文件 (0=不限)",
		Category:    "LOGGING",
		Value:       0,
		Destination: &DefaultConfig.LoggerCfg.TotalSizeCap,
	},
	&cli.BoolFlag{
		Name:        "log.console",
		Usage:       "同时输出到控制台 (即使指定了日志文件)",
		Category:    "LOGGING",
		Value:       true,
		Destination: &DefaultConfig.LoggerCfg.Console,
	},
	&cli.BoolFlag{
		Name:        "log.json",
		Usage:       "使用 JSON 格式输出到文件 (便于日志分析)",
		Category:    "LOGGING",
		Value:       true,
		Destination: &DefaultConfig.LoggerCfg.JSONFormat,
	},
}
var (
	P2PTxGossip = &cli.BoolFlag{
		Name:        "p2p.tx-gossip",
		Usage:       "Enable transaction gossip; disable only when transactions are supplied directly to each node.",
		Value:       true,
		Destination: &DefaultConfig.P2PCfg.TxGossipEnabled,
	}
	P2PNoDiscovery = &cli.BoolFlag{
		Name:        "p2p.no-discovery",
		Usage:       "Enable only local network p2p and do not connect to cloud bootstrap nodes.",
		Destination: &DefaultConfig.P2PCfg.NoDiscovery,
	}
	P2PIdentifyPrivate = &cli.BoolFlag{
		Name: "p2p.identify-private",
		Usage: "Announce no listen addresses in identify and dial peers only at configured addresses " +
			"(--p2p.peer, --p2p.bootstrap-node, --p2p.relay-node, admin_addPeer). Addresses learned from " +
			"identify, peer exchange or discovery are never stored, so redials always use the configured " +
			"address (e.g. a netfault proxy). Discovered nodes are not dialed. Default off.",
		Destination: &DefaultConfig.P2PCfg.IdentifyPrivate,
	}
	P2PStaticPeers = &cli.StringSliceFlag{
		Name:        "p2p.peer",
		Usage:       "Connect with this peer. This flag may be used multiple times.",
		Destination: p2pStaticPeers,
	}
	P2PBootstrapNode = &cli.StringSliceFlag{
		Name:        "p2p.bootstrap-node",
		Usage:       "The address of bootstrap node. Beacon node will connect for peer discovery via DHT.  Multiple nodes can be passed by using the flag multiple times but not comma-separated. You can also pass YAML files containing multiple nodes.",
		Destination: p2pBootstrapNode,
	}
	P2PRelayNode = &cli.StringFlag{
		Name: "p2p.relay-node",
		Usage: "The address of relay node. The beacon node will connect to the " +
			"relay node and advertise their address via the relay node to other peers",
		Value:       "",
		Destination: &DefaultConfig.P2PCfg.RelayNodeAddr,
	}
	P2PUDPPort = &cli.IntFlag{
		Name:        "p2p.udp-port",
		Usage:       "The port used by discv5.",
		Value:       61015,
		Destination: &DefaultConfig.P2PCfg.UDPPort,
	}
	P2PTCPPort = &cli.IntFlag{
		Name:        "p2p.tcp-port",
		Usage:       "The port used by libp2p.",
		Value:       61016,
		Destination: &DefaultConfig.P2PCfg.TCPPort,
	}
	P2PIP = &cli.StringFlag{
		Name:        "p2p.local-ip",
		Usage:       "The local ip address to listen for incoming data.",
		Value:       "",
		Destination: &DefaultConfig.P2PCfg.LocalIP,
	}
	P2PHost = &cli.StringFlag{
		Name:        "p2p.host-ip",
		Usage:       "The IP address advertised by libp2p. This may be used to advertise an external IP.",
		Value:       "",
		Destination: &DefaultConfig.P2PCfg.HostAddress,
	}
	P2PHostDNS = &cli.StringFlag{
		Name:        "p2p.host-dns",
		Usage:       "The DNS address advertised by libp2p. This may be used to advertise an external DNS.",
		Value:       "",
		Destination: &DefaultConfig.P2PCfg.HostDNS,
	}
	P2PPrivKey = &cli.StringFlag{
		Name:        "p2p.priv-key",
		Usage:       "The file containing the private key to use in communications with other peers.",
		Value:       "",
		Destination: &DefaultConfig.P2PCfg.PrivateKey,
	}
	P2PStaticID = &cli.BoolFlag{
		Name:        "p2p.static-id",
		Usage:       "Enables the peer id of the node to be fixed by saving the generated network key to the default key path.",
		Value:       true,
		Destination: &DefaultConfig.P2PCfg.StaticPeerID,
	}
	P2PMetadata = &cli.StringFlag{
		Name:        "p2p.metadata",
		Usage:       "The file containing the metadata to communicate with other peers.",
		Value:       "",
		Destination: &DefaultConfig.P2PCfg.MetaDataDir,
	}
	P2PMaxPeers = &cli.IntFlag{
		Name:        "p2p.max-peers",
		Usage:       "The max number of p2p peers to maintain.",
		Value:       5,
		Destination: &DefaultConfig.P2PCfg.MaxPeers,
	}
	P2PAllowList = &cli.StringFlag{
		Name: "p2p.allowlist",
		Usage: "The CIDR subnet for allowing only certain peer connections. " +
			"Using \"public\" would allow only public subnets. Example: " +
			"192.168.0.0/16 would permit connections to peers on your local network only. The " +
			"default is to accept all connections.",
		Destination: &DefaultConfig.P2PCfg.AllowListCIDR,
	}
	P2PDenyList = &cli.StringSliceFlag{
		Name: "p2p.denylist",
		Usage: "The CIDR subnets for denying certainty peer connections. " +
			"Using \"private\" would deny all private subnets. Example: " +
			"192.168.0.0/16 would deny connections from peers on your local network only. The " +
			"default is to accept all connections.",
		Destination: p2pDenyList,
	}
	P2PAllowPeers = &cli.StringSliceFlag{
		Name: "p2p.allow-peers",
		Usage: "Profile-1 validators only: peer ids of the operator's own relays and followers (bare ids or " +
			"multiaddrs ending in /p2p/<id>; repeat or comma-separate). With --consensus.member-peers they form the " +
			"connection allowlist: the validator accepts and dials connections only with these ids, the consensus " +
			"members, the --p2p.peer static peers and the --p2p.relay-node, and needs a fixed peer id " +
			"(--p2p.static-id or --p2p.priv-key). With --consensus.no-member-list and neither flag set the validator " +
			"runs without the allowlist and logs an ERROR line every minute (runbook R7 must then keep its " +
			"consensus ports closed). " +
			"Ignored on other nodes",
		Action: func(_ *cli.Context, v []string) error {
			DefaultConfig.P2PCfg.AllowPeers = v
			return nil
		},
	}
	P2PMinSyncPeers = &cli.IntFlag{
		Name:        "p2p.min-sync-peers",
		Usage:       "The required number of valid peers to connect with before syncing.",
		Value:       1,
		Destination: &DefaultConfig.P2PCfg.MinSyncPeers,
	}
	P2PGenesisOverride = &cli.StringFlag{
		Name:        "p2p.genesis-override",
		Usage:       "Override the genesis hash used for the P2P fork digest/status handshake (0x-prefixed 32-byte hex). Use to match a deployed network whose on-wire genesis differs from this binary's hardcoded constant. Empty = use configured chain genesis.",
		Value:       "",
		Destination: &DefaultConfig.P2PCfg.GenesisHashOverride,
	}
	P2PBlockBatchLimit = &cli.IntFlag{
		Name:        "p2p.limit.block-batch",
		Usage:       "The amount of blocks the local peer is bounded to request and respond to in a batch (per limiter period).",
		Value:       1024,
		Destination: &DefaultConfig.P2PCfg.P2PLimit.BlockBatchLimit,
	}
	P2PBlockBatchLimitBurstFactor = &cli.IntFlag{
		Name:        "p2p.limit.block-burst-factor",
		Usage:       "The factor by which block batch limit may increase on burst.",
		Value:       4,
		Destination: &DefaultConfig.P2PCfg.P2PLimit.BlockBatchLimitBurstFactor,
	}
	P2PBlockBatchLimiterPeriod = &cli.IntFlag{
		Name:        "p2p.limit.block-limiter-period",
		Usage:       "Period to calculate expected limit for a single peer.",
		Value:       1,
		Destination: &DefaultConfig.P2PCfg.P2PLimit.BlockBatchLimiterPeriod,
	}
)

var (
	DataDirFlag = &cli.StringFlag{
		Name:        "data.dir",
		Aliases:     []string{"datadir"},
		Usage:       "数据存储目录",
		Category:    "DATA",
		Value:       "./n42data",
		Destination: &DefaultConfig.NodeCfg.DataDir,
	}

	MinFreeDiskSpaceFlag = &cli.IntFlag{
		Name:        "data.minfreedisk",
		Aliases:     []string{"data.dir.minfreedisk"},
		Usage:       "Disk guard, off unless given (0 = off): when the file system of the data directory has less than this many GB free in two readings 5 s apart, stop signing, write stop_reason.txt and stop the node; a start needs 1 GB more",
		Category:    "DATA",
		Value:       0,
		Destination: &DefaultConfig.NodeCfg.MinFreeDiskSpace,
	}

	FromDataDirFlag = &cli.StringFlag{
		Name:     "chaindata.from",
		Usage:    "源数据目录 (用于数据迁移)",
		Category: "DATA",
	}
	ToDataDirFlag = &cli.StringFlag{
		Name:     "chaindata.to",
		Usage:    "目标数据目录 (用于数据迁移)",
		Category: "DATA",
	}

	// CSWarmDirFlag points to a pruned-CS "warm" freezer produced by
	// cmd/n42-cs-prune. When set, Reorg uses warm CS first (~2.5 GB
	// for 7 days of data) and falls back to the live freezer via a
	// TieredSource. Leave empty to use live freezer directly.
	CSWarmDirFlag = &cli.StringFlag{
		Name:        "cs-warm-dir",
		Aliases:     []string{"cs.warm.dir"},
		Usage:       "Warm CS freezer dir (produced by n42-cs-prune); enables tiered Reorg source. Empty = use live freezer only.",
		Category:    "DATA",
		Destination: &DefaultConfig.NodeCfg.CSWarmDir,
	}

	ChainFlag = &cli.StringFlag{
		Name:        "chain",
		Usage:       "区块链网络 (mainnet, testnet, eth-mainnet, eth-testnet, private)",
		Category:    "NETWORK",
		Value:       networkname.MainnetChainName,
		Destination: &DefaultConfig.NodeCfg.Chain,
	}

	ProfileFlag = &cli.StringFlag{
		Name:        "profile",
		Usage:       "执行配置族 (n42, eth)",
		Category:    "NETWORK",
		Value:       "",
		Destination: &DefaultConfig.NodeCfg.Profile,
	}
)

var (
	AuthRPCFlag = &cli.BoolFlag{
		Name:        "authrpc",
		Usage:       "启用认证 RPC (Engine API，用于共识层通信)",
		Category:    "AUTH-RPC",
		Value:       false,
		Destination: &DefaultConfig.NodeCfg.AuthRPC,
	}
	AuthRPCListenFlag = &cli.StringFlag{
		Name:        "authrpc.addr",
		Usage:       "认证 RPC 监听地址",
		Category:    "AUTH-RPC",
		Value:       "127.0.0.1",
		Destination: &DefaultConfig.NodeCfg.AuthAddr,
	}
	AuthRPCPortFlag = &cli.IntFlag{
		Name:        "authrpc.port",
		Usage:       "认证 RPC 监听端口",
		Category:    "AUTH-RPC",
		Value:       8551,
		Destination: &DefaultConfig.NodeCfg.AuthPort,
	}
	JWTSecretFlag = &cli.StringFlag{
		Name:        "authrpc.jwtsecret",
		Usage:       "JWT 密钥文件路径 (用于认证 RPC)",
		Category:    "AUTH-RPC",
		Value:       "",
		Destination: &DefaultConfig.NodeCfg.JWTSecret,
	}
)

var (
	UnlockedAccountFlag = &cli.StringFlag{
		Name:     "unlock",
		Aliases:  []string{"account.unlock"},
		Usage:    "启动时解锁的账户地址 (逗号分隔)",
		Category: "ACCOUNT",
		Value:    "",
	}
	PasswordFileFlag = &cli.PathFlag{
		Name:        "password",
		Aliases:     []string{"account.password"},
		Usage:       "密码文件路径 (用于解锁账户)",
		Category:    "ACCOUNT",
		Destination: &DefaultConfig.NodeCfg.PasswordFile,
	}
	LightKDFFlag = &cli.BoolFlag{
		Name:     "lightkdf",
		Aliases:  []string{"account.lightkdf"},
		Usage:    "降低密钥派生的资源消耗 (牺牲安全性)",
		Category: "ACCOUNT",
	}
	KeyStoreDirFlag = &cli.PathFlag{
		Name:        "keystore",
		Aliases:     []string{"account.keystore"},
		Usage:       "密钥库目录 (默认在数据目录内)",
		Category:    "ACCOUNT",
		TakesFile:   true,
		Destination: &DefaultConfig.NodeCfg.KeyStoreDir,
	}
	InsecureUnlockAllowedFlag = &cli.BoolFlag{
		Name:        "allow-insecure-unlock",
		Aliases:     []string{"account.allow.insecure.unlock"},
		Usage:       "允许通过 HTTP 解锁账户 (不安全，不推荐)",
		Category:    "ACCOUNT",
		Value:       false,
		Destination: &DefaultConfig.NodeCfg.InsecureUnlockAllowed,
	}
	MetricsEnabledFlag = &cli.BoolFlag{
		Name:        "metrics",
		Usage:       "启用指标收集 (Prometheus 格式)",
		Category:    "METRICS",
		Value:       false,
		Destination: &DefaultConfig.MetricsCfg.Enable,
	}
	MetricsHTTPFlag = &cli.StringFlag{
		Name:        "metrics.addr",
		Usage:       "指标服务监听地址",
		Category:    "METRICS",
		Value:       "127.0.0.1",
		Destination: &DefaultConfig.MetricsCfg.HTTP,
	}
	MetricsPortFlag = &cli.IntFlag{
		Name:        "metrics.port",
		Usage:       "指标服务监听端口",
		Category:    "METRICS",
		Value:       6061,
		Destination: &DefaultConfig.MetricsCfg.Port,
	}
)

var (
	authRPCFlag = []cli.Flag{
		AuthRPCFlag,
		AuthRPCListenFlag,
		AuthRPCPortFlag,
		JWTSecretFlag,
	}
	settingFlag = []cli.Flag{
		DataDirFlag,
		ChainFlag,
		ProfileFlag,
		MinFreeDiskSpaceFlag,
		CSWarmDirFlag,
	}
	accountFlag = []cli.Flag{
		PasswordFileFlag,
		KeyStoreDirFlag,
		LightKDFFlag,
		InsecureUnlockAllowedFlag,
		UnlockedAccountFlag,
	}

	metricsFlags = []cli.Flag{
		MetricsEnabledFlag,
		MetricsHTTPFlag,
		MetricsPortFlag,
	}

	p2pFlags = []cli.Flag{
		P2PTxGossip,
		P2PNoDiscovery,
		P2PIdentifyPrivate,
		P2PAllowList,
		P2PBootstrapNode,
		P2PDenyList,
		P2PAllowPeers,
		P2PIP,
		P2PHost,
		P2PMaxPeers,
		P2PMetadata,
		P2PStaticID,
		P2PPrivKey,
		P2PHostDNS,
		P2PRelayNode,
		P2PStaticPeers,
		P2PUDPPort,
		P2PTCPPort,
		P2PMinSyncPeers,
		P2PGenesisOverride,
	}

	p2pLimitFlags = []cli.Flag{
		P2PBlockBatchLimit,
		P2PBlockBatchLimitBurstFactor,
		P2PBlockBatchLimiterPeriod,
	}
	devFlags = []cli.Flag{
		DevTxGenFlag,
		DevTxGenMaxFlag,
		DevTxGenKeyFlag,
		DevTxGenKeyFileFlag,
		IngestFlag,
		IngestAddrFlag,
		IngestHintOnlyFlag,
	}
)

var (
	IngestFlag = &cli.BoolFlag{
		Name:        "ingest",
		Aliases:     []string{"ingest.enabled"},
		Usage:       "启用二进制 TCP 交易注入端点 (基准测试用)",
		Category:    "DEVELOPMENT",
		Value:       false,
		Destination: &DefaultConfig.IngestCfg.Enabled,
	}
	IngestAddrFlag = &cli.StringFlag{
		Name:        "ingest.addr",
		Usage:       "注入端点监听地址",
		Category:    "DEVELOPMENT",
		Value:       conf.DefaultIngestCfg().Addr,
		Destination: &DefaultConfig.IngestCfg.Addr,
	}
	IngestHintOnlyFlag = &cli.BoolFlag{
		Name:        "ingest.hint-only",
		Usage:       "注入端点只预恢复 sender 进缓存, 不入池 (follower 预热)",
		Category:    "DEVELOPMENT",
		Value:       false,
		Destination: &DefaultConfig.IngestCfg.HintOnly,
	}
)

var (
	DevTxGenFlag = &cli.BoolFlag{
		Name:        "dev.txgen",
		Usage:       "启用自动交易生成器 (开发测试用)",
		Category:    "DEVELOPMENT",
		Value:       false,
		Destination: &DefaultConfig.DevCfg.TxGenEnabled,
	}
	DevTxGenMaxFlag = &cli.IntFlag{
		Name:        "dev.txgen.max",
		Usage:       "每批次的最大交易数 (1-31; 0 使用默认值 10)",
		Category:    "DEVELOPMENT",
		Value:       10,
		Destination: &DefaultConfig.DevCfg.TxGenMaxPerBlock,
	}
	DevTxGenKeyFlag = &cli.StringFlag{
		Name:        "dev.txgen.key",
		Usage:       "faucet/coinbase 的 secp256k1 私钥 (hex, 开发测试用; keystore 仅有 BLS key 时必需)",
		Category:    "DEVELOPMENT",
		Value:       "",
		Destination: &DefaultConfig.DevCfg.TxGenKey,
	}
	DevTxGenKeyFileFlag = &cli.StringFlag{
		Name:        "dev.txgen.key-file",
		Usage:       "faucet/coinbase 的 secp256k1 私钥文件 (hex; 须为 0600 且属于本进程用户)。优先于 --dev.txgen.key, 后者会把私钥暴露在进程命令行中",
		Category:    "DEVELOPMENT",
		Value:       "",
		Destination: &devTxGenKeyFile,
	}
)

// devTxGenKeyFile is the --dev.txgen.key-file path.
var devTxGenKeyFile string
