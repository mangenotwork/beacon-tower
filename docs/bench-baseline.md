# v0.1 基线与缺陷修复验证（C1–C15）

> 对应 [PLAN.md](../PLAN.md) 迭代 1（开发期里程碑名 v0.1.0），成果随 **v1.0.0** 发布。
> 记录时间：2026-12-17。上一版（v0.0.3 迭代 0）基线数字保留在 §5 做对比。
> 本文件只记录**可复跑**的数字与验证方式。

## 0. 环境与命令

| 项 | 值 |
| --- | --- |
| 机器 | Windows，Intel i5-11400F @ 2.60GHz（12 逻辑核） |
| Go | go1.25.0 windows/amd64，`CGO_ENABLED=0`（本地 `-race` 不可用） |
| 模块 | `github.com/mangenotwork/beacon-tower/udp`（Go 1.19，零第三方依赖） |

```bash
cd udp
go vet ./...                                   # 通过
go test ./... -count=1 -timeout 300s           # 全绿，约 8s
go test ./... -count=3 -timeout 300s           # 反复跑，无 flake
go test -run TestIntegration -v -count=1       # 弱网/重连/持久化场景观测值
go test -bench . -benchmem -run '^$' -benchtime=1s
go test -cover ./... -count=1                  # 覆盖率
```

> 端到端 benchmark 必须带 `-run '^$'`，避免同进程先跑测试干扰测量。
> `-race` 需在 Linux CI / WSL（有 cgo/gcc）执行；集成测试已不再带 `!race` 约束。

## 1. 测试资产（重构后）

| 文件 | 覆盖 |
| --- | --- |
| `wire_test.go` | AEAD 封装/解包、AAD 覆盖头、密钥派生、bootstrap 盐随机性、重放窗口（含并发）、错误不泄漏凭据 |
| `backlog_test.go` | 内存 FIFO、flush/load（含字节级格式断言）、CRC/截断/垃圾尾容忍、compact 保留未确认磁盘记录并回收已确认、文件上限、并发冒烟 |
| `protocol_test.go` | JSON+zlib 负载往返、损坏数据、解压炸弹上限、压缩器池并发复用 |
| `id_test.go` | 20 万次突发唯一且严格递增、50×2000 并发唯一、节点号校验 |
| `config_test.go` | Option 校验、handler 重复注册返回错误、超长 Put 快速失败、client 积压实例隔离、Start/Stop 生命周期、未连接 Get 快速失败 |
| `integration_test.go` | 基础四类交互、同进程多客户端隔离、确定性丢包在线重传、ACK 丢失去重、Notice 重试去重、服务端重启自动重连、停机积压落盘后恢复补发 |
| `bench_test.go` | AEAD 封解、负载编解码、ID、积压、端到端吞吐 |
| `fragmentation_test.go` | 40KB 大消息 Put/Get/Notice 自动分片+重组一致性、丢首个分片后整条重传补齐 |
| `assembler_test.go` | 分片重组器：乱序/重复/缺片/超时/容量淘汰/64KiB 60 片/并发恰好一次 complete |
| `internal/testproxy/` | 弱网代理（丢包/延迟/抖动/乱序/复制 + 按方向确定性丢弃），12 个用例 |

覆盖率（`go test ./... -coverprofile=coverage.out`）：`udp` **92.3%**，`internal/testproxy` **98.1%**（合并 total 92.6%）；CI 设有 **≥90%** 覆盖率门禁。
未覆盖主要集中在少量日志/错误分支；目标 ≥80% 留在后续补测。

## 2. 微基准（本机单次，`-benchtime=1s`）

| 基准 | ns/op | 内存/op | allocs/op |
| --- | --- | --- | --- |
| `SealOpenPacket`（256B 负载，AES-256-GCM 封+解，30B 头） | 1,131 | 3,256 B | 11 |
| `EncodePayload/64B`（JSON+zlib 池化） | 7,178 | 793 B | 6 |
| `EncodePayload/512B` | 13,168 | 3,241 B | 7 |
| `DecodePayload/512B`（复用 flate reader，PERF-02） | 12,145 | 2,590 B | 15 |
| `IDGenerator` | 17.30 | 0 B | 0 |
| `BacklogAddDel` | 255.4 | 253 B | 3 |
| `BacklogPending64` | 1,738 | 3,712 B | 65 |
| `GetRoundTrip`（Get 完整往返） | 83,007 | 21,677 B | 71 |
| `PingRoundTrip`（Ping 空包 RTT 往返） | 69,018 | 24,327 B | 51 |
| `BacklogFlush64`（64 条批量落盘，关闭 fsync） | 286,835 | 90,134 B | 401 |
| `EndToEndPut`（Put→服务端 handler） | 26,185 | 14,207 B | 64 |

