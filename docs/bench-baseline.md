# 迭代 0 基线（characterization 测试 / 弱网代理 / CI / benchmark）

> 对应 [PLAN.md](../PLAN.md) 的「迭代 0：地基」。
> 记录时间：2026-12-12；**本文件只记录基线，不代表 v0.0.3 的行为是正确目标**。

## 0. 环境与执行命令

| 项 | 值 |
| --- | --- |
| 机器 | Windows，Intel i5-11400F @ 2.60GHz（12 逻辑核） |
| Go | go1.25.0 windows/amd64，`CGO_ENABLED=0`（本地无法跑 `-race`） |
| 模块 | `github.com/mangenotwork/beacon-tower/udp`（Go 1.19 语义，零第三方依赖） |

```bash
cd udp
go vet ./...                                          # 通过
go test ./... -count=1 -timeout 300s                 # 全绿，约 11s（含 10s 集成用例）
go test -run TestIntegration -count=1 -v             # 观察丢包/重复投递基线
go test -bench . -benchmem -run '^$' -benchtime=1s   # 微基准 + 端到端吞吐
go test -cover ./... -count=1                        # 覆盖率基线

# 已知缺陷复现（默认跳过，避免 v0.0.3 让 CI 变红）
BT_KNOWN_BUGS=1 go test -run TestKnownBug -count=1 -v .
```

> 端到端 benchmark 必须带 `-run '^$'`：一旦同进程先跑过集成测试，残留客户端的 5s 心跳会
> `SendBacklog` 全局积压，污染吞吐测量（原因见 §4.2 的 REL-13 实测）。

## 1. 测试资产（本次新增）

| 文件 | 类型 | 覆盖内容 |
| --- | --- | --- |
| `udp/protocol_test.go` | 单元 | 封包/解包往返（6 指令、空负载、1KB）、name/sign 补位规则、解包错误路径（空包/截断/错误密钥/垃圾字节）、zlib/gzip 往返、DES-ECB 往返与非法密钥、JSON 往返 |
| `udp/utils_test.go` | 单元 | `formatName`、int/int64↔bytes、ID 跨时钟 tick 唯一性 |
| `udp/sign_test.go` | 单元 | 签名长度/字符集、签名存取校验 |
| `udp/backlog_test.go` | 单元 | 积压增删计数、`.udb` 落盘 + `BacklogLoad` 回读（进程内模拟重启） |
| `udp/fuzz_test.go` | fuzz | `FuzzPacketDecrypt`：任意字节解包不 panic；限制输入 ≤64KiB 防 zip bomb 拖垮 fuzz |
| `udp/integration_test.go` | 集成（`!race`） | 真实 C/S：握手/在线表/Put+ACK/双向 Get/Notice；经代理的「确定性丢首个 Put」「确定性丢首个 ACK」两个弱网场景 |
| `udp/bench_test.go` | 基准 | 编解码/压缩/DES/ID 微基准 + 客户端 Put→服务端 handler 吞吐 |
| `udp/knownbugs_test.go` | 已知缺陷 | 默认跳过（`BT_KNOWN_BUGS=1` 复现）：超长包静默发送、ID 同 tick 碰撞、在线表 `name@ip` 折叠、超时误删同名节点 |
| `udp/internal/testproxy/` | 测试工具 | 仅测试用的弱网 UDP 代理：丢包/延迟/抖动/乱序/复制 + 按方向确定性丢弃（单客户端假设） |
| `udp/helpers_test.go` | 脚手架 | 启服务端/客户端、轮询等待、握手就绪探针（不直接读库内状态） |

覆盖率基线（`go test -cover ./...`）：

| 包 | 语句覆盖率 |
| --- | --- |
| `udp`（含集成） | **71.5%** |
| `udp/internal/testproxy` | **88.5%** |

> 目标（PLAN §2.3）是核心包 ≥80%。剩余未覆盖主要集中在：`Client/Server` 的异常分支、
> 信号退出路径、`ClientDiscard` 时间轮真实超时路径——这些要在 v0.1 引入可测的
> `Start/Stop` 与错误路径后才能覆盖，属于 REL-01/REL-02 的一部分。

## 2. 微基准（本机单次运行，`-benchtime=1s`）

| 基准 | ns/op | 内存/op | allocs/op | 说明 |
| --- | --- | --- | --- | --- |
| `PacketEncoder/64B` | 142,032 | 814,550 B | 33 | 每次新建 zlib writer → **固定约 800KB 分配** |
| `PacketEncoder/512B` | 150,447 | 815,938 B | 33 | 负载大小几乎不影响耗时，成本在 writer 初始化 |
| `PacketDecrypt`（512B） | 18,611 | 41,960 B | 14 | zlib reader + DES |
| `EncodeDecodeRoundTrip`（512B） | 222,923 | 857,901 B | 47 | 单条消息编解码全链路 |
| `ZlibRoundTrip`（1KB） | 205,460 | 857,275 B | 32 | 压缩+解压各新建一次 writer/reader |
| `DESECBEncrypt`（512B） | 7,979 | 1,608 B | 4 | 加密本身不是瓶颈 |
| `DESECBDecrypt`（512B） | 8,592 | 704 B | 2 | |
| `ID64` | 36.30 | 8 B | 1 | 每次新建 IdWorker（见 §4.1） |
| `EndToEndPut` | 413,343 | 1,714,857 B | 138 | **2,419 put/s**，本轮 0 lost（b.N=3879） |

