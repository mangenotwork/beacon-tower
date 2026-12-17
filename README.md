# beacon-tower

**基于 UDP 的应用层网络传输协议库**：为 C/S（Client/Server）架构提供认证加密、确认重传、断线补发、积压持久化与可嵌入的生命周期管理。

> 当前实现为 `udp/` 子模块的 **v0.1.0「可信」重构**（对应 [PLAN.md](./PLAN.md) 迭代 1，修复 C1–C15）。线格式与 v0.0.3 **不兼容**，双端必须同时升级。
> Go 1.19+，**零第三方依赖**（仅标准库）。TCP 尚未实现。

## 特性

- **认证加密** — AES-256-GCM AEAD；密钥由 `secret` 经 `SHA-256` + `HMAC-SHA256` 派生，握手时服务端下发 8 字节随机会话盐；包头与负载一同纳入 AAD 认证；不再有明文签名、DES-ECB、明文连接码。
- **防重放** — 每个会话每包携带单调递增 `counter`，接收端用 64 位滑动窗口去重；过旧、重复的包直接丢弃并计数。
- **可靠投递** — `Put` 先写入实例级积压再发送；服务端按「客户端 name + msgID」去重（断线重连后仍有效），ACK 丢失后的重传不会重复执行业务；未确认消息在已连接时按心跳半周期在线重传。
- **断线补发** — 积压可落盘（`长度 + CRC32 + JSON` 追加写），`Stop` 时压缩整理；重启或重连后自动补发。内存积压有上限，弱网恢复按批补发，避免瞬间雪崩。
- **可嵌入** — `New` 只构造（`NewServers` 额外 bind 端口），`Start` / `Run` / `Wait` / `Stop`（幂等）；不接管信号、不 `os.Exit`，信号与退出流程由宿主程序决定。
- **实例隔离** — 没有任何包级全局状态（旧版的 `signMap` / `backlog` / `GetDataMap` / `NoticeDataMap` 均已移除）；同进程可跑多个 `Servers` / `Client` 实例。
- **可观测** — 可注入 `Logger`（默认 stderr，可静默/分级）；`Stats()` 暴露收发包、丢弃、解包错误、认证失败、重放计数；`OnLineTable()` 返回 `name@addr` 在线快照。
- **可配置** — 函数式 `Option`，心跳、超时、重试、MTU、并发度、积压上限/目录/批量、重连退避、ID 节点号均可配；默认值见 [udp/config.go](./udp/config.go)。
- **轻量** — 固定 15 字节明文头 + AEAD 负载，单数据报默认 ≤ 1200 字节（避免 IP 分片）；编解码只依赖标准库（`encoding/json`、`compress/zlib`、`crypto/*`）。

---

## 快速开始

### 安装

```bash
go get github.com/mangenotwork/beacon-tower/udp
```