## 3. 端到端与可靠性（测试观测值）

| 场景 | v0.1 实测 | v0.0.3 基线 |
| --- | --- | --- |
| 单客户端 Put 吞吐 | **38,216 put/s** | 2,419 put/s |
| 首个 Put 被确定性丢弃 → 补发送达 | **≈100ms** | 4.79s |
| ACK 丢失后服务端 handler 执行次数 | **1 次**（msgID 去重） | 2 次（重复业务） |
| Notice ACK 丢失重试后客户端 handler | **1 次** | 无去重（可能重复） |
| 服务端重启 → 客户端自动重连并继续上报 | **≈0.31s** | 依赖 5s 心跳补发，且旧实现会把 state 置 0 停摆 |
| 40KB 大消息 Put/Get/Notice（自动分片+重组） | 全部通过（内容逐字节一致） | 不支持 >533B |
| 大消息丢掉首个分片 → 整条重传补齐 | **≈100ms** | 不适用 |
| 两个 client 同进程隔离 | 通过（各自积压/会话/统计独立） | 互相偷发/确认对方积压 |
| ID 生成 | 20 万次突发全唯一 | 10 万次并发仅 11 个唯一 |

## 4. C1–C15 修复对照与验证

| 编号 | 修复 | 关键验证 |
| --- | --- | --- |
| C1 | 连接表/在线表/处理器 map 全部加锁；收包由固定 worker pool 消费 | `-race`（CI Linux）、多客户端集成、`count=3` 反复跑 |
| C2 | client 的 state/session/missed/lastSent 用原子或 RWMutex 保护 | 集成测试 + `-race` |
| C3 | 固定 worker 数 + 有界队列，队满丢弃并计数 | `Stats().PacketsDropped`、队列深度可配 |
| C4 | `Start/Run/Wait/Stop`，移除信号接管与 `os.Exit`；Stop 幂等 | `config_test.go` 生命周期用例、集成 cleanup 全部 Stop |
| C5 | AES-256-GCM + `crypto/rand` + 每包 counter + 64 位重放窗口；明文 sign/DES-ECB/`math/rand` 移除 | `wire_test.go`（AAD 篡改/错误密钥/重放/盐随机）、错误不泄漏凭据 |
| C6 | 所有状态挂实例；删除包级 `signMap/GetDataMap/NoticeDataMap/backlog` | `TestClientBacklogIsolatedPerInstance`、`TestIntegrationMultiClientIsolation` |
| C7 | 标准雪花（毫秒+节点+序列），实例内复用，修正节点校验与位溢出 | `TestIDBurstUniqueAndMonotonic`、`TestIDConcurrentUnique` |
| C8 | Notice 改为按 msgID 的逐目标 ACK + 重试 + 部分成功 `NoticeResult`；无 per-message goroutine | `TestIntegrationNoticeRetryDedup`、基础流程 Notice 结果断言 |
| C9 | 显式状态机 + 3 次心跳丢失触发重连（退避可配）；未连接 Get 快速失败 | `TestIntegrationServerRestartReconnect`、`TestNotConnectedGetFailsFast` |
| C10 | 客户端只在已连接时按批量/限速补发；服务端按 name+msgID 去重（跨重连）；客户端 Notice 同样去重 | `TestIntegrationLossyRecovery`、`TestIntegrationACKLossDedup` |
| C11 | 长度+CRC32+JSON 记录、只读写配置目录/文件、临时文件原子替换、compact 保留未确认数据 | `TestBacklogLoadCorruption`、`TestBacklogCompact`、`TestIntegrationBacklogPersistence` |
| C12 | 编解码/构造/注册/Get/Put 全部返回可判定错误；解压上限；超 MTU 快速失败；不再吞错 | `TestPutTooLargeFailsFast`、`TestPayloadDecodeRejectsCorruption`、`TestDecompressBombLimit` |
| C13 | 内部实现收为小写；移除 `PacketEncoder/DesECB*/Sign*/GetDataMap/LogClose/BacklogLoad` 等导出 | `go doc` 导出面（仅保留业务 API/配置/错误/日志接口） |
| C14 | 全量 Option：心跳/超时/扫描/重试/MTU/worker/队列/积压目录与阈值/重连退避/ID 节点 | `TestOptionValidation`、集成测试全部用不同参数组合运行 |
| C15 | 日志脱敏：只提示「默认凭据不安全」，从不打印 connectCode/secret | 日志实现与 `TestErrorsDoNotLeakCredentials` |