**结论**：当前单客户端端到端吞吐约 **2.4k pps**，与「编解码全链路 ~223µs + 服务端反向解密」
吻合；性能瓶颈不是加密，而是**每条消息都新建 zlib writer/reader（约 800KB 分配）**。
这直接支撑 PLAN 的两项决策：
- PERF-02（池化）是必需项，不是优化项；
- 否则需要重新评估「小包是否值得压缩」（v0.2 可做 per-message 压缩开关）。

## 3. 集成基线（`testproxy` 确定性丢包）

| 场景 | 观测 | 含义 |
| --- | --- | --- |
| 基础链路（握手/Put+ACK/双向 Get/Notice） | 0.11s 内全部通过 | 协议骨架可用 |
| 首个 `Put` 被确定性丢弃 | **4.79s** 后靠 5s 心跳的 `SendBacklog` 补发成功 | 目前没有在线重传，恢复延迟 ≈ 心跳周期 |
| 首个 ACK 被确定性丢弃 | **4.99s** 后积压清空，服务端 handler 执行 **2 次** | 确认丢失 → 重复业务执行（无去重） |

这两条就是 v0.2 的验收基线：REL-08 在线重传应把恢复降到亚秒级，REL-07 去重应把
「handler 执行次数」稳定为 1。

## 4. 测试过程中发现/确认的缺陷（本轮不修，已登记到 PLAN）

### 4.1 ID 生成器在同一次时钟 tick 内完全重复（REL-04，比计划估计更严重）

```text
环境 Windows；coarse wall clock ≈ 15.6ms
100,000 次并发 ID64()          → 只有 11 个唯一值（99,989 个重复）
2,000 次紧循环 ID64()          → 只有 1 个唯一值
间隔 25ms 的 10 次 ID64()      → 全部唯一
```

影响：`GetDataMap` / `NoticeDataMap` / `backlog` 全部以 ID 为主键。同 tick 生成的
Put/Get/Notice 会互相覆盖主键，导致 ACK 删错、应答串包、积压丢数据。
复现：`BT_KNOWN_BUGS=1 go test -run TestKnownBug_ID64BurstCollisions -v .`
（Linux 上时钟分辨率高，碰撞不必然出现，因此该用例默认跳过、只作为手动复现工具。）

### 4.2 包级 `backlog` 让同进程多客户端互相偷数据（REL-13 / C6，实测确认）

集成测试最初按「每个用例一个新 client」写，结果随机失败；改成单 client 后稳定。
原因：`backlog` 是包级全局，客户端 A 的 5s 心跳回包会触发 `SendBacklog`，把客户端 B
**尚未确认**的数据发给 A 自己的服务端，A 收到 ACK 后调用 `backlogDel` 删除 B 的条目。

实测证据：
- 「首个 Put 被丢」用例失败时 `putN=0`、`backlog=1`——积压被别的 client 删了；
- 「ACK 丢失」用例在 1.57s 就「清空」且 handler 只执行 1 次——同样是被别的 client 确认了。

因此当前集成测试强制「整个包只有 1 个 client」，并在 `integration_test.go` 头部写明
`-count>1` 不可用，等 v0.2 REL-13 把状态实例化后解除。

### 4.3 超长负载静默发送（REL-03）

4000B 随机负载：`PacketEncoder` 返回 `err=nil`、wire=4039B；两侧读缓冲 1500/1024。
复现：`BT_KNOWN_BUGS=1 go test -run TestKnownBug_PacketEncoderOversizeNotRejected -v .`

### 4.4 在线表同名同 IP 折叠、超时误删同名节点（REL-11）

用 `clientJoin` 直接构造两个同 IP/同 name/不同端口的节点：在线表只有 1 条；
`ClientDiscard` 一次调用删掉该 name 下全部连接。
复现：`BT_KNOWN_BUGS=1 go test -run TestKnownBug_OnLineTable -v .`
（真实多客户端场景下同样成立，见 `docs/` 与最终汇报。）

## 5. 如何更新本文件

- 任何影响性能的改动（压缩策略、加解密、分片、worker pool）合并后，重跑 §0 的三条命令，
  用同样的表格更新数字，并在 PR 描述里引用本文件。
- benchmark 数字受机器影响，只做**同机前后对比**；跨机比较没有意义。
- 已知缺陷修复后：把 `knownbugs_test.go` 对应用例转成正式断言（去掉 skip 包装），
  同步更新 §4 的说明与 `integration_test.go` 的构建约束。

## 6. 与 CI 的对应关系

| CI job | 覆盖本文件的哪一部分 |
| --- | --- |
| `format` | 新测试文件必须 gofmt 干净 |
| `test`（ubuntu × 1.19/1.21/stable） | `-race` 跑单元/代理（集成带 `!race` 被排除） |
| `test`（ubuntu stable） | 额外一次非 race `go test ./...`，**真正执行集成测试** |
| `test`（windows/macos） | Windows 不带 race（无 cgo），含集成测试；macOS 带 race |
| `bench` | 每次 push 归档 benchmark 输出（暂无阈值） |
| `fuzz-nightly` | 每天 60s `FuzzPacketDecrypt` |
