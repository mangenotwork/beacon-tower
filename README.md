# beacon-tower

**基于 UDP 的应用层网络传输协议库**：为 C/S（Client/Server）架构提供认证加密、确认重传、消息分片重组、断线补发、积压持久化与可嵌入的生命周期管理。

> 当前版本：**v1.0.0**（`udp/version.go`、仓库根 [VERSION](./VERSION) 与 [CHANGELOG.md](./CHANGELOG.md) 由 CI `versiongate` 校验一致；自 v1.0.0 起遵守 SemVer 兼容承诺，见「版本策略」）。
> 当前实现为 `udp/` 子模块的 **v1.0.0**（首个 v1 正式版本；包含「可信」重构、线格式 v2 + 消息分片重组、安全加固、易用性 API、性能与可观测性等全部工作，见 [CHANGELOG.md](./CHANGELOG.md)）。线格式与 v0.0.3 **不兼容**，双端必须同时升级。
> Go 1.19+，**零第三方依赖**（仅标准库）。**UDP 专用协议库**：不提供 TCP 实现，也不提供传输抽象层（决策与理由见 [docs/design-transport.md](./docs/design-transport.md)）。

> 📖 **第一次使用？直接看 [使用指南 docs/usage-guide.md](./docs/usage-guide.md)**：3 分钟跑通 → 场景菜谱（周期上报 / 指令下发 / 请求-响应 / 断网补发 / 大消息 / 嵌入宿主 / 安全上线 / 接监控）→ 配置速查 → 错误对照 → 排障手册 → 上线检查清单。
> 本 README 是**参考手册**：协议设计、完整 API 摘要、配置全表、迁移指南；文档目录见 [docs/README.md](./docs/README.md)。

## 特性

- **认证加密** — AES-256-GCM AEAD；密钥由 `secret` 经 `SHA-256` + `HMAC-SHA256` 派生，握手时服务端下发 8 字节随机会话盐；完整 30 字节包头以 AAD 参与认证；不再有明文签名、DES-ECB、明文连接码。
- **挑战-应答双向认证** — 每次握手客户端发送 16 字节随机 `client_nonce`（在 AEAD 密文内），服务端在应答中原样回显、客户端常数时间校验；客户端还可用 `WithServerName` 校验服务端名称。凭据（连接码/nonce）只存在于 AEAD 密文中，明文包头与日志都不含凭据。
- **防重放** — 每个会话每个数据报（含每个分片）携带单调递增 `counter`，接收端用 64 位滑动窗口去重；过旧、重复的包直接丢弃并计数。
- **可靠投递** — `Put` 先写入实例级积压再发送；服务端按「客户端 name + msgID」去重（断线重连后仍有效），ACK 丢失后的重传不会重复执行业务；未确认消息由独立补发循环（默认 50ms 一轮）在线重传，同一消息两次重传间隔至少 `heartbeat/2`。
- **大消息分片** — 单条消息超出单个分片容量时自动分片，接收端按包头 `msgID` 重组（默认单条 ≤ 64 KiB，可配 1 KiB–1 MiB）；每片独立 AEAD 与独立 `counter`，分片丢失靠整条消息重传与 msgID 去重补齐。
- **断线补发** — 积压可落盘（`长度 + CRC32 + JSON` 追加写），`Stop` 时压缩整理；重启或重连后自动补发。内存积压有上限，弱网恢复按批补发，避免瞬间雪崩。
- **可嵌入** — `New` 只构造（`NewServers` 额外 bind 端口），`Start` / `Run` / `Wait` / `Stop`（幂等）；不接管信号、不 `os.Exit`，信号与退出流程由宿主程序决定。
- **易用性 API（§4.3 DX-02/03/06/07）** — 关键路径 `Context` 化（`Client.PutContext`/`GetContext`/`PingContext`，`Servers.GetContext`/`GetAtIPContext`/`GetFromClientContext`）；handler 可注销（`RemovePutHandleFunc`/`RemoveGetHandleFunc`/`RemoveNoticeHandleFunc`）；`Put` 处理器返回 `error` 时服务端回 `StatusHandlerError`，客户端可通过 `PutResult` 回调观测被拒消息；导出 `StatusCode` / `HandlerCode` / `RemoteError`，业务码可 `errors.As` 取；`Put` 回调里拿到的 `ClientInfo` 可直接 `Set`/`GetFromClient` 回推；`Client.Ping` 用空 `ping` 指令测 RTT。
- **实例隔离** — 没有任何包级全局状态（旧版的 `signMap` / `backlog` / `GetDataMap` / `NoticeDataMap` 均已移除）；同进程可跑多个 `Servers` / `Client` 实例。
- **访问控制与抗滥用** — 默认凭据（内置 `connectCode` + `defaultSecret`）在构造时直接返回 `ErrInsecureDefaults`，必须显式配置凭据（仅开发/测试可 `WithInsecureDefaults(true)` 放行）；服务端可选每 IP 令牌桶限速、握手应答超请求 4 倍即丢弃防放大；IP（精确 IP/CIDR v4/v6）与客户端名称黑白名单，deny 优先。
- **密钥轮换** — 服务端 `RotateSecret(newSecret, grace)` 在宽限期内兼容旧密钥、已建立会话不受影响；`RotateConnectCode(code)` 换连接码；客户端 `RotateSecret(newSecret)` 立即用新密钥重新握手。
- **可观测（§4.5 OBS-01~04）** — 可注入 `Logger`（默认 stderr；`WithLogLevel` 分级、`WithPacketTrace` 输出脱敏数据报轨迹、实现 `StructuredLogger` 时字段化输出）；`Stats()` 暴露收发包/字节、丢弃、解包错误、认证失败、重放、限速、未知指令、重传、Get/Notice 结果、积压长度、在线数与 RTT 近似分位；`OnEvent` 事件 Hook 覆盖连接/断开/认证失败/丢弃/积压溢出/handler 错误；`Stats().PrometheusText(prefix)` 导出 Prometheus 文本（零第三方依赖）；`OnLineTable()` 返回 `name@addr` 在线快照。
- **可配置** — 函数式 `Option`，心跳、超时、重试、`maxDatagram`、单条消息上限 `maxMessage`、重组超时/并发组数、积压上限/目录/批量、重连退避、ID 节点号、日志级别与数据报轨迹，以及凭据、ACL、限速等安全项均可配；默认值见 [udp/config.go](./udp/config.go)。
- **性能与容量（§4.4 PERF-01~05）** — 本机实测单客户端 Put **42,075 put/s（0 lost）**（目标 ≥20k）、Get 完整往返 **75,551 ns/op**、Ping RTT **65,511 ns/op**、64 条积压批量落盘约 **244 µs**（`BenchmarkBacklogFlush64`，关闭 fsync）；收包用固定 worker + 有界队列，队列满默认丢弃（可配 `QueueFullBlock` 强背压、不丢包）；`Notice`/`NoticeAll` 用 8 个 worker 限并发扇出；解压路径复用 `flate.Reader`（`DecodePayload` 每条约 2.6KB 分配）；benchmark 套件与 `benchgate` 回归门禁已接入 CI（详见「性能与基准」）。
- **轻量** — 固定 30 字节明文头 + AEAD 负载，单数据报默认 ≤ 1200 字节（避免 IP 分片）；大消息自动分片，无需业务层拆分；编解码只依赖标准库（`encoding/json`、`compress/zlib`、`crypto/*`）。

---

## 快速开始

### 安装

```bash
go get github.com/mangenotwork/beacon-tower/udp
```

> `udp/` 是独立 Go module，导入路径为 `github.com/mangenotwork/beacon-tower/udp`。发版使用带前缀的子模块 tag（`udp/v1.0.0`），`go get .../udp@v1.0.0` 即可；若该 tag 尚未推送，`go get` 会解析到伪版本，生产使用请锁定具体 commit（tag 与发版流程见「版本策略」）。

### 服务端（完整示例，可直接运行）

```go
package main

import (
	"log"
	"os"
	"os/signal"

	"github.com/mangenotwork/beacon-tower/udp"
)

func main() {
	// NewServers 只构造并绑定 UDP 端口，尚未启动收发循环。
	// connectCode / secret 双端必须一致且必须显式配置：使用内置默认凭据会直接返回
	// ErrInsecureDefaults（仅开发/测试可显式 WithInsecureDefaults(true) 放行）。
	s, err := udp.NewServers("0.0.0.0", 12345,
		udp.WithName("center"),
		udp.WithConnectCode("dev-connect-code"),
		udp.WithSecret("dev-secret-at-least-16-bytes"),
	)
	if err != nil {
		log.Fatal("NewServers: ", err)
	}

	// 注册 Put 处理器；重复注册同一 label 返回 ErrHandlerExists。
	// 返回值 error 是 DX-03 语义：返回 nil 表示处理成功；返回 error（或 panic）时
	// 服务端回 StatusHandlerError，客户端可通过 PutResultHandleFunc 观察到被拒消息。
	if err := s.PutHandleFunc("report", func(s *udp.Servers, c *udp.ClientInfo, body []byte) error {
		log.Printf("收到 %s(%s) 上报: %s", c.Name, c.Addr, body)
		return nil
	}); err != nil {
		log.Fatal("PutHandleFunc: ", err)
	}

	// 注册 Get 处理器：客户端 Get("hello", ...) 时调用；
	// 第一个返回值为业务码，0 表示成功（udp.HandlerOK）。
	if err := s.GetHandleFunc("hello", func(s *udp.Servers, param []byte) (int, []byte) {
		return udp.HandlerOK, []byte("hello from " + s.GetServersName())
	}); err != nil {
		log.Fatal("GetHandleFunc: ", err)
	}

	if err := s.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	// 生命周期归宿主程序：库不再接管 SIGINT/SIGTERM，也不会 os.Exit。
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt)
	<-quit
	if err := s.Stop(); err != nil {
		log.Printf("Stop: %v", err)
	}
}
```

### 客户端（完整示例，可直接运行）

```go
package main

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/mangenotwork/beacon-tower/udp"
)

func main() {
	// NewClient 只解析目标地址；Start 时才建立 UDP socket 并发起握手。
	// secret 至少 16 字节；使用内置默认凭据同样会返回 ErrInsecureDefaults。
	c, err := udp.NewClient("127.0.0.1:12345",
		udp.WithName("node1"),
		udp.WithConnectCode("dev-connect-code"),
		udp.WithSecret("dev-secret-at-least-16-bytes"),
		udp.WithServerName("center"),    // 可选：校验握手应答中的服务端名称（SEC-06 双向认证）
		udp.WithBacklogDir("./backlog"), // 不配置则积压仅存内存
	)
	if err != nil {
		log.Fatal("NewClient: ", err)
	}

	// 服务端 Notice 指定 name 为 "node1"（或使用 NoticeAll）命中本客户端时触发。
	if err := c.NoticeHandleFunc("cmd", func(c *udp.Client, data []byte) {
		log.Printf("收到通知: %s", data)
	}); err != nil {
		log.Fatal("NoticeHandleFunc: ", err)
	}

	// DX-03：观察每条 Put 的最终结果（成功也会回调；被拒绝时 Err 为 *RemoteError）。
	// 回调在收包 worker 中执行，不能阻塞（见「已知限制」）。
	if err := c.PutResultHandleFunc(func(_ *udp.Client, r udp.PutResult) {
		if r.Err != nil {
			log.Printf("Put 被拒绝: label=%s status=%s err=%v", r.Label, r.Status, r.Err)
		}
	}); err != nil {
		log.Fatal("PutResultHandleFunc: ", err)
	}

	if err := c.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	go func() {
		for i := 1; ; i++ {
			time.Sleep(2 * time.Second)

			// Put 先入积压，已连接时立即发送；确认由服务端 ACK 驱动。
			if err := c.Put("report", []byte(fmt.Sprintf("第 %d 条数据", i))); err != nil {
				log.Printf("Put 失败（超过 maxMessage 或积压已满）: %v", err)
			}

			// Get 是同步请求-响应；握手完成后才可用，未连接时快速返回 ErrNotConnected。
			rsp, err := c.Get("hello", nil)
			if err != nil {
				log.Printf("Get 失败: %v", err)
				continue
			}
			log.Printf("Get 返回: %s", rsp)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt)
	<-quit
	if err := c.Stop(); err != nil {
		log.Printf("Stop: %v", err)
	}
}
```

### 运行说明

1. 先启动服务端，再启动客户端；两端 `connectCode` 与 `secret` 必须完全一致且显式配置（`secret` ≥ 16 字节；使用内置默认凭据时两端都会在构造阶段返回 `ErrInsecureDefaults`），否则握手静默失败（双方只会累积认证失败计数，不会回错误包）。
2. `Client.Start()` 会**立即**发起首次 `Connect`（不再等待第一个心跳周期）；若服务端未就绪或凭据不一致，客户端会按退避持续重试，期间 `Get` 返回 `ErrNotConnected` 属正常。
3. `_examples/` 已重写为**单个 module**：`_examples/go.mod`（`require github.com/mangenotwork/beacon-tower/udp v0.0.0` + `replace github.com/mangenotwork/beacon-tower/udp => ../udp`），目录为 `basic/server|client`、`notice/server|client`、`security/server|client`、`embed`、`metrics`。运行方式：`cd _examples && go run ./basic/server`（客户端另开终端执行 `go run ./basic/client`），其余示例同理；`embed` 在同一进程内同时跑服务端与客户端并演示 `Set`/`GetFromClient`，`metrics` 把 `Stats().PrometheusText` 挂到 `/metrics` 并用 `OnEvent` 记录事件。CI 在 Linux stable 上对 `_examples` 执行 `go build ./... && go vet ./...`，gofmt 门禁也包含 `_examples`。
4. handler 的错误语义（DX-03）：服务端 `PutHandleFunc` 的 handler 返回非 nil `error`（或 panic）时回 `StatusHandlerError`，客户端把该消息移出积压不再重试，并通过 `PutResult` 回调给出 `Err=*RemoteError`；`Get` handler 返回非 0 业务码时调用方仍会拿到应答数据，同时 `Get` 返回 `*RemoteError`（`errors.As` 可取 `HandlerCode`）。

### 示例（`_examples/`）

`_examples/` 是**独立的单个 Go module**（`require github.com/mangenotwork/beacon-tower/udp v0.0.0` + `replace ... => ../udp`），所有示例都可直接编译运行。先 `cd _examples`，再按需执行：

| 示例 | 运行命令 | 内容 |
| --- | --- | --- |
| basic | `go run ./basic/server` / `go run ./basic/client` | 最小可用服务端与客户端：Put/Get、`PutResult` 回调、`Ping` |
| notice | `go run ./notice/server` / `go run ./notice/client` | S → C 通知与逐节点 ACK（`NoticeAll` + `NoticeRetry`） |
| security | `go run ./security/server` / `go run ./security/client` | 显式凭据、IP 白名单、每 IP 限速、`WithServerName` 身份校验 |
| embed | `go run ./embed` | 单进程同时跑服务端与客户端，演示生命周期与 `Set`/`GetFromClient` |
| metrics | `go run ./metrics` | 可观测性示例（OBS-02/04）：`Stats().PrometheusText` 挂到 `http://127.0.0.1:9090/metrics`、`OnEvent` 事件 Hook，并用周期 Put/Get/Ping 产生指标 |

源码入口：[_examples/basic/server/main.go](./_examples/basic/server/main.go)、[_examples/basic/client/main.go](./_examples/basic/client/main.go)、[_examples/notice/server/main.go](./_examples/notice/server/main.go)、[_examples/notice/client/main.go](./_examples/notice/client/main.go)、[_examples/security/server/main.go](./_examples/security/server/main.go)、[_examples/security/client/main.go](./_examples/security/client/main.go)、[_examples/embed/main.go](./_examples/embed/main.go)、[_examples/metrics/main.go](./_examples/metrics/main.go)；module 定义见 [_examples/go.mod](./_examples/go.mod)。CI 在 Linux stable 上对 `_examples` 执行 `go build ./... && go vet ./...`（gofmt 门禁含该目录）。