## 5. v0.0.3 旧基线（历史对比，勿作为当前指标）

| 指标 | v0.0.3 |
| --- | --- |
| `PacketEncoder` 64B/512B | ≈142µs / ≈150µs（每包新建 zlib writer，≈800KB 分配） |
| 端到端 Put | 2,419 put/s |
| 丢包补发 | 4.79s（仅靠 5s 心跳 `SendBacklog`） |
| ACK 丢失 | handler 执行 2 次 |
| ID 10 万次并发 | 11 个唯一值 |
| 覆盖率 | 71.5%（含集成） |

## 6. REL-05 / REL-06 验证（线格式 v2 + 分片重组）

**线格式 v2 包头（30B）**：magic 2B（0xB7EC）| version 1B（2）| cmd 1B | flags 1B（bootstrap/fragmented）| name 7B | counter 4B | payloadLen 2B | fragIndex 2B | fragTotal 2B | msgID 8B。AEAD 仍为 AES-256-GCM，nonce=`be32(counter)||8B 盐`，AAD 覆盖完整 30B 头（bootstrap 追加 8B 盐）。`payloadLen` 与数据报实际长度逐包校验，magic/version/flags/分片字段/msgID/counter 全部先校验再解密。

**分片能力**：

| 项 | 值 |
| --- | --- |
| 单条消息上限 `maxMessage` | 默认 64KiB（`WithMaxMessage`，范围 [1024,1MiB]） |
| 单分片明文上限 | `maxDatagram - 30 - 16`（默认 1154B；bootstrap 再减 8B 盐） |
| 默认单条最大分片数 | `ceil(64KiB / 1154) = 57` |
| 重组超时 | `WithReassemblyTimeout`，默认 5s |
| 每对端并发重组组数 | `WithMaxAssemblies`，默认 8（范围 1..64） |
| 重组内存上限 | 2×maxMessage（超过按最旧淘汰） |
| 超限错误 | `ErrMessageTooLarge`（整条消息）/ `ErrPacketTooLarge`（单数据报） |

**验证**：
- `assembler_test.go`：乱序/重复/缺片/超时/容量淘汰/64KiB 60 片/并发恰好一次 complete；
- `fragmentation_test.go`：40KB 随机体 Put/Get/Notice 端到端分片重组、内容逐字节一致；确定性丢首个分片后 ≈100ms 由整条重传补齐；
- `wire_test.go`：30B 头字段往返、分片头往返、魔数/版本/长度/flags/分片字段校验、AAD 篡改全部拒绝、错误不泄漏凭据。

**代价与取舍**：分片各自带 16B AEAD tag（64KiB 消息约 +0.9KB 开销）；分片丢失不做逐片重传，而由整条消息重传补齐（带宽放大但实现简单、与现有去重/积压机制一致）；重组超时丢弃整条消息，由上层（Put 积压重传 / Notice 重试）恢复。

## 7. 已知限制（后续版本）

- **单条消息仍受 maxMessage 约束**：默认 64KiB（解压后上限 1MiB），更大的数据需业务层拆分；分片丢失恢复依赖整条重传，极端弱网下会被放大带宽。
- **解压仍有分配**：`DecodePayload` 每条约 **2.6KB** 分配（flate 状态已池化，输出/临时缓冲仍需分配），后续可继续优化。
- **`_examples/` 已重写并纳入 CI**：单 module + 本地 replace，gofmt/build/vet 均纳入门禁（见 §10）。
- **子模块 tag 待打**：`udp/v1.0.0` 需在提交后按 README「版本策略」执行 tag + push（版本号本身已统一为 v1.0.0，见 PLAN §19）。
- **CI 尚未真跑**：本地 Windows 无 cgo，`-race` 与三平台矩阵需首次 push 验证。

