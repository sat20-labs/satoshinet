# SatoshiNet 节点

遵循 `~/github/AGENTS.md`。架构见 `docs/architecture-notes.md`，安装部署见 `install/guide.md`。

**构建前核对目录。** 当前 `build_core.sh` 和 `build_miner.sh` 会切到主线 `satoshinet` 并在那里写入程序和插件，后者还引用主线 `sat20wallet/sdk/plugin`。验证开发分支时先核对工作目录、依赖的 `go.mod` 和输出路径，不要直接用这两个脚本构建 `_dev` 产物。

- 节点基于 btcd fork。共识、内存池、网络和脚本分别从 `blockchain/`、`mempool/`、`peer/` 和 `txscript/` 入手。SAT20 扩展重点看 `mining/posminer/`、`anchortx/` 和 `stp/`。
- 本仓库的 `indexer/` 负责 L2 索引，包括 ascend、descend 和 core node 状态。BTC L1 的索引实现在独立的 `~/github/indexer` 仓库。