---

## 协议与安全设计

### 1. 线格式 v2：30 字节包头 + AEAD 负载

```
包头（固定 30 字节，多字节整数均为小端）：
 0..1   magic(2B)       2   version(1B)     3   command(1B)     4   flags(1B)
 5..11  name(7B)        12..15 counter(4B)  16..17 payloadLen(2B)
18..19  fragIndex(2B)  20..21 fragTotal(2B) 22..29 msgID(8B)

负载（紧跟包头）：
  session 包   = 密文 || 16B tag
  bootstrap 包 = 8B 随机盐 || 密文 || 16B tag
```

| 偏移 | 字段 | 长度 | 说明 |
| --- | --- | --- | --- |
| 0–1 | `magic` | 2 B | 固定 `0xB7EC`；不是本协议的数据报直接丢弃 |
| 2 | `version` | 1 B | 固定 `2`；版本不符按 `ErrVersionMismatch` 丢弃 |
| 3 | `command` | 1 B | 指令码（见下表），内部枚举未导出 |
| 4 | `flags` | 1 B | bit0 = bootstrap 握手包；bit1 = 分片消息；其余位必须为 0 |
| 5–11 | `name` | 7 B | 发送方逻辑名，右侧空格补位（解析时 `TrimRight`）；最长 7 字节，不能含 `@` |
| 12–15 | `counter` | 4 B | 发送方会话内单调递增 `uint32`；非握手包必须 ≥ 1，握手包固定为 0 |
| 16–17 | `payloadLen` | 2 B | 包头之后的字节数（含 tag，bootstrap 包含 8 B 盐）；接收端要求它等于「数据报长度 − 30」，用于拦截截断/拼接包 |
| 18–19 | `fragIndex` | 2 B | 分片下标，从 0 开始 |
| 20–21 | `fragTotal` | 2 B | 分片总数，1 表示不分片；`fragTotal > 1` 时必须置 `flags` 的分片位，反之亦然 |
| 22–29 | `msgID` | 8 B | 消息 ID（`uint64`）；整条消息及其重传保持不变；非握手包必须 ≥ 1，握手包固定为 0 |

- 握手包（connect / 连接应答）：`flags` bit0 置位，`counter = 0`、`msgID = 0`、`fragTotal = 1`，**不分片**。
- 每个分片都是独立数据报：AAD 覆盖该片完整 30 字节包头（bootstrap 包再追加包头后的 8 字节盐）、独立 `counter`、独立 AEAD tag；同一消息的各分片共享同一 `msgID`。

> 与 v0.0.3 的区别：旧版包头中的明文签名与 DES-ECB 均已移除；不再有「Zlib 后紧接负载」的布局。**新旧线格式互不兼容**，旧包会被当作认证失败/畸形包丢弃。

**指令码**（`commandCode` 枚举本身未导出；`StatusCode` / `HandlerCode` 已导出，见下）：

| 值 | 指令 | 用途 |
| --- | --- | --- |
| `0x0` | connect | 首次握手（bootstrap 包；负载为 JSON：`code`（连接码）+ 16 B 随机 `client_nonce`，都在 AEAD 密文内） |
| `0x1` | put | 客户端上报（需要服务端 ACK） |
| `0x2` | reply | 应答：ACK / Get 响应 / 连接应答 / Ping 回包 |
| `0x3` | heartbeat | 心跳（保活 + 触发服务端刷新 `lastSeen`） |
| `0x4` | notice | 服务端下发通知（需要客户端 ACK） |
| `0x5` | get | 请求-响应（双端都可发起） |
| `0x6` | ping | 空包探测：请求只带包头 `msgID`（无负载），服务端收到后立即回 `reply`（`type=ping`、`state=ok`），用于 `Client.Ping` 测 RTT（DX-07） |

> 状态码 `StatusCode`（`StatusOK`/`StatusAuthFail`/`StatusBadRequest`/`StatusHandlerError`）与业务码常量 `HandlerCode`（`HandlerOK`/`HandlerBadRequest`/`HandlerNotFound`）已导出（DX-03），用于解释 `reply` 中的 `state_code` 与 `handler_code`；指令码枚举本身仍不导出。

**负载结构**（JSON 序列化，内部协议结构不导出；`[]byte` 字段会被 JSON 编码为 base64；`msgID` 与分片信息已在包头，负载中不再重复）：

| 负载 | 字段 |
| --- | --- |
| put | `label`、`body` |
| get | `label`、`param`（请求参数；应答统一走 reply） |
| notice | `label`、`data` |
| reply | `type`（应答的指令）、`state_code`（`StatusCode`：ok/auth_failed/bad_request/handler_error）、`handler_code`（Get 处理器首返回值，`HandlerCode` 约定 0=成功）、`data` |
| connect 请求 | `code`（连接码）、`client_nonce`（16 B 随机挑战，服务端必须回显） |
| connect 应答 | `client_nonce`（回显挑战）、`session_salt`（8 字节服务端随机盐）、`server_name`（服务端名称，供客户端可选校验） |

**完整数据报大小**：session 包 `30 + 16 + len(明文分片)`；bootstrap 包 `30 + 8 + 16 + len(明文)`。默认 `maxDatagram=1200` 时，单个分片的明文上限为 `1200 − 30 − 16 = **1154 字节**`（bootstrap 额外 8 字节盐 → **1146 字节**）。单分片超限在编码阶段返回 `ErrPacketTooLarge`；整条消息超过 `maxMessage` 返回 `ErrMessageTooLarge`（二者都不会静默发送，修复 v0.0.3 的超长包静默发送缺陷），见「消息分片与重组」。

**压缩**：消息负载先 JSON 序列化，再（默认开启）用 zlib `BestSpeed` 压缩，然后按分片做 AEAD。解压后上限 1 MiB（防 zip bomb）。压缩开关 **双端必须一致**，不一致会导致解包失败、连握手应答都无法解析。

### 2. 密钥派生与 AEAD 参数

```
psk          = SHA-256(secret)
bootstrapKey = HMAC-SHA256(psk, "beacon-tower/bootstrap-v1")
sessionKey   = HMAC-SHA256(psk, "beacon-tower/session-v1" || serverSalt)
AES-256-GCM  key = 32 B，nonce = 12 B，tag = 16 B
nonce        = counter(4B 大端) || salt(8B)
               session 包 salt 固定为会话盐；bootstrap 包 salt 为每包随机盐（并前置在负载中）
AAD          = 完整 30 字节包头（bootstrap 包再追加包头后的 8 字节盐）
```

- `secret` 至少 **16 字节**（`WithSecret` 校验，短于 `minSecretLen=16` 返回 `ErrInvalidSecret`），双端一致；内部 `SHA-256` 哈希后再用 `HMAC-SHA256` 派生，密钥长度固定 32 字节。内置默认 `secret` 长度合规但属于公开的不安全凭据，只能用 `WithInsecureDefaults(true)` 显式放行（见下文「凭据保护」）。
- 所有随机盐、随机数使用 `crypto/rand`（不再用 `math/rand`）；`client_nonce` 为 16 字节随机值，`serverSalt` 与会话密钥相关。
- AEAD/格式错误统一映射为内部 `ErrAuthFailed` / `ErrMalformedPacket`，错误文本只描述问题，**不包含** `secret`、`connectCode` 或密钥材料。

### 3. 握手：connectCode + 挑战-应答（SEC-03/06）

```
Client                                          Servers
  |  Connect(bootstrap, counter=0, msgID=0, 不分片, 负载={code, client_nonce}) --->  用 bootstrapKey 解密
  |                                                        多密钥尝试：当前密钥 → 宽限期内的旧密钥（SEC-09）
  |                                                        常数时间比较 connectCode；校验来源 IP/客户端名称 ACL
  |                                                            生成 8B 随机 serverSalt，派生 sessionKey，登记会话
  |  <---  Reply(bootstrap, counter=0, msgID=0, 不分片, 负载={client_nonce, session_salt, server_name})
  校验 client_nonce 回显（防伪造/重放服务端）、可选校验 server_name（WithServerName），派生 sessionKey，Connected()=true
  |  Heartbeat(session)  ---------------------------->  刷新 lastSeen，回 Reply(heartbeat)
```

- **挑战-应答**：客户端每次握手生成 16 字节随机 `client_nonce`（在 AEAD 密文内发送），服务端在连接应答中原样回显；客户端用 `crypto/subtle` 常数时间比较回显值，不一致即拒绝（计入 `AuthFailures`），从而避免伪造/重放的握手应答被接受。`handleConnectReply` 在已连接后会直接忽略重复/重放的连接应答，防止旧应答把会话密钥回退。
- **服务端身份校验**：客户端可通过 `WithServerName(name)` 要求应答中的 `server_name` 与期望一致（名称规则同 `WithName`：≤ 7 字节、不含 `@`），不一致则拒绝（SEC-06 双向认证）；不配置则不校验名称，只依赖 nonce 回显与预共享密钥。
- 双方通过预共享 `secret` 隐式互证：只有持有一致 `secret` 的对端才能生成可解密的 bootstrap 包。
- 握手包**从不分片**（连接码与 nonce 很小，且解密前无法用会话密钥重组）。
- 每次成功握手（含重连）都会生成新的 `serverSalt` → 新的 `sessionKey`，旧会话的包在新会话中不可用。
- 服务端按「当前密钥 → `RotateSecret` 宽限期内的旧密钥」顺序逐个尝试解密 connect 包，用能成功解密的那把 PSK 派生会话密钥；`connectCode` 用常数时间比较。
- `connectCode` 错误、`secret` 不在可接受集合、IP/名称被拒绝时，服务端只累积 `AuthFailures`、不回任何错误包；客户端持续按退避重试。详见「观测与排障」。

### 4. 重放防护

- 每个会话维护 64 位滑动窗口（按 `counter` 计数）：`counter=0` 拒绝；窗口内重复的 `counter` 拒绝；落后窗口 ≥ 64 的包拒绝；窗口内未见过的乱序包接受并更新窗口。
- 每个数据报（包括同一条消息的每个分片）各自占用一个 `counter`；会话包还要求包头 `msgID ≥ 1`（握手包为 0），同一消息的整条重传保持 `msgID` 不变，接收端重组与去重都以它为准。
- 由于每次重连都会换会话盐/密钥，旧会话抓包无法在新会话重放。
- 被拒绝的重放包计入 `Stats().Replays`，认证/格式失败计入 `Stats().AuthFailures`。

### 5. 凭据保护与不安全默认值（SEC-02/03/05）

- 凭据（`connectCode`、`client_nonce`）只出现在 AEAD 密文内；30 字节明文包头不含任何凭据，抓包看不到连接码、`secret` 或密钥材料。
- 日志与错误信息同样脱敏：握手成功/失败、密钥轮换、限速丢弃只记录名称/地址/原因，**不打印** `connectCode` / `secret` / 会话盐 / 密钥。错误文本只描述问题（如「AEAD verification failed」）。
- 默认凭据为 `connectCode="c"` + 内置 `defaultSecret`（见 [udp/config.go](./udp/config.go)，值固定且公开）。**未显式配置时构造直接失败**：`NewServers` / `NewClient` 返回 `ErrInsecureDefaults`；只配置一半（例如只设置 `WithSecret`）同样失败——`usingInsecureDefaults` 只要 `connectCode` 或 `secret` 任一仍是默认值即判定不安全。
- 仅本地开发/测试可显式 `WithInsecureDefaults(true)` 放行，此时启动日志会打印一条「使用默认连接码/密钥（已显式允许，不安全）」告警；生产环境必须通过 `WithConnectCode` + `WithSecret` 配置真实凭据（`secret` ≥ 16 字节）。

### 6. 服务端限速与握手防放大（SEC-07）

- **每 IP 令牌桶限速**：`WithRateLimit(perSecond, burst)` 启用；`perSecond=0` 表示关闭（**默认关闭**，此时 `burst` 无意义），`perSecond<0` 返回 `ErrInvalidArgument`；启用时 `perSecond>0` 且 `burst>=1`。每个来源 IP 独立一个桶，首次出现的 IP 桶是满的（`burst` 个令牌）。
- 令牌按 `(now − last) × perSecond` 补充、上限 `burst`；空闲超过 `WithRateLimitIdleTTL`（默认 `5m`）的桶会被惰性/定期回收，key 表另有硬上限（4096）并按最久未访问淘汰，保证内存有界。
- 超限的数据报在**解密前**直接丢弃，只累加 `Stats().RateLimited`，不回任何错误（不给攻击者反馈），合法客户端在令牌回补后自动恢复。
- **握手防放大**：服务端生成连接应答后，若应答数据报长度超过对应请求的 **4 倍**（正常应答约为请求的 1~2 倍），则丢弃该应答并计入 `PacketErrors`，避免小请求触发大应答的反射放大攻击。
- 限速与 IP ACL 都在解密前生效，对伪造包/垃圾包洪泛同样有效。

### 7. IP / 名称黑白名单（SEC-08）

- `WithIPAllowList(list)` / `WithIPDenyList(list)`：服务端按来源 IP 过滤，条目支持**精确 IPv4/IPv6 地址与 CIDR 网段**（如 `127.0.0.1`、`10.0.0.0/8`、`2001:db8::/32`）。
- `WithNameAllowList(list)` / `WithNameDenyList(list)`：按握手包头里的客户端 `name` 做**精确匹配**（名称是 AEAD AAD 覆盖的包头字段，被篡改会被认证失败拦下）；不支持通配/前缀。
- 判定规则：`deny` 优先于 `allow`；`allow` 为空表示不施加白名单限制（`deny` 仍生效）。IP 由 `aclRules` 判断（`nil`/非法长度 IP 一律拒绝）；名称由精确集合判断。
- 条目在**构造时解析**（`newACLRules` → `parseACLEntry`），任一条目既不是合法 IP 也不是合法 CIDR 时，`NewServers` 返回 `ErrInvalidArgument`（错误信息含条目文本、不含任何凭据）；解析后规则只读，可被多 goroutine 并发使用。
- 被 ACL 拒绝的握手计入 `AuthFailures`（IP 在解密前即拒绝；名称在解密并校验连接码后拒绝），均不回错误包。

### 8. 密钥与连接码轮换（SEC-09）

- `Servers.RotateSecret(newSecret string, grace time.Duration) error`：服务端换用新 PSK；旧密钥在 `grace` 内仍可用于握手（便于客户端分批升级），`grace<=0` 表示立即停用旧密钥；`newSecret` 同样要求 ≥ 16 字节，否则返回 `ErrInvalidSecret`。
- **已建立的会话不受轮换影响**：会话密钥由握手时的 serverSalt 从握手所用 PSK 派生，轮换只影响后续握手；旧会话按 `onlineTimeout` 自然过期。
- `Servers.RotateConnectCode(code string) error`：立即换用新连接码，空字符串返回 `ErrInvalidConnectCode`；已建立会话不受影响。
- `Client.RotateSecret(newSecret string) error`：客户端立即切到新 PSK 并主动断开、用新密钥重新握手；未确认消息留在积压中，重连后按新会话补发（期间 `Get` 返回 `ErrNotConnected`）。
- 轮换需双端配合：旧密钥客户端在 grace 过后无法再握手（只会累积 `AuthFailures`）；ACL 是静态配置，轮换密钥/连接码不会改变 ACL。

---

## 传输与可靠性

### 1. C → S：Put（积压 + ACK + 在线重传 + 去重）

