# beacon-tower 需求与迭代计划

> **目标**：把 beacon-tower 从「能跑通的 UDP 协议实现」升级为**好用又实用**的网络协议库。
> 本文档只做规划，**不包含代码改动**；本次唯一新增文件就是本文档。
> 状态：v0.0.3 基线盘点完成，等待对 §9 的决策项拍板后进入迭代 0。

## 摘要（先看这里）

1. **骨架成立**：本机 loopback 实测 Connect 握手、Put/Get/Notice 全部跑通；`go build`/`go vet` 通过、零第三方依赖。问题集中在「生产化」，不是「跑不通」。
2. **差距是系统性的**：0 个测试、无 CI、本地无 `-race` 能力；并发 map/生命周期/安全/包级全局/大包/去重等 P0 缺口共 15 项（§1.3）。
3. **最痛的三件事**：① 库接管信号并 `os.Exit`、并发 map 可能 fatal —— 嵌进宿主程序即埋雷；② 签名明文传输 + DES-ECB + `math/rand` —— 只适合内网可信环境，默认配置不可上公网；③ 无去重、无在线重传、无分片 —— 弱网重复投递、大包静默丢失。
4. **迭代策略**：先补地基（测试/CI/bench 基线）→ v0.1「可信」（可嵌入 + 安全 + 并发安全）→ v0.2「实用」（线格式 v2 + 分片 + 去重 + 重传 + 积压重写）→ v0.3「好用」（API/文档/TODOLIST 清账）→ v0.4「规模」→ v1.0「冻结」。
5. **请先拍板 §9 的 D1–D10**，其中 D3（线格式不与 v0.0.3 兼容）、D4（`tcp/` 去留，已决策移除）、D6（场景优先级）直接决定工期与破坏面。

---

## 1. 现状盘点（可复核事实）

### 1.1 工程基线

| 项 | 事实 | 复核方式 |
| --- | --- | --- |
| 代码规模 | `udp/` 12 个 go 文件、约 1800 行；`tcp/` 仅 `version.go`（已随 TRANS-01 删除） | `git ls-files` |
| Go 版本 | `go.mod` 声明 1.19，本机工具链 1.25.0 | `go version` |
| 第三方依赖 | 无（声明与实况一致） | `go.mod` 无 require |
| 构建 | 根模块与 `udp` 子模块 `go build ./...` 均通过 | 已验证 |
| vet | `go vet ./...` 通过 | 已验证 |
| **测试** | **0 个测试文件**，`go test` 无任何用例 | `go test -list .` → `[no test files]` |
| 格式 | `gofmt -l .` 报全部 19 个 `.go` 文件 | 已验证；根因是 `core.autocrlf=true` 且无 `.gitattributes` |
| 本地 `-race` | 不可用：`CGO_ENABLED=0` 且无 gcc/clang，`go test -race` 直接报 "requires cgo" | 已验证；`-race` 门禁必须放到 Linux CI 或 WSL/容器 |
| CI | 无 `.github/`，无任何自动化门禁 | 目录列举 |
| 版本一致性 | **已统一（v1.0.0）**：仓库根 `VERSION` 为唯一版本源，`udp/version.go` / README 标记 / CHANGELOG 首节由 `versiongate` + CI 校验；原 `tcp/version.go` 已随 TRANS-01 删除（历史快照：当时 tag `v0.0.3`、`udp` = v0.0.1、`tcp` = v0.1.1） | `go run ./versiongate` |
| 子模块版本 | 从未打过 `udp/vX.Y.Z` 这类子模块 tag；实测 `go list -m github.com/mangenotwork/beacon-tower/udp@latest` 只能解析到伪版本 `v0.0.0-20261211085151-6b0027308299` | `git tag` + 模块探测 |
| 示例 | 6 个示例可读，但注释是 GBK→UTF-8 乱码，且锁死 2023 年伪版本 | 读文件 |

### 1.2 冒烟实测（本机 loopback，单 c / 单 s）

结论：**基本链路可用**——`Connect` 握手、`Client.Get→Server`、`Server.Get→Client`、`Put` 上报并 ACK、`Notice` 下发并 ACK 全部返回成功。说明协议骨架成立，问题集中在「生产化」而非「跑不通」。

同时实测暴露两个已确认缺陷：

1. **超长数据静默发送**：4000 字节随机负载经 `PacketEncoder` 编码后 `err=nil`、线上 4039 字节；服务端/客户端读缓冲分别是 1500/1024 字节，超出部分会被截断或整包丢弃，编码端却返回成功（`udp/protocol.go:79-81` 只打日志未 return err），上层只能看到「对方没收到」。
2. **在线表按 `name@ip` 建键**：同机两个客户端（不同端口、同名 `client`）在线表只有 **1 条**，服务端无法区分节点；`ClientDiscard` 还会把同名节点的连接全部删掉（`udp/servers.go:514-528`）。6 并发客户端压测下在线表仍是 1 条，确认不是偶发。
3. **并发 map 风险真实存在但难稳定复现**：12 秒、6 客户端并发 Put + 每 2 秒时间轮扫描的压测没有触发 `fatal error: concurrent map writes`，说明窗口很小；但 Go 运行时对 map 并发写是**进程级 fatal**（不可 recover），只要心跳/扫描/连接时序撞上就会整进程退出，属于不可接受的尾部风险。本地无 C 工具链也进一步说明必须有 Linux CI 才能跑 `-race` 兜住这类问题。

### 1.3 代码审计要点（与 §4 需求一一对应）

| 编号 | 缺陷 | 证据 | 影响 |
| --- | --- | --- | --- |
| C1 | `CMap` / `onLineTable` / handler map 均为普通 map，收包循环按包起 goroutine 写入，时间轮 goroutine 并发遍历 | `servers.go:126,493,563,587` | Go 对 map 并发写是进程级 fatal（不可 recover）；窗口虽小但线上高并发下会造成整进程退出 |
| C2 | 客户端 `state`、`sign` 被收包 goroutine 与心跳 goroutine 无锁读写 | `client.go:172,200,382` | 数据竞态；签名/状态错乱 |
| C3 | 每包一个 goroutine，无上限、无背压 | `servers.go:126`，`client.go:144` | 恶意/突发流量可打爆内存；handler 慢时 goroutine 堆积 |
| C4 | 库内部接管 SIGTERM/SIGINT 并 `os.Exit`，`Run()` 永久阻塞且无 `Stop()` | `client.go:110-126`，`servers.go:108` | 无法作为库嵌入宿主程序；测试无法优雅收尾；无法做优雅下线 |
| C5 | 签名是明文放在 15 字节头的 `sign` 字段里，且无防重放；加密为 DES-ECB 固定密钥；签名用 `math/rand` | `sign.go:13`，`protocol.go:196`，`servers.go:113` | 抓包即可重放/伪造；ECB 可被模式分析；弱随机 |
| C6 | `signMap` 是包级全局、无过期清理；`GetDataMap` / `NoticeDataMap` / `backlog` 也是包级全局 | `sign.go:21`，`get.go:18`，`notice.go:14`，`backlog.go:16` | 同进程多实例互相污染；长期运行内存只增不减。**迭代 0 实测**：两个 client 会互相偷发/确认对方积压，导致丢数据（见 [docs/bench-baseline.md](./docs/bench-baseline.md) §4.2） |
| C7 | `id()` 每次新建 worker；`InitIdWorker` 校验用字段而非入参，workerId=1000 绕过上限；纳秒时间戳左移 22 位溢出 int64 后靠取反兜底 | `utils.go:139-165,206-218` | ID 冲突概率不可控，会串错 Get/Notice 的应答匹配。**迭代 0 实测**：Windows 下 10 万次并发生成只有 11 个唯一值（同 tick 全重复） |
| C8 | `Notice` 每条消息起一个 goroutine 等 ACK；ACK 处理器直接 `ctxChan <- true` 无 select/超时兜底；`NoticeAll` 串行阻塞 | `servers.go:328-351,188-192,304-311` | 存在「消费者已退出仍发送」的竞态窗口 → goroutine 永久阻塞泄漏；广播耗时随节点数线性叠加 |
| C9 | 客户端心跳周期把 `state` 先置 0，只有收到回包才恢复；写失败不触发重连；`state=2` 定义了但没用 | `client.go:373-391` | 心跳回包一丢，Put 就地停摆 5 秒；服务端重启后恢复依赖运气 |
| C10 | 客户端重连时 `SendBacklog` 把积压全量一次性发出，且每次心跳回包都会触发 | `client.go:191-203,394-411` | 弱网恢复瞬间二次雪崩；ACK 丢失后重复投递（服务端无去重） |
| C11 | `.udb` 持久化：文件名按秒、换行 JSON 无校验、`ReadLine` 忽略 `isPrefix`、启动扫描当前目录任意 `*.udb` | `backlog.go:20,57,77-108,122` | 崩溃后数据可能损坏/静默丢行；误读其他文件 |
| C12 | 错误大量被吞：`_ = err`、`Error(...)` 后继续、构造函数 Dial 失败仍返回 | `protocol.go:80`，`client.go:79-81`，`servers.go:121-125` | 故障静默化，调用方无法感知 |
| C13 | 内部实现被导出（`PacketEncoder`/`DesECB*`/`Sign*`/`GetDataMap`/`LogClose`/`BacklogLoad`…） | `go doc` 导出面 | API 承诺失控，后续无法重构 |
| C14 | 配置几乎不可调：心跳 5s、剔除 6s、时间轮 2s、积压阈值、MTU、并发度都是 const/包级变量 | `constant.go:7-19`，`backlog.go:18-19` | 不同场景（高频上报 vs 低功耗）无法适配 |
| C15 | 启动日志打印 `connectCode` | `servers.go:83-84` | 凭据进日志/进工单 |

---

## 2. 目标定义：什么算「好用」、什么算「实用」

### 2.1 好用（DX 维度，可验收）

