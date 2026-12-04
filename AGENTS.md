# SatoshiNet 节点

跨项目联调遵循 `~/github/AGENTS.md`。架构见 `docs/architecture-notes.md`，安装部署见 `install/guide.md`。

- 节点基于 btcd fork。共识、内存池、网络和脚本分别从 `blockchain/`、`mempool/`、`peer/` 和 `txscript/` 入手。SAT20 扩展重点看 `mining/posminer/`、`anchortx/` 和 `stp/`。
- 本仓库的 `indexer/` 负责 L2 索引，包括 ascend、descend 和 core node 状态。BTC L1 的索引实现在独立的 `~/github/indexer` 仓库。