1. `Put(label, data)` 先在本地完成编码与大小校验（编码后超过 `maxMessage` 或分片数超过 `maxFragments` 立即返回 `ErrMessageTooLarge`）。
2. 写入**实例级**积压队列（先入队成功才返回），若当前已连接则立即发送一次；内容超过单个分片容量时自动分片，每片独立 AEAD 与 `counter`。
3. 服务端收到 `put` 后按「客户端 name + 包头 msgID」去重（大消息在分片重组完成后才执行业务）：
   - 首次收到：执行 `PutHandleFunc`，然后回 `Reply(put, msgID, state)` 作为 ACK（ACK 通过包头 msgID 关联，负载里不再带 ID）：
     - handler 返回 `nil` → `state=StatusOK`（0）；
     - handler 返回 `error` 或 panic → `state=StatusHandlerError`（3），并记服务端告警/错误日志；
     - label 未注册、负载无法解析等 → `state=StatusBadRequest`（2）。
   - 重复收到（ACK 丢失后的重传、跨重连重放）：**不再执行业务**，只补发 ACK；已处理过的大消息的重复分片也直接补 ACK，不再重组。
4. 客户端收到 ACK 才从积压删除：`StatusOK` 正常确认；`StatusHandlerError`/`StatusBadRequest` 时放弃该消息（不再重试）并记错误日志；两种结果都会触发 `PutResultHandleFunc` 回调（`PutResult{Label, MsgID, Status, Err}`，被拒时 `Err` 为 `*RemoteError`）。`StatusAuthFail` 表示会话失效，客户端直接转入重连、不触发该回调。
5. 已连接但未 ACK 的消息由**独立补发循环**在线重传：默认每 `WithDrainInterval`（50ms）扫描一轮积压，同一消息两次重传之间至少间隔 `heartbeat/2`（默认 2.5s，下限 50ms），每轮最多 `WithBacklogBatch` 条（默认 64），逐条发送（必要时重新分片）。补发节奏与心跳解耦，弱网恢复更快。

> 语义是**至少一次（at-least-once）**：网络/重连可能让同一条消息到达多次，服务端 msgID 去重保证业务处理器不重复执行。去重窗口按客户端名称维护，默认 4096 个 msgID（见「已知限制」）。

### 2. 积压与持久化

- 积压属于具体 `Client` 实例，FIFO 保存未确认消息；内存上限 `WithBacklogMemMax`（默认 10000 条）。
- 内存满时：未配置 `WithBacklogDir` → `Put` 返回 `ErrBacklogFull`；已配置目录 → 先把内存积压**追加落盘**并移出内存（之后同一连接内不再即时重试这些条目，需等重连或重启时重新载入补发）。
- 磁盘文件由 `Dir + name + ".udb"` 决定（客户端名称决定文件名）。记录格式：`uint32 负载长度 | uint32 CRC32 | JSON{id,label,body}`，小端，追加写；每批写入后 `fsync`。
- 启动/重连时只读取自己配置目录下的 `name.udb`（**不再扫描当前目录所有 `*.udb`**），跳过 CRC/长度/JSON 损坏的记录（尾部截断即停止），重复 ID 跳过。
- `Stop()` 时执行 compact：用临时文件 + 原子替换重写为「仍未确认」的记录，回收已 ACK 数据；运行期文件只追加，不做周期清理。

### 3. S → C：Notice（逐目标 ACK + 重试 + 部分成功明细）

- `Notice(name, label, data, retry)` 面向指定 name 的**所有在线节点**（`name` 为空等价于名称 `"client"`）；`NoticeAll` 面向所有在线节点（任意 name）。
- 同一条 Notice 使用同一个包头 msgID 逐个目标下发（大负载自动分片）；客户端收到后**先回 ACK**（ACK 通过包头 msgID 关联，负载里不再带 ID），再按 msgID 去重执行 `NoticeHandleFunc`（重试不会重复执行业务）。未注册的 label 也会 ACK，只记录告警——因此 `Acked` 表示**送达**，不代表业务执行成功。
- 服务端在单次调用内同步等待所有目标 ACK：每轮把未 ACK 的目标重发一遍，间隔 `RetryInterval`，最多重试 `MaxRetry` 次后返回结果。重传是**整条消息级**的（重发全部分片），客户端按 msgID 去重。每轮扇出用 8 个 worker 限并发（目标少于 8 个时按目标数），重试轮次复用同一路径，不产生 per-message 常驻 goroutine（PERF-03）。
- 单条 Notice 编码后超过 `maxMessage` 时直接返回 `ErrMessageTooLarge`（不发送）。
- 返回值 `NoticeResult{Total, Acked, Failed}`，元素为 `name@addr`；部分失败返回 `ErrNoticePartial`，无任何目标返回 `ErrNotFound`。
- 默认重试 3 次、间隔 200 ms（未全部 ACK 时最多等待约 800 ms 后返回）；可用 `WithNoticeRetry` 或每次调用的 `*NoticeRetry{MaxRetry, RetryInterval}` 覆盖。

### 4. Get（同步请求-响应）

- 客户端 `Get` / `GetTimeout` 向服务端发起；服务端 `Get` / `GetAtIP` / `GetAtNameTimeOut` / `GetAtIPTimeOut` 向客户端发起。超时参数类型均为 `time.Duration`；`name` 为空等价于名称 `"client"`。
- `Context` 版本（DX-02）：`Client.GetContext(ctx, label, param)`、`Servers.GetContext(ctx, label, name, param)`、`GetAtIPContext`、`GetFromClientContext`；`ctx` 取消/到期返回 `ctx.Err()`，单次请求的等待上限仍由 `WithGetTimeout`（或显式 `timeout` 参数）控制。
- 请求与应答通过包头 msgID 关联（负载里不再带 ID）：响应方回 `reply` 时复用请求的 msgID。
- 默认超时 `WithGetTimeout`（1500 ms）；超时返回 `ErrTimeout`，目标不在线返回 `ErrNotFound`。对端返回非 `StatusOK` 状态时返回 `*RemoteError{Status, HandlerCode}`；handler 返回非 0 业务码时**数据照常返回**，同时返回 `*RemoteError{Status: StatusOK, HandlerCode: 码}`，可用 `errors.As(err, &re)` 取业务码，且 `errors.Is(err, ErrRemoteError)` 恒成立（`RemoteError.Unwrap` 指向该哨兵）。
- 业务码约定（DX-03）：`ServersGetFunc` / `ClientGetFunc` 的首返回值 `0` 表示成功（`HandlerOK`），其余由业务自定义（预定义 `HandlerBadRequest=1`、`HandlerNotFound=2`）；非 0 不改变线格式状态码（仍是 `StatusOK`），只随应答的 `handler_code` 返回。
- 客户端未建立会话时 `Get` **快速失败** `ErrNotConnected`（不再阻塞等超时）。
- 服务端同名多节点时 `Get` 取其中一个（map 遍历顺序，等价随机）；`GetAtIP` 按客户端 IP 过滤。
- 直达客户端（DX-07）：`Servers.Set(c, label, data, retry)` / `GetFromClient(c, ...)` 直接针对 `Put` 回调里的 `*ClientInfo` 操作，不必按 name 查在线表；`ClientInfo` 过期/伪造返回 `ErrNotFound`、nil 返回 `ErrInvalidArgument`。详见下文「Set / GetFromClient / Ping」。
- Get 请求、应答以及 Put/Notice 的大负载都会自动分片与重组；单条消息编码后仍受 `maxMessage` 约束（默认 64 KiB）：超限的请求/应答不会发出——本地发起方通常返回 `ErrMessageTooLarge`，对端收到的是 `badReq` 状态（表现为 `*RemoteError{Status: StatusBadRequest}`）。Get 本身不做整条重传：分片丢失或重组超时后最终表现为 `ErrTimeout`，需要调用方重试。

### 5. Set / GetFromClient / Ping（DX-07 直达客户端与 RTT 探测）

- **在 Put 回调里直接回推**：`PutHandleFunc` 拿到的 `*ClientInfo`（`Name` + `Addr`）可直接用于 `Set` / `GetFromClient`，适合同名多节点场景（不必再按 name 从在线表里挑）。两者都要求 `ClientInfo` 仍对应在线会话：`nil` 返回 `ErrInvalidArgument`，已离线/伪造返回 `ErrNotFound`。
  - `Set(c, label, data, retry)` 等价于只针对该客户端的单目标 `Notice`：返回 `NoticeResult{Total:1, Acked/Failed}`，重试默认取实例配置（也可传 `*NoticeRetry`），单目标未 ACK 时返回 `ErrNoticePartial`。
  - `GetFromClient(c, label, param)` / `GetFromClientTimeout` / `GetFromClientContext` 的返回语义与 `Get` 一致（`ErrTimeout`、`*RemoteError`、`ctx.Err()`）。
- **Ping（RTT）**：`Client.Ping()` / `PingTimeout(d)` / `PingContext(ctx)` 发送一个无负载的 `ping`（指令 `0x6`）消息，服务端收到后在 `handlePing` 里立即回 `reply(type=ping, state=ok)`；客户端用 `time.Since(发送时刻)` 计算 RTT。未连接返回 `ErrNotConnected`，等待超时返回 `ErrTimeout`，`PingContext` 可被 `ctx` 取消。默认等待上限为 `WithGetTimeout`（1500 ms），可用 `PingTimeout` 覆盖。RTT 精度受 Go 单调时钟粒度影响（见「已知限制」）。

### 6. 心跳、状态机与重连

客户端显式状态机：`未连接 → 连接中 → 已连接 → 已关闭`（`Connected()` 仅在「已连接」为 true）。

- `Start()` 立即发出首个 `Connect`；之后状态机由 ticker 驱动，tick 间隔取「心跳周期」与「最小重连退避」中较小者（默认 min(5s, 500ms)=500ms，下限 20ms）。
- 已连接时仍按心跳周期（默认 5s）发送一次 `heartbeat`；服务端回 `reply(heartbeat)`。
- 连续 **3 次**心跳未收到回应，或读写 socket 出错、应答发送失败时，客户端清空会话、回到「连接中」并按指数退避重连：默认 500ms 起步、逐次翻倍、上限 10s，握手成功后重置。因此断线后会先快速重试，再逐步拉长间隔。
- 服务端每个 `scanInterval`（默认 2s）扫描会话，超过 `onlineTimeout` 没有任何会话包的节点被剔除；`onlineTimeout` 默认 **12s**（已 ≥ 2×心跳），可配；若配置小于 2×心跳，启动时会自动放大到 2.5×心跳。`scanInterval` 超过 `onlineTimeout/2` 时也会被自动降低。
- 在线表键为 `name@addr`（`name@ip:port`），同名不同端口的节点独立管理；超时只剔除对应节点。

### 7. 生命周期

| 方法 | 行为 |
| --- | --- |
| `NewServers(addr, port, opts...)` | 解析配置、校验参数、**绑定 UDP 端口**；不启动收发循环 |
| `NewClient(host, opts...)` | 解析配置、校验参数、解析目标地址；不建立 socket |
| `Start()` | `Servers` 启动收包/worker/时间轮；`Client` 建立 socket、加载积压、启动收包/发送 worker、心跳以及积压补发循环。可重复调用 |
| `Run()` | `Start() + Wait()`，阻塞直到 `Stop`；不接管信号、不 `os.Exit` |
| `Wait()` | 等待所有内部循环退出（通常在 `Stop()` 之后调用） |
| `WaitContext(ctx)` / `StopContext(ctx)` | 上述 `Wait`/`Stop` 的 `context` 版本：`ctx` 取消/到期返回 `ctx.Err()`；`StopContext` 提前返回时停止流程仍在后台继续完成 |
| `Stop()` | 幂等优雅停止：关闭 socket、停止循环；`Client` 还会把未确认积压落盘；`Servers` 会唤醒阻塞中的 Get/Notice（返回 `ErrClosed`） |
| `Stop()` 之后再 `Start()` | 返回 `ErrClosed` |

> `Stop()` 之后不能再启动同一实例；需要重启请重新 `New`。SIGKILL 无法被捕获，宿主程序若要在退出时落盘，请自行监听信号并调用 `Stop()`。

### 8. 背压与并发调度（PERF-01/03）

- **收包背压**：每个实例有固定数量的收包 worker（默认 `min(2×GOMAXPROCS, 32)`，下限 2）与有界任务队列（`WithQueueDepth`，默认 1024，≥ 16）。队列满时的行为由 `WithQueueFullPolicy` 决定：
  - `QueueFullDrop`（**默认**）：立即丢弃新数据报并累加 `Stats().PacketsDropped`，不阻塞读循环——UDP 语义下最稳，突发流量只会表现为丢包计数。
  - `QueueFullBlock`：读循环阻塞等待队列空位，**不丢包**换取强背压；慢 handler 会把整个实例的收包读循环一起拖慢（队头阻塞），实时性敏感场景仍建议用默认 Drop。
- **广播调度**：`Notice`/`NoticeAll` 的每个重试轮次都用 8 个 worker 限并发下发，未 ACK 目标在轮次间重发；扇出无 per-message 常驻 goroutine，目标很多时不会瞬间创建大量 goroutine。
- **解压复用**：`DecodePayload` 用池化的 `flate.Reader`（手动解析 zlib 头/尾并校验 Adler32）替代每包 `zlib.NewReader`，把每包解压分配从约 40KB 内部状态降到 KB 级（512B 原体约 2.6KB 分配，见「性能与基准」）。
- **观测**：因队列满而丢弃看 `Stats().PacketsDropped`；`QueueFullBlock` 下队列满不丢包，排障应关注 handler 耗时与读延迟而不是丢弃计数。

---

## 消息分片与重组

线格式 v2 支持把**单条消息**（JSON + 可选 zlib 编码后的完整负载）拆成多个数据报发送，接收端按包头 `msgID` 重组；业务代码不需要感知。握手包不分片。

### 1. 发送侧

- 单分片明文上限 `chunkSize = maxDatagram − 30 − 16`：默认 `maxDatagram=1200` → **1154 字节**（bootstrap 包再减 8 字节盐）。负载按 `ceil(len(payload)/chunkSize)` 切片，最后一片可更短。
- 单条消息上限 `maxMessage`：默认 **64 KiB**，`WithMaxMessage` 可配 **1024 B – 1 MiB**；编码后超过上限返回 `ErrMessageTooLarge`。
- 分片数上限 `maxFragments = ceil(maxMessage/chunkSize)`：默认 `ceil(65536/1154) = 57`；超过时同样返回 `ErrMessageTooLarge`。调大 `WithMaxMessage` 可提高单条容量，调大 `WithMaxDatagram` 可增大单分片、减少分片数（`maxDatagram` 取值 `[256, 9000]`，且 `maxDatagram − 46` 必须 ≥ 64）。
- 每个分片都是独立的线格式数据报：独立 AEAD（AAD 覆盖该片完整 30 字节包头）、独立 `counter`、同一 `msgID`，携带 `fragIndex`/`fragTotal`（`fragTotal > 1` 时置分片 flag）。
- 握手包（connect / 连接应答）**不分片**：`counter=0`、`msgID=0`、`fragTotal=1`。

### 2. 接收与重组

- 接收端按「对端会话 + `msgID`」把分片放入重组器；`fragTotal=1` 的消息不占用重组状态，直接完成。
- 乱序分片按 `fragIndex` 拼接；重复分片（同 `msgID` + `fragIndex`，即使内容不同）**忽略**，不改变重组状态。
- 未完成的重组组超过 `WithReassemblyTimeout`（默认 **5s**）被回收；`WithMaxAssemblies`（默认 **8**，范围 **1–64**）限制每个对端同时进行的重组组数；进行中组的总负载上限为 `2×maxMessage`（默认 128 KiB），超出时淘汰最旧的组。
- 同一消息的分片字段必须一致：`fragTotal` 变化、`fragIndex >= fragTotal`、分片数超过 `maxFragments` 等按畸形包丢弃并计入 `Stats().PacketErrors`。
- 重组完成后再解码（zlib → JSON）并分发；重连时清空未完成的重组状态。