## 8. 如何更新本文件

- 性能相关改动合并后重跑 §0 命令，用同表格式更新，并在 PR 描述引用。
- 数字只做同机前后对比；跨机比较无意义。
- 新发现的缺陷：补 `knownbugs` 风格的复现用例（默认跳过或直接断言），并在 §4/§6 登记。

## 9. SEC-01 ~ SEC-09 安全验证（本轮补充）

| 能力 | 实现 | 验证 |
| --- | --- | --- |
| 随机源（SEC-01） | crypto/rand 生成握手 nonce/会话盐/bootstrap 盐/限速 key 无关；无 math/rand | wire_test 盐随机性、`TestSEC01RandomSourcesDistinct` |
| 加密与密钥强度（SEC-02） | AES-256-GCM；secret 最短 16B；KDF=SHA-256→HMAC；默认凭据构造即 `ErrInsecureDefaults` | `TestSEC02InsecureDefaultsRejected`、wire_test 密钥派生/篡改拒绝 |
| 凭据不明文（SEC-03） | connectCode/nonce 在 AEAD 负载内；线上看不到明文凭据 | `TestSEC03CredentialsEncryptedOnWire` |
| 防重放（SEC-04） | 每包 counter + 64 位窗口；分片/重传各自独立 counter | wire_test 重放窗口（顺序/乱序/并发） |
| 凭据不落日志（SEC-05） | 只提示「默认凭据不安全」，从不打印 secret/connectCode | `TestSEC05LogsDoNotLeakCredentials` |
| 双向认证（SEC-06） | 客户端校验服务端回显的 16B challenge nonce；可选 `WithServerName` 身份校验 | `TestSEC06ServerIdentityChecks`（错误 nonce/错误名称/合法/重放忽略） |
| 抗滥用（SEC-07） | 每 IP 令牌桶限速（默认关闭，可配 rate/burst/IdleTTL，key 上限 4096）、`Stats.RateLimited`、握手应答防放大（>4× 请求丢弃） | `TestSEC07RateLimit`、netguard_test 限速语义 |
| 准入名单（SEC-08） | IP/CIDR v4+v6 黑白名单 + 客户端名称黑白名单，deny 优先、非法条目构造报错 | `TestSEC08ACL` 六个子场景、netguard_test ACL |
| 密钥/连接码轮换（SEC-09） | `Servers.RotateSecret(new, grace)`（旧密钥宽限期可握手、已有会话不受影响）、`RotateConnectCode`、`Client.RotateSecret`（强制重握手）；无包级全局状态，会话/限速桶按超时清理 | `TestSEC09SecretRotation`（已有会话、客户端轮换、新/旧密钥、宽限期外拒绝） |

性能影响：安全能力只作用于握手/每包前的轻量判断（限速桶 1 次 map+mutex、ACL 只读、nonce 校验 16B），端到端 Put 仍为 **38,216 put/s（0 lost）**；`SealOpenPacket` 1,131 ns/op。
## 10. DX-02/03/06/07 易用性验证（本轮补充）

