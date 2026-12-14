# 在 N42 合约中验证 RISC Zero 计算证明

在 N42 的 `--ethdev` 链上，[OffchainComputeDemo](../examples/n42-groth16-demo/contracts/OffchainComputeDemo.sol) 合约登记种子和轮数。链下程序迭代计算 SHA-256，合约验证 Groth16 证明后保存结果。100、1,000 和 10,000 轮三个任务均已完成。重启节点后，按事件主题查询和全量扫描都能查到任务 1、2、3 的完成记录。

这里使用普通的 [N42 节点](../cmd/n42/main.go)。节点照常执行提交证明的交易，合约只需验证指定程序的计算结果。输入和结果均公开。

## 一笔任务如何完成

以任务 1 为例，创建人调用 `createTask(seed, 100)` 登记 32 字节的种子和轮数。[Host](../examples/n42-groth16-demo/host/src/main.rs) 从合约读出任务，[RISC Zero Guest](../examples/n42-groth16-demo/methods/guest/src/main.rs) 从种子开始，每轮对上一轮的 32 字节结果做一次 SHA-256。Guest 将以下七个字段按 Solidity ABI 编码，输出 224 字节的 journal。

```solidity
abi.encode(chainId, app, deploymentId, taskId, seed, rounds, result)
```

Host 在本地验证 Receipt 后，另一个账户代创建人调用 `submitProof(journal, seal)`。本次使用的 seal 共 260 字节，包含 4 字节选择器和 256 字节 Groth16 证明。合约检查长度和编码后，调用部署时指定的 RISC Zero 3.1.0 验证器。

```solidity
VERIFIER.verify(seal, IMAGE_ID, sha256(journal));
```

`IMAGE_ID` 固定了允许执行的 Guest 程序。验证通过后，合约还会核对链 ID、合约地址、部署标识、任务号、种子及轮数。只有已登记且未完成的任务才能写入结果、递增 `completedCount` 并发出 `TaskCompleted` 事件。

任务 1 的提交交易为 `0x1f16ddf28fb2ad8739b400a9570ebd6ff0100c456f5ff506c3196deebd42aba4`。在 `debug_traceTransaction` 中可以看到 5 次 BN254 点加、5 次标量乘法和 1 次配对检查。配对调用的输入为 768 字节。追踪和交易回执记录的 Gas 均为 312,975。

## 有效证明也可能被拒绝

测试时先为尚未登记的任务 4 生成证明。直接调用验证器成功，将同一份证明交给业务合约则触发 `MissingTask`。随后用另一个种子登记任务 4，再次提交原证明，交易因 `InputMismatch` 回滚。这两笔交易用的 journal 和 seal 完全相同，回滚原因随链上的登记信息而变。

包括这两次提交在内，测试中预期回滚的 24 笔交易均已打包，回执状态均为 0。其中 9 笔涉及证明、公开输出或验证参数，10 笔涉及编码、轮数范围或部署配置，另有 5 笔使用有效证明测试任务匹配、跨部署提交和重复提交。每次回滚后，任务状态和完成计数保持不变，未产生完成事件。

## 直接计算和提交证明的成本

| SHA-256 轮数 | 链下出证（秒） | 直接计算 Gas | 单独验证 Gas | 登记 Gas | 提交并写入 Gas | 登记加提交 Gas |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 100 | 3.288 | 94,745 | 251,826 | 93,409 | 312,975 | 406,384 |
| 1,000 | 4.031 | 762,912 | 251,838 | 76,321 | 295,911 | 372,232 |
| 10,000 | 10.702 | 9,010,662 | 251,814 | 76,309 | 295,887 | 372,196 |

Gas 取自同一条隔离链上的交易回执。`computeDirect` 只返回计算结果。提交交易已包含证明验证、状态写入和事件，最后一列只加上登记费用，不重复计算单独验证的对照交易，也不含合约部署。首个任务将任务数和完成数从零改为非零，写入开销较高。

100 轮时直接计算更省 Gas。到 1,000 轮和 10,000 轮时，登记加提交分别少用 390,680 和 8,638,466 Gas。三组数据不足以确定精确的成本交点。出证时间从调用 `prove_with_opts` 算到取得完整 Receipt，包含 RTX 5080 上的证明计算、进程启动和参数加载，不含交易等待时间。