### 3. 丢片恢复

- **没有逐分片的重传/请求**：某个分片丢失后，接收端只能等整条消息重传。
  - `Put`：客户端积压未确认，补发循环重发整条消息（同一 `msgID`，重新分片）；服务端按 `msgID` 去重，业务只执行一次。
  - `Notice`：服务端按未 ACK 目标重试整条消息；客户端按 `msgID` 去重。
  - `Get`：请求/应答不做自动重传，分片丢失或重组超时后表现为 `ErrTimeout`，由调用方决定是否重试。
- 代价是弱网下可能重复传输已经到达的分片（重复带宽），换取协议简单、无需分片级 ACK。
- 极端弱网下若在 `WithReassemblyTimeout` 内凑不齐，整条消息会被丢弃：`Put`/`Notice` 依赖下一次整条重传，`Get` 依赖上层重试。

---

## 性能与基准（§4.4 PERF-01~05）

> 数字取自 [docs/bench-baseline.md](./docs/bench-baseline.md) §2 微基准、§3 端到端观测与 §11 PERF-01~05 执行记录，以及 [PLAN.md](./PLAN.md) §4.4 验收表；只用于**同机前后对比**，跨机器绝对数字不可比。

### 1. 本机实测

| 指标 | 基准 | 实测 |
| --- | --- | --- |
| 单客户端 Put 吞吐 | `BenchmarkEndToEndPut` | **42,075 put/s（0 lost）**（目标 ≥20k，已超过） |
| Get 完整往返 | `BenchmarkGetRoundTrip` | **75,551 ns/op**（27,028 B/op，71 allocs/op） |
| Ping RTT | `BenchmarkPingRoundTrip` | **65,511 ns/op** |
| 积压批量落盘（64 条、关闭 fsync） | `BenchmarkBacklogFlush64` | **244 µs/op**（244,044 ns/op） |
| 负载解压（512B 原体） | `BenchmarkDecodePayload/512B` | 10,848 ns/op（2,589 B/op，15 allocs/op） |

- 64 KiB 单条消息已支持（自动分片 + 重组，见「消息分片与重组」）；解压每条约 **2.6KB** 分配（flate 状态已池化，输出/临时缓冲仍需分配）。
- 端到端 Put 的每操作分配已从 145,812 B 降到 **15,943 B**（PERF-02，复用 flate reader + UDP 读缓冲池）。
- 单机基准不代表生产容量：1,000 在线客户端的规模压测尚未做（见「已知限制」）。

### 2. 基准套件

基准都定义在 [udp/bench_test.go](./udp/bench_test.go)；§4.4 行为用例在 [udp/perf_test.go](./udp/perf_test.go)。

| 基准 | 内容 |
| --- | --- |
| `BenchmarkSealOpenPacket` | 256B 负载 AES-256-GCM 封包 + 解包（含 30B 包头） |
| `BenchmarkEncodePayload/64B`、`/512B` | JSON + zlib 编码（writer 池化） |
| `BenchmarkDecodePayload/512B` | zlib 解压 + JSON 解码（flate reader 池化 + Adler32 校验） |
| `BenchmarkIDGenerator` | 雪花 ID 生成 |
| `BenchmarkBacklogAddDel` | 积压入队 + 删除 |
| `BenchmarkBacklogPending64` | 取 64 条待确认积压 |
| `BenchmarkBacklogFlush64` | 64 条批量落盘（关闭 fsync 衡量吞吐） |
| `BenchmarkGetRoundTrip` | 客户端 Get → 服务端 handler → 应答的完整往返 |
| `BenchmarkPingRoundTrip` | Ping 空包探测的完整往返 |
| `BenchmarkEndToEndPut` | 客户端 Put → 服务端 handler 的端到端吞吐（`-short` 下跳过） |

### 3. 运行基准

```bash
cd udp
go test -bench . -benchmem -run '^$' ./...
```

- **必须**带 `-run '^$'`：否则同进程先跑测试会干扰端到端测量；`-benchtime` 默认 `1s`。
- 数字与机器/CPU 频率/后台负载强相关，**只能同机前后对比**；弱网/重连/去重场景属于集成测试（`go test -run TestIntegration`），不要混入 benchmark 口径。

### 4. 回归门禁：`benchgate`

[benchgate](./benchgate/main.go) 是仓库根 module 的维护工具，比较两次 `go test -bench` 输出，发现显著性能回退时以非零退出码失败：

```bash
# 在仓库根目录执行：go run ./benchgate <旧 bench 输出> <新 bench 输出> [阈值百分比=25] [最小绝对差ns=1000]
cd udp && go test -bench . -benchmem -run '^$' ./... > bench-new.txt
cd .. && go run ./benchgate udp/bench-prev.txt udp/bench-new.txt 25 1000
```

- 只比较两边都存在的基准（名字匹配时去掉末尾 `-GOMAXPROCS` 后缀）；新结果比旧结果慢超过 `阈值%` **且**绝对差超过 `最小绝对差ns` 才判为回退，避免噪声误报。
- 旧文件不存在或为空时打印提示并成功退出（首次运行/缓存未命中不阻塞 CI）；检测到回退时 exit 1，并逐项打印 `旧 -> 新 ns/op` 与百分比。
- CI 的 bench job 仅在 `push` 触发：从 actions cache 恢复上一轮 `udp/bench-prev.txt` 基线（key 前缀 `bench-baseline-`）→ 跑基准 → `go run ./benchgate udp/bench-prev.txt udp/bench-new.txt 25 1000` → 把本轮结果存回缓存并归档 `bench-udp` artifact；**首次无基线自动跳过**。工具自身有单测：`go test ./benchgate`。

---

## API 摘要

所有错误均可用 `errors.Is` 判定；错误信息已脱敏。

### Servers

| 方法 | 说明 |
| --- | --- |
| `NewServers(addr string, port int, opts ...Option) (*Servers, error)` | `addr` 为空按 `0.0.0.0` 处理 |
| `Start() error` / `Run() error` / `Wait()` / `Stop() error` | 生命周期 |
| `WaitContext(ctx context.Context) error` / `StopContext(ctx context.Context) error` | 带 `context` 的 `Wait`/`Stop`：`ctx` 取消/到期返回 `ctx.Err()`；`StopContext` 提前返回时停止流程在后台继续完成 |
| `PutHandleFunc(label string, fn ServersPutFunc) error` | `ServersPutFunc = func(s *Servers, c *ClientInfo, body []byte) error`；重复注册返回 `ErrHandlerExists`；handler 返回非 nil error（或 panic）时服务端回 `StatusHandlerError`，客户端经 `PutResult` 回调观测 |
| `RemovePutHandleFunc(label string) error` | 注销 Put 处理器；不存在返回 `ErrNotFound` |
| `GetHandleFunc(label string, fn ServersGetFunc) error` | `ServersGetFunc = func(s *Servers, param []byte) (int, []byte)`；首返回值 `0` 表示成功（`HandlerOK`），非 0 随应答 `handler_code` 返回给调用方（`*RemoteError`） |
| `RemoveGetHandleFunc(label string) error` | 注销 Get 处理器；不存在返回 `ErrNotFound` |
| `Get(label, name string, param []byte) ([]byte, error)` | 向指定 name 的一个在线客户端发起 Get |
| `GetAtIP(label, name, ip string, param []byte) ([]byte, error)` | 按 name + IP 定位客户端 |
| `GetAtNameTimeOut(timeout time.Duration, label, name string, param []byte) ([]byte, error)` | 指定超时 |
| `GetAtIPTimeOut(timeout time.Duration, label, name, ip string, param []byte) ([]byte, error)` | 指定超时 |
| `GetContext(ctx context.Context, label, name string, param []byte) ([]byte, error)` | 带 `context`；`ctx` 取消/到期返回 `ctx.Err()`（DX-02） |
| `GetAtIPContext(ctx context.Context, label, name, ip string, param []byte) ([]byte, error)` | 带 `context` 的 `GetAtIP` |
| `GetFromClient(c *ClientInfo, label string, param []byte) ([]byte, error)` | 直接针对 Put 回调里的 `ClientInfo` 发起 Get（DX-07）；过期/伪造的 `ClientInfo` 返回 `ErrNotFound` |
| `GetFromClientTimeout(c *ClientInfo, timeout time.Duration, label string, param []byte) ([]byte, error)` | 指定超时 |
| `GetFromClientContext(ctx context.Context, c *ClientInfo, timeout time.Duration, label string, param []byte) ([]byte, error)` | 带 `context` + 指定超时 |
| `Set(c *ClientInfo, label string, data []byte, retry *NoticeRetry) (NoticeResult, error)` | 直接向该客户端下发通知（单目标 Notice，DX-07） |
| `Notice(name, label string, data []byte, retry *NoticeRetry) (NoticeResult, error)` | `name` 为空等价于 `"client"` |
| `NoticeAll(label string, data []byte, retry *NoticeRetry) (NoticeResult, error)` | 面向所有在线节点 |
| `OnLineTable() map[string]*ClientConnInfo` | 键为 `name@addr` 的只读快照（仅在线节点；`Online` 恒为 true，`DiscardTime` 当前未填充） |
| `OnEvent(fn func(Event))` / `ClearEventHook()` | 注册/注销事件 Hook（OBS-02）：单观察者，重复注册覆盖旧回调，`nil` 等价注销；回调同步执行且 panic 被 recover，不能阻塞（见「事件 Hook」） |
| `Stats() Stats` | 实例统计快照（OBS-01）：除各类计数外含 `OnlineClients`、`BacklogLength`、`RTT` 近似分位；`Stats().PrometheusText(prefix)` 可直接导出 Prometheus 文本（OBS-04） |
| `LocalAddr() net.Addr` | 实际监听地址 |
| `GetServersName() string` | 服务端名称（默认 `"servers"`） |
| `RotateSecret(secret string, grace time.Duration) error` | 轮换预共享密钥；旧密钥在 `grace` 内仍可握手，`grace<=0` 立即停用；已建立会话不受影响 |
| `RotateConnectCode(code string) error` | 轮换连接码；空字符串返回 `ErrInvalidConnectCode`；已建立会话不受影响 |

### Client

| 方法 | 说明 |
| --- | --- |
| `NewClient(host string, opts ...Option) (*Client, error)` | `host` 为 `"ip:port"`，构造时解析 |
| `Start() error` / `Run() error` / `Wait()` / `Stop() error` | 生命周期 |
| `WaitContext(ctx context.Context) error` / `StopContext(ctx context.Context) error` | 带 `context` 的 `Wait`/`Stop`：`ctx` 取消/到期返回 `ctx.Err()` |
| `Put(label string, data []byte) error` | 先入积压；未连接时也可入队（返回 nil），超长/积压满/实例已停止才报错 |
| `PutContext(ctx context.Context, label string, data []byte) error` | 带 `context`（DX-02）：`ctx` 已取消立即返回 `ctx.Err()`、不做入队；入队本身不阻塞，`ctx` 只决定「是否接受本次提交」 |
| `Get(label string, param []byte) ([]byte, error)` | 默认超时；未连接快速失败 |
| `GetTimeout(label string, param []byte, timeout time.Duration) ([]byte, error)` | 指定超时 |
| `GetContext(ctx context.Context, label string, param []byte) ([]byte, error)` | 带 `context`（DX-02）：`ctx` 取消/到期返回 `ctx.Err()` |
| `Ping() (time.Duration, error)` | 测到服务端的 RTT（DX-07）；默认等待上限 `WithGetTimeout`（1500 ms） |
| `PingTimeout(timeout time.Duration) (time.Duration, error)` | 指定等待上限 |
| `PingContext(ctx context.Context) (time.Duration, error)` | 带 `context` 的 RTT 探测；`ctx` 取消/到期返回 `ctx.Err()` |
| `GetHandleFunc(label string, fn ClientGetFunc) error` | `ClientGetFunc = func(c *Client, param []byte) (int, []byte)`；首返回值 `0` 表示成功 |
| `RemoveGetHandleFunc(label string) error` | 注销 Get 处理器；不存在返回 `ErrNotFound` |
| `NoticeHandleFunc(label string, fn ClientNoticeFunc) error` | `ClientNoticeFunc = func(c *Client, data []byte)` |
| `RemoveNoticeHandleFunc(label string) error` | 注销 Notice 处理器；不存在返回 `ErrNotFound` |
| `PutResultHandleFunc(fn ClientPutResultFunc) error` | 注册 Put 结果回调（DX-03）：`ClientPutResultFunc = func(c *Client, result PutResult)`；收到 ACK 时触发（成功也触发）；重复注册返回 `ErrHandlerExists` |
| `ClearPutResultHandleFunc()` | 注销 Put 结果回调（无返回值） |
| `Connected() bool` | 会话是否已建立 |
| `OnEvent(fn func(Event))` / `ClearEventHook()` | 注册/注销事件 Hook（OBS-02）：单观察者覆盖注册、同步执行且 recover，不能阻塞（见「事件 Hook」） |
| `Stats() Stats` | 客户端统计快照（OBS-01）：含 `BacklogLength`、`OnlineClients`（0/1）、`RTT` 近似分位等；`Stats().PrometheusText(prefix)` 可导出 Prometheus 文本（OBS-04） |
| `LocalAddr() net.Addr` | 本地 socket 地址（`Start` 前为 nil） |
| `GetName() string` | 客户端名称（默认 `"client"`） |
| `RotateSecret(secret string) error` | 换用新 PSK 并立即重新握手；未确认消息保留在积压中，`secret` ≥ 16 字节 |

### 类型

