# 传输层决策记录（TRANS-01 / TRANS-02）

> 状态：**已决策（2026-12-18）**，对应 [PLAN.md](../PLAN.md) §4.7。
> 本文档记录「为什么现在不实现 TCP」「为什么不做 Transport 抽象」，以及未来重新评估的触发条件与需要付出的改动。
> 变更本决策前请先更新本文档，并同步 [README.md](../README.md) 与 [PLAN.md](../PLAN.md)。

## 1. TRANS-01：`tcp/` 目录的去留 —— 移除

### 决策

**移除仓库根目录下的 `tcp/` 包**。原内容只有一个 `version.go`（`var version = "v0.1.1"`，与仓库实际 tag `v0.0.x` 不一致），没有任何实现、没有测试、没有任何代码引用它。

### 理由

1. **零实现、零引用**：全仓库没有任何 Go 代码 import `github.com/mangenotwork/beacon-tower/tcp`，包内只有 `Version()`。它不提供能力，只提供一个会随时间漂移的版本字符串。
2. **误导性承诺**：README 曾写「TCP 版本规划中」。用户 `go get` 到这个包后看到的是空壳，会误判项目具备 TCP 能力。移除目录比保留「规划中」更诚实。
3. **版本号与事实冲突**：`tcp/version.go` 自称 v0.1.1，而仓库 tag 只有 v0.0.1–v0.0.3，且当时 `udp/version.go` 是 v0.1.0（现统一为 v1.0.0，由仓库根 `VERSION` 单源管理）。保留它就必须持续维护一个无意义的版本号。
4. **CI/工具负担**：gofmt、vet、build 矩阵都要为它跑一遍，收益为零。
5. **不影响任何调用方**：因为无人引用，删除是**非破坏性**变更；`go.mod` 的 module path 不变。

### 已在代码/文档中落地

| 位置 | 处理 |
| --- | --- |
| `tcp/`（`version.go`） | 已删除（`git rm -r tcp`） |
| `.github/workflows/ci.yml` | 新增「Verify transport decision」步骤：若 `tcp/` 目录再次出现则 CI 失败，提示先更新本文档 |
| `README.md` | 移除「TCP 规划中」「`tcp/` 仅 version.go」表述，项目结构与已知限制同步 |
| `PLAN.md` | §4.7 TRANS-01 标记完成；§18 记录执行结果；§5 风险表与 D4 决策项标注已落地 |
| `TODOLIST.md` | 旧的「设计 tcp」条目改为「已决策：不实现，见 docs/design-transport.md」 |

### 未来重新引入 TCP 的条件（任一满足即重新评估）

1. 有**真实落地场景**需要 TCP 语义（长连接、大流量、需要内核级流控/拥塞控制），而非「UDP 不好用想换一个」。
2. 至少有 **1 个真实下游项目**愿意作为首批使用者并参与联调/回归。
3. 需求能明确回答：是否需要与 udp 共享同一套 `Put/Get/Notice` 业务语义？如果是，能否复用现有的 msgID 去重、积压与重连模型？

### 若重新引入，需要付出的改动

- 新建**独立 Go module** `github.com/mangenotwork/beacon-tower/tcp`（与 `udp` 同级，各自 `go.mod`），不要塞进根 module。
- 复用而非照抄 `udp` 的：错误哨兵（`errors.go`）、日志接口（`Logger`/`StructuredLogger`）、`Option` 风格配置、`Stats`/`Metrics` 结构、事件 `Event`/`EventType`。
- **不要复用** UDP 的：可靠层设计（TCP 自带有序可靠传输，ACK/重传/积压/重连属于重复实现）、心跳保活节奏、`commandPing`。业务层语义（Put/Get/Notice、msgID 去重）可复用。
- 需要独立的一套集成测试与 `internal/testproxy` 的 TCP 版本（丢包/延迟注入对 TCP 意义不同，应改为连接中断/半开连接/慢读注入）。
- 版本与 tag 规则：`tcp/vX.Y.Z` 子模块 tag。

## 2. TRANS-02：是否做 `Transport` 接口抽象 —— 暂不做

### 决策

**不引入** `Transport`/`Conn` 抽象层；`udp` 保持「UDP 专用协议库」定位。

### 理由

1. **语义差异大于共性**：UDP 侧的核心价值是「在不可靠传输上补可靠性与安全」（ACK/重传/积压/去重/分片/重放窗口）；TCP 侧这些能力大多由内核提供。把两者塞进同一个接口，要么抽象过粗（只剩 Send/Recv，等于没抽象），要么抽象过细（接口里出现 `fragment`、`replayWindow` 这类 UDP 专属概念，TCP 实现被迫空转）。
2. **过早抽象会绑死核心**：当前 `udp` 的热路径（worker pool、分片、AEAD、msgID 路由）是为 UDP 优化的。一旦为了「可替换传输」把它们挪到接口后面，会引入间接调用、额外分配与状态同步，损吞吐且难以再演进。
3. **只有一种真实实现**：抽象的价值来自「至少两个实现 + 明确的共同需求」。现在 TCP 未实现、也没有第二家使用者，抽象是纯投机。
4. **可逆性**：不抽象的代价是「将来要做时得重构」。但真到那时，TCP 大概率是独立 module + 独立实现，只需要共享**数据模型**（`Stats`、`Event`、错误哨兵）而不需要共享**传输接口**——共享数据模型现在已经做到了（都在 `udp` 包里导出，未来可提到共享包）。

### 已在代码/文档中落地

- 代码：**无任何** `Transport`/`interface{ Send() }` 之类的抽象；`Servers`/`Client` 直接持有 `*net.UDPConn`。
- 文档：本节即为决策记录；README 的路线图不再出现「传输抽象层」。
- 可复用的共享面已经导出（未来若抽公共包可直接搬走）：`Logger`/`StructuredLogger`、`LogLevel`、`Stats`/`RTTStats`/`PrometheusText`、`Event`/`EventType`、`StatusCode`/`RemoteError`、错误哨兵、`Option` 模式。

### 重新评估的触发条件

同时满足以下 2 条才考虑抽象：

1. 已经存在 **2 个生产级实现**（例如 udp + tcp，且都有人真实使用）。
2. 能写出**少于 6 个方法**的接口，且两个实现都不需要「空转」越界概念。

即便如此，也优先做**共享数据模型包**（`observability`/`errors`/`config`），而不是把传输接口塞进协议核心。

## 3. 当前仓库的模块边界（决策后的实际结构）

```
beacon-tower/
├── go.mod              # 根 module：仅承载工具（benchgate）
├── benchgate/          # benchmark 回归门禁（package main）
├── udp/                # 库本体：独立 module github.com/mangenotwork/beacon-tower/udp
│   ├── go.mod
│   └── internal/testproxy/
├── _examples/          # 独立 module，require udp + replace ../udp
└── docs/               # 设计与基线文档
```

> 注意：根 module 现在不再包含任何库代码（`tcp/` 移除后只剩 `benchgate`）。给下游的安装路径始终是 `go get github.com/mangenotwork/beacon-tower/udp`。

## 4. 相关需求编号对照

| 需求 | 决策 | 备注 |
| --- | --- | --- |
| TRANS-01 `tcp/` 去留 | **移除** | 非破坏性（无人引用） |
| TRANS-02 传输抽象 | **暂不做** | 触发条件见 §2 |
| D4（PLAN §9 决策项） | 与 TRANS-01 一致 | 已落地 |
| D9（PLAN §9 决策项） | 与 TRANS-02 一致 | 已落地 |
| P5 场景（其它传输） | 冻结为「未实现」 | 不在 v1.0 前承诺 |