1. **五分钟接入**：`go get` 后照 README 抄 20 行以内跑通 C/S 往返；示例可直接运行，不依赖伪版本/本地 replace。
2. **零惊吓**：库不接管进程级资源（信号、`os.Exit`、stdout 强制输出）、不做隐式网络动作（构造函数不发包）、失败必须返回 error 且错误可判定（`errors.Is/As`）。
3. **配置即能力**：心跳/超时/重试/MTU/积压/日志/并发度全部可配，有合理默认值；默认值不安全时必须启动即报错而不是静默降级。
4. **文档即事实**：README、GoDoc、示例、`Version()` 与代码行为一致；提供 v0.0.3 → 新版迁移指南。
5. **可嵌入**：同进程可跑多套 C/S 实例、可嵌进宿主程序、可被单元测试驱动（`Start(ctx)`/`Stop()`）。
6. **可观测**：出问题时能回答「丢了多少、重传几次、谁掉线、积压多长、RTT 多少」。

### 2.2 实用（能力维度，可验收）

面向真实场景（首要参考已有落地：`website-monitor` 的监控 agent 上报）：

| 场景 | 要求 |
| --- | --- |
| 监控 agent 周期上报（多节点、弱网、服务端会重启） | 不丢已接收数据、不重复执行业务、断线自动补齐、内存有界 |
| S→C 指令/配置下发（需要知道成功与否） | 逐节点 ACK、失败可定位、可重试、可并发广播 |
| 内网可信环境 | 认证 + 加密 + 防重放齐全，凭据不落日志 |
| 单条数据偶尔超过 533 字节 | 支持分片重组（至少 64 KiB），超 MTU 不静默丢 |
| 嵌入式/单进程多实例 | 状态全部实例级，无包级全局 |

### 2.3 量化目标（初版建议值，按 §9 场景优先级校准）

| 指标 | 目标 | 备注 |
| --- | --- | --- |
| 在线客户端 | 单实例 ≥ 1,000（2 核） | 以时间轮扫描与内存为准 |
| 小包吞吐 | ≥ 20,000 pps（本机 loopback） | benchmark 固化 |
| 端到端可靠性 | 1% 丢包 + 乱序下，1,000 条 Put/Notice 0 丢失、0 重复业务处理 | 需要去重 + 重传 |
| Get 延迟 | loopback p99 < 10ms；内网 p99 < 50ms | 不含业务 handler 耗时 |
| 最大消息 | 64 KiB（可配 1–64 KiB） | 分片重组 |
| 断线恢复 | 服务端恢复后 ≤ 2 个心跳周期内自动补齐积压 | 可配 |
| 内存 | 10k 条积压 ≤ 50 MB；30 min soak goroutine 数收敛 | 无泄漏 |
| 安全 | 抓包重放 ≥ 5s 窗口被拒；篡改包 100% 拒绝；fuzz 无 panic/OOM | AEAD + 计数器 |
| 覆盖 | `udp` 核心包行覆盖率 ≥ 80%，`-race` 全绿 | CI 门禁 |

---

## 3. 用户与场景（需求优先级依据）

| 角色 | 诉求 | 对本项目的含义 |
| --- | --- | --- |
| P1 监控/采集 agent 开发者（首要） | 弱网不丢、不重复、自动补发、接入简单 | 可靠性、积压、日志、文档 > 极致性能 |
| P2 中心端运维/下发指令 | 广播、逐节点确认、失败定位、在线表准确 | Notice 语义、在线表、事件回调 |
| P3 嵌入式/单进程多实例 | 无全局状态、可启停、可注入日志 | 实例化、Context、日志接口 |
| P4 公网/不可信网络（次要） | 认证、加密、防重放、限速 | 安全加固，但不做企业级 DDoS 防护 |
| P5 后续协议扩展 | TCP/其它传输 | 先冻结为「未实现」，不在本轮承诺 |

---

## 4. 需求清单（编号 + 优先级 + 目标版本）

> P0 = 不解决就不能叫「生产可用」；P1 = 明显影响实用性；P2 = 锦上添花。
> 版本见 §6 路线图。

### 4.1 协议正确性与可靠性（REL）

- [P0] **REL-01** 并发安全：所有共享状态加锁/原子化；收包改固定 worker pool（可配并发度），handler 注册可并发且可注销；`-race` 全绿。→ v0.1
- [P0] **REL-02** 生命周期：`New` 只构造不联网；`Start(ctx)` / `Stop(ctx)` / `Wait()` / 幂等 `Close`；不接管信号、不 `os.Exit`；可选 `signal.NotifyContext` 示例。→ v0.1
- [P0] **REL-03** 错误模型：消灭 `_ = err`；`PacketEncode/Decode` 返回可判定错误；解压设上限（防 zip bomb）；超 MTU 明确报错而非静默发送。→ v0.1
- [P0] **REL-04** ID 生成：标准雪花或原子计数，单实例内严格唯一；修正 workerId 校验与位溢出；禁止每调用新建 worker。→ v0.1
- [P0] **REL-05** 线格式 v2：增加 magic + version + flags + 长度 + msgId 字段；解包先校验长度与版本；明确与 v0.0.x 的不兼容策略。→ v1.0.0（原计划 v0.2，已提前完成）
- [P0] **REL-06** 分片与重组：超过单包上限自动分片、乱序重组、超时回收、重复片去重、内存上限；支持 64 KiB。→ v1.0.0（原计划 v0.2，已提前完成）
- [P0] **REL-07** 去重与幂等：Put/Notice 携带 `msgId`(+seq)，接收端滑动窗口去重；ACK 重发不导致业务重复执行。→ v0.2
- [P0] **REL-08** 在线重传：已连接时未 ACK 的消息定时重传（指数退避 + 上限 + 抖动），与积压队列统一调度，不再只靠重连。→ v0.2
- [P1] **REL-09** 顺序语义：同一 `(client,label)` 的 Put 保证 FIFO（按 seq 排序或明确文档化为「不保证顺序」并给业务侧排序工具）。→ v0.2
- [P1] **REL-10** Notice 重写：按 `msgId` 精确匹配 ACK、并发扇出、部分成功返回明细（哪些节点失败）、调用不阻塞；删除 `ctxChan` 裸发送。→ v0.2
- [P1] **REL-11** 在线表修正：键改为 `name@addr`；超时只剔除该节点；同名多节点独立管理；清理空集合；提供 `OnConnect/OnDisconnect` 事件。→ v0.2
- [P1] **REL-12** 心跳与状态机：`state` 显式建模（未连接/握手中/已连接/关闭）；写失败/读超时触发重连；心跳间隔可配；未连接时 Get 快速失败。→ v0.1
- [P1] **REL-13** 积压引擎重写：实例级队列 + 有界内存 + WAL/追加写 + 原子替换 + 启动校验恢复 + 限速回放 + 周期清理；去掉扫描当前目录全量 `*.udb`。→ v0.2

### 4.2 安全（SEC）

- [P0] **SEC-01** 随机源：`crypto/rand` 替代 `math/rand`；签名/Nonce 必须密码学随机。→ v0.1
- [P0] **SEC-02** 传输加密：AES-GCM（AEAD，带 Nonce）替代 DES-ECB；密钥长度 16/32 字节（可配 KDF 派生）；默认值不安全时启动即报错。→ v0.1（v0.2 随线格式 v2 定稿）
- [P0] **SEC-03** 凭据不在线上明文出现：签名/认证标签不放在明文头；握手用 challenge-response（服务端下发 Nonce，客户端回 HMAC）。→ v0.2
- [P0] **SEC-04** 防重放：每包单调计数器 + 时间窗校验；重复/过期包计数丢弃。→ v0.2
- [P0] **SEC-05** 凭据不进日志：启动日志脱敏；错误信息不回显 secret/connectCode。→ v0.1
- [P1] **SEC-06** 双向认证：客户端可校验服务端（预共享密钥 HMAC，避免连到伪造中心端）。→ v0.2
- [P1] **SEC-07** 抗滥用：每 IP 连接/包速率限制、未知 name 丢弃策略、应答不大于请求（防放大）。→ v0.3
- [P1] **SEC-08** 准入名单：IP / name 黑白名单（TODOLIST 旧项）。→ v0.3
- [P2] **SEC-09** 密钥轮换接口 + 过期清理（替换包级 `signMap`）。→ v0.3

### 4.3 易用性与 API（DX）

- [P0] **DX-01** 配置收敛：`Config` + 函数式 Option；心跳/超时/重试/MTU/积压/日志/并发度/名单全部可配，默认值成表格写进 README。→ v0.1
- [P0] **DX-02** Context 化：`Get(ctx, ...)`、`Put(ctx, ...)`；全局默认超时可配。→ v0.3（内部超时机制 v0.1 先留好）
- [P0] **DX-03** 回调语义：注册重复返回 error（不再 panic）；Put handler 可返回错误 → 状态码回传 C 端（现在恒为 0）；Get handler `(code int, data []byte)` → 明确定义 code 枚举。→ v0.3
- [P1] **DX-04** 日志注入：`Logger` 接口（默认 `log/slog` 或内置），按实例、可关闭、可分级；删除语义倒置的全局 `LogClose`。→ v0.1
- [P1] **DX-05** 导出面收敛：内部实现移入 `internal/` 或不导出；删除包级 `GetDataMap/NoticeDataMap/backlog/SignStore...` 公开符号。→ v0.1
- [P1] **DX-06** 示例与文档：示例全部改 UTF-8、可运行（`go.work` 或本地 replace）、数量精简为「最小 C/S / 广播下发 / 安全配置 / 大包 / 嵌入启停」；README 与 GoDoc 对齐；写迁移指南。→ v0.3
- [P2] **DX-07** `Set` 应答直达（TODOLIST 旧项：收到 Put 可直接应答/下发）；`Get` 支持指定 `ClientInfo`（旧项）；Ping 探测工具（旧项，向服务端发空包测 RTT）。→ v0.3

### 4.4 性能与容量（PERF）