| 类型 | 字段 |
| --- | --- |
| `ClientInfo` | `Name string`、`Addr *net.UDPAddr`、`Interactive int64`（Unix 秒）、`PacketSize int`（收到的数据报字节数） |
| `ClientConnInfo` | `Name`、`Online bool`、`IP`、`Addr`、`LastTime int64`（Unix 秒）、`DiscardTime int64`（预留，当前未赋值） |
| `NoticeRetry` | `MaxRetry int`、`RetryInterval time.Duration`；`nil` 表示使用实例默认配置 |
| `NoticeResult` | `Total int`、`Acked []string`、`Failed []string`（元素为 `name@addr`） |
| `QueueFullPolicy` | 收包队列满时的背压策略（`int`）：`QueueFullDrop`(0，默认)、`QueueFullBlock`(1)；`String()` 返回 `drop`/`block` |
| `StatusCode` | 应答状态码 `uint8`：`StatusOK`(0)、`StatusAuthFail`(1)、`StatusBadRequest`(2)、`StatusHandlerError`(3)；`String()` 返回 `ok`/`auth_failed`/`bad_request`/`handler_error` |
| `HandlerCode` | Get 处理器业务码约定（`int`）：`HandlerOK=0`（成功）、`HandlerBadRequest=1`、`HandlerNotFound=2`；其余值由业务自定义 |
| `RemoteError` | `Status StatusCode`、`HandlerCode int`；`Error()` 给出脱敏描述；`Unwrap()` 指向 `ErrRemoteError`，故 `errors.Is(err, ErrRemoteError)` 恒成立，`errors.As(err, &re)` 可取两个字段 |
| `PutResult` | `Label string`、`MsgID int64`、`Status StatusCode`、`Err error`（`StatusHandlerError`/`StatusBadRequest` 时给出 `*RemoteError`） |
| `ClientPutResultFunc` | `func(c *Client, result PutResult)`；在收包 worker 中调用，**不能阻塞** |
| `Stats` | 计数（`uint64`）：`PacketsReceived`、`PacketsSent`、`PacketsDropped`、`BytesReceived`、`BytesSent`、`PacketErrors`、`AuthFailures`、`Replays`、`RateLimited`、`UnknownCommands`、`Retransmissions`、`GetRequests`、`GetSuccesses`、`GetTimeouts`、`NoticeSent`、`NoticeAcked`、`NoticeFailed`；快照值：`BacklogLength int`、`OnlineClients int`、`RTT RTTStats`；方法 `PrometheusText(prefix string) string`（OBS-04） |
| `RTTStats` | `Count uint64`、`P50`/`P95`/`P99`/`Avg`/`Max time.Duration`；指数桶近似（OBS-01） |
| `EventType` | `uint8`：`EventConnect`(0)、`EventDisconnect`(1)、`EventAuthFailure`(2)、`EventDrop`(3)、`EventBacklogOverflow`(4)、`EventHandlerError`(5)；`String()` 返回 `connect`/`disconnect`/`auth_failure`/`drop`/`backlog_overflow`/`handler_error`（未知值 `unknown`） |
| `Event` | `Type EventType`、`Name string`、`Addr string`、`Reason string`、`At time.Time`（触发时刻，由库填充）；`String()` 输出 `type name="..." addr="..." reason="..."` |
| `LogLevel` | `int`（值越小越详细）：`LogLevelDebug`(0)、`LogLevelInfo`(1)、`LogLevelWarn`(2)、`LogLevelError`(3)；`String()` 返回 `debug`/`info`/`warn`/`error`（越界值 `log`） |
| `StructuredLogger` | 可选扩展接口 `LogStructured(level string, msg string, fields map[string]string)`；实现它的 `Logger` 会以字段输出事件/配置/轨迹，否则退化为 `msg key=value ...` 文本 |
| `Logger` | `Debugf/Infof/Warnf/Errorf`；默认 stderr（info 级）；`NewTextLogger(w)`（info+）、`NewDebugLogger(w)`（debug+）、`NewTextLoggerLevel(w, level)`、`NopLogger()` |

### 错误哨兵

公开 API 会返回且可判定的错误（`ErrVersionMismatch` 为接收路径内部判定，一并列出便于排障）：

| 错误 | 典型来源 |
| --- | --- |
| `ErrInvalidArgument` | 参数非法（空 label、nil handler、超时区间、配置值越界等） |
| `ErrInvalidName` / `ErrInvalidSecret` / `ErrInvalidConnectCode` | `WithName` / `WithSecret`（< 16 字节）/ `WithConnectCode` 校验失败 |
| `ErrInsecureDefaults` | `NewServers` / `NewClient` 仍在使用内置默认凭据且未显式 `WithInsecureDefaults(true)`（只配一半也会触发） |
| `ErrPacketTooLarge` | 单个数据报（分片）编码后超过 `maxDatagram` |
| `ErrMessageTooLarge` | 单条消息编码后超过 `maxMessage`，或分片数超过 `maxFragments`（`Put`/`Get`/`Notice` 等发送路径） |
| `ErrVersionMismatch` | 收到的数据报版本字段不是 2（接收路径内部判定，计入 `PacketErrors`，不会从公开 API 返回） |
| `ErrHandlerExists` | 同一实例重复注册相同 label 的处理器，或重复注册 `PutResultHandleFunc` |
| `ErrNotConnected` | 客户端未建立会话时调用 `Get` / `Ping` / `GetContext` 等（快速失败） |
| `ErrTimeout` | `Get` / `GetFromClient` / `Ping` 等待应答超时 |
| `ErrRemoteError` | `Get`/`GetFromClient` 对端返回非成功状态，或对端 handler 返回非 0 业务码；也是 `*RemoteError.Unwrap()` 的目标，用于 `errors.Is` 判定（字段值用 `errors.As` 取） |
| `ErrNotFound` | 服务端 `Get`/`Notice`/`Set`/`GetFromClient` 找不到目标节点（含过期/伪造的 `ClientInfo`）；`Remove*` 注销不存在的处理器 |
| `ErrNoticePartial` | `Notice`/`NoticeAll` 只送达部分目标（明细见 `NoticeResult`） |
| `ErrClosed` | 实例已停止 / 停止后调用 `Start` / 等待中被停止 |
| `ErrBacklogFull` / `ErrBacklogClosed` / `ErrPersistence` | `Put` 时积压满（纯内存模式）、积压已关闭、落盘失败 |
| `ErrRateLimited` | 预留：服务端每 IP 限速丢弃**不对外返回**，仅用于内部统计/测试断言 |

`udp/errors.go` 中还导出了内部/预留哨兵：`ErrMalformedPacket`、`ErrAuthFailed`、`ErrUnknownCommand`、`ErrEmptyPayload`、`ErrNotStarted`、`ErrRateLimited`。正常 API 调用路径不会返回它们，分别用于内部包解析/认证失败分类、限速统计与未来扩展；认证、重放、格式错误、限速丢弃都计入 `Stats()`，不会把底层细节泄露给调用方。

> 注意：`Put` 入队成功即返回 `nil`，服务端是否接受「投递结果」通过 `PutResultHandleFunc` 异步回调给出（`StatusHandlerError`/`StatusBadRequest` 时 `PutResult.Err` 为 `*RemoteError`）；`Put` 的 `error` 只表示本地编码/积压/实例状态问题。

---

## 配置表

`Option` 由 `Servers` / `Client` 共用；**只对一端有意义的选项，在另一端会被忽略（构造不报错）**。默认值来自 [udp/config.go](./udp/config.go)。

| Option | 适用 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `WithName(name)` | 两端 | 服务端 `"servers"` / 客户端 `"client"` | 最长 7 字节，不能含 `@`；客户端名称还会拼成积压文件名，因此不能含路径分隔符（否则 `NewClient` 报错） |
| `WithConnectCode(code)` | 两端 | `"c"`（仅在 `WithInsecureDefaults(true)` 下可用） | 非空；双端一致；默认值仅供开发/测试 |
| `WithSecret(secret)` | 两端 | 无默认（内置不安全 `defaultSecret` 仅 `WithInsecureDefaults(true)` 下可用） | ≥ **16 字节**；双端一致；经 KDF 派生 AES-256 密钥 |
| `WithInsecureDefaults(allow)` | 两端 | `false` | 显式允许内置默认连接码/密钥（仅开发/测试）；为 `true` 时允许构造，若仍在使用默认凭据会打印告警 |
| `WithServerName(name)` | 客户端 | 空（不校验） | 期望的服务端名称；非空时校验握手应答中的 `server_name`，规则同 `WithName`（≤7 字节、不含 `@`） |
| `WithIPAllowList(list)` | 服务端 | 空（不限制） | 来源 IP 白名单：精确 IP 或 CIDR（v4/v6）；与 deny 同时命中时 deny 优先 |
| `WithIPDenyList(list)` | 服务端 | 空 | 来源 IP 黑名单；非法条目使 `NewServers` 返回 `ErrInvalidArgument` |
| `WithNameAllowList(list)` | 服务端 | 空（不限制） | 客户端名称白名单（精确匹配） |
| `WithNameDenyList(list)` | 服务端 | 空 | 客户端名称黑名单（精确匹配，优先于 allow） |
| `WithRateLimit(perSecond, burst)` | 服务端 | 关闭（`perSecond=0`） | 每 IP 令牌桶；启用时 `perSecond>0` 且 `burst>=1`，负值返回 `ErrInvalidArgument`；超出丢弃并计入 `Stats().RateLimited` |
| `WithRateLimitIdleTTL(d)` | 服务端 | `5m` | 限速桶空闲回收阈值，必须 > 0 |
| `WithLogger(l)` | 两端 | stderr 文本日志（info 级） | 传 `NopLogger()` 静默；可自定义实现；实现 `StructuredLogger` 时事件/配置/轨迹以字段输出 |
| `WithLogLevel(level)` | 两端 | `LogLevelInfo` | OBS-03：日志最低级别（`LogLevelDebug`/`LogLevelInfo`/`LogLevelWarn`/`LogLevelError`）；越界返回 `ErrInvalidArgument`；对 `WithLogger` 注入的 Logger 也过滤（`Errorf` 始终下发） |
| `WithPacketTrace(enabled)` | 两端 | `false` | OBS-03：在 debug 级别输出每个数据报的脱敏轨迹（`side/cmd/name/msg_id/frag/counter/bytes`，rx 另含 `bootstrap`）；不含凭据；需日志级别允许 debug 才可见 |
| `WithMaxDatagram(n)` | 两端 | `1200` | 取值范围 `[256, 9000]`；含 30 B 头与 16 B tag（bootstrap 包另加 8 B 盐）；决定单分片明文上限 `n − 46` |
| `WithMaxMessage(n)` | 两端 | `65536`（64 KiB） | 单条消息（编码后）上限，取值范围 `[1024, 1048576]`（1 KiB–1 MiB）；超出返回 `ErrMessageTooLarge` |
| `WithReassemblyTimeout(d)` | 两端 | `5s` | 未凑齐的分片组超过该时长即回收；必须 > 0 |
| `WithMaxAssemblies(n)` | 两端 | `8` | 每个对端同时进行的重组组数上限，范围 `[1, 64]` |
| `WithCompression(enabled)` | 两端 | `true` | zlib `BestSpeed`；双端必须一致 |
| `WithWorkers(n)` | 两端 | 自动 `min(2×GOMAXPROCS, 32)`，下限 2 | 收包 worker 数；显式传必须 > 0 |
| `WithQueueDepth(n)` | 两端 | `1024` | 收包任务队列；≥ 16；队列满时按 `WithQueueFullPolicy` 处理（默认丢弃并计入 `PacketsDropped`） |
| `WithQueueFullPolicy(policy)` | 两端 | `QueueFullDrop` | 收包队列满策略（PERF-01）：`QueueFullDrop` 丢弃新数据报并计数；`QueueFullBlock` 阻塞读循环等待空位（强背压、不丢包，但可能增加读延迟）；非法值返回 `ErrInvalidArgument` |
| `WithBacklogFsync(enabled)` | 客户端 | `true` | 积压每批落盘是否 fsync（PERF-05）；关闭后落盘吞吐更高，但崩溃时可能丢最后一批尚未刷盘的数据 |
| `WithHeartbeat(d)` | 两端 | `5s` | 客户端心跳周期；服务端用于计算 `onlineTimeout` 下界 |
| `WithOnlineTimeout(d)` | 服务端 | `12s`；配置 < 2×心跳 时启动自动放大到 2.5×心跳 | 默认 12s ≥ 2×5s，不触发修正 |
| `WithScanInterval(d)` | 服务端 | `2s` | 会话超时扫描周期；超过 `onlineTimeout/2` 时自动降低 |
| `WithGetTimeout(d)` | 两端 | `1500ms` | `Get` 默认超时 |
| `WithNoticeRetry(maxRetry, interval)` | 服务端 | `3` 次 / `200ms` | 初次发送 + 最多 `maxRetry` 次重传，总等待约 `(maxRetry+1)×interval` |
| `WithBacklogDir(dir)` | 客户端 | `""`（仅内存） | 落盘目录；文件名为 `name.udb`；构造时创建目录 |
| `WithBacklogMemMax(n)` | 客户端 | `10000` | 内存积压上限（条） |
| `WithBacklogBatch(n)` | 客户端 | `64` | 每次补发/落盘批大小；> `backlogMemMax` 时自动收敛到上限 |
| `WithBacklogFileMax(n)` | 客户端 | `0`（不限） | 积压文件字节上限，超限返回 `ErrPersistence` |
| `WithDrainInterval(d)` | 客户端 | `50ms` | 积压补发扫描节奏（与心跳解耦，越小恢复越快）；< 5ms 时启动自动收敛到 5ms |
| `WithReconnectBackoff(min, max)` | 客户端 | `500ms` / `10s` | 断线重连指数退避区间 |
| `WithIDNode(node)` | 两端 | 自动分配 | `0..1023`；多进程共用同一后端时用于避免 ID 冲突 |

启动时还有几项自动修正：`Servers` 的 `onlineTimeout < 2×heartbeat` 会放大到 `2.5×heartbeat`；`queueDepth < workers` 会放大到 `workers×2`；`backlogBatch > backlogMemMax` 会收敛到上限；`drainInterval < 5ms` 会提到 `5ms`。分片参数在构造时推导：`chunkSize = maxDatagram − 30 − 16`（默认 1154 B，且必须 ≥ 64 B），`maxFragments = ceil(maxMessage/chunkSize)`（默认 57）。这些规则以 [udp/config.go](./udp/config.go) 的 `applyOptions` 为准。

---

## 观测与排障

### 日志（OBS-03）

- **级别**：`LogLevelDebug`(0) → `LogLevelInfo`(1) → `LogLevelWarn`(2) → `LogLevelError`(3)，数值越小越详细；默认 `LogLevelInfo`，用 `WithLogLevel(level)` 调整。该级别对 `WithLogger` 注入的自定义 `Logger` 同样生效（内部用 `levelFilterLogger` 过滤 `Debugf`/`Infof`/`Warnf`，`Errorf` 始终下发），越界值使构造返回 `ErrInvalidArgument`。
- **内置实现**：`NewTextLogger(w)`（info+）、`NewDebugLogger(w)`（debug+）、`NewTextLoggerLevel(w, level)`（任意最低级别）、`NopLogger()`（全部丢弃）；默认 stderr 文本格式 `2006-01-02T15:04:05.000Z07:00 [级别] 消息`。
- **启动「生效配置」结构化日志**：`Servers.Start()` / `Client.Start()` 各输出一条（消息为「服务端生效配置」/「客户端生效配置」），字段来自 `redactedConfigSummary`：`role`、`name`、`workers`、`queue`、`queueFull`、`maxDatagram`、`maxMessage`、`chunk`、`compression`、`heartbeat`、`getTimeout`、`reassemblyTimeout`、`maxAssemblies`；服务端另有 `onlineTimeout`、`scanInterval`、`rateLimit`、`rateBurst`、`acl`、`nameACL`，客户端另有 `drainInterval`、`backlogDir`（只输出是否配置）、`backlogMemMax`、`backlogBatch`、`backlogFsync`、`reconnect`；末尾为 `logLevel` / `packetTrace`。摘要**不含** `connectCode` / `secret` / `client_nonce` / 密钥 / 盐。
- **数据报轨迹（`WithPacketTrace(true)`，默认 `false`）**：仅当日志级别允许 debug 时，对每个收/发数据报输出 `packet rx` / `packet tx`，字段为 `side`（server/client）、`cmd`、`name`、`msg_id`、`frag`（`index/total`）、`counter`、`bytes`（rx 另含 `bootstrap`）；轨迹不含凭据与负载内容。级别为 Info/Warn/Error 时不输出。
- **结构化输出**：若注入的 `Logger` 实现了 `StructuredLogger`（`LogStructured(level, msg, fields map[string]string)`），事件/配置/轨迹会以字段形式输出；否则退化为 `msg key=value ...` 文本（字段按 key 字典序），内置 `textLogger` 已实现该接口。
- **脱敏**：成功握手/重连/关闭、积压落盘失败、密钥与连接码轮换（只提示「已轮换」）、ACL/限速丢弃等均有日志；显式允许默认凭据时额外打印一条「使用默认连接码/密钥（已显式允许，不安全）」告警。**不会**输出 `connectCode` / `secret` / `client_nonce` / 密钥 / 盐。

### 事件 Hook（OBS-02）

