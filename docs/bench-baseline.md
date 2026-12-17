# v0.1 基线与缺陷修复验证（C1–C15）

> 对应 [PLAN.md](../PLAN.md) 迭代 1「v0.1.0 可信」。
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
go test ./... -count=1 -timeout 300s           # 全绿，约 2.5s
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
| `fuzz_test.go` | `FuzzOpenPacketSession` / `FuzzOpenPacketBootstrap` / `FuzzDecodePayload`（CI nightly 运行） |
| `internal/testproxy/` | 弱网代理（丢包/延迟/抖动/乱序/复制 + 按方向确定性丢弃），12 个用例 |

覆盖率（`go test -cover ./...`）：`udp` **73.5%**，`internal/testproxy` **88.5%**。
未覆盖主要集中在少量日志/错误分支；目标 ≥80% 留在后续补测。

## 2. 微基准（本机单次，`-benchtime=1s`）

| 基准 | ns/op | 内存/op | allocs/op |
| --- | --- | --- | --- |
| `SealOpenPacket`（256B 负载，AES-256-GCM 封+解） | 1,091 | 3,168 B | 10 |
| `EncodePayload/64B`（JSON+zlib 池化） | 7,574 | 536 B | 5 |
| `EncodePayload/512B` | 15,107 | 3,239 B | 7 |
| `DecodePayload/512B` | 17,434 | 43,128 B | 21 |
| `IDGenerator` | 17.45 | 0 B | 0 |
| `BacklogAddDel` | 246.6 | 253 B | 3 |
| `BacklogPending64` | 1,466 | 3,712 B | 65 |
| `EndToEndPut`（Put→服务端 handler） | 33,446 | 165,813 B | 80 |

## 3. 端到端与可靠性（测试观测值）

| 场景 | v0.1 实测 | v0.0.3 基线 |
| --- | --- | --- |
| 单客户端 Put 吞吐 | **29,918 put/s** | 2,419 put/s |
| 首个 Put 被确定性丢弃 → 补发送达 | **≈100ms** | 4.79s |
| ACK 丢失后服务端 handler 执行次数 | **1 次**（msgID 去重） | 2 次（重复业务） |
| Notice ACK 丢失重试后客户端 handler | **1 次** | 无去重（可能重复） |
| 服务端重启 → 客户端自动重连并继续上报 | **≈0.31s** | 依赖 5s 心跳补发，且旧实现会把 state 置 0 停摆 |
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

## 6. 已知限制（本轮未修，已排入后续版本）

- **无自动分包**：单条消息负载上限 ≈ `maxDatagram - 15 - 16`（默认 1200 → 压缩后约 1169B），大包需业务拆分（PLAN REL-06，v0.2）。
- **解压仍有分配热点**：`DecodePayload` 每条约 43KB 分配（zlib reader 未池化），后续可优化。
- **`_examples/` 仍是 v0.0.3 API**：v0.3 按新 API 重写后再纳入 CI 编译门禁。
- **子模块 tag 尚未打**：`udp/v0.1.0` 需要单独发布流程（PLAN ENG-05）。
- **CI 尚未真跑**：本地 Windows 无 cgo，`-race` 与三平台矩阵需首次 push 验证。

## 7. 如何更新本文件

- 性能相关改动合并后重跑 §0 命令，用同表格式更新，并在 PR 描述引用。
- 数字只做同机前后对比；跨机比较无意义。
- 新发现的缺陷：补 `knownbugs` 风格的复现用例（默认跳过或直接断言），并在 §4/§6 登记。
