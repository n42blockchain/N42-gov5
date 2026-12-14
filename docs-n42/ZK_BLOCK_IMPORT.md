# N42 节点验证区块执行证明

在本地 Paris 开发链上，验证节点连续导入了 8 个区块。对照节点执行了其中的 7 笔交易，验证节点没有重放交易。逐块比对了两端的区块哈希、状态根、账户、合约存储、交易回执和日志，结果一致。

实验入口是 [n42-zkdev](../cmd/n42-zkdev/main.go)，需要显式指定 `--ethdev`。普通节点 `cmd/n42` 的启动方式不变。测试链使用固定的出资账户，只允许向指定地址转账、部署和调用 `StorageProbe`，只接收当前链头的直接子块。跨分支重组和通用合约不在本次验证范围内。

## GitHub zk 分支的验证范围

下表和计时数据来自 Gitee 提交 `63ebe99ee` 的实验。GitHub 的 Ethereum MPT 配置校验以太坊编码的回执根。此分支按该配置出块，并拒绝 Paris 之后的区块头字段和移动注册表根。只有专用进程显式开启历史检查点，普通节点不会因设置环境变量而改变写库方式。

不依赖 GPU 的回归可运行 `go test -count=1 -v ./cmd/n42-zkdev`。`TestParisStaging` 使用本地计算的 journal 验证写库、空块错配和重试。`TestParisProofRejectsInconsistentCheckpoint` 检查历史根与规范块头的绑定。真实区块 Receipt 验收仍需下文的 Linux 实验。缺少外部输入或 prlimit 时，相应测试显示 SKIP。

## 节点如何导入区块

三个节点使用相同的创世配置，各自维护独立的 MDBX 数据库。A 执行交易并出块，C 通过 `InsertChain` 正常导入同一个块。证明端从 A 读取候选块，从 B 读取父块的状态证明，再由 N42-zeth 生成 RISC Zero Receipt。B 负责验收和写库。

B 在本地通过 `POST /block` 接收候选块，通过 `POST /proof` 接收证明包。证明包包含执行证明 `Receipt`、状态差分 `Diff` 和交易执行结果 `Results`。两者按 N42 原生块哈希配对，先到的一方收到 `waiting`。等待期间不占用数据库写事务。

两份数据到齐后，[验证逻辑](../cmd/n42-zkdev/proof.go)依次做三项检查。

1. 核对创世块、规则、父块和高度，调用本机的 `n42-verify` 在 CPU 上验证 Receipt。节点固定了 `N42_ETHDEV` 的 Image ID，验证成功后取出 32 字节的 journal。
2. 检查本地状态根、历史 MPT 根和父块头中的状态根是否一致。在写事务内应用 `Diff`，重算新状态根，并核对候选块的交易、回执、Gas 和日志。
3. 用本地父块、候选块、重算的状态根和回执构造[以太坊兼容区块头](../internal/api/block_args.go)。journal 必须等于该区块头的哈希。N42 原生块哈希用于配对，不能直接拿来和 journal 比较。

[CommitParis](../internal/paris_import.go) 在提交前再次确认链头，检查分叉选择，并在同一笔事务中写入区块、状态、MPT 检查点、回执、索引和新链头。验证失败时链头保持不变，B 不会回退到 EVM 执行。

## 连续导入结果

| 高度 | 操作 | Gas 用量 | 发送方 nonce | 存储槽 0 |
| ---: | --- | ---: | ---: | ---: |
| 1 | 两笔转账 | 42,000 | 2 | — |
| 2 | 部署 `StorageProbe` | 155,425 | 3 | 0 |
| 3 | `set(1)` | 44,593 | 4 | 1 |
| 4 | `increment()` | 27,512 | 5 | 2 |
| 5 | `fail()` 回滚 | 27,395 | 6 | 2 |
| 6 | 空块 | 0 | 6 | 2 |
| 7 | 空块 | 0 | 6 | 2 |
| 8 | `set(0)` | 22,681 | 7 | 0 |

第 3 块提交后，B 用原数据目录重启。生成第 4 块证明时，证明端向 B 请求了合约的存储证明，`increment()` 将槽值从 1 改为 2。第 8 块清零后，再用 `eth_getProof` 查询第 3 块，仍能读到 1。

第 5 块的 `fail()` 先写入 99，发出事件，随后执行 `REVERT`。B 保存的回执状态为 0，日志为空，槽值保持为 2。发送方的 nonce 增加到 6，Gas 正常扣除。

第 6、7 块都是空块，状态根相同。测试中把第 6 块证明包的外层哈希和高度改成第 7 块的值，B 返回 `journal mismatch`，链头停在第 6 块。重启并提交第 7 块自己的证明后，导入成功。

[执行计数](../internal/paris_audit.go)按原生块哈希记录。B 的串行执行、并行执行、交易执行和回退次数均为 0。首轮 8 个块中，B 从收齐数据到返回提交成功的耗时中位数为 23.575 ms，C 的 `InsertChain` 为 10.866 ms。B 的计时不含生成证明和等待数据的时间。这组小块上，直接执行更快。

## 复现

将 `N42-gov5`、`N42-zeth` 和 `risc0` 放在同一父目录下。N42-zeth 需要包含 `n42-verify`，且 `cli prove` 支持 `--receipt-out` 和 `--split-compression`。先准备好 `../risc0/target/release/r0vm`。本次使用 Linux、CUDA、Go 1.25.7、Rust 1.94.1、RISC Zero guest 工具链、Python 3.12 和 solc 0.8.19。脚本会校验合约字节码，编译器版本需保持一致。

验证器用 `/usr/bin/prlimit` 限制资源占用。在 N42-gov5 根目录执行以下命令，按实际安装位置调整 `PATH`。

```bash
export PATH="$HOME/.cargo/bin:/usr/local/cuda/bin:$PATH"
unset RISC0_DEV_MODE N42_MPT_HISTORY_PROOFS
(
  cd ../N42-zeth &&
  cargo build --locked --release -p zeth-host --bin cli --bin n42-verify \
    -p zeth-rpc-proxy --bin zeth-rpc-proxy
)
go build -o build/bin/n42-zkdev ./cmd/n42-zkdev
python3 -u scripts/zkdev.py
```

[测试脚本](../scripts/zkdev.py)会创建临时数据目录，启用历史 MPT 证明，并交替测试先收块和先收证明两种顺序。检查输出中的 `MATCH`、`RESTART` 和 `HISTORICAL`。连续导入、错误输入、写入失败回滚和重试等检查全部通过后，最后一行是 `PASS all`。