- `Servers.OnEvent(fn func(Event))` / `Client.OnEvent(fn func(Event))` 注册**单观察者**回调；重复注册会**覆盖**旧回调（`OnEvent(nil)` 等价注销）；`ClearEventHook()` 注销当前回调。
- 回调在实例内部 goroutine（收包 worker / 时间轮 / 心跳与补发循环）中**同步执行**：库不做事件缓冲或历史回放，进程退出即丢；回调**不能阻塞**或做耗时操作，应尽快返回或转投自己的队列。回调 panic 会被 `recover`（该事件静默丢弃，不影响收发循环）。
- `Event{Type EventType; Name, Addr, Reason string; At time.Time}`，`At` 由库在分发时填为触发时刻；`EventType.String()` 返回 `connect` / `disconnect` / `auth_failure` / `drop` / `backlog_overflow` / `handler_error`（未知值 `unknown`）。
- 触发点：

| `EventType` | String | 触发点 |
| --- | --- | --- |
| `EventConnect` | `connect` | 服务端 `handleConnect` 会话登记成功后；客户端 `handleConnectReply` 通过 nonce 回显与可选 `WithServerName` 校验并建立会话后（仅首次连接） |
| `EventDisconnect` | `disconnect` | 服务端 `scanLoop` 中会话超过 `onlineTimeout` 被剔除（`Reason="online timeout"`）；客户端 `markDisconnected`（心跳/读写失败、Get/Ping 发送失败、补发写入失败、Put 应答 `auth_fail` 等，且仅从「已连接」迁移时触发） |
| `EventAuthFailure` | `auth_failure` | 服务端：IP ACL 拒绝、无会话、AEAD 校验失败、包头 `name` 不匹配、bootstrap 解密失败、连接码不匹配、客户端名称 ACL 拒绝；客户端：bootstrap/AEAD 失败、无会话、握手 nonce 回显不符、`WithServerName` 名称不符 |
| `EventDrop` | `drop` | 收包队列满（`QueueFullDrop`）、每 IP 限速丢弃、坏包头、bootstrap 指令不符、握手防放大丢弃、未知指令、未注册 put/get label、客户端收到被拒 Put（如 `StatusBadRequest`） |
| `EventBacklogOverflow` | `backlog_overflow` | 客户端积压写入失败（纯内存模式已满、落盘失败等），`Reason` 为错误文本 |
| `EventHandlerError` | `handler_error` | 服务端 Put handler 返回 `error` 或 panic、服务端 Get handler panic；客户端自身 Get handler panic、或收到 `handler_error` 应答（`PutResult` 路径） |

> 服务端 Get handler panic 会触发 `EventHandlerError` 并回 `bad_request`；同一地址重连覆盖旧会话会产生一次 `EventDisconnect`（reason=`replaced by new session`）。

### Stats（OBS-01）

| 字段 | 类型 | 含义 |
| --- | --- | --- |
| `PacketsReceived` / `PacketsSent` | `uint64` | 收到/发出的 UDP 数据报数（含 bootstrap 包） |
| `BytesReceived` / `BytesSent` | `uint64` | 收到/发出的 UDP 字节数（按数据报长度计，含 30 B 头、16 B tag 与盐） |
| `PacketsDropped` | `uint64` | 收包队列满且策略为 `QueueFullDrop`（默认）时丢弃的数据报数（`QueueFullBlock` 不丢包、不在此计数）；Get/Ping 应答 channel 满导致的丢弃；服务端收到未注册 label 的 Put/Get 请求时的丢弃 |
| `PacketErrors` | `uint64` | 解包/业务分发中的格式或逻辑错误（坏包头、分片重组失败、编码/应答失败、handler panic 等） |
| `AuthFailures` | `uint64` | AEAD 校验失败、会话不存在、连接码/名称不匹配、IP/名称被 ACL 拒绝、nonce 回显校验失败等认证/准入失败 |
| `Replays` | `uint64` | 被 64 位重放窗口拒绝的重复/过旧 `counter` |
| `RateLimited` | `uint64` | 服务端每 IP 限速丢弃的数据报数（仅在启用 `WithRateLimit` 时增长；限速在解密前生效） |
| `UnknownCommands` | `uint64` | 未知指令丢弃数（仅在服务端增长） |
| `Retransmissions` | `uint64` | 在线重传次数：同一积压项第二次及以后的重发（仅在客户端增长） |
| `GetRequests` | `uint64` | Get 请求数：客户端统计「发起 + 收到」，服务端统计「主动发起 + 收到客户端的 Get」 |
| `GetSuccesses` / `GetTimeouts` | `uint64` | 收到 `StatusOK` + `handler_code=0` 的成功应答数 / 等待应答超时数 |
| `NoticeSent` | `uint64` | 服务端 Notice 实际写出目标次数（含重试轮次，仅在服务端增长） |
| `NoticeAcked` | `uint64` | 服务端收到 Notice ACK 的目标次数（仅在服务端增长） |
| `NoticeFailed` | `uint64` | 重试上限后仍失败的目标数（仅在服务端增长） |
| `BacklogLength` | `int` | 客户端当前**内存**积压条数（不含已 flush 到磁盘的条目）；服务端恒为 0 |
| `OnlineClients` | `int` | 服务端在线会话数（按 `name@addr` 计）；客户端已连接为 1、否则为 0 |
| `RTT` | `RTTStats` | RTT 近似统计（见下）；采样点为客户端 `Ping`/成功 `Get` 与服务端主动成功 `Get` |

`RTTStats{Count, P50, P95, P99, Avg, Max}`：`Count` 为样本数，`P50/P95/P99/Avg/Max` 为 `time.Duration`。分位由**指数桶近似**（桶边界 `1/2/5/10/20/50/100/200/500 ms`、`1/2/5 s` 加溢出桶）取「累计占比达标的最小桶上界」，是保守近似值；依赖单调时钟，时钟粒度粗或超低延迟（本机 loopback 常见）时可能全为 `0`，用于排障量级而非精确 SLA（见「已知限制」）。

### 指标导出（OBS-04）

`Stats().PrometheusText(prefix string) string` 把当前 `Stats` 快照渲染为 Prometheus 文本格式（`# HELP` / `# TYPE` + 样本行），**零第三方依赖**，可直接挂到 HTTP `/metrics` 或交给采集器。

- `prefix` 为空默认 `beacon_tower`；仅 `[A-Za-z0-9_-]` 保留，其余字符替换为 `_`。建议只用字母/数字/下划线——`-` 不是 Prometheus 合法指标名字符，部分采集端会拒绝。
- 指标清单（`{prefix}` 为上述前缀）：counter 为 `packets_received_total`、`packets_sent_total`、`packets_dropped_total`、`bytes_received_total`、`bytes_sent_total`、`packet_errors_total`、`auth_failures_total`、`replays_total`、`rate_limited_total`、`unknown_commands_total`、`retransmissions_total`、`get_requests_total`、`get_successes_total`、`get_timeouts_total`、`notice_sent_total`、`notice_acked_total`、`notice_failed_total`、`rtt_samples_total`；gauge 为 `backlog_length`、`online_clients`，以及纳秒 RTT 分位 `rtt_p50_nanoseconds` / `rtt_p95_nanoseconds` / `rtt_p99_nanoseconds` / `rtt_avg_nanoseconds` / `rtt_max_nanoseconds`（仅 `RTT.Count > 0` 时输出）。
- HTTP 挂载示例（`s` 为 `*udp.Servers`，客户端同理用 `c.Stats()`；需 import `fmt`、`net/http`）：

```go
mux := http.NewServeMux()
mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprint(w, s.Stats().PrometheusText("beacon_tower"))
})
```

- 完整可运行示例见 [_examples/metrics/main.go](./_examples/metrics/main.go)：`cd _examples && go run ./metrics`，然后 `curl -s http://127.0.0.1:9090/metrics`；该示例同时演示 `OnEvent` 与周期 Put/Get/Ping 生成指标。

### 在线表

`OnLineTable()` 返回 `map["name@addr"]*ClientConnInfo`：条目在收到该节点任意会话包时刷新，超过 `onlineTimeout` 未收到包即被剔除。可用它观察节点是否在线、IP/端口与最后活跃时间。

### 常见问题排查

| 现象 | 可能原因 | 排查方式 |
| --- | --- | --- |
| `Connected()` 一直为 false | `connectCode`/`secret` 不一致；端口/防火墙；服务端未启动 | 服务端 `Stats().AuthFailures` 是否增长；客户端成功握手时会打印 info 日志；`Start()` 已立即发起 `Connect`，持续为 false 通常是凭据/网络问题 |
| `Get` 立即返回 `ErrNotConnected` | 会话尚未建立（`Ping` 同理） | 等待 `Connected()` 为 true；或调小 `WithHeartbeat` |
| `Put`/发送返回 `ErrMessageTooLarge` / `ErrPacketTooLarge` | 编码（JSON + base64 + 可选 zlib）后超过 `maxMessage`（默认 64 KiB）、分片数超限，或单个分片超过 `maxDatagram` | 缩短 body；调大 `WithMaxMessage` / `WithMaxDatagram`（双端一致）；单条超过 64 KiB 建议业务层拆分 |
| 大消息偶发收不到、`Stats().PacketErrors` 增长 | 分片丢失后重组超时（默认 5s）整条被丢弃；或双端分片参数不一致 | 开 debug 日志看「分片重组失败」；`Put`/`Notice` 靠整条重传补齐，`Get` 需调用方重试；确认双端 `maxMessage`/`maxDatagram`/压缩开关一致 |
| 数据未送达且积压不降 | 服务端未 ACK：label 未注册、handler 返回 error/panic（服务端回 `bad_request`/`handler_error`）、连接中断、服务端队列满 | 看服务端 `OnLineTable` 与 `Stats`；在客户端注册 `PutResultHandleFunc` 观察被拒消息（`Err` 为 `*RemoteError`）；开启 debug 日志 |
| `Put` 被拒绝但 `Put` 调用本身返回 `nil` | 服务端是否接受是异步结果；`Put` 的 `error` 只覆盖本地编码/积压/实例状态 | 用 `PutResultHandleFunc` 看 `PutResult.Status`：`StatusHandlerError`（handler 返回 error/panic）、`StatusBadRequest`（label 未注册/格式错误） |
| `Get`/`GetFromClient` 返回 `*RemoteError` | 对端返回非 `StatusOK`，或 handler 返回非 0 业务码 | `var re *udp.RemoteError; errors.As(err, &re)` 看 `re.Status`/`re.HandlerCode`；`HandlerBadRequest`/`HandlerNotFound` 为预定义值，其余为业务自定义；同时检查返回数据是否可用 |
| `Ping` 返回 `0` 或 `ErrTimeout` | RTT 低于时钟粒度时为 `0`；`ErrTimeout` 表示 `reply` 未在等待上限内收到 | 换更大的 `PingTimeout`；结合服务端 `OnLineTable`/丢包排查；`0` 只表示「往返快于计时粒度」，不是错误 |
| 服务端 `Get` 返回 `ErrTimeout` | 客户端不在线、客户端未注册对应 Get 处理器、大应答分片丢失/重组超时 | 检查在线表与客户端 debug 日志；必要时调用方重试；确认 `maxMessage` 足够容纳应答 |
| `Notice` 返回 `ErrNoticePartial` | 部分节点在重试上限内未 ACK（离线、丢包或大消息分片未凑齐） | 查看 `NoticeResult.Failed` 中的 `name@addr`；必要时调大重试次数/重组超时 |
| `Replays` 持续增长 | 网络重复包/攻击，或抓包重放 | 检查网络；少量增长通常来自重复数据报 |
| `PacketsDropped` 持续增长 | 收包队列满且为默认 `QueueFullDrop` 策略（handler 慢/突发流量），或 Get/Ping 应答 channel 满 | 调大 `WithQueueDepth`/`WithWorkers`、加快 handler；实时性不敏感且不能丢包的场景可改 `WithQueueFullPolicy(QueueFullBlock)`（用读延迟换不丢包） |
| `NewServers` / `NewClient` 返回 `ErrInsecureDefaults` | 仍在使用内置默认连接码/密钥（或只配置了一半） | 显式配置 `WithConnectCode` + `WithSecret`（`secret` ≥ 16 字节）；仅开发/测试可 `WithInsecureDefaults(true)` |
| 合法客户端一直连不上且 `AuthFailures` 增长 | 连接码/密钥不一致、旧密钥已过轮换宽限期、来源 IP/客户端名称被 ACL 拒绝 | 检查 `WithIPAllowList`/`WithIPDenyList`、`WithNameAllowList`/`WithNameDenyList` 与 `RotateSecret` 的 grace；开 debug 日志看 ACL 拒绝/名称不符 |
| `RateLimited` 增长且部分客户端握手失败 | 触发每 IP 限速（默认关闭） | 确认 `WithRateLimit(perSecond, burst)` 与来源 IP；限速丢弃不回错误包，令牌回补后自动恢复；NAT 后多客户端共享同一 IP 桶 |
| 客户端日志告警「nonce 校验失败」 | 收到伪造/重放的连接应答，或 `WithServerName` 与服务端名称不符 | 检查网络中间人；确认客户端 `WithServerName` 与服务端 `WithName` 一致 |
| 进程退出后积压丢失 | 未调用 `Stop()`（SIGKILL 无法捕获） | 宿主程序监听退出信号并调用 `Stop()`；或依赖服务端去重保证重放不重复执行 |
| `Stats().RTT.Count` 为 0 或分位全为 0 | 尚无 RTT 采样（只有客户端 `Ping`/成功 `Get`、服务端主动成功 `Get` 才记录），或延迟低于计时粒度落入 0 桶 | 多调几次 `Ping`/`Get` 制造样本；`Ping` 返回 `0` 只表示「快于时钟粒度」；RTT 为指数桶近似，仅用于量级排障 |
| `/metrics` 缺少 `rtt_*` 指标 | 无 RTT 样本时按设计不输出分位 gauge；也可能 prefix 含非法字符被替换 | 先产生 `Ping`/`Get` 样本；前缀只用字母/数字/下划线；用 `Stats().RTT.Count` 确认样本数 |
| `OnEvent` 收不到事件 | 重复 `OnEvent` 覆盖了旧回调、已 `ClearEventHook()`、该事件类型未触发，或回调 panic 被 recover | 核对「事件 Hook」触发点表；每个实例只保留一个回调；panic 不向调用方传播 |
| 日志看不到 debug 细节或 `packet rx/tx` 轨迹 | `WithLogLevel` 高于 Debug、注入 Logger 自身最低级别更高，或未开 `WithPacketTrace` | 设 `WithLogLevel(LogLevelDebug)`/`NewDebugLogger` 并 `WithPacketTrace(true)`；确认注入实现自身未丢弃 debug |

---

## 已知限制