- [P1] **PERF-01** 固定 worker pool + 队列上限 + 背压策略（阻塞/丢弃可配），禁止无界 goroutine。→ v0.1
- [P1] **PERF-02** 缓冲池化：`sync.Pool` 复用 UDP 读缓冲、zlib writer、bytes.Buffer；减少每包分配。→ v0.4
- [P1] **PERF-03** 广播调度器：单定时器堆管理重试，替代「每消息一 goroutine」；`NoticeAll` 并发扇出。→ v0.2
- [P1] **PERF-04** Benchmark 套件：编解码、加解密、分片重组、端到端 pps/latency，CI 记录回归阈值。→ v0.1 起持续
- [P2] **PERF-05** 积压/持久化批量化：批量写、fsync 策略可配、回放限速。→ v0.2

### 4.5 可观测性（OBS）

- [P1] **OBS-01** `Stats()` 快照：收发包/字节、解包失败、验签失败、未知指令、重传次数、积压长度、在线数、Get/Notice 成功率、RTT 分位。→ v0.2
- [P1] **OBS-02** 事件 Hook：`OnConnect/OnDisconnect/OnAuthFail/OnDrop/OnBacklogOverflow`，便于接 metrics。→ v0.3
- [P1] **OBS-03** 日志分级 + 结构化字段；`Debug` 包轨迹（脱敏）；启动打印生效配置（脱敏）。→ v0.2
- [P2] **OBS-04** 指标适配示例（`expvar` / Prometheus 文本格式，零依赖实现）。→ v0.4

### 4.6 工程化（ENG）

- [P0] **ENG-01** 测试体系：**已完成（覆盖率 92.3%/98.1%）**——单测/集成/fuzz（3 个 target）/bench 齐备，250 个用例；剩余为 soak 与 `-race`（受本机无 cgo 限制，交 CI）。→ 已完成
- [P0] **ENG-02** 丢包/乱序测试代理：用标准库自研可注入丢包/延迟/乱序的 UDP 代理（仅测试工具，保持零依赖）。→ 迭代 0
- [P0] **ENG-03** CI 门禁：**已完成**——GitHub Actions 三平台矩阵 + gofmt/vet/build/test(`-race`)/集成非 race/bench 归档与 `benchgate` 回归门禁/**覆盖率 ≥90% 门禁**/nightly fuzz。→ 已完成
- [P0] **ENG-04** 格式与换行：新增 `.gitattributes`（`*.go text eol=lf`），`gofmt -l` 清零。→ 迭代 0
- [P0] **ENG-05** 版本与发布：**已完成（v1.0.0）**——仓库根 `VERSION` 为唯一版本源，`versiongate` 校验/回写 `udp/version.go`、README 标记与 CHANGELOG 首节；`udp/vX.Y.Z` 子模块 tag 规则、Keep a Changelog 格式 CHANGELOG、SemVer 兼容承诺均已落地。→ 已完成
- [P1] **ENG-06** 文档一致性：README 中的 API 表与实际签名对齐（可用脚本/示例编译校验）；所有导出符号有注释。→ v0.3
- [P2] **ENG-07** 仓库治理：issue/PR 模板、贡献指南、安全策略（漏洞上报）、LICENSE 保持 MIT；维持零依赖（`go mod verify`）。→ v0.4

### 4.7 传输扩展（TRANS）

- [P1] **TRANS-01** `tcp/` 去留决策：`tcp/` 目前只有 `version.go`，README 却宣称「规划中」。**已决策移除目录与 README 声明**，真实需求出现后再立项（避免半成品误导用户）。→ 已完成（随 v1.0.0 发布，见 §18）
- [P2] **TRANS-02** 传输抽象：暂不做 `Transport` 接口抽象（UDP/TCP 语义差异大，过早抽象会绑死协议核心）。**已决策不抽象**，触发条件与改动清单见 [docs/design-transport.md](./docs/design-transport.md)。→ 已决策（随 v1.0.0 发布，见 §18）

---

## 5. 非目标与约束（明确不做，避免范围蔓延）

1. **不实现 QUIC/KCP/SCTP** —— 本库价值在「UDP + 轻量可靠层」，不是通用传输栈。
2. **不追求零拷贝/极致性能** —— 目标 20k pps，够监控类场景；性能优化服务于「不泄漏、不雪崩」。
3. **不做公网大规模抗 DDoS** —— 只做基础限速与准入，企业级防护交给前置设施。
4. **不做服务发现/集群/管理后台/多语言绑定**。
5. **保持零第三方依赖**（测试工具也用标准库）；若某天必须引入（如 x/crypto），需单独立项拍板。
6. **不承诺 0.x 阶段 API 稳定**，但每次破坏性变更必须给迁移指南 + 至少保留一个版本的旧示例。

---

## 6. 迭代路线图

```
迭代0 地基(0.5–1周) → v0.1.0 可信(2–3周) → v0.2.0 实用可靠(3–4周)
                    → v0.3.0 好用(2–3周) → v0.4.0 规模与打磨(2–4周) → v1.0.0 冻结(1–2周)
```

> **实际执行（2026-12-18）**：上述 v0.1.0–v0.4.0 各阶段的能力按 §4 需求清单分批并行交付，
> 未按版本号逐个发布，最终一次性以 **v1.0.0** 发布（版本统一管理见 §19）。
> 本文档保留原路线图作为规划记录；`v0.1.0`–`v0.4.0` 均为开发期里程碑名，不对应已发布的 tag。
> 假设：单人业余投入。总周期约 3–4 个月；若全职可压缩到 4–6 周。

### 迭代 0：地基（不改变协议行为）——P0 部分已完成（2026-12-12）

**目标**：先有「可量化、可回归」的基线，再动核心；避免重构无参照。
**范围（本轮 P0）**
- [x] 补 characterization 测试：编解码/加解密/签名/ID/积压落盘 + 真实 C/S 集成（握手、Put/Get/Notice 往返）。
- [x] 自研 UDP 丢包/延迟/乱序代理（`udp/internal/testproxy`，12 用例，仅测试工具）；C/S 集成脚手架（单 client 约束已写入测试头注释）。
- [x] CI 骨架：gofmt / build / vet / `-race` / 集成非 race / bench 归档 / nightly fuzz（`.github/workflows/ci.yml`）。
- [x] `.gitattributes`（统一 LF，解决 Windows autocrlf 导致 gofmt 全量误报）；新增测试文件 gofmt 干净。
- [x] benchmark 基线：微基准 + 端到端 pps，记录到 [docs/bench-baseline.md](./docs/bench-baseline.md)（本机单客户端 ≈2.4k pps）。
- [x] 已知缺陷可执记录（`udp/knownbugs_test.go`，默认跳过，`BT_KNOWN_BUGS=1` 复现）。

**范围（迭代 0 剩余，未随 P0 执行）**
- [ ] 工作区换行重规范化（`git add --renormalize .`，避免大 diff 与并行改动冲突，放到下一个干净窗口）。
- [x] 版本号统一：仓库根 `VERSION` 为唯一源，`versiongate` 校验 + `-sync` 回写；当前版本 **v1.0.0**（见 §19）。
- [ ] README「已知限制」与审计结论对齐（把 C1–C15 写进 issue 清单）。

**验收门槛**：本地 `go vet` / `go test ./...` 全绿（已完成，覆盖率 udp 71.5% / proxy 88.5%）；benchmark 有数字（已完成）；**CI 三平台全绿待首次 push 验证**（本地 Windows 无 cgo，无法跑 `-race`）；无协议行为变更（已完成：库源码零改动）。
**风险**：为不可工作行为写死测试 → 只固化"确实正确"的行为，其余标注预期变更；集成测试受包级全局状态限制只能单 client（见 bench-baseline §4.2），v0.2 REL-13 后解除。

### 迭代 1：「可信」——先能放心嵌进宿主程序（成果随 v1.0.0 发布，开发期里程碑名 v0.1.0）

**目标**：解决"进程级隐患"，让库可嵌入、可观测、出错可判定、默认安全。
**破坏性**：是（API + 配置 + 日志 + 信号处理）。
**范围**
- [ ] REL-01 并发安全（锁/sync.Map、worker pool、handler 注册加锁）；`-race` 集成测试通过。
- [ ] REL-02 生命周期 `Start(ctx)/Stop()/Wait()`；移除信号接管与 `os.Exit`；可选信号示例。
- [ ] REL-03 错误模型 + 解压上限 + 超 MTU 报错（修 `protocol.go:79-81`）。
- [ ] REL-04 ID 生成修正（唯一性单测：并发 100 goroutine 生成 10 万 ID 无冲突）。
- [ ] REL-12 状态机与心跳（写失败重连、未连接 Get 快速失败、心跳可配）。
- [ ] DX-01/DX-04/DX-05 Config+Option、日志注入、导出面收敛。
- [ ] SEC-01/SEC-02/SEC-05 `crypto/rand`、AEAD（先落内部接口，线格式 v2 在 v0.2 切换）、凭据脱敏。
- [ ] PERF-01/PERF-04 worker pool 可配 + bench 固化。
- [ ] 文档：README v0.1 API、迁移指南草案、每导出符号注释。

**验收门槛**
- Linux CI 上 `go test -race ./...` 全绿；三平台 CI 通过。
- 同进程 3 个 Servers + 5 个 Clients 并发 30 分钟 soak：goroutine 数收敛、无 panic、内存平稳。
- fuzz（`PacketDecrypt` 30 分钟）无 panic / 无 OOM；502 类畸形包全部返回 typed error。
- `go vet`、gofmt 干净；安全 checklist（SEC-01/02/05）逐项打勾。
- 启动日志中不出现 connectCode/secret（自动化断言）。

**风险**：改动面大 → 每完成一组跑一次集成测试；保持 wire 兼容（本迭代不改线格式，只改内部与 API）。

### 迭代 2：v0.2.0 「实用可靠」——真实弱网下不丢不重