## 节点侧的修复与回归

- [交易追踪](../internal/api/debug_trace.go) 在重放第 N 块时，使用高度 N 对应的块初状态，并将只读事务保留到重放结束。[历史存储索引](../modules/utils.go) 区分 52 字节普通键和 54 字节旧键，避免截掉槽号开头的两个字节。修复后，最小复现中追踪的 Gas 从 28,852 恢复到与回执一致的 48,752。
- [事件过滤](../internal/api/filters/filter_query.go) 用 `SetBytes` 读取已编码的 32 字节主题，避免再次哈希。此前按地址能查到事件，加上正确的主题反而返回空集。
- [节点隔离](../internal/node/devp2p_adapter.go) 在监听回环地址、关闭发现且 `MaxPeers` 为 0 时，跳过额外的 Ethereum devp2p 服务。

在 N42-gov5 根目录可单独运行这四项回归测试。

```bash
go test -short -count=1 \
  -run '^(TestTraceStateReadsParentUntilReplayEnds|TestStorageIndexChunkKeyPlainAndLegacy|TestFilterCriteriaPreservesEncodedTopic|TestIsolatedDevP2P)$' \
  ./internal/api ./modules ./internal/api/filters ./internal/node
```

Gitee 原实验记录的 10 项失败属于该版本的测试基线。GitHub `zk` 分支保留了已有的主题解码实现，加入对应回归测试。移植后 `go test -short -count=1 ./internal/api` 通过。

## 复现合约实验

仓库样本来自 Gitee 提交 `44a0e97d3`，当时创世块的 Gas 上限是 30,000,000。GitHub `zk` 分支沿用当前开发链的 1,000,000,000 上限，单笔交易的 Gas 上限仍为 15,000,000。离线检查会复算三项任务的公开结果和核对交易记录。仓库只提供任务 1 的 Receipt，任务 2 和 3 的密码学复验需要另行提供对应的 Receipt。

示例位于 [examples/n42-groth16-demo](../examples/n42-groth16-demo/)。在仓库根目录执行下列命令即可编译当前检出的 N42，启动隔离链并重新出证。脚本以自身位置定位仓库，无需在仓库旁另放一份 Demo。

```bash
./examples/n42-groth16-demo/scripts/run_e2e.sh
```

本次使用 Linux x86-64、Go 1.25.7、Python 3.12、CUDA 和 RTX 5080。运行前准备好 `rustup`、RISC Zero Rust 1.94.1（`rustc +risc0 -V`）和 `~/.local/share/svm/0.8.28/solc-0.8.28`。脚本为 Host 选择 Rust 1.97.1，并检查 Groth16 参数和依赖版本。首次运行需要联网下载缺少的依赖。`strace`、`ss` 和 `nvidia-smi` 分别用于检查证明机调用、节点监听地址和 GPU。

Guest 的错误信息中会包含依赖源码的路径。为避免换个检出目录就改变 Image ID，[Guest 编译脚本](../examples/n42-groth16-demo/methods/guest-rustc.sh) 在编译时统一了路径前缀。本次在两个不同目录编译出的 Guest ELF 逐字节一致，Image ID 均为 `acfef7a6a56bf51f9ad194c5dbc5bc0c1e05b959e768f90dcc42ba581039c3ad`。修改 Guest 或更换工具链后，如果 Image ID 变化，需要重新出证。

脚本结束后，在示例目录的 `.build/evidence/results.json` 中查找 `submit-A`，可以对照 `trace.calls` 和交易回执。`restart` 和 `rpc_log_consistency` 应为 `PASS`，共 44 笔交易，其中 20 笔成功、24 笔按预期回滚。每次部署的合约地址和交易哈希都会变化。

[样本记录](../examples/n42-groth16-demo/evidence/results.json)里的交易和上表来自同一轮实验。任务 1 的 Receipt、journal 和 seal 一并保存在该目录。已有构建环境时，可分别校验本地最近一次成功运行的记录和仓库样本。

```bash
cd examples/n42-groth16-demo
./scripts/run_e2e.sh offline .build/evidence
./scripts/run_e2e.sh offline evidence
```

离线复验会核对任务 1 的 Receipt、journal、seal 和 CPU 计算结果，不启动节点。重新出证的结果写入 `.build/evidence/`，不会覆盖仓库样本。