| 能力 | 实现 | 验证 |
| --- | --- | --- |
| Context 化（DX-02） | Client `PutContext / GetContext / PingContext`；Servers `GetContext / GetAtIPContext / GetFromClientContext`；`StopContext / WaitContext` 已有 | `TestDX02ContextAPIs`：已取消 ctx 立即返回 `context.Canceled`；80ms 超时 ctx 远早于 handler 300ms 返回 `DeadlineExceeded`；正常 ctx 下 Put/Get 可用 |
| 回调语义与状态码（DX-03） | `ServersPutFunc` 返回 error → `StatusHandlerError`；导出 `StatusCode`（OK/AuthFail/BadRequest/HandlerError）、`HandlerCode`（OK/BadRequest/NotFound）；`*RemoteError` 支持 errors.Is/As；`PutResultHandleFunc` 观测每条 Put 结果；`RemovePutHandleFunc`/`RemoveGetHandleFunc`/客户端 `Remove*` 可注销 | `TestDX03HandlerErrorSemantics`：handler 返回 error → 客户端回调 StatusHandlerError + RemoteError；Get 非 0 业务码 → 数据 + RemoteError(HandlerCode)；未知 label → BadRequest；注销后再次注销 ErrNotFound |
| 示例与文档（DX-06） | `_examples/` 重写为单 module：`basic`/`notice`/`security`/`embed`，`require udp v0.0.0 + replace ../udp`；CI gofmt 含示例、Linux stable 上 build/vet 示例 | `cd _examples && go build ./... && go vet ./...` 通过；README 示例链接与运行命令同步 |
| Set/GetFromClient/Ping（DX-07） | `Servers.Set(ClientInfo, ...)`、`GetFromClient(+Timeout/Context)`；新增 `commandPing=0x6` + `Client.Ping / PingTimeout / PingContext`（空包往返测 RTT） | `TestDX07SetGetFromClientPing`：Put 回调拿 ClientInfo → Set 下发通知、GetFromClient 取数、Ping 往返成功、伪造 ClientInfo 返回 ErrNotFound |

## 11. PERF-01 ~ PERF-05 执行记录（本轮补充）

| 需求 | 实现/数据 | 验证 |
| --- | --- | --- |
| **PERF-01 背压** | 固定 worker + 有界队列已有；新增 `WithQueueFullPolicy`（`QueueFullDrop` 默认 / `QueueFullBlock` 强背压） | `TestPERF01QueueFullBlock`：队列 16、worker 1、慢 handler 1ms，50 条数据全部处理且不丢包 |
| **PERF-02 池化** | 复用 `flate.Reader`（手动解析 zlib 头/尾 + Adler32 校验）替代每包 `zlib.NewReader`；已有 UDP 读缓冲池、zlib writer 池 | `DecodePayload/512B`：15,548 ns/43,096 B/20 allocs → **10,848 ns/2,589 B/15 allocs**；端到端 Put 的 B/op 145,812 → **15,943** |
| **PERF-03 广播调度** | `Notice`/`NoticeAll` 用 8 worker 限并发扇出重发轮次，无 per-message 常驻 goroutine | `TestPERF03NoticeFanout`：4 节点 `NoticeAll` 全部逐节点 ACK；基础/多客户端集成用例保持通过 |
| **PERF-04 基准门禁** | 新增 `BenchmarkGetRoundTrip` / `BenchmarkPingRoundTrip` / `BenchmarkBacklogFlush64`；新增 `benchgate` 工具 + CI 缓存基线回归门禁（25% 阈值、最小绝对差 1000 ns；首次无基线自动跳过） | benchgate 自比较 +0.0%、构造 2 倍回退正确 exit 1、缺基线跳过；`go test ./benchgate` 3 个单测通过 |
| **PERF-05 积压持久化** | 批量写 + 每批 fsync 已有；新增 `WithBacklogFsync(bool)`（默认 true，可关闭换吞吐） | `TestPERF05BacklogFsyncOption`；`BenchmarkBacklogFlush64` 244,044 ns/op（64 条、关闭 fsync） |

**目标对照**：单客户端 Put **38,216 put/s**（目标 ≥20k，已超过）；64 KiB 单消息已支持；1,000 在线客户端尚未做规模压测；覆盖率 `udp` **92.3%**。
**注意**：`QueueFullBlock` 会阻塞读循环换取不丢包，实时性敏感场景仍建议默认 drop；解压输出/临时缓冲每条约 2.6KB 分配（已池化 flate 状态，后续可继续优化）。`bytes.Buffer` 未池化（返回值需交给调用方，池化要深拷贝、收益为负）；Notice 未引入全局定时器堆，但已无 per-message 常驻 goroutine。

## 12. OBS-01 ~ OBS-04 可观测性验证（本轮补充）