**目标**：达到 §2.3 的可靠性指标；这是"实用"的分水岭。
**破坏性**：是（线格式 v2，与 v0.0.x/v0.1 不兼容，需迁移期）。
**范围**
- [ ] REL-05 线格式 v2（magic/version/flags/len/msgId），解包先校验长度/版本，超限直接拒。
- [ ] REL-06 分片重组（64 KiB；乱序/重复/超时/内存上限；fuzz 覆盖）。
- [ ] REL-07 去重幂等（滑动窗口；1% 丢包下「0 重复业务执行」集成断言）。
- [ ] REL-08 在线重传（退避+抖动+上限，单一调度器）。
- [ ] REL-09 顺序语义落地（FIFO 或文档化 + 工具）。
- [ ] REL-10 Notice 重写（msgId 精确 ACK、并发扇出、部分成功明细、无阻塞泄漏）。
- [ ] REL-11 在线表按 `name@addr`、事件回调。
- [ ] REL-13 积压引擎重写（实例级、WAL 校验恢复、限速回放、清理）。
- [ ] SEC-03/SEC-04/SEC-06 防重放、challenge-response、双向认证，切换 AEAD 到线格式。
- [ ] PERF-03 广播调度器；OBS-01/OBS-03 Stats + 结构化日志。
- [ ] 迁移指南（v0.1 → v0.2 双端升级步骤 + 兼容策略：旧版连新版直接拒绝并给日志）。

**验收门槛**
- 丢包代理 1% 丢包 + 10% 乱序 + 50ms 抖动：1,000 条 Put/Notice 全部最终送达，业务执行次数 = 消息数（去重断言）。
- 64 KiB 消息分片重组成功 ≥ 99.99%（同条件）；截断/重复分片不产生错误数据。
- 服务端 kill → 30s 后重启：客户端 ≤ 2 个心跳周期补发完积压，且服务端无重复处理。
- 与 v0.1 对比 benchmark 回退不超过 15%（分片/去重开销可解释）。

**风险**：线格式改版同时改 5 个机制，容易互相掩盖问题 → 分 3 个 PR：格式+分片 → 去重+重传 → 积压+Notice；每个 PR 单独过门禁。

### 迭代 3：v0.3.0 「好用」——接入体验与 API 收口

**目标**：新用户 20 行跑通；TODOLIST 旧需求清账。
**范围**
- [ ] DX-02 Context 化 Get/Put；DX-03 回调错误语义与状态码枚举。
- [ ] 示例重写（UTF-8、可运行、5 个以内、每个 ≤ 30 行）；`go.work` 或 replace 方案；CI 编译示例。
- [ ] GoDoc 全覆盖 + README API 表与代码对齐校验；迁移指南定稿；`docs/` 放设计说明（含线格式图）。
- [ ] SEC-07/SEC-08 限速与黑白名单；SEC-09 密钥轮换接口。
- [ ] DX-07 TODOLIST 清账：`Set` 应答直达、`Get` 针对 `ClientInfo`、Ping 探测工具。
- [ ] OBS-02 事件 Hook（接 metrics 示例）。

**验收门槛**
- CI 端到端用例：只照 README 示例启动 C/S，10 秒内跑通 Get/Notice/Put。
- `go doc` 导出面检查脚本：所有导出符号有注释、无内部实现泄漏。
- 黑白名单/限速单测 + 压测（超速被拒、正常不受影响）。

**风险**：TODOLIST 三项是新增能力，容易再加协议字段 → 优先复用现有指令的扩展字段，禁止为它们再改线格式。

### 迭代 4：v0.4.0 「规模与打磨」

**目标**：性能与长期稳定性；补齐运维视角。
**范围**
- [ ] PERF-02 池化；PERF-05 持久化批量；pprof 报告；benchmark 达到 §2.3 目标。
- [ ] 8 小时 soak + 长时间弱网回归；内存/goroutine/连接表曲线归档。
- [ ] OBS-04 指标适配示例（expvar / Prometheus 文本格式）。
- [x] TRANS-01 TCP 决策落地（已移除 `tcp/`、记录原因于 [docs/design-transport.md](./docs/design-transport.md)，CI 加守卫）。
- [ ] ENG-07 仓库治理（模板、贡献指南、安全策略）。

**验收门槛**：20k pps / 1k clients 达标；p99 达标；8h soak 无泄漏无 panic；压测报告归档。

### 迭代 5：v1.0.0 「冻结」

**目标**：承诺兼容性，让下游（website-monitor 等）敢长期依赖。
**范围**
- [ ] API 冻结评审（导出面清单逐项确认）+ 兼容策略（SemVer + 弃用流程）。
- [ ] 安全自审 checklist（认证/加密/重放/密钥/日志/依赖）。
- [ ] 文档站或 `docs/` 完整手册；README 重写；CHANGELOG 完整。
- [ ] 发布流程演练（tag、tag 子模块、示例升级、迁移验证）。

**验收门槛**：API 冻结后 30 天无破坏性变更；安全 checklist 全过；示例与文档经一次「新人模拟接入」验证。

---

## 7. 每个迭代的 Definition of Done

1. 需求项全部有代码 + 测试；测试在 CI 三平台通过。
2. `-race`、`vet`、`gofmt`、benchmark 回归全部满足。
3. 文档（README/GoDoc/示例/CHANGELOG）同步更新，无「说了没做」。
4. `Version()` 与 tag 一致；有迁移说明（若破坏性）。
5. 复杂改动前先写设计说明（线格式/积压/重传三块必须有 `docs/design-*.md`）。
6. 代码评审：核心协议文件（protocol/servers/client/backlog）改动需第二双眼睛（可用子代理审计）。

---

## 8. 风险登记

| 风险 | 概率 | 影响 | 应对 |
| --- | --- | --- | --- |
| 无测试基线导致重构回归 | 高 | 高 | 迭代 0 先固化可工作行为，再重构 |
| 线格式 v2 破坏下游 website-monitor | 高 | 中 | 明确迁移窗口 + 双端升级步骤 + 旧版拒绝日志；提前通知下游 |
| 单人进度滑 | 中 | 中 | 每迭代拆成可独立发布的小 PR；允许发布 alpha tag |
| 分片/去重引入新复杂度与漏洞 | 中 | 高 | fuzz + 丢包代理 + 3 个 PR 分批过门禁 |
| 「零依赖」限制性能优化 | 低 | 低 | 标准库足够；真需要时单独立项 |
| TCP 半成品误导 | 中 | 中 | **已消除**：`tcp/` 已移除、README 不再宣称「规划中」、CI 守卫防止重新出现 |
| 包级全局残留导致多实例串数据 | 中 | 高 | 迭代 1 起所有状态挂实例；增加「同进程多实例」集成测试 |

---

## 9. 需要拍板的决策（建议值已给出）

| ID | 决策 | 建议 | 影响 |
| --- | --- | --- | --- |
| D1 | 0.x 阶段是否允许破坏性变更 | 允许，但每版给迁移指南 | 决定 v0.1/v0.2 的改版空间 |
| D2 | 是否保持零第三方依赖 | 保持（测试工具也用标准库） | 影响实现手段 |
| D3 | 线格式是否兼容 v0.0.3 | 不兼容；v0.2 起旧版连接直接拒绝并打日志 | 下游需升级 |
| D4 | `tcp/` 去留 | **已决策：移除目录与 README 声明**（TRANS-01，见 docs/design-transport.md） | 避免误导 |
| D5 | 最低 Go 版本 | 1.19 → 1.21（可用 `slog`、`min/max`） | 用户的工具链门槛 |
| D6 | 场景优先级 | 内网监控上报 > S→C 指令下发 > 公网/大包 | 决定门槛与指标 |
| D7 | 是否要求同进程多实例 | 要求（很多嵌入场景） | 强制实例化改造 |
| D8 | 大包上限 | 64 KiB（可配 1–64 KiB） | 分片设计 |
| D9 | 是否做传输抽象层 | **已决策：不做**（TRANS-02），仅保留可复用的数据模型（Stats/Event/错误哨兵/Option） | 减少过度设计 |
| D10 | 是否公开 roadmap/issues | 是，并加模板 | 社区可预期 |

---

## 10. 立即可执行的「本周清单」（无需协议改动）

- [ ] 按 §1.3 / §4 生成 GitHub issues（C1–C15 为 bug，REL/SEC/DX/PERF/OBS/ENG 为 feature）。
- [ ] 加 `.gitattributes`（`*.go text eol=lf`）+ `gofmt -w` 全量，提交一次纯格式 commit。
- [ ] 加 `.github/workflows/ci.yml`：gofmt 检查、`go vet`、`go build`、`go test -race`。
- [x] 修 `udp/version.go` 与 README/tag 不一致；制定 tag 规则（根仓库 vs 子模块）→ 见 §19（`udp/v1.0.0` 子模块 tag 规则已写入 README「版本策略」）。
- [ ] 补 3 个最小测试：编解码往返、签名校验、手写 C/S 往返（先建立测试骨架）。
- [ ] README「已知限制」按本计划 §1.3 更新（把问题列清楚，比隐藏更专业）。

---

## 11. 迭代 0 执行记录（2026-12-12，P0 已完成）

**交付（库源码零改动）**

| 类别 | 文件 |
| --- | --- |
| 单元/集成/fuzz/基准 | `udp/protocol_test.go`、`utils_test.go`、`sign_test.go`、`backlog_test.go`、`knownbugs_test.go`、`helpers_test.go`、`integration_test.go`（`!race`）、`fuzz_test.go`、`bench_test.go` |
| 弱网测试工具 | `udp/internal/testproxy/`（proxy.go + 12 个用例） |
| CI 与格式 | `.github/workflows/ci.yml`、`.gitattributes` |
| 基线数据 | [docs/bench-baseline.md](./docs/bench-baseline.md) |

**门禁结果**：`go vet ./...` 通过；`go test ./... -count=1` 全绿（约 11s）；覆盖率 `udp` 71.5%、`testproxy` 88.5%；微基准与端到端 2.4k pps 已归档。CI 首次 push 结果待验证。

**本轮新确认的缺陷（详见 bench-baseline §4）**

