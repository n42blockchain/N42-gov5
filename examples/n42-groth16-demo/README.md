# N42 Groth16 示例

[Guest](methods/guest/src/main.rs) 做多轮 SHA-256，[Host](host/src/main.rs) 生成并验证 RISC Zero 证明。[OffchainComputeDemo](contracts/OffchainComputeDemo.sol) 在本地 N42 开发链上登记任务、调用 Groth16 验证器并保存计算结果。输入和结果公开。

按[环境要求](../../docs-n42/GROTH16_ONCHAIN_VERIFICATION.md#复现合约实验)准备好工具链后，在本目录执行以下命令。

```bash
./scripts/run_e2e.sh
```

脚本使用本仓库的 `cmd/n42`。完整运行会构建程序，启动本地链，发送交易并重启节点核对回执和事件。运行结束后节点自动停止。

| 命令 | 用途 |
| --- | --- |
| `./scripts/run_e2e.sh build` | 准备依赖，编译节点、证明机、Host 和 Guest，运行相关测试 |
| `./scripts/run_e2e.sh smoke` | 生成一份小规模证明，检查 GPU 和证明参数的使用情况 |
| `./scripts/run_e2e.sh offline evidence` | 用已构建的 Host 校验随仓库提供的任务 1 样本 |
| `./scripts/run_e2e.sh offline .build/evidence` | 校验本地最近一次完整运行的任务 1 样本 |

[完整实验记录](evidence/results.json)和同目录的Receipt、journal、seal来自同一轮运行。新结果写入 `.build/evidence/`，历史运行保存在 `.build/evidence-*/`。Git 会忽略构建目录和运行输出。
