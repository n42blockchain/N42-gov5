# 外部 CL Runbook — eth-el 真链 catch-up + 12s live

**Date:** 2026-05-23
**Status:** ✅ 验证 Engine API 真实现完整。Operator setup ~1h。

## 关键背景

`cmd/eth-el --caplin.enabled` 只开 MDBX 不做 sync — Caplin 是 Phase 6 stub。
但 `internal/ethel/engineapi/service.go` 注册的 engine_* JSON-RPC 全部**真实现**：

- HTTP listener + JWT (HS256, Engine API §3.1)
- engine_newPayloadV1/V2/V3/V4 — 真跑 EVM
- engine_forkchoiceUpdatedV1/V2/V3 — 真更新 canonical head
- 17 个 engine namespace 方法全注册

所以外部 CL (Lighthouse / Prysm) 可以正常接入。

## 部署架构

```
[Ethereum mainnet]
       │ beacon block + execution payload
       ▼
[Lighthouse/Prysm beacon node]   ← 标准 CL，跑 ports 5052 (HTTP) + 9000 (P2P)
       │ engine_newPayloadV3
       │ engine_forkchoiceUpdatedV3
       │ (JWT HS256 auth)
       ▼ TCP :20014
[cmd/eth-el (auth-RPC listener)]
       │ ExecutePayload → EVM → state root verify → MDBX commit
       ▼
[D:/N42-eth1177 chaindata + freezer]
```

## 前置数据

- D:/N42-eth1177 datadir（已有 25.1M blocks PlainState + freezer，~278 GB MDBX）
- 必须先 `mv mdbx.dat → chaindata/mdbx.dat`（见 docs/ethel/eth-el-datadir-layout.md）
- 不需要预先准备 HashedAccount/Storage 和 Trie 表，Engine API 第一次用到时自己建

## Step 1 — 生成 JWT secret

```powershell
# 32 字节 hex（geth/erigon/lighthouse 标准）
$secret = -join (1..64 | ForEach-Object { '{0:x}' -f (Get-Random -Min 0 -Max 15) })
$secret | Out-File -Encoding ascii D:/N42-eth1177/jwt.hex
```

或者让 eth-el 自动生成（路径不存在时它会写一个）。

## Step 2 — 启动 eth-el (EL side)

```powershell
# Build with n42el tag
cd C:/N42/N42-gov5
go build -tags n42el -o D:/tmp/eth-el.exe ./cmd/eth-el

# Launch — disable Caplin stub, ONLY enable engineAPI
D:/tmp/eth-el.exe `
    --datadir D:/N42-eth1177 `
    --bootstrap.enabled=false `
    --caplin.enabled=false `
    --engine.enabled `
    --engine.host=127.0.0.1 `
    --engine.port=20014 `
    --engine.jwt=D:/N42-eth1177/jwt.hex
```

预期日志：
```
eth-el: storage opened chaindata="D:/N42-eth1177/chaindata" freezer="..."
eth-el: engineAPI listening addr=127.0.0.1:20014 jwt=D:/.../jwt.hex namespaces=engine
Already caught up frozen=25101867 head=25101866
eth-el: live mode entered (waiting for ctx.Done)
```

## Step 3 — 启动 Lighthouse (CL side)

**安装** — Linux/Mac 用 Docker，Windows 用 release binary：

```powershell
# Windows release（约 100 MB）
Invoke-WebRequest -Uri "https://github.com/sigp/lighthouse/releases/latest/download/lighthouse-v5.x.x-x86_64-windows.tar.gz" -OutFile lighthouse.tar.gz
# 解压 → D:/lighthouse/lighthouse.exe
```

**首次 checkpoint sync**（绕过几年 beacon history，~5 min）：

```powershell
D:/lighthouse/lighthouse.exe bn `
    --network mainnet `
    --datadir D:/lighthouse-data `
    --execution-endpoint http://127.0.0.1:20014 `
    --execution-jwt D:/N42-eth1177/jwt.hex `
    --checkpoint-sync-url https://mainnet.checkpoint.sigp.io `
    --disable-deposit-contract-sync `
    --http `
    --http-address 127.0.0.1 `
    --http-port 5052
```

可用 checkpoint URLs（避免单点）：
- https://mainnet.checkpoint.sigp.io
- https://sync-mainnet.beaconcha.in/
- https://beaconstate.info

## Step 4 — 观察 catch-up

eth-el 日志会出现：
```
Payload executed block=25101867 root=0x... txs=N gas=N
Payload executed block=25101868 root=0x... ...
...
```

55K blocks × ~3-5 s 单块 EVM ≈ 3-5 hours 到 tip（与节点 EVM 速度相关，参考机器配置）。

Lighthouse 日志会出现：
```
INFO Synced     slot=N head_slot=N peers=N
```

## Step 5 — 12s live loop

到 tip 后：
- Lighthouse 每 12s 收一个新 slot
- 调 eth-el engine_newPayloadV3 → ExecutePayload → commit
- 调 engine_forkchoiceUpdatedV3 → 更新 head

eth-el 应该稳定每 12s 输出一行 "Payload executed"。

## 验证健康