1. **REL-04 优先级上调**：ID 在同一次时钟 tick 内完全重复（Windows 10 万次并发 → 11 个唯一值），比计划里「冲突概率不可控」严重得多。
2. **REL-13 实锤**：包级 `backlog` 让同进程两个 client 互相偷发/确认对方积压，直接导致数据丢失；集成测试因此强制单 client。
3. **PERF-02 从「优化」变「必需」**：单条消息编解码约 223µs，其中每包新建 zlib writer 固定分配约 800KB；2.4k pps 的上限主要来自这里，而非加密。

**进入迭代 1 前的输入**：把 C1–C15 拆成 issue；对 D1–D10 拍板（尤其 D3/D4/D5/D6）；`ClientDiscard` 真实时间轮超时路径目前仍缺用例（需 REL-02 可停止的 Run 才方便测）。

## 12. 缺陷修复记录（C1–C15，2026-12-17，已完成；随 v1.0.0 发布）

**结论**：§1.3 的 **C1–C15 全部修复**。库从「能跑通的 UDP 协议实现」升级为「可嵌入宿主、可回归、弱网可用」的基线（随 v1.0.0 发布）。

**主要交付**

| 类别 | 内容 |
| --- | --- |
| 线格式与安全 | `udp/wire.go`：15B 头（cmd/name/counter/flags/reserved）+ AES-256-GCM、SHA-256→HMAC 密钥派生、每包 counter + 64 位重放窗口、bootstrap 握手盐；`crypto/rand` 全量替代 `math/rand`，DES-ECB/明文 sign 移除 |
| 并发与生命周期 | `servers.go`/`client.go` 重写：实例级锁/原子状态、固定 worker pool + 有界队列、Start/Run/Wait/Stop、显式连接状态机 + 重连退避，移除信号接管与 `os.Exit` |
| 可靠性 | 实例级积压（`backlog.go` 长度+CRC32+JSON、崩溃安全、compact 保留未确认记录）、按批次限速补发、服务端 name+msgID 去重（跨重连）、客户端 Notice 去重、Notice 逐目标 ACK + 部分成功 `NoticeResult` |
| 配置与 DX | `config.go` 全量 Option、`log.go` 可注入 Logger 且凭据脱敏、`id.go` 标准雪花、`errors.go` 可判定错误、`types.go` 收口 API；删除包级全局与内部导出符号 |
| 测试 | 9 个测试文件重写 + `internal/testproxy`；集成覆盖多客户端隔离/确定性丢包/ACK 丢失去重/Notice 重试/服务端重启/停机积压恢复；fuzz 覆盖 AEAD 解包 |
| 文档/CI | README 按新 API 重写；`docs/bench-baseline.md` 记录新基线与 C1–C15 验证；CI 的 fuzz target 更新为 `FuzzOpenPacketSession`，集成测试可在 `-race` 下运行 |

**验证结果**：`go vet ./...` 通过；`go test ./... -count=3` 全绿（约 8s）；覆盖率 udp 75.0% / testproxy 88.5%。关键指标对比 v0.0.3：端到端 Put **2,419 → 42,075 put/s**；丢包补发 **4.79s → ≈100ms**；ACK 丢失业务重复执行 **2 次 → 1 次**；ID 突发唯一性 **11/10万 → 20万/20万**。详见 [docs/bench-baseline.md](./docs/bench-baseline.md)。

### 12.1 需求完成状态（v0.1 范围）

- 已完成：REL-01/02/03/04/07/08/10/11/12/13、SEC-01/02/03/04/05、DX-01/04/05、PERF-01/02（zlib writer 池化）、PERF-04（benchmark）、OBS-01（Stats）、ENG-01（测试骨架）、ENG-03（CI 更新）。
- 部分完成：DX-03（注册返回 error/panic 回 badReq，Put handler 仍无返回值）、DX-06（README/GoDoc 已重写，示例待 v0.3）、OBS-03（结构化文本日志，未加包轨迹）。
- 未开始（后续版本）：SEC-06（服务端身份双向认证，v0.2）、REL-09（顺序语义，文档化「不保证顺序」，未做业务侧排序工具）、DX-02（Context API，v0.3）、DX-07（Set 应答/Ping/Get 指定 ClientInfo，v0.3）、OBS-02/04、子模块 `udp/v1.0.0` tag 与 CI 首推验证（TRANS-01/02 已完成，见 §18；版本统一见 §19）。
- **REL-05 / REL-06 已在本轮补完成（原计划 v0.2，提前合入），见 §13。**

### 12.2 破坏性变更（迁移必读）

1. **线格式不兼容 v0.0.3**：AEAD + counter + AAD，双端必须同时升级；旧客户端连新服务端会被认证拒绝。
2. **API 变更**：`SetServersConf`/`SetClientConf` → 函数式 Option；`Run` 不再接管信号且返回 error，新增 `Start/Wait/Stop`；`Client.Put` 返回 error；`Get` 超时参数改为 `time.Duration`；`Notice` 返回 `(NoticeResult, error)`；`SetNoticeRetry` 移除；`OnLineTable` 键改为 `name@addr`；导出的内部实现与包级全局 map（`PacketEncoder`/`DesECB*`/`Sign*`/`GetDataMap`/`NoticeDataMap`/`LogClose`/`BacklogLoad`）移除。
3. **积压持久化默认关闭**：需 `WithBacklogDir(dir)` 显式开启；只读写配置目录/文件，不再扫描当前目录 `*.udb`。
4. **默认凭据不再静默可用**：`connectCode=c` / 内置默认 secret 在构造时返回 `ErrInsecureDefaults`；开发/测试需显式 `WithInsecureDefaults(true)`，生产必须配置 `WithConnectCode + WithSecret`（secret ≥16 字节）；日志只提示「默认凭据不安全」，不打印取值。

## 13. REL-01 ~ REL-13 补充执行记录（2026-12-17）

**结论**：§4.1 的 REL-01 ~ REL-13 已全部满足（REL-09 按计划采用「文档化不保证顺序」的可选分支）。其中 REL-05（线格式 v2）与 REL-06（分片重组）原计划在 v0.2 完成，本轮提前合入（当时尚未发布，不存在外部兼容负担；后统一以 v1.0.0 发布）。

| 需求 | 状态 | 本轮新增/证据 |
| --- | --- | --- |
| REL-01 并发安全 | 完成 | 实例级锁 + 固定 worker pool + 有界队列；集成测试可 `-count=3` 重复、`Stats().PacketsDropped` 可见丢包 |
| REL-02 生命周期 | 完成（补充） | Start/Run/Wait/Stop 已有；新增 `WaitContext(ctx)` / `StopContext(ctx)`（带取消/超时，停止流程后台继续） |
| REL-03 错误模型 | 完成 | 新增 `ErrMessageTooLarge`（整条消息超限）与 `ErrVersionMismatch`（对端协议版本不符） |
| REL-04 ID 生成 | 完成 | 雪花生成器：20 万突发唯一、50×2000 并发唯一、严格递增 |
| REL-05 线格式 v2 | **本轮完成** | 包头 30B：magic(2)/version(2)/cmd/flags/name(7)/counter(4)/payloadLen(2)/fragIndex(2)/fragTotal(2)/msgID(8)；解包先校验 magic/version/长度/flags/分片/counter/msgID 再 AEAD；`wire_test.go` 全覆盖 |
| REL-06 分片与重组 | **本轮完成** | 消息层自动分片（单分片上限 maxDatagram-46=1154B）、按 msgID 重组、乱序/重复/缺片/超时/容量淘汰（`assembler.go` + 15 组用例）、默认 maxMessage 64KiB；大消息 Put/Get/Notice 端到端逐字节一致；丢首个分片后整条重传 ≈100ms 补齐 |
| REL-07 去重与幂等 | 完成 | 服务端按 name+msgID 去重（跨重连），客户端 Notice 去重；ACK 丢失场景 handler 恰好执行 1 次 |
| REL-08 在线重传 | 完成（增强） | 未 ACK 按「补发节奏」批量重传；新增 `WithDrainInterval`（默认 50ms，与心跳解耦，恢复更快）；benchmark 0 lost |
| REL-09 顺序语义 | 完成（文档化分支） | README「已知限制」明确：不保证顺序，业务需按 label 自行排序；未承诺严格 FIFO |
| REL-10 Notice 重写 | 完成 | 逐目标 ACK/重试/部分成功 `NoticeResult`；大 data 自动分片 |
| REL-11 在线表修正 | 完成 | 键 `name@addr`、按节点剔除、同名多节点独立；多客户端集成用例 |
| REL-12 心跳与状态机 | 完成 | 立即握手、3 次心跳丢失重连、未连接 Get 快速失败、心跳/重连退避可配 |
| REL-13 积压引擎重写 | 完成 | 实例级积压、长度+CRC32+JSON、原子 compact、只读自身文件、限速批量补发；跨重启恢复用例 |

**验证**：`go vet` 通过；`go test ./... -count=3` 全绿（约 8s）；覆盖率 udp 75.0% / testproxy 88.5%；benchmark 单客户端 Put **42,075 put/s**（0 lost）。详见 [docs/bench-baseline.md](./docs/bench-baseline.md) §6。

**破坏性变更（相对上一轮未发布的 15B 头方案）**：包头 15B→30B（新增 magic/version/payloadLen/fragIndex/fragTotal/msgID），msgID 从负载移到包头，负载结构去掉 ID 字段；任何旧构建与新实现不互通，双端必须同时升级。

## 14. SEC-01 ~ SEC-09 执行记录（2026-12-17）

**结论**：§4.2 安全条目全部落地。其中 SEC-01/04/05 复核确认已满足并补测试；SEC-02/03/06/07/08/09 为本轮新增能力。