1. **单条消息上限**：支持自动分片与重组，但单条消息（编码后）仍受 `maxMessage` 约束（默认 64 KiB，可配 1 KiB–1 MiB；zlib 解压后另有 1 MiB 上限）。业务 `[]byte` 会经 JSON base64 包裹，随机二进制实际可承载的数据量略小于该上限；更大的数据请在业务层拆分发送。分片丢失没有逐片重传，只靠整条消息重传恢复（`Put`/`Notice` 自动，`Get` 需调用方重试），可能带来重复带宽；极端弱网下重组超时（默认 5s）会丢弃整条消息，由上层重传。去重窗口固定 4096 个 msgID，超出窗口的旧重放可能重复执行业务（见下一条）。
2. **压缩开关双端必须一致**：不一致会导致解包失败，连握手应答都无法解析。
3. **至少一次语义，不保证「恰好一次」**：重复消息可能到达；「业务不重复执行」依赖服务端去重窗口（每客户端名称 4096 个 msgID，超出窗口的旧重放可能被再次执行）和客户端 Notice 去重窗口（4096）。积压内已确认 ID 集合上限 8192，重启后旧确认记录可能被重放，同样由服务端去重兜底。
4. **不保证顺序**：积压是 FIFO，但在线重传与网络乱序可能让同一 label 的消息乱序到达，业务侧如需顺序请自行排序或拆 label。
5. **默认凭据必须显式允许**：内置默认 `connectCode="c"` + `defaultSecret` 在构造阶段直接返回 `ErrInsecureDefaults`（只配置一半也一样）；仅 `WithInsecureDefaults(true)` 可在开发/测试中放行，且启动日志会打印告警。生产必须配置 `WithConnectCode` + `WithSecret`（`secret` ≥ 16 字节）。日志不会打印凭据。
6. **握手失败静默**：`connectCode`/`secret` 错误或名称不匹配时服务端不回错误包，客户端只会在内部重试；只能从服务端 `Stats().AuthFailures` 与客户端 `Connected()` 状态观察。
7. **握手/重连节奏**：`Start()` 会立即发起首次 `Connect`；断线重连由「tick = min(心跳周期, 最小重连退避)」驱动并按指数退避（默认 500ms → 10s），不是固定心跳周期。
8. **服务端选项不做端别校验**：`WithBacklogDir`、`WithReconnectBackoff` 等纯客户端选项传给 `Servers` 会被忽略而不报错（`applyOptions` 目前不区分端别）。
9. **积压运行期只追加**：内存满触发落盘后，已落盘但未确认的记录要等下一次重连/重启时重新载入补发；文件只在 `Stop()` 时 compact 回收已确认记录。
10. **积压文件名由客户端名称决定**（`name.udb`）：同一目录下多个同名客户端会共用同一文件，请让同名客户端使用不同目录或不同名称。
11. **handler 非 0 业务码由业务约定**：`Get` 处理器（`ServersGetFunc`/`ClientGetFunc`）首返回值约定 `0`=成功（`HandlerOK`）；非 0 时线格式状态仍是 `StatusOK`，调用方拿到数据的同时收到 `*RemoteError{Status: StatusOK, HandlerCode: 码}`。预定义 `HandlerBadRequest=1`/`HandlerNotFound=2` 只是建议值，业务可自定义；服务端不会因非 0 主动判定失败。
12. **`PutResult` 回调在收包 worker 中执行，不能阻塞**：回调里做耗时操作会拖慢该实例的收包/ACK 处理，应尽快返回或转投自己的队列。同一条 Put 的结果回调**至多一次**（重复 ACK/分片重传的补 ACK 会被去重）；成功与被拒（`StatusBadRequest`/`StatusHandlerError`）都会触发，`StatusAuthFail` 走重连且不触发。回调 panic 会被 recover 并计入 `PacketErrors`。
13. **RTT 依赖 Go 单调时钟且为桶近似**：`Ping` 用 `time.Since` 计算往返时延；`Stats().RTT` 由指数桶（`1/2/5/10/20/50/100/200/500 ms`、`1/2/5 s` 加溢出桶）近似，分位取「累计占比达标的最小桶上界」（保守近似值）。时钟粒度粗或本机超低延迟时可能返回 `0`（见 [udp/dx_test.go](./udp/dx_test.go) 用例日志）；采样点只有客户端 `Ping`/成功 `Get` 与服务端主动成功 `Get`，只适合判断链路量级，不要当作精确基准或 SLA。
14. **`Notice`/`NoticeAll` 尚未 `Context` 化**：它们是同步调用、用 `*NoticeRetry` 控制重试，无法用 `ctx` 提前取消；本次 `Context` 化覆盖 `Put`/`Get`/`Ping`、`Wait`/`Stop` 以及服务端 `Get`/`GetAtIP`/`GetFromClient`。
15. **仅 UDP，无 TCP、无传输抽象（TRANS-01/TRANS-02 已决策）**：`tcp/` 空壳已移除，本库定位为「在不可靠 UDP 上补可靠性与安全」；不做 `Transport` 接口抽象。重新引入 TCP 或做抽象需先满足 [docs/design-transport.md](./docs/design-transport.md) 中列出的触发条件，并在该文档记录改动。CI 有守卫：`tcp/` 目录重新出现会让构建失败。
16. **未实现的能力**（PLAN 中列出的后续版本项）：顺序语义、expvar 指标导出等；事件 Hook 与 Prometheus 文本导出已在 §4.5（OBS-02/OBS-04）交付。
17. **限速默认关闭且按 IP 粒度**：不配置 `WithRateLimit` 时不限速；启用后每个来源 IP 一个令牌桶，**没有**按客户端名称的独立限速；NAT/代理后多个客户端共享同一个桶可能互相影响。桶空闲回收默认 `5m`，key 表硬上限 4096（按最久未访问淘汰）。
18. **ACL 是静态配置**：IP/名称黑白名单只在 `NewServers` 构造时解析，运行期不能增删条目（修改需重建实例）；非法条目令构造失败；名称是精确匹配，不支持通配/前缀。
19. **密钥轮换需双端配合**：`Servers.RotateSecret` 的旧密钥只在 `grace` 内可用于握手，grace 过后旧客户端无法再握手（只能改配置重连）；已建立会话不受轮换影响，按 `onlineTimeout` 自然过期。`Client.RotateSecret` 会立即断线重连，期间 `Get` 返回 `ErrNotConnected`、`Put` 仍先入积压并重连后补发。
20. **握手防放大是固定阈值**：服务端丢弃长度超过请求 4 倍的连接应答（正常约 1~2 倍），阈值不按链路/流量自适应；异常压缩比或极端配置下可能误伤，需要时确认双端 `WithCompression`/分片参数一致，并从服务端 `PacketErrors` 观察。
21. **解压仍有分配**：`DecodePayload` 每条约 **2.6KB** 分配（zlib/flate 状态已池化，输出与临时缓冲仍需分配），后续可继续优化；端到端 Put 的每操作分配为 15,943 B（见「性能与基准」）。
22. **`QueueFullBlock` 用延迟换不丢包**：队列满时阻塞 UDP 读循环，慢 handler 会造成整个实例的队头阻塞、放大读延迟；实时性敏感场景建议保持默认 `QueueFullDrop`（丢弃并计数），只有明确不能丢包时才选 Block。
23. **规模与基准的边界**：1,000 在线客户端的规模压测**尚未做**，现有数字只是单机/少量节点的基准；`benchgate` 门禁基于 CI 缓存基线（同一 runner 同机对比），跨机器/跨环境绝对数字不可比，首次无基线时自动跳过门禁。
24. **事件 Hook 是同步单观察者**：`OnEvent` 重复注册会覆盖旧回调（`ClearEventHook` 注销），库不缓冲/不回放事件，回调在内部 goroutine 中同步执行，**不能阻塞**或做耗时操作；回调 panic 被 recover（事件被静默丢弃）。
25. **Prometheus 导出是拉模式快照**：`Stats().PrometheusText(prefix)` 由一次 `Stats()` 快照生成，未实现 `Histogram`/`Summary`（RTT 只能给近似纳秒 gauge），不支持 push gateway；prefix 中非 `[A-Za-z0-9_-]` 字符会被替换为 `_`，而 `-` 不是 Prometheus 指标名合法字符（建议只用字母/数字/下划线）；`RTT.Count == 0` 时不输出 RTT 分位。
26. **计数口径**：`PacketsReceived`/`PacketsSent` 与 `BytesReceived`/`BytesSent` 按 UDP 数据报计（字节数含 30 B 头、16 B tag、bootstrap 盐）；`PacketsDropped` 含收包队列满（`QueueFullDrop`）、Get/Ping 应答 channel 满、服务端未注册 label 的 Put/Get 丢弃；`PacketErrors` 含坏包头/分片重组失败/编码失败/handler panic 等解包与分发错误；`UnknownCommands`、`NoticeSent`/`NoticeAcked`/`NoticeFailed` 只在服务端增长，`Retransmissions`、`BacklogLength` 只在客户端有意义；`GetRequests` 在客户端统计「发起 + 接收」、在服务端统计「发起 + 接收客户端的 Get」；`OnlineClients` 服务端为会话数、客户端为 0/1。

---

## 迁移指南：v0.0.3 → v1.0.0

**线格式不兼容，必须双端同时升级**；只升级一端时旧包会被新端判定为认证/格式失败而丢弃（反之亦然）。

| 变更类别 | v0.0.3 | v1.0.0 |
| --- | --- | --- |
| 线格式 | 旧版明文签名头（DES-ECB 加密）；建议负载很小，超长仅告警 | **30 B 头**（`magic/version/command/flags/name/counter/payloadLen/fragIndex/fragTotal/msgID`）；AES-256-GCM，完整头作 AAD；单分片超 `maxDatagram` 返回 `ErrPacketTooLarge` |
| 消息分片 | 无：单条消息必须装进一个数据报（实际约 1 KB 量级），超长仅告警 | 自动分片 + 按包头 `msgID` 重组；单条消息默认 ≤ 64 KiB（可配至 1 MiB）；丢片靠整条消息重传与 msgID 去重补齐 |
| 安全模型 | `math/rand` 签名、固定密钥 DES-ECB、连接码/密钥可能进日志 | `crypto/rand`、`SHA-256`→`HMAC` KDF、握手会话盐、每包 counter + 64 位重放窗口；凭据不落日志 |
| 构造与配置 | `NewServers(addr, port, SetServersConf(name, code, secret))`；`NewClient(host, SetClientConf(...))` | 统一为函数式 `Option`：`WithName` / `WithConnectCode` / `WithSecret` / `WithHeartbeat` / `WithMaxDatagram` / `WithBacklogDir` 等（见配置表） |
| 生命周期 | `Run()` 永久阻塞并接管 SIGTERM/SIGINT、内部 `os.Exit`；无 `Stop()` | `Start()` / `Run()` / `Wait()` / `Stop()`（幂等）；停止后 `Start` 返回 `ErrClosed`；不接管信号 |
| `Put` 返回值 | 无返回值 | 返回 `error`（超长 `ErrMessageTooLarge`、积压满 `ErrBacklogFull`、已关闭 `ErrClosed`） |
| `Get` 未连接行为 | 阻塞到超时 | 立即返回 `ErrNotConnected` |
| `Get` 超时参数 | `int` 毫秒 | `time.Duration`；默认超时 1000 ms → **1500 ms** |
| 处理器注册 | `PutHandleFunc` / `GetHandleFunc` / `NoticeHandleFunc` 无返回值，重复注册覆盖或 panic | 返回 `error`；重复注册 `ErrHandlerExists`；handler panic 被恢复并计错 |
| `ServersPutFunc` 返回值 | `func(s, c, body)` 无返回值，服务端一律回 `state=0` | `func(s *Servers, c *ClientInfo, body []byte) error`；handler 返回 error 或 panic → 回 `StatusHandlerError`，客户端放弃该消息并经 `PutResult` 回调观测 |
| 处理器注销 | 无 | `Servers.RemovePutHandleFunc` / `RemoveGetHandleFunc`、`Client.RemoveGetHandleFunc` / `RemoveNoticeHandleFunc`；不存在返回 `ErrNotFound` |
| `Context` API | 无（`Put`/`Get` 无法取消） | `Client.PutContext` / `GetContext` / `PingContext`、`Servers.GetContext` / `GetAtIPContext` / `GetFromClientContext`；`ctx` 取消/到期返回 `ctx.Err()` |
| Put 结果观测 | 无（服务端拒绝不可见） | `Client.PutResultHandleFunc`（`ClientPutResultFunc`，参数 `PutResult{Label,MsgID,Status,Err}`，成功/被拒都回调）+ `ClearPutResultHandleFunc` |
| 直达客户端 | 只能按 name/IP `Get`/`Notice` | `Servers.Set(ClientInfo, ...)` / `GetFromClient*`：在 Put 回调里直接回推；过期/伪造 `ClientInfo` 返回 `ErrNotFound` |
| 状态码与业务码 | 状态码未导出；Get 的 `int` 只在错误文本中出现 | 导出 `StatusCode`（ok/auth_failed/bad_request/handler_error）、`HandlerCode`（0=成功）与 `RemoteError{Status,HandlerCode}`；`errors.Is(err, ErrRemoteError)` 与 `errors.As(err, &re)` 均可判定 |
| RTT 探测 | 无 | `Client.Ping` / `PingTimeout` / `PingContext`；新增线指令 `ping=0x6`（空包，服务端立即回 `reply`），默认等待 `WithGetTimeout` |
| 示例 | 旧示例为每个示例各自独立的 module（v0.0.3 API，已不可编译） | 单个 `_examples/go.mod`（`require udp v0.0.0` + `replace ../udp`）：`basic/{server,client}`、`notice/{server,client}`、`security/{server,client}`、`embed`、`metrics`；运行命令见「运行说明」，CI 校验 build/vet/gofmt |
| `Notice` / `NoticeAll` | `Notice` 返回 `(string, error)`，`NoticeAll` 无返回值；`SetNoticeRetry(max int, timer int)` | 返回 `(NoticeResult, error)`；重试用 `WithNoticeRetry` 或 `NoticeRetry{MaxRetry, RetryInterval}`；逐目标 ACK、部分成功明细 |
| 积压 | 包级全局 `sync.Map`；超过 10000 条自动落盘；退出落盘；启动扫描当前目录 `*.udb` | 实例级队列；**必须显式配置 `WithBacklogDir` 才会落盘**；文件固定为 `name.udb`；记录带长度与 CRC32；启动只读自己的文件 |
| 积压相关 API | `SendBacklog()` / `BacklogLoad()` 等导出函数 | 已移除；补发自动进行（独立补发循环在线重传 + 重连/重启加载） |
| 全局状态 / 多实例 | `signMap`、`backlog`、`GetDataMap`、`NoticeDataMap` 为包级全局，多实例互相污染 | 无包级全局状态，同进程多实例安全；相应全局符号已移除 |
| 在线表 | 键为 `name@ip`，同 IP 同名节点折叠；`ClientDiscard` 会删同名全部连接 | 键为 `name@addr`（含端口），同名多节点独立管理；超时只剔除对应节点 |
| 心跳/断线 | 心跳前把 `state` 置 0，回包丢失即停摆 5s；写失败不重连 | 显式状态机；`Start` 立即握手；连续 3 次心跳无回应或写失败即重连（指数退避可配）；默认心跳 5s、在线超时 12s |
| 超长包 | 静默发送并被截断/丢弃 | 单分片超 `maxDatagram` 返回 `ErrPacketTooLarge`，整条消息超 `maxMessage` 返回 `ErrMessageTooLarge`，均不发送 |
| 日志 | 包级 `udp.Info` / `udp.Error` / `SetLogFile` / `CloseLog` | 实例级 `Logger` 注入（`WithLogger`、`NewTextLogger`、`NewDebugLogger`、`NopLogger`），默认 stderr |
| 日志级别与结构化 | 无级别区分；`NewDebugLogger` 恒定输出 debug | `WithLogLevel(LogLevel)`（默认 `LogLevelInfo`，对注入 Logger 也过滤）、`NewTextLoggerLevel(w, level)`；`StructuredLogger` 可选接口：实现后事件/配置/轨迹以字段输出；启动输出脱敏「生效配置」日志（不含 `connectCode`/`secret`） |
| 包轨迹 | 无 | `WithPacketTrace(true)`（默认 `false`）：debug 级别输出 `packet rx`/`packet tx` 脱敏轨迹（`side/cmd/name/msg_id/frag/counter/bytes`，rx 另含 `bootstrap`），不含凭据与负载 |
| 事件 Hook | 无 | `Servers.OnEvent`/`Client.OnEvent`（`func(Event)`，单观察者覆盖注册、同步执行且 recover）+ `ClearEventHook()`；`EventType`/`Event{Name,Addr,Reason,At}`（OBS-02） |
| 指标导出 | 无 | `Stats().PrometheusText(prefix)` 输出 Prometheus 文本（counter/gauge + 纳秒 RTT 分位 gauge），零第三方依赖；示例 `_examples/metrics`（OBS-04） |
| 导出面 | `PacketEncoder`、`PacketDecrypt`、`DesECBEncrypt/Decrypt`、`Sign*`、`ObjToByte`、`ByteToObj`、`ID64`、`GetDataMap`、`NoticeDataMap` 等 | 均已移除/不导出；协议细节收敛为内部实现，对外只保留本文档列出的 API |
| 安全默认值 | 使用默认 `connectCode`/`secret` 仅打印告警，仍可启动 | 构造时返回 `ErrInsecureDefaults`（`NewServers`/`NewClient`）；开发/测试需显式 `WithInsecureDefaults(true)` |
| `secret` 最短长度 | 8 字节 | **16 字节**（`minSecretLen`）；更短返回 `ErrInvalidSecret` |
| 握手认证 | 无挑战-应答；连接码在明文负载中 | 16 B 随机 `client_nonce`（在 AEAD 内）、服务端回显、客户端常数时间校验；连接码只在 AEAD 内；可选 `WithServerName` 校验服务端名称 |
| 访问控制 | 无 | `WithIPAllowList`/`WithIPDenyList`（精确 IP 或 CIDR v4/v6）、`WithNameAllowList`/`WithNameDenyList`（deny 优先，allow 空 = 不限制） |
| 限速与防放大 | 无 | `WithRateLimit(perSecond, burst)`（每 IP 令牌桶，默认关闭）、`WithRateLimitIdleTTL`（默认 5m）；握手应答超请求 4 倍丢弃 |
| 密钥/连接码轮换 | 无 | `Servers.RotateSecret(newSecret, grace)` / `RotateConnectCode(code)`；`Client.RotateSecret(newSecret)` |
| `Stats` | 收/发/丢弃/解包错误/认证失败/重放 | 新增 `RateLimited`（服务端每 IP 限速丢弃数，SEC-07）与 §4.5 OBS-01 字段：`BytesReceived`/`BytesSent`、`UnknownCommands`、`Retransmissions`、`GetRequests`/`GetSuccesses`/`GetTimeouts`、`NoticeSent`/`NoticeAcked`/`NoticeFailed`、`BacklogLength`、`OnlineClients`、`RTT`（`RTTStats{Count,P50,P95,P99,Avg,Max}`）；只增字段、不改语义，`Stats` 的快照读取方式不变 |
| 错误哨兵 | — | 新增 `ErrInsecureDefaults`、`ErrRateLimited`（内部统计用，不对外返回） |
| 默认通知重试 | 10 次 / 100 ms | 3 次 / 200 ms |
| 性能/背压选项 | 无 | 新增 `WithQueueFullPolicy`（默认 `QueueFullDrop`，可选 `QueueFullBlock` 强背压）与 `WithBacklogFsync`（默认 `true`）；均为**非破坏性新增**，旧配置代码无需修改 |
| 默认 Get 超时 | 1000 ms | 1500 ms |