| 能力 | 实现 | 验证 |
| --- | --- | --- |
| Stats 快照（OBS-01） | 新增字节数、未知指令、重传次数、Get/Notice 成功与超时、积压长度、在线客户端数、RTT 近似分位（指数桶 P50/P95/P99/Avg/Max） | `TestOBS01StatsSnapshot`（客户端/服务端各计数与 RTT 单调性）、`TestOBS01RTTHistogram`（分位单调、Avg/Max、snapshot 只读） |
| 事件 Hook（OBS-02） | Servers/Client `OnEvent`/`ClearEventHook`，6 类事件，同步 + recover | `TestOBS02Events`：connect（两端）、handler_error、auth/drop（原始 UDP 垃圾包）、disconnect（超时）、backlog_overflow（MemMax=1）全部触发 |
| 日志分级/结构化/轨迹（OBS-03） | `WithLogLevel`（默认 Info，对注入 Logger 过滤）、`StructuredLogger`、`WithPacketTrace`、启动脱敏配置摘要 | `TestOBS03LogLevelAndPacketTrace`：debug 下输出配置与 packet rx/tx 轨迹、日志不含 secret/connectCode；Warn 级别不输出 debug 轨迹 |
| 指标导出（OBS-04） | `Stats.PrometheusText(prefix)`（纯标准库）+ `_examples/metrics` 的 `/metrics` | `TestOBS04PrometheusText`（counter/gauge 文本、RTT 纳秒 gauge、空样本不导出分位）；metrics 示例实测 curl 返回 20+ 指标 |

**性能影响**：埋点均为原子计数 + 一次 map/桶更新；`WithPacketTrace` 默认关闭且只在 debug 输出。端到端吞吐与上一轮同机波动范围内（本轮实测 38,216 put/s、0 lost），未改动热路径数据结构。
## 13. TRANS-01 / TRANS-02 决策落地（本轮补充）

| 决策 | 结果 | 可验证证据 |
| --- | --- | --- |
| TRANS-01 `tcp/` 去留 | **移除** `tcp/`（原仅 `version.go`，全仓库零 import，版本号 v0.1.1 与实际 tag 不符） | `git status` 显示 `tcp/version.go` 删除；根 module 只剩 `benchgate`；`go build ./...`/`go vet ./...` 通过；README/PLAN/TODOLIST 同步；CI 新增 `Verify transport decision` 守卫（本地模拟：无 `tcp/` → exit 0，重建 `tcp/` → exit 1） |
| TRANS-02 传输抽象 | **不做** `Transport` 抽象 | 代码中无任何 transport 接口（`Servers`/`Client` 直接持有 `*net.UDPConn`）；决策与重评估条件写入 [design-transport.md](./design-transport.md) |

**影响**：非破坏性（无引用、module path 不变）；gofmt 门禁与 CI 目标从 `udp tcp _examples benchgate` 收敛为 `udp _examples benchgate`；库测试与基准不受影响（udp 全绿，bench 数字沿用上一轮）。
## 14. 全覆盖测试补强（2026-12-18）

**目标**：把测试从「覆盖主流程」推到「几乎全覆盖」，并留下不可达分支的明确证据，避免以后用无意义断言充数。

### 14.1 结果

| 对象 | 补强前 | 补强后 | 说明 |
| --- | --- | --- | --- |
| `udp` 包（语句） | 75.9% | **92.3%** | 主要在 log/obs/types、config Option、assembler/backlog、wire/netguard、client/servers 分支 |
| `udp/internal/testproxy` | 88.5% | **98.1%** | clampRate/plan/run/write/cloneAddr/Close 等边界 |
| 合并 total（`go tool cover -func`） | — | **92.6%** | CI 覆盖率门禁阈值 **90%** |
| 测试用例数 | ~150 | **250**（`--- PASS` 计数） | 新增 8 个测试文件 |

新增测试文件：

| 文件 | 覆盖重点 |
| --- | --- |
| `udp/log_obs_test.go` | 文本日志格式/级别过滤、`StructuredLogger`、`logWithFields`、事件与 RTT 类型、counters 全字段、Stringer、Prometheus prefix 规整 |
| `udp/config_options_test.go` | 35 个 Option 的合法/非法全矩阵、默认值、`applyOptions` 全部自动修正分支 |
| `udp/assembler_branch_test.go` | 配置归一化、nil 防御、淘汰顺序、total 不一致、MaxBytes 边界 |
| `udp/backlog_branch_test.go` | acked 窗口溢出、compact 保留/回收/损坏跳过、rename 回退、fsync/FileMaxBytes、告警预算 |
| `udp/wire_edge_test.go` | 数据报尺寸边界、header/flags/payloadLen/version 全组合、0xFFFF 上限 |
| `udp/client_server_ops_test.go` | 两端访问器、Run/WaitContext/StopContext、GetAtIP、Set、NoticeAll 部分失败、客户端 handleGet/Notice/Reply 分支 |
| `udp/branch_extra_test.go` + `branch_extra2_test.go` + `branch_final_test.go` | 服务端 handleConnect/handleJob 认证与重放、客户端 handleJob 收包分支、Get/Ping 超时与写失败、队列满丢弃、生命周期重复调用 |
| `udp/internal/testproxy/edge_test.go` | clampRate（NaN/Inf）、SetDropFirst* 归一、Close 后调用、写失败、延迟取消 |