| 需求 | 状态 | 实现与验证 |
| --- | --- | --- |
| SEC-01 随机源 | 完成 | `crypto/rand` 生成盐/nonce/会话盐/ID 节点；无 `math/rand`；`TestSEC01RandomSourcesDistinct`、wire 盐随机性用例 |
| SEC-02 传输加密/密钥强度 | 完成 | AES-256-GCM（已完成）；secret 最短 **16 字节**（原 8 字节移除）；KDF=SHA-256→HMAC；默认凭据不再「告警可用」而是构造返回 `ErrInsecureDefaults`，开发/测试需 `WithInsecureDefaults(true)`（`TestSEC02InsecureDefaultsRejected`） |
| SEC-03 凭据不明文 | 完成（增强） | 连接码/凭据只在 AEAD 负载内（`TestSEC03CredentialsEncryptedOnWire`）；握手改为 challenge-response：客户端 16B ClientNonce 在 AEAD 内，服务端回显 |
| SEC-04 防重放 | 完成 | 每包 counter + 64 位滑动窗口（wire_test）；分片/重传均使用独立 counter |
| SEC-05 凭据不进日志 | 完成 | 启动仅提示「默认凭据不安全」；`TestSEC05LogsDoNotLeakCredentials` 断言日志不含 secret/connectCode |
| SEC-06 双向认证 | 完成 | 客户端校验服务端回显 nonce（防伪造/重放），并可选校验服务端名称（`WithServerName`）；`TestSEC06ServerIdentityChecks` 覆盖错误 nonce/错误名称/合法应答/已连接后重放忽略 |
| SEC-07 抗滥用 | 完成 | 服务端每 IP 令牌桶限速（`WithRateLimit(perSecond, burst)` 默认关闭、`WithRateLimitIdleTTL` 默认 5m、空闲回收 + key 上限 4096）；`Stats.RateLimited`；握手应答防放大（>4× 请求丢弃）；`TestSEC07RateLimit` |
| SEC-08 准入名单 | 完成 | IP 精确/CIDR v4/v6 黑白名单 + 客户端名称黑白名单（deny 优先、allow 空不限、非法条目构造报错）；`TestSEC08ACL` 六个子场景 |
| SEC-09 密钥轮换/清理 | 完成 | `Servers.RotateSecret(secret, grace)`（旧密钥宽限期内仍可握手、已有会话不受影响）、`Servers.RotateConnectCode`、`Client.RotateSecret`（强制重新握手）；无 `signMap` 全局，会话按 onlineTimeout 清理、限速桶按 IdleTTL 清理；`TestSEC09SecretRotation` |

**验证**：`go vet` 通过；`go test ./... -count=3` 全绿（约 22.9s，含 ACL 负向用例）；覆盖率 udp **75.0%** / testproxy 88.5%；benchmark 端到端 Put **42,075 put/s（0 lost）**。详见 [docs/bench-baseline.md](./docs/bench-baseline.md) §9。

**破坏性变更**：secret 最短长度 8→16；默认凭据构造即失败（需显式配置或 `WithInsecureDefaults(true)`）；新增安全相关 Option/API（`WithServerName`/`WithIPAllowList`/`WithIPDenyList`/`WithNameAllowList`/`WithNameDenyList`/`WithRateLimit`/`WithRateLimitIdleTTL`/`WithInsecureDefaults`、`RotateSecret`/`RotateConnectCode`）与 `Stats.RateLimited`、`ErrInsecureDefaults`；握手请求/应答负载新增 nonce/服务端名称字段（线格式仍为 v2，旧实现不受影响的原因是 v2 未对外发布）。

## 15. DX-01 ~ DX-07 执行记录（2026-12-17）

**结论**：§4.3 易用性与 API 全部落地。DX-01/04/05 在此前迭代已完成并复核；DX-02/03/06/07 为本轮新增（原计划 v0.3，提前合入）。

| 需求 | 状态 | 实现与验证 |
| --- | --- | --- |
| DX-01 配置收敛 | 已完成（复核） | 函数式 Option 覆盖全部运行参数，默认值成表写入 README；本轮无新增配置项 |
| DX-02 Context 化 | **本轮完成** | Client `PutContext / GetContext / PingContext`；Servers `GetContext / GetAtIPContext / GetFromClientContext`；配合已有 `StopContext / WaitContext`；ctx 取消/超时返回 ctx.Err()；`TestDX02ContextAPIs` |
| DX-03 回调语义 | **本轮完成** | `ServersPutFunc` 改为返回 `error`（handler error → `StatusHandlerError`）；导出 `StatusCode`/`HandlerCode`/`RemoteError`（errors.Is/As 兼容）；Client `PutResultHandleFunc` 观测每条 Put 结果；`RemovePutHandleFunc`/`RemoveGetHandleFunc`/客户端 `RemoveGetHandleFunc`/`RemoveNoticeHandleFunc` 支持注销；`TestDX03HandlerErrorSemantics` |
| DX-04 日志注入 | 已完成（复核） | 可注入 `Logger`、按实例、可静默/分级；安全日志脱敏（SEC-05 用例） |
| DX-05 导出面收敛 | 已完成（复核） | 内部实现不导出；本轮新增仅业务 API/类型（StatusCode/HandlerCode/RemoteError/PutResult） |
| DX-06 示例与文档 | **本轮完成** | `_examples/` 重写为单 module（basic/notice/security/embed，require udp v0.0.0 + replace ../udp）；旧 3 组示例目录移除；CI 的 gofmt 门禁与 Linux build/vet 纳入示例；README 示例与命令同步 |
| DX-07 TODOLIST 清账 | **本轮完成** | `Servers.Set(ClientInfo,...)`（收到 Put 可直接 Set/下发）、`GetFromClient(+Timeout/Context)`（直接针对 ClientInfo Get）、`Ping/PingTimeout/PingContext`（新增 `commandPing=0x6` 空包探测 RTT）；`TestDX07SetGetFromClientPing` |

**验证**：`go vet` 通过；`go test ./... -count=3` 全绿（约 24s）；覆盖率 udp **75.0%** / testproxy 88.5%；`cd _examples && go build ./... && go vet ./...` 通过；benchmark 端到端 Put **42,075 put/s（0 lost）**。详见 [docs/bench-baseline.md](./docs/bench-baseline.md) §10。

**Breaking / 注意**：
- `ServersPutFunc` 由 `func(...)` 变为 `func(...) error`（所有注册处需返回 error；README 与示例已更新）。
- Get 处理器返回非 0 业务码时，调用方现在拿到「数据 + *RemoteError」（此前只体现在错误文本中）。
- 新增 `commandPing=0x6` 指令（线格式不变，但旧实现不识别该指令，会按未知指令丢弃）。
- RTT 依赖 Go 单调时钟，低延迟/粗粒度时钟平台可能为 0；`PutResult` 回调在收包 worker 中执行，不能阻塞；Notice/NoticeAll 暂未 Context 化。

## 16. PERF-01 ~ PERF-05 执行记录（2026-12-17）

**结论**：§4.4 性能与容量条目全部落地；端到端吞吐超过 §2.3 目标（≥20k pps），解压分配从约 43KB/条降到约 2.6KB/条。

| 需求 | 状态 | 实现与验证 |
| --- | --- | --- |
| PERF-01 worker pool/背压 | **本轮完成** | 固定 worker + 有界队列已有；新增 `WithQueueFullPolicy`（Drop 默认 / Block 强背压）；`TestPERF01QueueFullBlock`（队列 16、1 worker、慢 handler，50 条零丢包） |
| PERF-02 池化 | **本轮完成** | 复用 `flate.Reader`（手动 zlib 头/尾 + Adler32 校验）替代每包 `zlib.NewReader`；UDP 读缓冲/zlib writer 池已有。`DecodePayload` 15,548ns/43,096B/20allocs → **10,848ns/2,589B/15allocs**；端到端 B/op 145,812→**15,943** |
| PERF-03 广播调度 | **本轮完成** | Notice/NoticeAll 改为 8 worker 限并发扇出（无 per-message 常驻 goroutine）；`TestPERF03NoticeFanout` 4 节点全部 ACK |
| PERF-04 基准套件/门禁 | **本轮完成** | 新增 `BenchmarkGetRoundTrip`(75,551ns) / `BenchmarkPingRoundTrip`(65,511ns) / `BenchmarkBacklogFlush64`(244µs/64条)；新增 `benchgate` 工具 + CI 缓存基线回归门禁（25% 阈值、1000ns 最小绝对差；首次无基线跳过）；benchgate 单测 3 个通过 |
| PERF-05 积压持久化批量化 | **本轮完成** | 批量写/每批 fsync 已有；新增 `WithBacklogFsync(bool)`（默认 true）；`TestPERF05BacklogFsyncOption` |

**目标对照**：单客户端 Put **42,075 put/s**（目标 ≥20k，已超过）；64KiB 单消息已支持；1,000 在线客户端规模压测尚未做；覆盖率 udp 75.4%。

**注意**：`QueueFullBlock` 阻塞读循环换不丢包，实时性敏感场景建议默认 Drop；解压输出/临时缓冲仍约 2.6KB/条分配；benchmark 只适合同机前后对比，CI 门禁基于缓存基线。`bytes.Buffer` 未做池化（返回值所有权交给调用方，池化需深拷贝、收益为负）；Notice 未实现全局定时器堆，但已消除 per-message goroutine 并由 8 worker 扇出，开销可控。

## 17. OBS-01 ~ OBS-04 执行记录（2026-12-18）

**结论**：§4.5 可观测性条目全部落地；`Stats()` 从「几个计数器」升级为可排障、可接监控的完整快照，并新增事件 Hook 与 Prometheus 文本导出。

