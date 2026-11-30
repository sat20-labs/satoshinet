# BTC Lucky Mining

本文定义待实现的公共通道自动分账方案。链上没有需要迁移的 Lucky Mining 结果，本次直接切换到以下格式和流程。

## 矿工配置与 Bitcoin 出块

- 节点和 PWA 共用 Go 矿工。矿工只填写当前网络的**聪网收款地址**。节点配置项为 `btcluckyrewardaddr`，PWA 在挖矿页面填写或选用钱包的聪网地址。聪网 PoS 的 `miningpubkey` 和 `miningaddr` 沿用原有用途。
- 提供模板的 L1 索引器绑定实际服务的 Core。矿工从可信的服务配置得到该 Core 和 Bootstrap 的公共通道地址。该地址用于 Bitcoin coinbase 的全额奖励输出，收款方在矿工开始计算该模板时确定。
- Coinbase 输入脚本在区块高度、`satoshinet` 标记和 8 字节 `extraNonce` 后，用一个规范的数据推送编码矿工收款地址对应的聪网付款脚本。校验脚本类型、编码和 Bitcoin coinbase 输入脚本长度。交易 ID 和区块 Merkle 根绑定收款脚本与公共通道奖励输出。

### 模板与广播

1. 从 L1 索引器的 `GET /btc/lucky/template` 读取父块、版本、时间、bits、target、coinbase 金额、witness commitment、按序排列的交易和 coinbase 的 Merkle 分支。轮询发送 `If-None-Match`，模板相同返回 HTTP 304。
2. 各 worker 从随机的 64 位 `extraNonce` 起点取得不同序列，构造 coinbase，更新 Merkle 根，再搜索区块头 nonce。新模板下载期间可继续计算已缓存的模板。
3. 命中后，用 BIP22 JSON-RPC 2.0 的 `submitblock` 把含 witness 的完整区块提交到 `POST /v3/bitcoin/block/submit`。`params[0]` 是完整区块的十六进制字符串。原端点暂不可用时，向备用索引器提交同一完整区块，保留原公共通道地址和矿工收款脚本。
4. 收到 accepted 或 duplicate 回执后核对该高度的 Bitcoin 主链区块哈希。下载模板和提交区块默认各有两分钟时限。所有提交端均暂不可达时可重试同一块，停矿会取消传输并释放内存中的候选块。

### 节点配置示例

以下示例适用于实现本方案后的构建。

```ini
btcluckymining=1
btcluckyrewardaddr=YOUR_SATOSHINET_ADDRESS
btcluckyminingjobs=1
btcluckymininglowpriority=1
btcluckymininglowprioritysleep=1ms

indexerscheme=http
indexerhost=127.0.0.1:8009
indexerproxy=testnet
```

主端点负责模板归属，备用端点负责提交。切换网络时使用对应的索引器路径和聪网收款地址。

## 成熟后自动分账

1. Core 从公共通道的 Bitcoin UTXO 中发现奖励。以链上的 coinbase 为准，核对 `satoshinet` 标记、收款脚本、原始 outpoint、金额、公共通道脚本、未花费状态，以及当前主链的区块哈希和确认数。成熟度沿用 L1 索引器 `share_rpc.bitcoin.coinbase_maturity`，通过 `/btc/lucky/info` 提供。默认 100 个确认，隔离测试链按其配置执行。
2. Core 在成熟后签发一笔输出绑定的 AnchorTx，直接分配 coinbase 全额。聪网输出按矿工 85%、提供模板的 Core 10%、Bootstrap 5% 排列。服务费以聪为单位向下取整，余数归矿工，相同脚本合并并保留第一次出现的顺序。矿工直接收到普通聪网余额，分账由这一笔 AnchorTx 完成。
3. 复用现有 `AscendData` 和 funding outpoint 的唯一性校验。重启或暂时广播失败后，从当前主链和已有 Anchor 记录继续处理。成熟前被重组移除的奖励退出待结算列表。Anchor 已确认后，深度 Bitcoin 重组仍可能影响其抵押来源，BTC 区块高度与哈希用于核验来源状态。
4. 原始 Bitcoin coinbase 留在公共通道作抵押。待结算奖励由公共通道的 Lucky 入口独占处理，公共通道通用 Anchor 和选币也须避免提前消费或以普通资金绕过分账。结算后按现有公共通道规则管理其抵押。原始 BTC 由 Core 和 Bootstrap 的 2-of-2 控制，矿工控制 AnchorTx 支付到自己地址的聪网余额。

Lucky 识别、成熟度和分账校验留在公共通道奖励流程和公共资金准入边界。删除私人通道的 Lucky 专用过滤、矿工共签和手动 Claim。私人通道的正常资产操作沿用各自的输入、资产和承诺校验。

聪网节点启动时从配置的同网络 L1 索引器读取一次成熟度。读取未完成或未取得有效值时，只拒绝 Lucky 分账，不影响普通交易。分账入池前，节点先通过 `/v3/utxo/info/:utxo` 按索引器视图确认输出未花费，并核对 coinbase 的区块位置、金额和脚本；再通过 `/v3/bitcoin/tx/evidence/batch` 取得交易原文、区块信息和确认数，本地解码核对币基承诺及分账规则。两次查询均在内存池全局锁外执行；它们是各自时点的观察，不构成 Bitcoin 链的原子快照，本步骤不额外查询区块或处理重组。已确认的聪网区块回放不发起 L1 查询，Core 对抵押的后续检查及结算历史不变。

## 中奖记录与钱包展示

- PWA 区分 Bitcoin 已确认、等待成熟、已成熟且等待自动分账、已到账。成熟不代表 AnchorTx 已广播；已到账时显示 AnchorTx ID 和矿工实收金额。
- AnchorTx 复用 `CONTENT_TYPE_BTC_LUCKY` 标记及输出绑定签名。标记记录 Bitcoin 区块高度、哈希，现有 funding outpoint 唯一地绑定币基输出。收款地址和实收金额由首个分账输出取得，服务 Core 从公共通道身份取得。
- 中奖历史复用 `AscendData.BTCLucky` 和索引回滚路径，按聪网收款地址查询。`GET /{network}/v3/btc/lucky/blocks?address={satsnetAddress}&start=0&limit=20` 返回已确认的分账 Anchor。省略 `address` 时查询全部；汇总涵盖所有匹配记录。总奖励按 coinbase 全额记，矿工实收以对应输出为准。

## 验收

- 在 Bitcoin Regtest 验证 coinbase 的公共通道输出、收款脚本承诺、成熟前等待和 Bitcoin 重组。备用提交保留同一 coinbase。
- 验证成熟后仅一笔 AnchorTx，输出脚本、85/10/5 金额、合并结果、聪网确认及到账余额一致。重启后同一 outpoint 只结算一次。
- 在 Transcend 模拟环境跑私人通道混合资产回归，重点覆盖 BRC-20 Splicing in 签名、Expand、Lock/Unlock，并核对公共通道普通资金处理与 Lucky 分账分别正常。