```powershell
# eth-el (via auth RPC) — needs JWT in header
# 简单测试 engine_exchangeCapabilities
$jwt = # JWT 工具生成 HS256 token from secret
$body = '{"jsonrpc":"2.0","method":"engine_exchangeCapabilities","params":[[]],"id":1}'
Invoke-RestMethod -Method POST -Uri http://127.0.0.1:20014 `
    -Headers @{"Authorization"="Bearer $jwt"} `
    -Body $body -ContentType "application/json"

# Lighthouse status
Invoke-RestMethod http://127.0.0.1:5052/eth/v1/node/syncing
```

## 故障排查

| 症状 | 原因 | 修复 |
|---|---|---|
| eth-el "DISCARDING freezer tail" | datadir 上有 top-level mdbx.dat | `mv mdbx.dat chaindata/`（见 layout doc）|
| Lighthouse "execution layer not synced" | eth-el state 落后 tip | 正常 catch-up 中，等 |
| Lighthouse "missing JWT" | path/permission 错 | 检查 secret 文件 32B hex |
| eth-el "state root mismatch" | EVM/state code 与 mainnet 分歧 | 单块 EVM bug，加 trace bisect |
| eth-el silent no-op | --caplin.enabled 误开 + 没开 --engineapi.enabled | 改成 caplin=false engineapi=true |
| Lighthouse 12s 后没新 payload | beacon peers 失联 | 检查 9000 udp/tcp 端口 firewall |

## Engine API 的限制

- **出块：** `forkchoiceUpdated` 带 attributes 时先构建一次 payload；交易池有变化就每秒再构建一次，最长 12 秒，保留价值更高的一份，`getPayload` 取走后不再改变。`newPayload` 和 `forkchoiceUpdated` 优先，重建会让路。
- **重建的上限：** 上一次构建超过 500 ms 就不再重建，此后到达的交易不会进入这个 payload。
- **耗时：** 在当前 head 上构建和导入只重算改动过的路径，几乎不随账户总数增长：每次调用 1,000 个账户约 5 ms，400 万个约 10 到 20 ms。
- **第一次会慢，不是卡死：** Trie 表还不完整时（旧数据目录第一次启动、重组、`n42 rebuild-trie` 之后），要先全量建一次表，时间随账户总数增长：400,000 个账户每次调用约 1 s，400 万个约 20 s。下一个区块导入后恢复正常。
- **仍要全量计算的情况：** 父区块还没有成为 head，或父区块在旧高度上。
- **已知限制，Trie 表损坏：** 磁盘上某一行 Trie 数据损坏时，本节点构建出的 payload 可能带错误的状态根，自己导入时也查不出，因为构建和导入读的是同一行；别的节点会拒绝它。之后导入别的节点出的有效区块时，根对不上，Trie 表会全量重建并恢复正常。怀疑磁盘损坏时，先停节点，再运行 `n42 rebuild-trie`。
- **构建失败：** `forkchoiceUpdated` 对 head 仍回 `VALID`，但不带 `payloadId`，原因写在日志里。
- **只存哈希状态（`--hashed-canonical`）：** 可以和 Engine API 或 `--caplin.enabled` 一起用，磁盘上不再有明文状态表。
  - 需要新数据目录。已有明文状态的目录会被拒绝；已是哈希状态的目录必须带这个参数启动。
  - 不能和 `N42_STAGED=1` 一起用，启动时会被拒绝。
  - 每个区块执行两次：`newPayload` 验证一次，`forkchoiceUpdated` 采纳时再执行一次并写入。两种状态都是这样。
  - 父区块在别的分支上时，按记录的变更退回到分叉点，每退一块都和区块头的状态根比较。分叉点不低于已敲定区块时，深度没有上限，长时间不敲定也能换到别的分支，只是越深越慢。分叉点低于已敲定区块且超过 128 块时，`newPayload` 回 `SYNCING`。
  - 算出的状态根和区块头不符时，拒绝之前会先通读全部状态重算一次。区块没问题就接受并重写 Trie 表，日志有一行 `The trie tables gave a wrong state root`。区块确实有错，则一小时内再遇到坏区块时只按 Trie 表拒绝，日志有一行 `by the trie tables alone`。主网规模下这次重算要多久还没有测过，期间节点不处理别的区块。
  - 只服务坎昆及之后的区块。更早的区块里，合约可以连同旧存储一起销毁再重建，这个模式会算错状态根，所以 `newPayload` 直接回错误（不是 `INVALID`），也不构建这样的区块。

以上时间测于 2026-12-31，机器同时有其他负载，只表示量级。

## 不需要的

- Caplin（Phase 6 stub）— `--caplin.enabled=false`
- 预先建好的 HashedAccount/Storage 和 TrieOfAccounts/Storage 表 — Engine API 自己建立并维护
- 自己的 sentinel / p2p beacon — Lighthouse 全包

## 与 ethexec freezer-replay 的区别

| | ethexec replay | external CL + eth-el |
|---|---|---|
| 输入 | 本地 witness freezer | 实时 mainnet beacon |
| 上限 | freezer 末块 (25.1M) | mainnet tip + live |
| 速度 | ~2900 blk/s（无网络）| ~1-3 blk/s（mainnet density）|
| 用途 | 重建 state / 验证 archive | 真链上线节点 |

## 关联文档

- docs/ethel/eth-el-datadir-layout.md — chaindata/ subdir 要求
- docs/ethel/catchup-from-eth1177-recipe.md — 老 recipe（含 stale Caplin 误导信息，本文取代）
- memory/project_caplin_stub_reality.md — Caplin 状态 + 修正