> `udp/` 是独立 Go module，导入路径为 `github.com/mangenotwork/beacon-tower/udp`。该子模块尚未打 `udp/vX.Y.Z` tag（见 [PLAN.md](./PLAN.md) 迭代 0 遗留项），`go get` 可能解析到伪版本，生产使用请锁定具体 commit。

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
	// connectCode / secret 双端必须一致；不配置时使用不安全的默认值并打印告警。
	s, err := udp.NewServers("0.0.0.0", 12345,
		udp.WithName("center"),
		udp.WithConnectCode("dev-connect-code"),
		udp.WithSecret("dev-secret-at-least-8-bytes"),
	)
	if err != nil {
		log.Fatal("NewServers: ", err)
	}

	// 注册 Put 处理器；重复注册同一 label 返回 ErrHandlerExists。
	if err := s.PutHandleFunc("report", func(s *udp.Servers, c *udp.ClientInfo, body []byte) {
		log.Printf("收到 %s(%s) 上报: %s", c.Name, c.Addr, body)
	}); err != nil {
		log.Fatal("PutHandleFunc: ", err)
	}

	// 注册 Get 处理器：客户端 Get("hello", ...) 时调用；第一个返回值为业务码（0 表示成功）。
	if err := s.GetHandleFunc("hello", func(s *udp.Servers, param []byte) (int, []byte) {
		return 0, []byte("hello from " + s.GetServersName())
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
	c, err := udp.NewClient("127.0.0.1:12345",
		udp.WithName("node1"),
		udp.WithConnectCode("dev-connect-code"),
		udp.WithSecret("dev-secret-at-least-8-bytes"),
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

	if err := c.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	go func() {
		for i := 1; ; i++ {
			time.Sleep(2 * time.Second)

			// Put 先入积压，已连接时立即发送；确认由服务端 ACK 驱动。
			if err := c.Put("report", []byte(fmt.Sprintf("第 %d 条数据", i))); err != nil {
				log.Printf("Put 失败（超过单包上限或积压已满）: %v", err)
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

1. 先启动服务端，再启动客户端；两端 `connectCode` 与 `secret` 必须完全一致，否则握手静默失败（双方只会累积认证失败计数，不会回错误包）。
2. `Client.Start()` 会**立即**发起首次 `Connect`（不再等待第一个心跳周期）；若服务端未就绪或凭据不一致，客户端会按退避持续重试，期间 `Get` 返回 `ErrNotConnected` 属正常。
3. `_examples/` 目录仍是 **v0.0.3 旧 API**（`SetServersConf`、`udp.Info`、无错误返回的 `Put` 等），**已过期、不能编译**；它将在 v0.3 重写，CI 目前也不校验该目录。请以上面的示例为准，不要参考 `_examples/`。

---

## 协议与安全设计

### 1. 线格式：15 字节包头 + AEAD 负载

```
 0        1                      8        12      13      15
+--------+----------------------+--------+-------+-------+------------------------------+
| cmd(1) | name(7，空格补位)     |counter(4)|flags(1)|reserved(2)| 负载（密文 + 16B tag）    |
+--------+----------------------+--------+-------+-------+------------------------------+
固定 15 字节明文头（参与 AEAD 认证）                    变长：
  session 包   = 密文 || 16B tag
  bootstrap 包 = 8B 随机盐 || 密文 || 16B tag
```

| 偏移 | 字段 | 长度 | 说明 |
| --- | --- | --- | --- |
| 0 | `command` | 1 B | 指令码（见下表），内部枚举未导出 |
| 1–7 | `name` | 7 B | 发送方逻辑名，右侧空格补位（解析时 `TrimRight`）；最长 7 字节，不能含 `@` |
| 8–11 | `counter` | 4 B | 发送方会话内单调递增 `uint32`（小端）；`bootstrap` 包固定为 0，会话包必须 ≥ 1 |
| 12 | `flags` | 1 B | bit0 = bootstrap 标志；其余位必须为 0 |
| 13–14 | `reserved` | 2 B | 必须为 0，否则按畸形包丢弃 |
| 15… | `payload` | 变长 | 见上：session 包为 `密文||tag`；bootstrap 包为 `盐||密文||tag` |

> 与 v0.0.3 的区别：旧包头中的 `sign`（7 B）已删除；不再有「明文签名」「DES-ECB」「Zlib 后紧接负载」的布局。**新旧线格式互不兼容**，旧包会被当作认证失败丢弃。

**指令码**（线格式事实，常量本身未导出）：

| 值 | 指令 | 用途 |
| --- | --- | --- |
| `0x0` | connect | 首次握手（bootstrap 包，负载为 `connectCode` 原文，非 JSON） |
| `0x1` | put | 客户端上报（需要服务端 ACK） |
| `0x2` | reply | 应答：ACK / Get 响应 / 连接应答 |
| `0x3` | heartbeat | 心跳（保活 + 触发服务端刷新 `lastSeen`） |
| `0x4` | notice | 服务端下发通知（需要客户端 ACK） |
| `0x5` | get | 请求-响应（双端都可发起） |

**负载结构**（JSON 序列化，内部协议结构不导出；`[]byte` 字段会被 JSON 编码为 base64）：

| 负载 | 字段 |
| --- | --- |
| put | `label`、`id`（msgID）、`body` |
| get | `label`、`id`、`param`、`data`（应答时携带） |
| notice | `label`、`id`、`data` |
| reply | `type`（应答的指令）、`id`、`state_code`、`handler_code`（Get 处理器首返回值）、`data` |
| connect 应答 | `session_salt`（8 字节服务端随机盐） |

**完整数据报大小**：session 包 `15 + 16 + len(明文)`；bootstrap 包 `15 + 8 + 16 + len(明文)`。默认 `maxDatagram=1200` 时，session 明文负载上限 **1169 字节**，bootstrap 明文负载上限 **1161 字节**。超过上限在编码阶段直接返回 `ErrPacketTooLarge`，不会静默发送（修复 v0.0.3 的超长包静默发送缺陷）。

**压缩**：负载先 JSON 序列化，再（默认开启）用 zlib `BestSpeed` 压缩，最后 AEAD。解压后上限 1 MiB（防 zip bomb）。压缩开关 **双端必须一致**，不一致会导致解包失败、连握手应答都无法解析。

### 2. 密钥派生与 AEAD 参数

```
psk          = SHA-256(secret)
bootstrapKey = HMAC-SHA256(psk, "beacon-tower/bootstrap-v1")
sessionKey   = HMAC-SHA256(psk, "beacon-tower/session-v1" || serverSalt)
AES-256-GCM  key = 32 B，nonce = 12 B，tag = 16 B
nonce        = counter(4B 大端) || salt(8B)
               session 包 salt 固定为会话盐；bootstrap 包 salt 为每包随机盐（并前置在负载中）
AAD          = 完整 15 字节包头（bootstrap 包再追加 8 字节盐）
```

- `secret` 至少 8 字节（`WithSecret` 校验），双端一致；内部 `SHA-256` 哈希后再用 `HMAC-SHA256` 派生，密钥长度固定 32 字节。
- 所有随机盐、随机数使用 `crypto/rand`（不再用 `math/rand`）。
- AEAD/格式错误统一映射为内部 `ErrAuthFailed` / `ErrMalformedPacket`，错误文本只描述问题，**不包含** `secret`、`connectCode` 或密钥材料。

### 3. 握手：connectCode + 会话盐

```
Client                                          Servers
  |  Connect(bootstrap, counter=0, 负载=connectCode)  --->  用 bootstrapKey 解密，常数时间比较 connectCode
  |                                                        生成 8B 随机 serverSalt，派生 sessionKey，登记会话
  |  <---  Reply(bootstrap, counter=0, 负载={session_salt})  用 bootstrapKey 加密
  派生 sessionKey，Connected()=true
  |  Heartbeat(session)  ---------------------------->  刷新 lastSeen，回 Reply(heartbeat)
```

- 双方通过预共享 `secret` 隐式互证：只有持有一致 `secret` 的对端才能生成可解密的 bootstrap 包。
- 每次成功握手（含重连）都会生成新的 `serverSalt` → 新的 `sessionKey`，旧会话的包在新会话中不可用。
- `connectCode` 错误或 `secret` 不一致时，服务端只累积认证失败计数、不回任何错误包；客户端持续按退避重试。详见「观测与排障」。

### 4. 重放防护

- 每个会话维护 64 位滑动窗口（按 `counter` 计数）：`counter=0` 拒绝；窗口内重复的 `counter` 拒绝；落后窗口 ≥ 64 的包拒绝；窗口内未见过的乱序包接受并更新窗口。
- 由于每次重连都会换会话盐/密钥，旧会话抓包无法在新会话重放。
- 被拒绝的重放包计入 `Stats().Replays`，认证/格式失败计入 `Stats().AuthFailures`。

### 5. 凭据保护

- 启动日志只提示「使用默认连接码/密钥（不安全）」，**不打印** `connectCode` / `secret`；错误信息同样脱敏。
- 默认凭据为 `connectCode="c"`、`secret="12345678"`，**仅供本地开发**，生产必须通过 `WithConnectCode` / `WithSecret` 配置。

---

## 传输与可靠性

### 1. C → S：Put（积压 + ACK + 在线重传 + 去重）

1. `Put(label, data)` 先在本地完成编码与大小校验（超过单包上限立即返回 `ErrPacketTooLarge`）。
2. 写入**实例级**积压队列（先入队成功才返回），若当前已连接则立即发送一次。
3. 服务端收到 `put` 后按「客户端 name + msgID」去重：
   - 首次收到：执行 `PutHandleFunc`，然后回 `Reply(put, id, state=0)` 作为 ACK；
   - 重复收到（ACK 丢失后的重传、跨重连重放）：**不再执行业务**，只补发 ACK。
4. 客户端收到 ACK 才从积压删除；服务端返回 `state=2`（如 label 未注册、handler panic）时客户端放弃该消息并记错误日志。
5. 已连接但未 ACK 的消息由补发循环在线重传：每个 `heartbeat/2`（默认 2.5s，下限 50ms）扫描一次积压，跳过最近已发送的条目，每轮最多 `WithBacklogBatch` 条（默认 64），逐条发送。

> 语义是**至少一次（at-least-once）**：网络/重连可能让同一条消息到达多次，服务端 msgID 去重保证业务处理器不重复执行。去重窗口按客户端名称维护，默认 4096 个 msgID（见「已知限制」）。

### 2. 积压与持久化

- 积压属于具体 `Client` 实例，FIFO 保存未确认消息；内存上限 `WithBacklogMemMax`（默认 10000 条）。
- 内存满时：未配置 `WithBacklogDir` → `Put` 返回 `ErrBacklogFull`；已配置目录 → 先把内存积压**追加落盘**并移出内存（之后同一连接内不再即时重试这些条目，需等重连或重启时重新载入补发）。
- 磁盘文件由 `Dir + name + ".udb"` 决定（客户端名称决定文件名）。记录格式：`uint32 负载长度 | uint32 CRC32 | JSON{id,label,body}`，小端，追加写；每批写入后 `fsync`。
- 启动/重连时只读取自己配置目录下的 `name.udb`（**不再扫描当前目录所有 `*.udb`**），跳过 CRC/长度/JSON 损坏的记录（尾部截断即停止），重复 ID 跳过。
- `Stop()` 时执行 compact：用临时文件 + 原子替换重写为「仍未确认」的记录，回收已 ACK 数据；运行期文件只追加，不做周期清理。

### 3. S → C：Notice（逐目标 ACK + 重试 + 部分成功明细）

- `Notice(name, label, data, retry)` 面向指定 name 的**所有在线节点**（`name` 为空等价于名称 `"client"`）；`NoticeAll` 面向所有在线节点（任意 name）。
- 同一条 Notice 使用同一个 msgID 逐个目标下发；客户端收到后**先回 ACK**，再按 msgID 去重执行 `NoticeHandleFunc`（重试不会重复执行业务）。未注册的 label 也会 ACK，只记录告警——因此 `Acked` 表示**送达**，不代表业务执行成功。
- 服务端在单次调用内同步等待所有目标 ACK：每轮把未 ACK 的目标重发一遍，间隔 `RetryInterval`，最多重试 `MaxRetry` 次后返回结果。
- 返回值 `NoticeResult{Total, Acked, Failed}`，元素为 `name@addr`；部分失败返回 `ErrNoticePartial`，无任何目标返回 `ErrNotFound`。
- 默认重试 3 次、间隔 200 ms（未全部 ACK 时最多等待约 800 ms 后返回）；可用 `WithNoticeRetry` 或每次调用的 `*NoticeRetry{MaxRetry, RetryInterval}` 覆盖。

### 4. Get（同步请求-响应）

- 客户端 `Get` / `GetTimeout` 向服务端发起；服务端 `Get` / `GetAtIP` / `GetAtNameTimeOut` / `GetAtIPTimeOut` 向客户端发起。超时参数类型均为 `time.Duration`；`name` 为空等价于名称 `"client"`。
- 默认超时 `WithGetTimeout`（1500 ms）；超时返回 `ErrTimeout`，目标不在线返回 `ErrNotFound`，对端返回非 0 状态码返回 `ErrRemoteError`。
- 客户端未建立会话时 `Get` **快速失败** `ErrNotConnected`（不再阻塞等超时）。
- 服务端同名多节点时 `Get` 取其中一个（map 遍历顺序，等价随机）；`GetAtIP` 按客户端 IP 过滤。
- 处理器返回的第一个 `int` 目前只出现在 `ErrRemoteError` 的错误文本中，未作为业务错误码返回（DX-03 计划项）。
- Get 请求与应答同样受单包上限约束；方向不同时超限可能表现为直接错误或 `ErrTimeout`，请控制请求/应答大小。

### 5. 心跳、状态机与重连

客户端显式状态机：`未连接 → 连接中 → 已连接 → 已关闭`（`Connected()` 仅在「已连接」为 true）。

- `Start()` 立即发出首个 `Connect`；之后状态机由 ticker 驱动，tick 间隔取「心跳周期」与「最小重连退避」中较小者（默认 min(5s, 500ms)=500ms，下限 20ms）。
- 已连接时仍按心跳周期（默认 5s）发送一次 `heartbeat`；服务端回 `reply(heartbeat)`。
- 连续 **3 次**心跳未收到回应，或读写 socket 出错、应答发送失败时，客户端清空会话、回到「连接中」并按指数退避重连：默认 500ms 起步、逐次翻倍、上限 10s，握手成功后重置。因此断线后会先快速重试，再逐步拉长间隔。
- 服务端每个 `scanInterval`（默认 2s）扫描会话，超过 `onlineTimeout` 没有任何会话包的节点被剔除；`onlineTimeout` 默认 **12s**（已 ≥ 2×心跳），可配；若配置小于 2×心跳，启动时会自动放大到 2.5×心跳。`scanInterval` 超过 `onlineTimeout/2` 时也会被自动降低。
- 在线表键为 `name@addr`（`name@ip:port`），同名不同端口的节点独立管理；超时只剔除对应节点。

### 6. 生命周期

| 方法 | 行为 |
| --- | --- |
| `NewServers(addr, port, opts...)` | 解析配置、校验参数、**绑定 UDP 端口**；不启动收发循环 |
| `NewClient(host, opts...)` | 解析配置、校验参数、解析目标地址；不建立 socket |
| `Start()` | `Servers` 启动收包/worker/时间轮；`Client` 建立 socket、加载积压、启动收包/发送 worker、心跳与补发循环。可重复调用 |
| `Run()` | `Start() + Wait()`，阻塞直到 `Stop`；不接管信号、不 `os.Exit` |
| `Wait()` | 等待所有内部循环退出（通常在 `Stop()` 之后调用） |
| `Stop()` | 幂等优雅停止：关闭 socket、停止循环；`Client` 还会把未确认积压落盘；`Servers` 会唤醒阻塞中的 Get/Notice（返回 `ErrClosed`） |
| `Stop()` 之后再 `Start()` | 返回 `ErrClosed` |

> `Stop()` 之后不能再启动同一实例；需要重启请重新 `New`。SIGKILL 无法被捕获，宿主程序若要在退出时落盘，请自行监听信号并调用 `Stop()`。

---

## API 摘要

所有错误均可用 `errors.Is` 判定；错误信息已脱敏。

### Servers

| 方法 | 说明 |
| --- | --- |
| `NewServers(addr string, port int, opts ...Option) (*Servers, error)` | `addr` 为空按 `0.0.0.0` 处理 |
| `Start() error` / `Run() error` / `Wait()` / `Stop() error` | 生命周期 |
| `PutHandleFunc(label string, fn ServersPutFunc) error` | `ServersPutFunc = func(s *Servers, c *ClientInfo, body []byte)` |
| `GetHandleFunc(label string, fn ServersGetFunc) error` | `ServersGetFunc = func(s *Servers, param []byte) (int, []byte)` |
| `Get(label, name string, param []byte) ([]byte, error)` | 向指定 name 的一个在线客户端发起 Get |
| `GetAtIP(label, name, ip string, param []byte) ([]byte, error)` | 按 name + IP 定位客户端 |
| `GetAtNameTimeOut(timeout time.Duration, label, name string, param []byte) ([]byte, error)` | 指定超时 |
| `GetAtIPTimeOut(timeout time.Duration, label, name, ip string, param []byte) ([]byte, error)` | 指定超时 |
| `Notice(name, label string, data []byte, retry *NoticeRetry) (NoticeResult, error)` | `name` 为空等价于 `"client"` |
| `NoticeAll(label string, data []byte, retry *NoticeRetry) (NoticeResult, error)` | 面向所有在线节点 |
| `OnLineTable() map[string]*ClientConnInfo` | 键为 `name@addr` 的只读快照（仅在线节点；`Online` 恒为 true，`DiscardTime` 当前未填充） |
| `Stats() Stats` | 实例统计快照 |
| `LocalAddr() net.Addr` | 实际监听地址 |
| `GetServersName() string` | 服务端名称（默认 `"servers"`） |

### Client

| 方法 | 说明 |
| --- | --- |
| `NewClient(host string, opts ...Option) (*Client, error)` | `host` 为 `"ip:port"`，构造时解析 |
| `Start() error` / `Run() error` / `Wait()` / `Stop() error` | 生命周期 |
| `Put(label string, data []byte) error` | 先入积压；未连接时也可入队（返回 nil），超长/积压满/实例已停止才报错 |
| `Get(label string, param []byte) ([]byte, error)` | 默认超时；未连接快速失败 |
| `GetTimeout(label string, param []byte, timeout time.Duration) ([]byte, error)` | 指定超时 |
| `GetHandleFunc(label string, fn ClientGetFunc) error` | `ClientGetFunc = func(c *Client, param []byte) (int, []byte)` |
| `NoticeHandleFunc(label string, fn ClientNoticeFunc) error` | `ClientNoticeFunc = func(c *Client, data []byte)` |
| `Connected() bool` | 会话是否已建立 |
| `Stats() Stats` | 客户端统计快照 |
| `LocalAddr() net.Addr` | 本地 socket 地址（`Start` 前为 nil） |
| `GetName() string` | 客户端名称（默认 `"client"`） |

### 类型

| 类型 | 字段 |
| --- | --- |
| `ClientInfo` | `Name string`、`Addr *net.UDPAddr`、`Interactive int64`（Unix 秒）、`PacketSize int`（收到的数据报字节数） |
| `ClientConnInfo` | `Name`、`Online bool`、`IP`、`Addr`、`LastTime int64`（Unix 秒）、`DiscardTime int64`（预留，当前未赋值） |
| `NoticeRetry` | `MaxRetry int`、`RetryInterval time.Duration`；`nil` 表示使用实例默认配置 |
| `NoticeResult` | `Total int`、`Acked []string`、`Failed []string`（元素为 `name@addr`） |
| `Stats` | `PacketsReceived`、`PacketsSent`、`PacketsDropped`、`PacketErrors`、`AuthFailures`、`Replays`（均为 `uint64`） |
| `Logger` | `Debugf/Infof/Warnf/Errorf`；默认 stderr；`NewTextLogger(w)`（info+）、`NewDebugLogger(w)`（debug+）、`NopLogger()` |

### 错误哨兵

公开 API 会返回且可判定的错误：

| 错误 | 典型来源 |
| --- | --- |
| `ErrInvalidArgument` | 参数非法（空 label、nil handler、超时区间、配置值越界等） |
| `ErrInvalidName` / `ErrInvalidSecret` / `ErrInvalidConnectCode` | `WithName` / `WithSecret` / `WithConnectCode` 校验失败 |
| `ErrPacketTooLarge` | `Put` 或编码后的数据报超过 `maxDatagram` |
| `ErrHandlerExists` | 同一实例重复注册相同 label 的处理器 |
| `ErrNotConnected` | 客户端未建立会话时调用 `Get` |
| `ErrTimeout` | `Get` 等待应答超时 |
| `ErrRemoteError` | `Get` 对端返回非 0 状态码 |
| `ErrNotFound` | 服务端 `Get`/`Notice` 找不到目标节点 |
| `ErrNoticePartial` | `Notice`/`NoticeAll` 只送达部分目标（明细见 `NoticeResult`） |
| `ErrClosed` | 实例已停止 / 停止后调用 `Start` / 等待中被停止 |
| `ErrBacklogFull` / `ErrBacklogClosed` / `ErrPersistence` | `Put` 时积压满（纯内存模式）、积压已关闭、落盘失败 |

`udp/errors.go` 中还导出了内部/预留哨兵：`ErrMalformedPacket`、`ErrAuthFailed`、`ErrUnknownCommand`、`ErrEmptyPayload`、`ErrNotStarted`。正常调用路径不会返回它们，分别用于内部包解析/认证失败分类与未来扩展；认证、重放、格式错误都计入 `Stats()`，不会把底层细节泄露给调用方。

---

## 配置表

`Option` 由 `Servers` / `Client` 共用；**只对一端有意义的选项，在另一端会被忽略（构造不报错）**。默认值来自 [udp/config.go](./udp/config.go)。

| Option | 适用 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `WithName(name)` | 两端 | 服务端 `"servers"` / 客户端 `"client"` | 最长 7 字节，不能含 `@`；客户端名称还会拼成积压文件名，因此不能含路径分隔符（否则 `NewClient` 报错） |
| `WithConnectCode(code)` | 两端 | `"c"` | 非空；双端一致；默认值仅供开发 |
| `WithSecret(secret)` | 两端 | `"12345678"` | ≥ 8 字节；双端一致；经 KDF 派生 AES-256 密钥 |
| `WithLogger(l)` | 两端 | stderr 文本日志（info 级） | 传 `NopLogger()` 静默；可自定义实现 |
| `WithMaxDatagram(n)` | 两端 | `1200` | 取值范围 `[256, 9000]`；含 15 B 头与 16 B tag |
| `WithCompression(enabled)` | 两端 | `true` | zlib `BestSpeed`；双端必须一致 |
| `WithWorkers(n)` | 两端 | 自动 `min(2×GOMAXPROCS, 32)`，下限 2 | 收包 worker 数；显式传必须 > 0 |
| `WithQueueDepth(n)` | 两端 | `1024` | 收包任务队列；≥ 16；队列满丢弃并计入 `PacketsDropped` |
| `WithHeartbeat(d)` | 两端 | `5s` | 客户端心跳周期；服务端用于计算 `onlineTimeout` 下界 |
| `WithOnlineTimeout(d)` | 服务端 | `12s`；配置 < 2×心跳 时启动自动放大到 2.5×心跳 | 默认 12s ≥ 2×5s，不触发修正 |
| `WithScanInterval(d)` | 服务端 | `2s` | 会话超时扫描周期；超过 `onlineTimeout/2` 时自动降低 |
| `WithGetTimeout(d)` | 两端 | `1500ms` | `Get` 默认超时 |
| `WithNoticeRetry(maxRetry, interval)` | 服务端 | `3` 次 / `200ms` | 初次发送 + 最多 `maxRetry` 次重传，总等待约 `(maxRetry+1)×interval` |
| `WithBacklogDir(dir)` | 客户端 | `""`（仅内存） | 落盘目录；文件名为 `name.udb`；构造时创建目录 |
| `WithBacklogMemMax(n)` | 客户端 | `10000` | 内存积压上限（条） |
| `WithBacklogBatch(n)` | 客户端 | `64` | 每次补发/落盘批大小；> `backlogMemMax` 时自动收敛到上限 |
| `WithBacklogFileMax(n)` | 客户端 | `0`（不限） | 积压文件字节上限，超限返回 `ErrPersistence` |
| `WithReconnectBackoff(min, max)` | 客户端 | `500ms` / `10s` | 断线重连指数退避区间 |
| `WithIDNode(node)` | 两端 | 自动分配 | `0..1023`；多进程共用同一后端时用于避免 ID 冲突 |

启动时还有几项自动修正：`Servers` 的 `onlineTimeout < 2×heartbeat` 会放大到 `2.5×heartbeat`；`queueDepth < workers` 会放大到 `workers×2`；`backlogBatch > backlogMemMax` 会收敛到上限。这些规则以 [udp/config.go](./udp/config.go) 的 `applyOptions` 为准。

---

## 观测与排障

### 日志

- 默认输出到 stderr，格式 `时间 [级别] 消息`；`NewTextLogger(w)` 输出 info 及以上，`NewDebugLogger(w)` 额外输出 debug（含握手、超时、下发失败等细节），`NopLogger()` 全部丢弃。
- 启动仅提示默认凭据不安全；成功握手、重连、关闭、积压落盘失败等有明确日志。**不会**输出 `connectCode` / `secret` / 密钥 / 盐。

### Stats

| 字段 | 含义 |
| --- | --- |
| `PacketsReceived` / `PacketsSent` | 收到/发出的 UDP 数据报数 |
| `PacketsDropped` | 收包队列满，或应答 channel 满导致的丢弃 |
| `PacketErrors` | 解包/业务分发中的格式或逻辑错误 |
| `AuthFailures` | AEAD 校验失败、会话不存在、连接码/名称不匹配 |
| `Replays` | 被 64 位重放窗口拒绝的重复/过旧 `counter` |

### 在线表

`OnLineTable()` 返回 `map["name@addr"]*ClientConnInfo`：条目在收到该节点任意会话包时刷新，超过 `onlineTimeout` 未收到包即被剔除。可用它观察节点是否在线、IP/端口与最后活跃时间。

### 常见问题排查

| 现象 | 可能原因 | 排查方式 |
| --- | --- | --- |
| `Connected()` 一直为 false | `connectCode`/`secret` 不一致；端口/防火墙；服务端未启动 | 服务端 `Stats().AuthFailures` 是否增长；客户端成功握手时会打印 info 日志；`Start()` 已立即发起 `Connect`，持续为 false 通常是凭据/网络问题 |
| `Get` 立即返回 `ErrNotConnected` | 会话尚未建立 | 等待 `Connected()` 为 true；或调小 `WithHeartbeat` |
| `Put` 返回 `ErrPacketTooLarge` | 编码（JSON + base64 + 可选 zlib）后超过 `maxDatagram-31` | 缩短 body、调大 `WithMaxDatagram`（双端一致）；注意关闭压缩时随机二进制上限反而更小 |
| 数据未送达且积压不降 | 服务端未 ACK：label 未注册（客户端会打印「服务端拒绝 Put」并放弃该消息）、连接中断、服务端队列满 | 看服务端 `OnLineTable` 与 `Stats`，开启 debug 日志 |
| 服务端 `Get` 返回 `ErrTimeout` | 客户端不在线、客户端未注册对应 Get 处理器、应答过大 | 检查在线表与客户端 debug 日志 |
| `Notice` 返回 `ErrNoticePartial` | 部分节点在重试上限内未 ACK（离线、丢包或下发过大） | 查看 `NoticeResult.Failed` 中的 `name@addr` |
| `Replays` 持续增长 | 网络重复包/攻击，或抓包重放 | 检查网络；少量增长通常来自重复数据报 |
| 进程退出后积压丢失 | 未调用 `Stop()`（SIGKILL 无法捕获） | 宿主程序监听退出信号并调用 `Stop()`；或依赖服务端去重保证重放不重复执行 |

---

## 已知限制

1. **不支持自动分包**：单条消息（Put body、Get 请求/应答、Notice data）都必须装进一个 UDP 数据报。默认 `maxDatagram=1200` 时编码后负载上限 1169 字节；业务 `[]byte` 会经 JSON base64 包裹，随机二进制实测上限约 1.0–1.1 KB（压缩默认开启）、约 840 字节（关闭压缩，label 1–7 字节），具体随内容压缩率浮动。可压缩文本收益更大，解压后上限 1 MiB。更大的数据请在业务层拆分发送。
2. **压缩开关双端必须一致**：不一致会导致解包失败，连握手应答都无法解析。
3. **至少一次语义，不保证「恰好一次」**：重复消息可能到达；「业务不重复执行」依赖服务端去重窗口（每客户端名称 4096 个 msgID，超出窗口的旧重放可能被再次执行）和客户端 Notice 去重窗口（4096）。积压内已确认 ID 集合上限 8192，重启后旧确认记录可能被重放，同样由服务端去重兜底。
4. **不保证顺序**：积压是 FIFO，但在线重传与网络乱序可能让同一 label 的消息乱序到达，业务侧如需顺序请自行排序或拆 label。
5. **默认凭据不安全**：`connectCode="c"`、`secret="12345678"` 仅用于开发；未修改时启动会打印告警。日志不会打印凭据。
6. **握手失败静默**：`connectCode`/`secret` 错误或名称不匹配时服务端不回错误包，客户端只会在内部重试；只能从服务端 `Stats().AuthFailures` 与客户端 `Connected()` 状态观察。
7. **握手/重连节奏**：`Start()` 会立即发起首次 `Connect`；断线重连由「tick = min(心跳周期, 最小重连退避)」驱动并按指数退避（默认 500ms → 10s），不是固定心跳周期。
8. **服务端选项不做端别校验**：`WithBacklogDir`、`WithReconnectBackoff` 等纯客户端选项传给 `Servers` 会被忽略而不报错（`applyOptions` 目前不区分端别）。
9. **积压运行期只追加**：内存满触发落盘后，已落盘但未确认的记录要等下一次重连/重启时重新载入补发；文件只在 `Stop()` 时 compact 回收已确认记录。
10. **积压文件名由客户端名称决定**（`name.udb`）：同一目录下多个同名客户端会共用同一文件，请让同名客户端使用不同目录或不同名称。
11. **`Get` 处理器返回的 `int` 未作为业务错误码透出**：非 0 只会让调用方拿到 `ErrRemoteError`，具体值仅在错误文本中（DX-03 计划项）。
12. **`_examples/` 已过期**：仍是 v0.0.3 API，不能编译运行，将在 v0.3 重写并由 CI 校验；当前不要参考。
13. **TCP 未实现**：[tcp/](./tcp) 目前仅有版本文件，README 不再承诺「规划中」的 TCP 能力，是否保留目录待 v0.4 决策。
14. **未实现的能力**（PLAN 中列出的后续版本项）：自动分片重组、顺序语义、事件 Hook、IP/name 黑白名单与限速、密钥轮换、`Context` 化 API、Prometheus/expvar 指标示例等。

---

## 迁移指南：v0.0.3 → v0.1.0

**线格式不兼容，必须双端同时升级**；只升级一端时旧包会被新端判定为认证/格式失败而丢弃（反之亦然）。

| 变更类别 | v0.0.3 | v0.1.0 |
| --- | --- | --- |
| 线格式 | 15 B 头含明文 `sign` 7 B；DES-ECB 加密；建议负载 < 533 B，超长仅告警 | 15 B 头为 `cmd/name/counter/flags/reserved`；AES-256-GCM；超长直接返回 `ErrPacketTooLarge`；单包明文上限 `maxDatagram-31` |
| 安全模型 | `math/rand` 签名、固定密钥 DES-ECB、连接码/密钥可能进日志 | `crypto/rand`、`SHA-256`→`HMAC` KDF、握手会话盐、每包 counter + 64 位重放窗口；凭据不落日志 |
| 构造与配置 | `NewServers(addr, port, SetServersConf(name, code, secret))`；`NewClient(host, SetClientConf(...))` | 统一为函数式 `Option`：`WithName` / `WithConnectCode` / `WithSecret` / `WithHeartbeat` / `WithMaxDatagram` / `WithBacklogDir` 等（见配置表） |
| 生命周期 | `Run()` 永久阻塞并接管 SIGTERM/SIGINT、内部 `os.Exit`；无 `Stop()` | `Start()` / `Run()` / `Wait()` / `Stop()`（幂等）；停止后 `Start` 返回 `ErrClosed`；不接管信号 |
| `Put` 返回值 | 无返回值 | 返回 `error`（超长 `ErrPacketTooLarge`、积压满 `ErrBacklogFull`、已关闭 `ErrClosed`） |
| `Get` 未连接行为 | 阻塞到超时 | 立即返回 `ErrNotConnected` |
| `Get` 超时参数 | `int` 毫秒 | `time.Duration`；默认超时 1000 ms → **1500 ms** |
| 处理器注册 | `PutHandleFunc` / `GetHandleFunc` / `NoticeHandleFunc` 无返回值，重复注册覆盖或 panic | 返回 `error`；重复注册 `ErrHandlerExists`；handler panic 被恢复并计错 |
| `Notice` / `NoticeAll` | `Notice` 返回 `(string, error)`，`NoticeAll` 无返回值；`SetNoticeRetry(max int, timer int)` | 返回 `(NoticeResult, error)`；重试用 `WithNoticeRetry` 或 `NoticeRetry{MaxRetry, RetryInterval}`；逐目标 ACK、部分成功明细 |
| 积压 | 包级全局 `sync.Map`；超过 10000 条自动落盘；退出落盘；启动扫描当前目录 `*.udb` | 实例级队列；**必须显式配置 `WithBacklogDir` 才会落盘**；文件固定为 `name.udb`；记录带长度与 CRC32；启动只读自己的文件 |
| 积压相关 API | `SendBacklog()` / `BacklogLoad()` 等导出函数 | 已移除；补发自动进行（心跳半周期在线重传 + 重连/重启加载） |
| 全局状态 / 多实例 | `signMap`、`backlog`、`GetDataMap`、`NoticeDataMap` 为包级全局，多实例互相污染 | 无包级全局状态，同进程多实例安全；相应全局符号已移除 |
| 在线表 | 键为 `name@ip`，同 IP 同名节点折叠；`ClientDiscard` 会删同名全部连接 | 键为 `name@addr`（含端口），同名多节点独立管理；超时只剔除对应节点 |
| 心跳/断线 | 心跳前把 `state` 置 0，回包丢失即停摆 5s；写失败不重连 | 显式状态机；`Start` 立即握手；连续 3 次心跳无回应或写失败即重连（指数退避可配）；默认心跳 5s、在线超时 12s |
| 超长包 | 静默发送并被截断/丢弃 | 编码阶段返回 `ErrPacketTooLarge`，不发送 |
| 日志 | 包级 `udp.Info` / `udp.Error` / `SetLogFile` / `CloseLog` | 实例级 `Logger` 注入（`WithLogger`、`NewTextLogger`、`NewDebugLogger`、`NopLogger`），默认 stderr |
| 导出面 | `PacketEncoder`、`PacketDecrypt`、`DesECBEncrypt/Decrypt`、`Sign*`、`ObjToByte`、`ByteToObj`、`ID64`、`GetDataMap`、`NoticeDataMap` 等 | 均已移除/不导出；协议细节收敛为内部实现，对外只保留本文档列出的 API |
| 默认通知重试 | 10 次 / 100 ms | 3 次 / 200 ms |
| 默认 Get 超时 | 1000 ms | 1500 ms |

迁移步骤建议：① 先升级服务端并同时升级所有客户端（或灰度期间双端口并行部署两套实例）；② 把所有 `SetServersConf`/`SetClientConf` 改为 `Option`；③ 去掉对 `Run()` 阻塞与信号的依赖，改由宿主调用 `Start`/`Stop`；④ 检查所有 `Put`/`Get`/处理器注册的返回值并处理 `error`；⑤ 需要断线补发的客户端显式配置 `WithBacklogDir`，并按「客户端名称唯一 + 目录隔离」规划文件名；⑥ 更新 `connectCode` / `secret` 为真实凭据。

---

## 版本历史与路线图

| 版本 | 内容 |
| --- | --- |
| v0.0.1 | UDP 协议基础实现、示例 |
| v0.0.2 | 打包发布、`Put` 回调增加 `ClientInfo` |
| v0.0.3 | 旧稳定版：15 B 头含明文签名、DES-ECB、包级全局状态（本次重构的基线） |
| **v0.1.0（当前代码）** | **「可信」重构**：AEAD 线格式、会话盐握手、防重放、实例隔离、`Start/Wait/Stop` 生命周期、错误返回、实例级积压与持久化、msgID 去重、在线重传、逐目标 ACK 的 Notice、`Option` 配置、Logger 注入、`Stats`/在线表。`udp/version.go` 返回 `v0.1.0` |

> 子模块尚未打 `udp/v0.1.0` 之类的 tag（仓库现有 tag 为 `v0.0.1`–`v0.0.3`），tag 策略见 [PLAN.md](./PLAN.md) ENG-05。

后续规划（详见 [PLAN.md](./PLAN.md) §6）：v0.2「实用可靠」自动分片与顺序语义等；v0.3「好用」API 收口、示例重写（届时 `_examples/` 恢复可用）；v0.4「规模」性能与长期稳定性；v1.0 API 冻结。TCP 的实现/移除待 v0.4 决策。

---

## 项目结构

```
beacon-tower/
├── udp/                       # UDP 协议实现（独立 Go module）
│   ├── config.go              # Option、默认值与启动期自动修正
│   ├── errors.go              # 对外可判定的错误哨兵
│   ├── log.go                 # Logger 接口与默认实现
│   ├── types.go               # ClientInfo / ClientConnInfo / NoticeResult / Stats 等公共类型
│   ├── commandCode.go         # 指令码、flags/reserved/尺寸常量
│   ├── wire.go                # 15B 包头、KDF、AES-256-GCM、重放窗口
│   ├── protocol.go            # 负载 JSON + zlib 编解码（含解压上限）
│   ├── id.go                  # 雪花 ID 生成器（实例级）
│   ├── client.go              # 客户端：状态机、心跳/重连、Put/Get/Notice
│   ├── servers.go             # 服务端：worker pool、会话表、去重、Notice/Get
│   ├── backlog.go             # 实例级积压与 name.udb 持久化
│   ├── version.go
│   ├── internal/testproxy/    # 仅测试用的弱网 UDP 代理
│   └── *_test.go              # 单元/集成/fuzz/benchmark
├── tcp/                       # 仅 version.go，TCP 尚未实现
├── _examples/                 # v0.0.3 旧 API，已过期（v0.3 重写）
├── docs/bench-baseline.md     # v0.1 基线与缺陷修复验证（含 v0.0.3 对比数据）
├── PLAN.md                    # 需求、审计（C1–C15）与迭代计划
├── TODOLIST.md                # 历史待办（部分已被 PLAN 取代）
├── go.mod                     # 根模块（无第三方依赖）
└── README.md
```

测试与基准入口：

```bash
cd udp
go vet ./...
go test ./... -count=1 -timeout 300s
go test -bench . -benchmem -run '^$' ./...
```

弱网/重连/去重场景的集成用例在 [udp/integration_test.go](./udp/integration_test.go)，线格式/重放窗口用例在 [udp/wire_test.go](./udp/wire_test.go)，积压恢复用例在 [udp/backlog_test.go](./udp/backlog_test.go)。当前 v0.1 的性能基线、覆盖率与缺陷修复验证见 [docs/bench-baseline.md](./docs/bench-baseline.md)（含 v0.0.3 对比数据）。

## License

MIT，详见 [LICENSE](./LICENSE)。