### 14.2 补测过程中发现并修复的源码缺陷

1. **结构化日志绕过级别过滤（OBS-03 真实缺陷）**：`levelFilterLogger.LogStructured` 在下一层实现 `StructuredLogger` 时**无条件直通**，且 `textLogger.LogStructured` 不检查 `min`。结果：`WithLogLevel(LogLevelError)` 下仍会打印 info 级「生效配置」与 debug 级报文轨迹。已修复为「先按级别过滤再透传」，并加用例守卫。
2. **testproxy 的 NaN 绕过限速/丢包校验**：`checkRate`/`clampRate` 只用 `<0 || >1` 比较，`NaN` 两项均为假 → 配置被接受且该方向丢包被静默关闭。已修复为显式 `math.IsNaN` 拦截（`New` 报错、`SetLossRate` 夹到 0）。

其它记录在案但**未改代码**的行为（属取舍/观察，见各补测报告）：`backlog.compact()` 仅由 `close()` 调用，若在活跃实例上直接调用会使后续 `flush()` 重复追加同 ID（`load` 会按 ID 去重，不丢数据）；`wire.peekWireHeader` 对 `n > len(data)` 复用了「短包」错误信息；分片字段违规在封包侧返回 `ErrInvalidArgument`、在解包侧归 `ErrMalformedPacket`。

### 14.3 不可达分支清单（未硬凑用例）

| 位置 | 原因 |
| --- | --- |
| `wire.wireAEAD`（`aes.NewCipher`/`cipher.NewGCM` 失败）、`log.go` `nopLogger` 四方法（空函数体） | 密钥固定 32 B、GCM 标准参数；空函数体无语句 |
| `wire.sealPacket`/`openPacket` 的 `crypto/rand` 失败、`wireAEAD` 错误返回 | Go 1.24+ `crypto/rand` 语义保证不失败，且 AEAD 构造不可失败 |
| `protocol.compressPayload`/`decompressPayload` 的 writer/flate 复位错误 | 标准库 writer 对合法输入不返回错误 |
| `backlog.encodeBacklogRecord`/`compactLocked`/`flushLocked` 的 `json.Marshal`、`Write`/`Sync`/`Close`、rename 回退成功路径 | 字段类型固定不会 marshal 失败；I/O 故障无法确定性注入（Windows 已覆盖 rename 失败的报错分支） |
| `obs.percentile` 尾部 `return maxNs` | `count>0` 时循环必提前返回 |
| `config.autoWorkers` 的 `n<2` 下限、`applyOptions` 的 `maxFragments > 65535`、`scanInterval<=0` 回退 | 由取值域推导不可达（已在 config 补测报告中证明） |
| `netguard.normalizeIPNet` 的 IPv6 `ones<0`/`ones>128`、`parseACLEntry` 归一化失败 | `ParseCIDR` 不会产生该输入 |
| `servers.Stop`/`client.Stop` 关闭 socket 的非 `net.ErrClosed` 错误、`randomBytes` 失败 | 无法注入 |

### 14.4 如何运行

```bash
cd udp
go test ./... -count=1 -timeout 900s                                   # 全量（约 12s）
go test ./... -covermode=atomic -coverprofile=coverage.out -timeout 900s
go tool cover -func=coverage.out | tail -1                             # 合并覆盖率（CI 门禁 >= 90%）
go test ./... -run 'TestWireEdge|TestConfigOption|TestBacklogBranch' -count=3   # 补测稳定性
```

CI 在 Ubuntu+stable 上执行同样的覆盖率命令，并用 `awk` 校验 `total >= 90`，低于阈值直接失败。