| 需求 | 状态 | 实现与验证 |
| --- | --- | --- |
| OBS-01 Stats 快照 | **本轮完成** | 新增 `BytesReceived/BytesSent`、`UnknownCommands`、`Retransmissions`、`GetRequests/GetSuccesses/GetTimeouts`、`NoticeSent/NoticeAcked/NoticeFailed`、`BacklogLength`、`OnlineClients`、`RTT{RTTStats}`（指数桶近似 P50/P95/P99/Avg/Max）；`Servers.Stats()` 附带在线数与 RTT，`Client.Stats()` 附带积压长度；`TestOBS01StatsSnapshot`、`TestOBS01RTTHistogram` |
| OBS-02 事件 Hook | **本轮完成** | `Servers.OnEvent / ClearEventHook`、`Client.OnEvent / ClearEventHook`；`EventType` 覆盖 connect/disconnect/auth_failure/drop/backlog_overflow/handler_error；回调同步执行 + recover（不可阻塞）；埋点覆盖握手成功、超时剔除、AEAD/ACL/名称/限速拒绝、队列满、未知指令、未注册 label、handler panic/error、积压写入失败；`TestOBS02Events` |
| OBS-03 日志分级/结构化/轨迹 | **本轮完成** | `WithLogLevel(LogLevel)`（默认 Info，对注入 Logger 同样过滤）、`NewTextLoggerLevel`、`StructuredLogger` 可选接口（key=value 字段输出）、`WithPacketTrace(bool)`（debug 级别打印脱敏数据报轨迹）；启动输出「生效配置」（`redactedConfigSummary`，绝不含 connectCode/secret）；`TestOBS03LogLevelAndPacketTrace` |
| OBS-04 指标适配示例 | **本轮完成** | `Stats.PrometheusText(prefix)` 输出 Prometheus 文本格式（零依赖，counter/gauge，RTT 分位以纳秒 gauge）；`_examples/metrics` 用标准库 `net/http` 暴露 `/metrics`，实测 `curl 127.0.0.1:9090/metrics` 返回完整指标；`TestOBS04PrometheusText` |

**验证**：`go vet` 通过；`go test ./... -count=3` 全绿（约 26s）；覆盖率 udp **75.9%** / testproxy 88.5%；`_examples` 全部可编译并通过 vet；metrics 示例运行后 `/metrics` 拉取成功（`beacon_tower_packets_received_total` 等 20+ 指标）。benchmark 不受影响（OBS 埋点仅为原子计数与可选 debug 分支）。

**破坏性**：无（Stats 为新增字段、新增方法/类型/Option）；注入的自定义 Logger 会受 `WithLogLevel` 过滤（默认 Info，行为向后兼容）；`WithPacketTrace` 默认关闭。

## 18. TRANS-01 / TRANS-02 执行记录（2026-12-18）

**结论**：传输层决策已落地并固化为「可验证的约束」，而不是只写在文档里。决策全文见 [docs/design-transport.md](./docs/design-transport.md)。

| 需求 | 状态 | 实现 |
| --- | --- | --- |
| **TRANS-01** `tcp/` 去留 | **完成（移除）** | `git rm -r tcp`（原目录仅 `version.go`，`var version="v0.1.1"` 与仓库 tag 不符，全仓库零 import）；README 顶部/已知限制/项目结构/路线图同步；TODOLIST 旧条目改为「已决策不实现」并附理由链接 |
| **TRANS-02** 传输抽象 | **完成（明确不做）** | 代码中**无**任何 `Transport`/`Conn` 抽象；决策文档记录 5 条理由（语义差异、过早抽象绑死热路径、仅一种真实实现、可逆性、共享数据模型已足够）与 2 条重新评估触发条件 |
| 决策守卫（工程化） | **完成** | CI 新增 `Verify transport decision (no tcp/ module)` 步骤：`tcp/` 目录重新出现即失败并提示先更新决策文档；gofmt 门禁从 `udp tcp _examples benchgate` 收敛为 `udp _examples benchgate` |

**模块边界（决策后）**：根 module 只剩 `benchgate`（工具）；库本体是独立 module `udp`；`_examples` 是独立 module（`require udp v0.0.0` + `replace ../udp`）；无 `tcp/`。

**验证**：`go build ./...`/`go vet ./...`（根 module、udp、_examples）全部通过；`go test ./...` 全绿；LF 模拟 `gofmt -l udp _examples benchgate` 干净；`actionlint` 0 告警；本地模拟 `tcp/` 重建可让守卫生效（见下）。

**影响**：删除 `tcp/` 是**非破坏性**变更（无任何代码引用它，module path 不变）；下游安装路径始终是 `go get github.com/mangenotwork/beacon-tower/udp`。README 不再出现「TCP 规划中」这类无法兑现的承诺。

## 19. 版本统一管理与 v1.0.0 发布（2026-12-18，ENG-05）

**结论**：版本号从「散落在多个文件、彼此不一致」改为**单一版本源 + 自动校验 + 自动回写**，当前版本统一为 **v1.0.0**。

### 19.1 唯一版本源与校验链

| 项 | 内容 |
| --- | --- |
| 唯一版本源 | 仓库根 [`VERSION`](./VERSION)，内容 `v1.0.0` |
| 必须与之一致的位置 | `udp/version.go` 的 `var version`；README「当前版本：**vX.Y.Z**」标记；README 迁移指南标题终点；`CHANGELOG.md` 首个版本小节标题 |
| 校验工具 | `go run ./versiongate`（根 module 工具，零依赖）：逐项比对，不一致即非零退出并给出 got/want；另提示子模块 tag 是否已打（发布步骤，不阻塞 CI） |
| 自动回写 | `go run ./versiongate -sync`：从 VERSION 回写上述三处；`-sync -v=v1.1.0` 可一步完成「改 VERSION + 回写」 |
| CI 门禁 | `.github/workflows/ci.yml` 的 `Verify version consistency` 步骤（格式 job），任何漂移导致构建失败 |
| tag 规则 | 库本体是独立 module，**必须**打 `udp/vX.Y.Z` 子模块 tag；根 tag `vX.Y.Z` 仅标记工具/仓库快照，不用于库分发 |

### 19.2 本次调整明细

- `VERSION` 新建为 `v1.0.0`；`udp/version.go` 由 v0.1.0 → **v1.0.0**，注释说明「唯一版本源」与 SemVer 承诺。
- README：顶部新增「当前版本：**v1.0.0**」标记行并改为 v1.0.0 定位；迁移指南标题 `v0.0.3 → v1.0.0`；版本历史表当前行改 v1.0.0；新增「版本策略」小节（单一版本源、发版流程、模块与 tag 对应、SemVer 承诺、线格式版本独立于库版本）。
- 新增 [`CHANGELOG.md`](./CHANGELOG.md)（Keep a Changelog 格式）：`[1.0.0]` 小节列新增/变更/移除/迁移，并保留 v0.0.1–v0.0.3 历史条目。
- 新增 `versiongate/`（`main.go` + 7 组单测：版本源解析与归一化、四项漂移检测、`-sync` 回写且不破坏其他内容、SemVer 正则、从子目录定位仓库根）。
- CI：格式门禁加入 `versiongate`；新增版本一致性步骤；根 module 步骤改为 `Build/Vet/Test root module (tools)`（覆盖 `benchgate` + `versiongate`）。
- 历史一致性：`v0.1.0` 明确为**开发期里程碑名**（未单独发布），其成果全部包含在 v1.0.0；PLAN 中 §12–§18 的阶段性记录保留原编号与日期，不回改历史。

### 19.3 验证

- `go run ./versiongate`：4 项检查全 OK（`udp/version.go` / README 当前版本 / README 迁移目标 / CHANGELOG 首节），并提示 `udp/v1.0.0` tag 待打。
- `go test ./versiongate/`：7 组用例全绿（含 5 个漂移子场景与 `-sync` 回写）。
- `go build ./...` / `go vet ./...`（根 module 含两个工具）通过；CI YAML 通过 actionlint。
- `go test ./udp/...` 全绿（版本常量变更不影响库行为）。

### 19.4 发布步骤（未执行的部分）

tag 与推送属于发布动作，需要先提交本次改动：

```bash
git add -A && git commit -m "release: v1.0.0"
git tag -a udp/v1.0.0 -m "udp/v1.0.0"
git tag -a v1.0.0 -m "v1.0.0"
git push origin main udp/v1.0.0 v1.0.0
go run ./versiongate      # 再校验一次（tag 提示应变为已就绪）
```

**v1.0.0 的含义与承诺**：自本版本起对外 API 遵守 SemVer——`MAJOR` 为破坏性（线格式/导出 API/语义）、`MINOR` 为向后兼容新增（新 Option/方法/`Stats` 字段）、`PATCH` 为修复与文档。线格式自带 `version` 字段（当前为 2），是**协议版本**，独立于库版本。

## 20. 全覆盖测试补强（2026-12-18，ENG-01/ENG-03）

**结论**：`udp` 包语句覆盖率 **75.9% → 92.3%**，`internal/testproxy` **88.5% → 98.1%**，合并 total **92.6%**；测试用例 **250** 个，CI 新增 **≥90%** 覆盖率门禁（ENG-03 的「覆盖率」项从此有硬约束）。

### 20.1 做了什么

| 批次 | 新增文件 | 覆盖对象 |
| --- | --- | --- |
| 并行补测（4 个子代理） | `log_obs_test.go`、`config_options_test.go`、`assembler_branch_test.go`、`backlog_branch_test.go`、`wire_edge_test.go`、`internal/testproxy/edge_test.go` | 日志/观测类型、35 个 Option 全矩阵、组装器与积压异常分支、线格式边界、弱网代理边界 |
| 根 agent 补测 | `client_server_ops_test.go`、`branch_extra_test.go`、`branch_extra2_test.go`、`branch_final_test.go` | 两端 API 表面与生命周期、服务端握手/收包认证重放分支、客户端收包/超时/写失败、队列满丢弃 |

### 20.2 补测挖出并修复的 2 个真实缺陷

1. **结构化日志绕过级别过滤（OBS-03）**：`levelFilterLogger.LogStructured` 直通下游 `StructuredLogger` 且不判 `min`，`textLogger.LogStructured` 也不判 —— `WithLogLevel(Error)` 下仍会输出 info 级生效配置与 debug 级包轨迹。已修复（先过滤再透传），并加守卫用例。
2. **testproxy 接受 NaN 丢包率（测试工具静默失效）**：`checkRate`/`clampRate` 用 `v<0 || v>1` 判断，NaN 恒不成立 → 配置被接受、该方向丢包被静默关闭。已修复（`math.IsNaN` 显式拦截）。