迁移步骤建议：① 先升级服务端并同时升级所有客户端（或灰度期间双端口并行部署两套实例）；② 把所有 `SetServersConf`/`SetClientConf` 改为 `Option`；③ 去掉对 `Run()` 阻塞与信号的依赖，改由宿主调用 `Start`/`Stop`；④ 检查所有 `Put`/`Get`/处理器注册的返回值并处理 `error`；⑤ 需要断线补发的客户端显式配置 `WithBacklogDir`，并按「客户端名称唯一 + 目录隔离」规划文件名；⑥ 更新 `connectCode` / `secret` 为真实凭据（`secret` ≥ 16 字节；不要依赖默认凭据，否则构造返回 `ErrInsecureDefaults`）；⑦ 对外网/多租户场景评估启用 `WithRateLimit` 与 IP/名称 ACL，并为 `RotateSecret` 规划轮换宽限期；⑧ 按需接入 §4.3 新 API（`Context` 版本、`Ping`、`PutResult` 回调、`Set`/`GetFromClient`、`Remove*`），并让所有 `ServersPutFunc` handler 显式返回 `nil`/`error`；⑨ 可选：按需加 `WithQueueFullPolicy`（默认 `QueueFullDrop`，强背压场景用 `QueueFullBlock`）与 `WithBacklogFsync(false)`（用崩溃时可能丢最后一批换取落盘吞吐），二者均为非破坏性新增。⑩ 可选接入 §4.5 可观测性：`OnEvent`/`ClearEventHook` 事件 Hook、`WithLogLevel`/`WithPacketTrace`/`StructuredLogger` 日志分级与脱敏轨迹、`Stats().PrometheusText` + `_examples/metrics` 指标导出——全部为非破坏性新增（`Stats` 仅增加字段、`Logger` 接口未变、`Option` 只增不减），旧调用代码无需修改。旧示例模块结构（每个示例各自独立 module、v0.0.3 API）已删除，参考 `_examples/` 新结构。

> v1.0.0 同时包含原计划 v0.2 的 REL-05/REL-06（线格式 v2 + 消息分片重组）与后续 DX/PERF/OBS 全部工作，因此任何按旧方案（短明文头）构建的中间版本也**无法互通**：双端必须一起升级到 v1.0.0，没有兼容开关。

---

## 版本历史与路线图

| 版本 | 内容 |
| --- | --- |
| v0.0.1 | UDP 协议基础实现、示例 |
| v0.0.2 | 打包发布、`Put` 回调增加 `ClientInfo` |
| v0.0.3 | 旧稳定版：明文签名头、DES-ECB、包级全局状态（本次重构的基线） |
| **v1.0.0（当前版本）** | **首个 v1 正式版本**：AEAD 线格式 v2（30 B 包头，msgID/分片字段在包头）、会话盐 + 挑战-应答双向认证、防重放、消息分片与重组（单条 ≤ 64 KiB）、实例隔离、`Start/Wait/Stop` 生命周期（含 `WaitContext`/`StopContext`）、错误返回、实例级积压与持久化（独立补发循环）、msgID 去重、逐目标 ACK 的 Notice、安全加固（默认凭据拒绝、每 IP 限速与握手防放大、IP/名称 ACL、密钥/连接码轮换）、易用性 API（`Context` 化、handler 错误语义与可注销、`StatusCode`/`HandlerCode`/`RemoteError`、`PutResult` 回调、`Set`/`GetFromClient`/`Ping`）、`Option` 配置、Logger 注入、`Stats`/在线表、性能与容量（`WithQueueFullPolicy` 背压、flate reader 池化、Notice 8 worker 扇出、`benchgate` CI 回归门禁、`WithBacklogFsync`）、可观测性（`Stats` 扩展与 RTT 分位、`OnEvent` 事件 Hook、`WithLogLevel`/`WithPacketTrace`/`StructuredLogger`、`PrometheusText` 导出）、`tcp/` 空壳移除与传输层决策。`udp/version.go` 返回 `v1.0.0` |

> 版本历史与逐项变更见 [CHANGELOG.md](./CHANGELOG.md)。`v0.1.0` 曾是开发期里程碑名（PLAN 迭代 1 阶段标签），未单独发布；其成果全部包含在 v1.0.0 中。

后续规划（详见 [PLAN.md](./PLAN.md) §6）：v1.0.0 已发布，进入 v1.x 增量阶段——顺序语义工具、`Notice` Context 化、1,000 在线客户端规模压测与长稳 soak、覆盖率补齐、官方指标 histogram 化；破坏性变更只进 v2.0。传输层决策（TRANS-01/TRANS-02）已落地：不实现 TCP、不做传输抽象，理由与重新评估条件见 [docs/design-transport.md](./docs/design-transport.md)。

## 版本策略

- **唯一版本源**：仓库根 [VERSION](./VERSION)（内容形如 `v1.0.0`）。`udp/version.go` 的 `var version`、本 README 的「当前版本」标记、迁移指南标题终点版本、[CHANGELOG.md](./CHANGELOG.md) 首个版本小节，全部由 `go run ./versiongate` 校验一致，CI 强制执行。
- **发版流程**：

  ```bash
  echo "v1.1.0" > VERSION
  go run ./versiongate -sync     # 回写 udp/version.go、README 标记、CHANGELOG 首节标题
  go run ./versiongate           # 校验 + 提示待打 tag
  git tag -a udp/v1.1.0 -m "udp/v1.1.0"
  git tag -a v1.1.0 -m "v1.1.0"  # 根 module 仅含工具，可选
  git push origin udp/v1.1.0 v1.1.0
  ```

- **模块与 tag 对应**：库本体是独立 module `github.com/mangenotwork/beacon-tower/udp`，因此**必须打带 `udp/` 前缀的子模块 tag**（`udp/v1.0.0`）才能被 `go get` 解析；根 module 只含 `benchgate`/`versiongate` 工具，其 tag 不用于库分发。
- **语义化版本承诺**（自 v1.0.0 起）：`MAJOR` 变更 = 破坏性（线格式/导出 API/语义）；`MINOR` = 向后兼容的新增能力（新 Option、新方法、新字段）；`PATCH` = 修复与文档。新增导出符号、给 `Stats` 加字段属 MINOR；删除/改签名属 MAJOR。
- **线格式版本独立于库版本**：包头内有 `version` 字段（当前为 2），它是**协议**版本，不等于库版本；库升级不一定改线格式，但线格式变更通常意味着库 MAJOR 升级。

---

## 项目结构

```
beacon-tower/
├── udp/                       # UDP 协议实现（独立 Go module）
│   ├── config.go              # Option、默认值（含分片/重组参数）与启动期自动修正
│   ├── errors.go              # 对外可判定的错误哨兵
│   ├── log.go                 # Logger 接口、LogLevel 分级、StructuredLogger 与默认实现
│   ├── obs.go                 # OBS-01/02/03：RTT 近似分位、EventType/Event、事件分发、脱敏配置摘要、包轨迹
│   ├── metrics.go             # OBS-04：Stats → Prometheus 文本导出（零第三方依赖）
│   ├── types.go               # 公共类型：ClientInfo / ClientConnInfo / NoticeResult / RemoteError / PutResult / Stats / RTTStats / Event 等
│   ├── commandCode.go         # 指令码（含 ping=0x6）、StatusCode/HandlerCode、30B 包头布局与尺寸常量
│   ├── wire.go                # 30B 包头编解码、KDF、AES-256-GCM、重放窗口
│   ├── protocol.go            # 消息负载编解码（JSON + zlib）与分片切分
│   ├── assembler.go           # 按 msgID 的分片重组器（超时/并发组数/内存上限）
│   ├── id.go                  # 雪花 ID 生成器（实例级）
│   ├── client.go              # 客户端：状态机、心跳/重连、Put/Get/Notice、Context API、Ping、PutResult 回调、OnEvent/Stats
│   ├── servers.go             # 服务端：worker pool、会话表、去重、Notice/Get、Set/GetFromClient、OnEvent/Stats
│   ├── netguard.go            # IP/名称黑白名单（ACL）与每 IP 令牌桶限速
│   ├── backlog.go             # 实例级积压与 name.udb 持久化
│   ├── version.go
│   ├── internal/testproxy/    # 仅测试用的弱网 UDP 代理
│   └── *_test.go              # 单元/集成/fuzz/benchmark/全覆盖补测（含 bench_test.go、perf_test.go、dx_test.go、obs_test.go、config_options_test.go、wire_edge_test.go、branch_*.go）
├── benchgate/                 # benchmark 回归门禁工具（main.go + main_test.go，属根 module）
├── versiongate/               # 版本一致性校验/回写工具（VERSION ↔ 代码/README/CHANGELOG）
├── _examples/                 # 可编译示例（单 module：basic/notice/security/embed/metrics）
├── docs/README.md             # 文档索引（按「你想干什么」选文档）+ 推荐阅读路线
├── docs/usage-guide.md        # ★ 使用指南（面向使用者：上手/菜谱/配置/排障/上线清单）
├── docs/bench-baseline.md     # 基线、缺陷修复、PERF 与「全覆盖测试」执行记录（含 v0.0.3 对比数据）
├── docs/design-transport.md   # TRANS-01/TRANS-02 决策记录（为何不做 TCP / 不做传输抽象）
├── docs/agent-skill.md        # 给 AI Agent 用的技能说明（目录结构 / 安装 / 验证）
├── PLAN.md                    # 需求、审计（C1–C15）与迭代计划
├── .agents/skills/beacon-tower/  # ★ Agent 技能：SKILL.md + references/（API/模板/排障/测试/升级）
├── TODOLIST.md                # 历史待办（部分已被 PLAN 取代）
├── go.mod                     # 根 module：仅承载工具（benchgate）；库本体是 udp 子模块（零第三方依赖）
└── README.md
```

测试与基准入口：

```bash
cd udp
go vet ./...
go test ./... -count=1 -timeout 900s
go test ./... -covermode=atomic -coverprofile=coverage.out -timeout 900s
go tool cover -func=coverage.out | tail -1        # 合并覆盖率（CI 门禁 >= 90%）
go test -bench . -benchmem -run '^$' ./...

# 基准回归门禁（在仓库根目录执行：旧输出 新输出 [阈值%] [最小绝对差ns]）
cd ..
go run ./benchgate udp/bench-prev.txt udp/bench-new.txt 25 1000
```

当前测试规模与覆盖率：**250 个用例**，`udp` 语句覆盖率 **92.3%**、`internal/testproxy` **98.1%**（合并 92.6%）。CI 在 Ubuntu + stable 上强制 **≥90%** 覆盖率门禁；补测中认定的不可达分支（AEAD 构造/`crypto/rand` 失败、`json.Marshal` 失败、I/O 故障等）在 [docs/bench-baseline.md](./docs/bench-baseline.md) §14.3 逐条列出，避免用无意义断言凑数。

CI 的 bench job 只在 `push` 触发：从 actions cache 恢复上一轮基线 → 跑基准 → `benchgate` 以 25% 阈值 / 1000ns 最小绝对差做回归门禁 → 保存新基线并归档输出；首次无缓存基线时自动跳过（详见「性能与基准」）。

弱网/重连/去重场景的集成用例在 [udp/integration_test.go](./udp/integration_test.go)，线格式/重放窗口用例在 [udp/wire_test.go](./udp/wire_test.go)，积压恢复用例在 [udp/backlog_test.go](./udp/backlog_test.go)，分片端到端与重组器用例分别在 [udp/fragmentation_test.go](./udp/fragmentation_test.go)、[udp/assembler_test.go](./udp/assembler_test.go)，ACL/限速用例在 [udp/netguard_test.go](./udp/netguard_test.go)，SEC-01~09 安全用例在 [udp/security_test.go](./udp/security_test.go)，§4.3 易用性 API（`Context`/handler 错误语义/`PutResult`/`Set`/`GetFromClient`/`Ping`）用例在 [udp/dx_test.go](./udp/dx_test.go)，§4.5 可观测性（`Stats` 扩展/事件 Hook/日志级别与包轨迹/Prometheus 文本）用例在 [udp/obs_test.go](./udp/obs_test.go)，benchmark 套件在 [udp/bench_test.go](./udp/bench_test.go)，§4.4 性能行为用例（背压/扇出/fsync）在 [udp/perf_test.go](./udp/perf_test.go)，门禁工具见 [benchgate/main.go](./benchgate/main.go)。当前 v0.1 的性能基线、覆盖率与缺陷修复验证见 [docs/bench-baseline.md](./docs/bench-baseline.md)（含 v0.0.3 对比数据）。

## License

MIT，详见 [LICENSE](./LICENSE)。