### 20.3 不可达分支（已记录，未硬凑）

`wireAEAD`/`crypto/rand` 失败、`json.Marshal` 失败、`Write/Sync/Close` I/O 故障、`percentile` 尾部、`autoWorkers` 下限、`maxFragments>65535`、`scanInterval<=0` 回退、`normalizeIPNet` 越界夹取、`nopLogger`（空函数体）等，逐条原因见 [docs/bench-baseline.md](./docs/bench-baseline.md) §14.3。

### 20.4 验证

- `go test ./... -count=1` 全绿（约 12s）；`-count=2` 全绿（约 23s，无 flake）
- `go tool cover -func`：udp 92.3% / testproxy 98.1% / total 92.6%
- 本地复算 CI 门禁逻辑：`total=92.6 ≥ 90` → PASS
- `gofmt` 干净、`go vet` 通过、CI YAML 通过 actionlint
- `-race` 仍受本机无 cgo 限制，需 CI 首次 push 验证（与既有风险一致）

**对 §2.3 目标的结论**：覆盖率目标（≥80%）已达成并显著超出；`CLAUDE`/`README` 中「覆盖率补齐」的规划项可关闭。

## 21. 使用文档编写（2026-12-18）

**背景**：README 已长到 950+ 行，混着协议设计、审计记录、API 全表与迁移指南——对"第一次接入的人"不友好（要从上往下读几百行才能跑起来）。因此把**使用者视角**的内容单独成书。

### 交付

| 文件 | 面向 | 内容 |
| --- | --- | --- |
| [`docs/usage-guide.md`](./docs/usage-guide.md) | 使用者 | 3 分钟上手（完整可运行 C/S）→ 核心概念（一张图 + 六个词 + Put/Notice/Get 选择表）→ **场景菜谱**（周期上报/指令下发/请求-响应/断网补发/大消息/嵌入宿主/安全上线/接监控）→ 配置速查（最常改 8 个 + 进阶表）→ 错误处理速查表 → 排障手册（症状→原因→处理）→ 上线检查清单 → FAQ 10 问 → 版本/升级/限制 |
| [`docs/README.md`](./docs/README.md) | 使用者 | 文档索引：按"你想干什么"选文档 + 推荐阅读路线 + 文档维护约定 |
| `README.md` | 参考手册 | 顶部新增「第一次使用？直接看使用指南」指引；项目结构补两个 docs 条目 |

### 质量保证（不是"写完就算"）

1. **文档即代码**：使用指南里的 **2 个完整可运行示例**（服务端/客户端）与 **11 个代码片段**全部实际编译验证——
   - 两个完整程序提取到临时 module（`require udp v0.0.0` + 本地 `replace`）→ `go build` / `go vet` / `gofmt` 全通过；
   - 11 个片段按"整块包进函数 + 预置公共变量"合成一个程序 → `go vet` 通过（为此顺手修正了 3 处片段自身的不严谨：`res`/`rsp`/`s` 未使用、`opts...` 占位符、片段内重复 `:=`）。
2. **链接可解析**：`docs/usage-guide.md` 9 个、`docs/README.md` 9 个、`README.md` 47 个相对链接逐条检查，0 缺失；使用指南 10 个目录锚点与 32 个标题逐一比对，全部命中。
3. **事实以代码为准**：文中的默认值（心跳 5s、在线超时 12s、单条消息 64KiB、单包 1200B、Get 超时 1.5s、Notice 3×200ms、积压 10000/64 等）、错误哨兵、方法签名均来自 `udp/config.go` 与 `go doc`，不是凭记忆写。

### 与其它文档的分工

- **使用指南**：怎么用 + 为什么这样用（不展开协议实现）；
- **README**：协议设计、包头/握手/重放细节、完整 API 摘要、配置全表、迁移指南；
- **docs/bench-baseline.md**：可复跑的性能与覆盖率数据；
- **docs/design-transport.md**：TCP/传输抽象的决策记录；
- **PLAN.md**：需求、审计、迭代与验收记录。

## 22. AI Agent 技能（Skill）编写（2026-12-18）

**背景**：人类文档（README 950 行、usage-guide 444 行）对 Agent 来说太长——每次提问都全量读会挤占上下文，且最容易踩的坑（默认凭据被拒、`Put` handler 必须返回 `error`、Get handler 注册在错的一端、至少一次语义）埋在长文里。因此新增一份**面向 Agent 的技能**，按「首轮最小上下文 + 按需加载细节」组织。

### 交付

```
.agents/skills/beacon-tower/
├── SKILL.md                    # 8 条硬约束 + 交互三选一表 + 最小可运行代码 + 按任务查表 + 交付前自检 + 禁止事项
└── references/
    ├── README.md               # 参考目录索引与维护约定
    ├── api.md                  # 构造/生命周期/处理器/Put/Get/Notice/Stats/Event/错误/Option 全表（9.2KB）
    ├── patterns.md             # 10 个场景模板（上报+结果、下发/广播/回推、双向 Get、补发、大包、嵌入、安全、监控、编解码、Agent 形态）
    ├── troubleshooting.md      # 错误类型表 + 症状→原因 + 7 条语义陷阱 + 诊断手段
    ├── testing.md              # 接入方测试套路 + 反 flaky 清单
    └── upgrade.md              # 版本源/SemVer/v0.0.x→v1.0.0 迁移/兼容性清单
docs/agent-skill.md             # 技能说明（结构、发现机制、安装到其它工作区、验证方法）
```
README 与 `docs/README.md` 已加入入口链接。

### 关键设计

| 原则 | 落地 |
| --- | --- |
| 首轮最小上下文 | `SKILL.md` 只放约束 + 心智模型 + 60 行级最小代码；细节延后到 5 份 references |
| 约束前置 | 把「最容易写错的 8 条」放在文件开头（默认凭据、handler 返回 error、Get handler 位置、name 唯一、至少一次、64KiB、积压需显式开启、Ack≠业务成功） |
| 可执行 | 所有代码片段实际编译（见下）+「交付前自检」7 条可勾选 |
| 不越界 | 明确禁止改库源码、依赖 `wire*`/`assembler` 等非承诺面、把 `Notice` 当业务确认 |

### 质量保证

1. **被发现**：仓库根 `.agents/skills/beacon-tower/SKILL.md` 已出现在本会话的可用技能目录中（`beacon-tower`），说明 DSH 本地技能提供者按 Git 根定位生效。
2. **frontmatter 可解析**：`name` / `description`（含“何时使用”）/ `whenToUse` / `metadata`。
3. **引用完整**：SKILL.md 表格 5 个 `references/*.md` + 索引内链接逐条校验存在。
4. **代码块编译通过**：SKILL.md / patterns.md / troubleshooting.md / testing.md 的 Go 片段全部提取到临时 module（`require udp v0.0.0` + 本地 `replace`）→ `go vet` exit 0。为此修正 5 处片段缺陷（未使用变量、重复 `:=`、`NoticeHandleFunc` 传错函数类型、缺 `Start`、`Set` 回调写法）。

### 与其它文档分工

- **技能（本目录）**：短、可执行、带自检，面向 Agent；
- **docs/usage-guide.md**：完整教学，面向人类；
- **README**：协议设计与参考手册；
- **docs/bench-baseline.md**：可复算的性能/覆盖率数据。

## 附录 A：旧 TODOLIST 与新需求映射

| 旧 TODO（`TODOLIST.md`） | 归入 | 版本 |
| --- | --- | --- |
| S 端 Set 应答场景 | DX-07 | v0.3 |
| S 端 Get 直接针对 ClientInfo | DX-07 | v0.3 |
| Ping 空包探测 RTT | DX-07（同时依赖 OBS-01 RTT 统计） | v0.3 |
| 设计 TCP | TRANS-01（先决策去留） | v0.4 |
| 其他设计（空项） | 由 §4 需求清单替代 | — |

## 附录 B：线格式 v2 讨论稿（供 v0.2 设计评审，不在本轮定稿）

目标：**单个 UDP 数据报 ≤ 1200 字节**（避免 IP 分片），同时塞下分片/去重/防重放所需字段。

| 字段 | 长度 | 说明 |
| --- | --- | --- |
| Magic | 2 B | 固定魔数，先筛掉垃圾包 |
| Version | 1 B | 线格式版本，旧版直接拒绝 |
| Command | 1 B | 沿用现有 6 种指令（后续可扩 `Fragment`/`Ping`） |
| Flags | 1 B | request/response、首片/尾片、压缩位 |
| Name | 7 B | 保留现有逻辑寻址（可后续扩到 16 B，需评估 V1 兼容） |
| MsgID | 8 B | 消息唯一 ID（去重、ACK 精确匹配、积压主键） |
| Seq | 4 B | 同一 (client,label) 的流内序号（顺序语义） |
| FragIndex / FragTotal | 2 B + 2 B | 分片定位 |
| Length | 2 B | 负载长度，解包先校验，防截断/越界 |
| Counter | 4 B | 防重放单调计数器（放在 AEAD 关联数据里） |
| AuthTag | 16 B | AES-GCM tag；签名不再明文占位 |
| Payload | ≤ ~1100 B | 压缩后负载 |

要点：
- 明文头从 15 B 增到约 29 B，单包有效负载仍 ≥ 1 KB，比现状（533 B）提升一倍多；64 KiB 消息约 57 片。
- `Name` 是否扩长、是否引入「服务端下发 name 别名」留给设计文档讨论；线格式一旦发布只加不改。
- 兼容策略：Version 不匹配 → 回一个「版本不支持」的明文 Reply 并计数，客户端日志明确提示升级，而不是静默超时。

## 附录 C：本次盘点的复核命令

```bash
# 基线
go version && go build ./... && go vet ./...
go test ./... -list .          # 0 测试
gofmt -l .                     # 全量文件（CRLF）
git tag ; git log --oneline -5
# 实测结论来源：本机 loopback 冒烟脚本 + 4000B 超长包编码验证（均在 %TEMP% 临时模块中运行，未改动仓库）
```
