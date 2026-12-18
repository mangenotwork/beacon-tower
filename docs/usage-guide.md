# beacon-tower 使用指南

> 给「要把它接进项目的人」看的文档：从跑起来到上线，按使用顺序组织。
> 想了解设计原理与协议细节，看 [README](../README.md)；想查某一个函数，看 `go doc github.com/mangenotwork/beacon-tower/udp`。

**目录**

- [1. 它是什么，适合什么场景](#1-它是什么适合什么场景)
- [2. 三分钟跑通](#2-三分钟跑通)
- [3. 核心概念（一次讲清）](#3-核心概念一次讲清)
- [4. 场景菜谱](#4-场景菜谱)
- [5. 配置速查](#5-配置速查)
- [6. 错误处理速查](#6-错误处理速查)
- [7. 排障手册](#7-排障手册)
- [8. 上线检查清单](#8-上线检查清单)
- [9. FAQ](#9-faq)
- [10. 版本、升级与限制](#10-版本升级与限制)

---

## 1. 它是什么，适合什么场景

一句话：**在 UDP 上加了一层"带确认、能补发、有加密"的消息通道**，让 C/S 两端像调用本地函数一样收发数据。

| 你想要 | 它直接给你 |
| --- | --- |
| 客户端定期上报，服务端要确定收到了 | `Put` 自动等 ACK，没确认就重传，断网进积压、恢复后自动补发 |
| 服务端给一批设备下发指令，要逐台知道成功没有 | `NoticeAll` 返回逐节点的成功/失败明细 |
| 双向问答（服务端问客户端、客户端问服务端） | 双向 `Get`，有超时、有 `Context` 取消 |
| 内网/半可信网络里传数据 | 默认 AES-256-GCM 加密 + 握手认证 + 防重放 |
| 大消息（>1KB） | 自动分片、对端自动重组，最大 64KiB（可调到 1MiB） |

**什么时候不该用它**：需要浏览器直连（用 WebSocket）、需要严格有序或恰好一次语义、单条消息几百 MB、需要 TCP 的长连接流式大文件、需要跨公网穿透复杂 NAT 的 P2P。这些场景 UDP 打洞/应用层自建协议的成本会高于收益。

它在真实项目里通常这样放：**监控 Agent ↔ 中心服务器**、**边缘节点 ↔ 采集网关**、**游戏/物联网内网信令**。

---

## 2. 三分钟跑通

### 2.1 安装

```bash
go get github.com/mangenotwork/beacon-tower/udp@v1.0.0
```

> 库本体是独立 module `github.com/mangenotwork/beacon-tower/udp`，Go 1.19+，零第三方依赖。

### 2.2 服务端（完整可运行）

```go
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/mangenotwork/beacon-tower/udp"
)

func main() {
	s, err := udp.NewServers("0.0.0.0", 12345,
		udp.WithName("center"),
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"), // ≥16 字节，双端一致
	)
	if err != nil {
		log.Fatal("NewServers: ", err)
	}

	// 客户端 Put 过来的数据：返回 nil 表示处理成功，客户端会收到 OK
	if err := s.PutHandleFunc("report", func(_ *udp.Servers, c *udp.ClientInfo, body []byte) error {
		log.Printf("收到 %s(%s) 上报：%s", c.Name, c.Addr, body)
		return nil
	}); err != nil {
		log.Fatal("PutHandleFunc: ", err)
	}

	// 客户端调用 Get("hello") 时的应答
	if err := s.GetHandleFunc("hello", func(s *udp.Servers, param []byte) (int, []byte) {
		return udp.HandlerOK, []byte("hello from " + s.GetServersName())
	}); err != nil {
		log.Fatal("GetHandleFunc: ", err)
	}

	if err := s.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	// 生命周期归你：库不接管信号、不会 os.Exit
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.StopContext(stopCtx)
}
```

### 2.3 客户端（完整可运行）

```go
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"
	"time"

	"github.com/mangenotwork/beacon-tower/udp"
)

func main() {
	c, err := udp.NewClient("127.0.0.1:12345",
		udp.WithName("node1"), // 每个节点取唯一名字（≤7 字节）
		udp.WithConnectCode("demo-connect-code"),
		udp.WithSecret("demo-secret-at-least-16-bytes"),
		udp.WithServerName("center"), // 可选：校验服务端身份，防连到假中心
	)
	if err != nil {
		log.Fatal("NewClient: ", err)
	}

	// 想知道每条 Put 最终有没有成功，注册结果回调（异步触发）
	if err := c.PutResultHandleFunc(func(_ *udp.Client, r udp.PutResult) {
		if r.Err != nil {
			log.Printf("上报被拒：label=%s status=%s err=%v", r.Label, r.Status, r.Err)
		}
	}); err != nil {
		log.Fatal("PutResultHandleFunc: ", err)
	}

	if err := c.Start(); err != nil {
		log.Fatal("Start: ", err)
	}

	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if err := c.Put("report", []byte("heartbeat data")); err != nil {
				log.Printf("Put: %v", err) // 只有尺寸/参数问题才在这里报错；网络问题靠积压+重传
			}
			if rsp, err := c.Get("hello", nil); err == nil {
				log.Printf("服务端应答：%s", rsp)
			}
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.StopContext(stopCtx)
}
```

### 2.4 验证

```bash
# 终端 A
go run ./server
# 终端 B
go run ./client
```

看到服务端打印「收到 node1(...) 上报：...」、客户端打印「服务端应答：hello from center」，就通了。

> **两个必知点**
> 1. `connectCode` / `secret` 双端必须一致；不配置会得到 `ErrInsecureDefaults`（默认凭据被明确拒绝，不是警告）。
> 2. 每个客户端的 `name` 要唯一（同一 `name` + 同一 IP 的多进程会互相顶掉会话）；名字最长 7 字节。

---

## 3. 核心概念（一次讲清）

### 3.1 一张图

```
┌──────────┐   ① Connect(连接码)       ┌──────────┐
│  Client  │ ─────────────────────────▶ │  Servers │
│  node1   │ ◀───────────────────────── │  center  │  ② 下发会话盐
│          │   ③ Put(report, 数据)      │          │  需要 ACK
│          │ ─────────────────────────▶ │          │
│          │ ◀───────────────────────── │          │  ④ Reply OK / 拒绝
│          │   ⑤ Notice(下发指令)      │          │  需要 ACK
│          │ ◀───────────────────────── │          │
│          │   ⑥ Get(问答，双向)        │          │
│          │ ◀────────────────────────▶ │          │
└──────────┘                            └──────────┘
```

### 3.2 六个词

| 词 | 含义 | 你需要关心吗 |
| --- | --- | --- |
| `name` | 节点逻辑名（≤7 字节），服务端按它找客户端 | **要**：唯一、稳定（改名等于换节点） |
| `addr` | 真实 `IP:Port`；在线表里是 `name@addr` | 一般不用，排障时会看 |
| `connectCode` / `secret` | 准入凭据 / 加密密钥，双端一致 | **要**：上线必须改掉 |
| `label` | 业务处理器名字，相当于"频道/方法名" | **要**：收发两端按 label 对应 |
| `msgID` | 消息唯一 ID，用于 ACK 匹配与去重 | 不用，但结果回调里能拿到 |
| 积压（backlog） | 未确认消息的本地队列，可落盘 | **弱网/停电重启要配** |

### 3.3 三种交互，选哪个

| 交互 | 谁发起 | 对端要 ACK | 适合 | 关键 API |
| --- | --- | --- | --- | --- |
| **Put** | 客户端 → 服务端 | 是 | 上报、采集、日志、事件 | `Client.Put` + `Servers.PutHandleFunc` |
| **Notice** | 服务端 → 客户端 | 是，逐节点 | 下发指令/配置、广播 | `Servers.Notice/NoticeAll/Set` + `Client.NoticeHandleFunc` |
| **Get** | 双向都可发起 | 是（请求-响应） | 拉取状态、一问一答 | `Client.Get` / `Servers.Get` + 对端 `GetHandleFunc` |

> 简单记：**数据"推"过去用 Put/Notice，数据"拉"回来用 Get**。
> `Put` 是**异步**的：调用返回只代表"已入队"，最终结果看 `PutResultHandleFunc`；`Get` 是**同步**的，直接拿到应答或超时。

### 3.4 投递语义（很重要）

- **至少一次**：ACK 丢失时会重传，所以对端可能收到同一消息两次。
- **业务不会重复执行**：服务端按 `客户端name + msgID` 去重（跨重连有效）；客户端对 Notice 也去重。你**不需要**在 handler 里自己防重。
- **不保证顺序**：多分片、重传、网络乱序都可能让同一 label 的消息乱序到达。需要顺序就在业务数据里带序号。
- **断网不丢**：配置了 `WithBacklogDir(dir)` 后，未确认消息落盘；进程重启/重连后自动补发。
- **大消息自动分片**：单条 ≤64KiB 默认，对端自动重组；单分片丢失靠"整条重发"补齐。

---

## 4. 场景菜谱

每个菜谱都是独立的完整程序或可直接粘贴的片段。依赖同一个 `go.mod`：

```bash
go get github.com/mangenotwork/beacon-tower/udp@v1.0.0
```

### 4.1 周期上报 + 确认结果（最常见）

```go
// 服务端：处理上报
s.PutHandleFunc("metric", func(_ *udp.Servers, c *udp.ClientInfo, body []byte) error {
	if len(body) == 0 {
		return errors.New("empty metric") // 返回 error → 客户端收到 StatusHandlerError
	}
	return nil // 返回 nil → 客户端收到 StatusOK
})

// 客户端：上报 + 观察结果
c.PutResultHandleFunc(func(_ *udp.Client, r udp.PutResult) {
	switch r.Status {
	case udp.StatusOK:
		// 服务端已确认（业务处理成功）
	case udp.StatusHandlerError:
		// 服务端 handler 返回了 error 或 panic；消息已从积压移除，不会无限重试
	case udp.StatusBadRequest:
		// label 没注册 / 请求格式错；同样不会重试
	}
})
for {
	_ = c.Put("metric", payload) // 入队即返回；网络失败由库重传
	time.Sleep(10 * time.Second)
}
```

> 注意：`Put` 的返回值只反映**本地入队/参数**问题（例如超过 `maxMessage`）；网络问题不会让它报错——这正是积压机制的意义。

### 4.2 服务端下发指令（Notice / 广播）

```go
// 客户端：注册指令处理器（必须注册，否则服务端会收到"已送达但业务未执行"）
c.NoticeHandleFunc("config", func(c *udp.Client, data []byte) {
	log.Printf("收到新配置：%s", data)
	// 不要在这里做超长耗时操作：它在收包 worker 里执行
})

// 服务端：发给某个节点
res, err := s.Notice("node1", "config", cfgBytes, &udp.NoticeRetry{MaxRetry: 3, RetryInterval: 200 * time.Millisecond})
if errors.Is(err, udp.ErrNoticePartial) {
	log.Printf("部分失败：%v", res.Failed) // 列出没确认的 name@addr
}

// 服务端：广播给所有在线节点（并发扇出，逐节点 ACK）
res, err = s.NoticeAll("config", cfgBytes, nil) // nil = 用默认重试参数
log.Printf("广播结果：total=%d acked=%v failed=%v err=%v", res.Total, res.Acked, res.Failed, err)
```

> `Notice` 的第一个参数是**客户端 name**（传 `""` 等价于名为 `client` 的节点）；要发给"所有"用 `NoticeAll`。
> `Acked` 表示"送达并被客户端 ACK"，不代表业务处理成功（客户端是先 ACK 再执行业务）。

### 4.3 请求-响应（Get）

```go
// 客户端问服务端
rsp, err := c.Get("status", []byte("query"))
switch {
case errors.Is(err, udp.ErrTimeout): // 服务端没在 1.5s 内应答，可重试
case errors.Is(err, udp.ErrNotConnected): // 还没握手成功，快速失败
case err != nil:
	log.Printf("Get 失败：%v", err)
default:
	log.Printf("应答：%s", rsp)
}

// 服务端问客户端（handler 注册在客户端！）
if err := c.GetHandleFunc("runtime", func(_ *udp.Client, param []byte) (int, []byte) {
	return udp.HandlerOK, []byte("ok")
}); err != nil {
	log.Fatal(err)
}
rsp, err = s.Get("runtime", "node1", nil) // name 为空时等价于 "client"
log.Printf("客户端返回：%s err=%v", rsp, err)

// 带超时 / 带 Context（ctx 取消会立即返回 ctx.Err()）
rsp, err = s.GetAtNameTimeOut(500*time.Millisecond, "runtime", "node1", nil)
rsp, err = c.GetContext(ctx, "status", nil)
log.Printf("rsp=%s err=%v", rsp, err)
```

**业务码**：Get handler 返回 `(code int, data []byte)`。`code == HandlerOK(0)` 表示成功；
非 0 时调用方会同时拿到**数据**和 `*udp.RemoteError`，用 `errors.As` 取原始码：

```go
var re *udp.RemoteError
if errors.As(err, &re) {
	log.Printf("业务码=%d 状态=%s", re.HandlerCode, re.Status)
}
```

### 4.4 断网补发（弱网/停机必配）

```go
c, err := udp.NewClient("10.0.0.1:9000",
	udp.WithName("node1"),
	udp.WithConnectCode("your-code"),
	udp.WithSecret("your-16-byte-secret!"),
	udp.WithBacklogDir("/var/lib/myagent"), // ← 关键：显式开启落盘
	udp.WithBacklogMemMax(5000),            // 内存积压上限
	udp.WithBacklogBatch(64),               // 每次补发条数，避免恢复瞬间雪崩
)
if err != nil {
	log.Fatal(err)
}
if err := c.Start(); err != nil { // Start 会加载已落盘的积压
	log.Fatal(err)
}
```

行为：未确认消息先入内存积压；超过上限落盘为 `<name>.udb`；`Stop()` 时整理落盘；重连后按批补发。
`SIGKILL` 不可捕获，但已落盘的消息下次启动会继续补发。

### 4.5 大消息（自动分片）

```go
// 默认单条 ≤ 64KiB；调大上限与单包大小（双端必须一致，建议抽成公共配置）
commonOpts := []udp.Option{
	udp.WithConnectCode("your-code"),
	udp.WithSecret("your-16-byte-secret!"),
	udp.WithMaxMessage(256 << 10),
	udp.WithMaxDatagram(1400),
}
s, _ := udp.NewServers("0.0.0.0", 9000, commonOpts...)
c, _ := udp.NewClient("host:9000", append(commonOpts, udp.WithName("node1"))...)

_ = s      // 服务端照常 Start/Run
_ = c.Put("file", bigBytes) // 超过 maxMessage 会被拒绝（ErrMessageTooLarge），不会静默丢
```

> 单分片明文上限 = `maxDatagram - 30 - 16`（默认 1154 字节）。压缩默认开启；**双端 compression 设置必须一致**。
> `Get` 的请求与应答、`Notice` 的数据同样受 `maxMessage` 约束并自动分片。

### 4.6 嵌进宿主程序 / 单机多实例

```go
s, _ := udp.NewServers("127.0.0.1", 12345, opts...)
c, _ := udp.NewClient("127.0.0.1:12345", opts...)

if err := s.Start(); err != nil {
	log.Fatalf("server start: %v", err) // 宿主自行决定失败策略（返回 error / 退出 / 重试）
}
if err := c.Start(); err != nil {
	log.Fatalf("client start: %v", err)
}

// 宿主自己的信号/退出流程：
ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
defer cancel()
_ = c.StopContext(ctx) // 超时返回 ctx.Err()，后台仍会完成停止
_ = s.StopContext(ctx)
```

- `New*` 只构造（服务端额外 bind 端口），**不会**联网 / 不会被库接管信号。
- 同一进程可以跑**任意多套** Servers/Client，状态全部实例级，无全局变量。
- `Start` 幂等；`Stop` 幂等；停止后 `Start` 返回 `ErrClosed`。

### 4.7 安全上线（内网也建议做）

```go
// 服务端：显式凭据 + 来源限制 + 限速
s, _ := udp.NewServers("0.0.0.0", 9000,
	udp.WithConnectCode("prod-code-not-guessable"),
	udp.WithSecret("32-byte-random-secret-here!!!!"),
	udp.WithIPAllowList([]string{"10.0.0.0/8"}),   // 只允许内网
	udp.WithIPDenyList([]string{"10.9.9.9"}),
	udp.WithNameAllowList([]string{"node1", "node2"}),
	udp.WithRateLimit(500, 100), // 每 IP 500 包/秒，突发 100
)

// 客户端：同时校验服务端名字（防假中心端）
c, _ := udp.NewClient("10.0.0.1:9000",
	udp.WithConnectCode("prod-code-not-guessable"),
	udp.WithSecret("32-byte-random-secret-here!!!!"),
	udp.WithServerName("center"),
)

if err := s.Start(); err != nil {
	log.Fatal(err)
}
if err := c.Start(); err != nil {
	log.Fatal(err)
}
```

密钥轮换（不停机）：服务端先 `RotateSecret(newSecret, 10*time.Minute)`（旧密钥宽限期内仍可握手），
客户端逐个 `RotateSecret(newSecret)` 自动重新握手；到期后旧密钥失效。

### 4.8 可观测性（接监控）

```go
// 结构化事件
s.OnEvent(func(ev udp.Event) {
	log.Printf("event=%s name=%s addr=%s reason=%s", ev.Type, ev.Name, ev.Addr, ev.Reason)
})

// Prometheus 文本（零依赖，挂到 /metrics 即可）
http.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
	_, _ = fmt.Fprint(w, s.Stats().PrometheusText("beacon_tower"))
})
```

`Stats()` 里常用字段：`PacketsReceived/Sent`、`PacketsDropped`、`AuthFailures`、`Replays`、
`Retransmissions`、`GetTimeouts`、`NoticeFailed`、`OnlineClients`、`BacklogLength`、`RTT`（P50/P95/P99）。

---

## 5. 配置速查

### 5.1 最常改的 8 个

| Option | 默认 | 什么时候改 |
| --- | --- | --- |
| `WithConnectCode` | `"c"`（不安全） | **上线必改** |
| `WithSecret` | 内置默认值（不安全） | **上线必改**，≥16 字节，双端一致 |
| `WithName` | 服务端 `servers`／客户端 `client` | 客户端**必须**设成唯一节点名 |
| `WithBacklogDir` | 关闭（仅内存） | 需要断网补发/重启恢复时开启 |
| `WithHeartbeat` | `5s` | 低功耗设备可调大（15–60s），但服务端 `WithOnlineTimeout` 要同步放大 |
| `WithMaxMessage` | `64KiB` | 业务单条 >64KiB 时（上限 1MiB，双端一致） |
| `WithMaxDatagram` | `1200` | 网络 MTU 较小（如 VPN）时降到 1000；双端一致 |
| `WithGetTimeout` | `1500ms` | 内网 RTT 高/业务处理慢时调大 |

### 5.2 进阶配置（按需）

| Option | 默认 | 说明 |
| --- | --- | --- |
| `WithOnlineTimeout(d)` | `12s` | 服务端判定客户端离线的时间；会自动保证 ≥2×心跳 |
| `WithScanInterval(d)` | `2s` | 服务端扫描离线会话的周期（自动 ≤ 超时的一半） |
| `WithWorkers(n)` | 自动（2×CPU，上限 32） | 收包并发度；handler 慢就调大 |
| `WithQueueDepth(n)` | `1024` | 收包队列长度；太小会丢包（看 `Stats.PacketsDropped`） |
| `WithQueueFullPolicy(p)` | `QueueFullDrop` | 队列满时丢弃（默认）或 `QueueFullBlock` 阻塞（不丢包但会拖慢读） |
| `WithNoticeRetry(max, interval)` | `3` / `200ms` | Notice 默认重试策略 |
| `WithDrainInterval(d)` | `50ms` | 客户端补发节奏，越小恢复越快、唤醒越频繁 |
| `WithBacklogMemMax(n)` | `10000` | 内存积压上限，超出落盘 |
| `WithBacklogBatch(n)` | `64` | 每次补发条数 |
| `WithBacklogFsync(bool)` | `true` | 落盘是否每批 fsync；关掉更快但崩溃可能丢最后一批 |
| `WithReconnectBackoff(min,max)` | `500ms`/`10s` | 断线重连退避区间 |
| `WithMaxAssemblies(n)` | `8` | 每个对端同时进行的重组组数 |
| `WithReassemblyTimeout(d)` | `5s` | 分片重组超时 |
| `WithCompression(bool)` | `true` | zlib 压缩；**双端必须一致** |
| `WithLogger(l)` / `WithLogLevel(lv)` | stderr / `Info` | 日志注入与级别（`Debug` 才输出包轨迹） |
| `WithPacketTrace(bool)` | `false` | 打印脱敏数据报轨迹，排障用 |
| `WithIPAllowList/DenyList`、`WithNameAllowList/DenyList` | 空 | 准入名单，deny 优先 |
| `WithRateLimit(perSec, burst)` | 关闭 | 每 IP 令牌桶限速 |
| `WithServerName(name)` | 空 | 客户端校验服务端身份 |
| `WithIDNode(n)` | 自动 | 多进程共用同一后端时避免 ID 撞（0–1023） |
| `WithInsecureDefaults(true)` | `false` | **仅开发/测试**：允许使用默认凭据 |

> 只对一端有意义的 Option 传给另一端会被**忽略**（不报错），方便共用一份配置构造函数。

---

## 6. 错误处理速查

| 错误 | 出现场景 | 你该怎么做 |
| --- | --- | --- |
| `ErrInsecureDefaults` | `New*` 时没配连接码/密钥 | 配 `WithConnectCode` + `WithSecret`；测试用 `WithInsecureDefaults(true)` |
| `ErrInvalidSecret` | 密钥 <16 字节 | 换 ≥16 字节的随机串 |
| `ErrInvalidName` | 名字 >7 字节或含 `@` | 缩短/改名 |
| `ErrHandlerExists` | 同一 label 重复注册 | 先 `Remove*HandleFunc` 或改 label |
| `ErrMessageTooLarge` | 单条消息超过 `maxMessage` | 拆消息或调大 `WithMaxMessage`（双端） |
| `ErrPacketTooLarge` | 单分片/数据报超过 `maxDatagram` | 调大 `WithMaxDatagram`（双端）或减小 chunk |
| `ErrNotConnected` | 未握手就 `Get`/`Ping` | 等 `Connected()` 为 true（或重试） |
| `ErrTimeout` | `Get`/`Ping`/`Notice` 超时 | 检查在线表、网络、对端 handler 是否注册/太慢 |
| `ErrNotFound` | 目标节点不在线 / label 未注册 | 查 `OnLineTable()`；确认对端注册了该 label |
| `ErrClosed` | 实例已 Stop | 只在使用期内调用 |
| `ErrBacklogFull` | 纯内存模式积压满 | 配 `WithBacklogDir` 或调大 `WithBacklogMemMax` |
| `ErrPersistence` | 积压落盘/读取失败 | 查目录权限/磁盘；目录不要指向文件 |
| `ErrRemoteError` / `*RemoteError` | 对端返回非成功状态/业务码 | `errors.As` 取 `Status`/`HandlerCode` 后决定重试或告警 |
| `ErrNoticePartial` | 广播时部分节点未确认 | 看 `NoticeResult.Failed`，对失败节点单独重发 |

```go
// 推荐统一写法
switch {
case errors.Is(err, udp.ErrTimeout):      // 可重试
case errors.Is(err, udp.ErrNotConnected): // 等重连
case errors.Is(err, udp.ErrRemoteError):  // 对端业务拒绝，通常不重试
case errors.Is(err, udp.ErrClosed):       // 生命周期结束，退出
default:                                   // 记录并上报
}
```

---

## 7. 排障手册

| 症状 | 优先检查 | 常见原因 |
| --- | --- | --- |
| 客户端一直 `Connected()==false` | 服务端 `Stats().AuthFailures` 是否增长 | 连接码/密钥不一致；被 ACL/名称名单拒绝；端口/防火墙不通 |
| `Put` 没报错但服务端没收到 | 客户端 `BacklogLength` 是否在降；服务端 `PacketsDropped` | label 未注册（服务端回 BadRequest，客户端已放弃）；队列满；网络单向不通 |
| 积压一直不降 | 服务端 `AuthFailures`、`GetTimeouts`、在线表 | 服务端 handler 返回 error（客户端会放弃）；未握手成功；`maxMessage` 超限被丢弃 |
| 收到重复数据 | 业务是否依赖"恰好一次" | 库保证"业务不重复执行"，但业务侧自行再消费了原始数据；检查是否多处注册了同一 label |
| `Get` 总是超时 | 对端是否注册了该 label 的 Get handler | **server→client 的 Get 需要客户端注册 handler**；handler 太慢超过超时；包被丢弃 |
| `Notice` 返回 `ErrNoticePartial` | `NoticeResult.Failed` 里的 `name@addr` | 目标离线；目标未注册 notice label（仍会 ACK，但业务未执行——看客户端 Warn 日志） |
| 内存持续上涨 | `BacklogLength`、`OnlineClients`、`PacketsReceived` 增速 | 积压未确认且无限增长（服务端处理太慢/拒绝）；未配 `WithBacklogDir`；客户端心跳间隔过大导致服务端会话不清理 |
| CPU 偏高 | `Workers`、handler 耗时、`WithPacketTrace` | handler 里做重活（它在收包 worker 里跑）；开了 debug 包轨迹；压缩成本 |
| 大消息随机失败 | 双端 `maxDatagram`/`maxMessage`/`Compression` 是否一致 | 单端调过配置；MTU 改小但未同步 |
| 重启后消息没了 | 是否配了 `WithBacklogDir`；`Stop` 是否被调用 | 未落盘；`SIGKILL` 前未 `Stop`（已落盘的部分仍会补发） |
| 两个客户端互相顶掉 | 客户端 `name` 是否唯一 | 同 name 同 IP 的多进程冲突；改 name 或分机器 |

**排障三板斧**

```go
// 1) 打开 debug 日志（含握手、重连、拒绝原因）——作为 New* 的参数传入
s, _ := udp.NewServers("0.0.0.0", 9000,
	udp.WithLogger(udp.NewDebugLogger(os.Stderr)),
	udp.WithLogLevel(udp.LogLevelDebug),
)

// 2) 打数据报轨迹（脱敏，只含 cmd/name/msg_id/frag/counter/bytes）
s, _ = udp.NewServers("0.0.0.0", 9000, udp.WithPacketTrace(true))

// 3) 看统计与事件
log.Printf("stats=%+v", s.Stats())
s.OnEvent(func(ev udp.Event) { log.Printf("event=%+v", ev) })
```

---

## 8. 上线检查清单

- [ ] `connectCode` / `secret` 已改为生产值，`secret` ≥16 字节，双端一致
- [ ] 所有客户端 `name` 唯一且 ≤7 字节（含 `-`、`_` 也可以，但不能有 `@`）
- [ ] 需要断线补发的客户端已配 `WithBacklogDir`（目录独立、可写、客户端名唯一对应文件名）
- [ ] 宿主的退出流程调用 `Stop` / `StopContext`（不要依赖库接管信号）
- [ ] 服务端配置了 `WithOnlineTimeout ≥ 2×心跳`（默认已满足）
- [ ] 收包队列/handler 耗时匹配：`Stats.PacketsDropped` 长期为 0
- [ ] 对外网场景：开 `WithRateLimit` + IP ACL + 客户端 `WithServerName`
- [ ] 监控已采集 `Stats()`（至少 `AuthFailures`、`PacketsDropped`、`BacklogLength`、`OnlineClients`）
- [ ] 双端 `maxDatagram` / `maxMessage` / `Compression` 一致
- [ ] 已确认业务能接受"至少一次 + 不保证顺序"语义

---

## 9. FAQ

**Q1：能不能当 RPC 用？**
可以。`Get` 就是同步请求-响应；但它是**无连接、单次超时**语义，不要拿它做长事务或大文件流。

**Q2：消息会不会重复？**
可能重复送达，但**业务 handler 不会重复执行**（库按 `name+msgID` 去重）。你要保证 handler 本身幂等或有副作用控制。

**Q3：为什么 `Put` 返回 nil 但对方没收到？**
`Put` 只保证"已入队"。网络问题由积压+重传解决；最终结果看 `PutResultHandleFunc`。

**Q4：服务端怎么知道客户端在线？**
看 `OnLineTable()`（键是 `name@addr`），或 `Stats().OnlineClients`。超时由 `WithOnlineTimeout` 控制。

**Q5：客户端断线会自己重连吗？**
会。`Start` 立即发起握手，断线后按退避重连（`WithReconnectBackoff`），已建立的会话不受影响。

**Q6：能不能一个进程收多个服务端的数据？**
可以，起多个 `Client` 实例即可（状态全实例级）。但每个实例的 `name` 应唯一。

**Q7：能不能同一个客户端名部署在多台机器？**
可以，它们会作为**不同节点**（`name@不同IP`）；但同一 `name` + 同一 IP（含 NAT 后同 IP）的两个进程会互相顶掉会话，请避免。

**Q8：怎么测自己的处理逻辑？**
库里大量用例可参考；测试时用 `WithInsecureDefaults(true)` 省去配凭据，用随机端口 + `127.0.0.1`。

**Q9：支持 IPv6 吗？**
网络层由 Go 标准库决定；ACL 的精确 IP / CIDR 支持 v4 与 v6。

**Q10：能不能改线格式/加自定义字段？**
不建议。线格式是内部协议；自定义数据请放在 `[]byte` 负载里自行编解码（JSON、protobuf 均可）。

---

## 10. 版本、升级与限制

### 10.1 版本与安装

- 当前版本 **v1.0.0**（仓库根 [VERSION](../VERSION) 唯一版本源，`udp.Version()` 返回同一值）。
- 子模块 tag `udp/v1.0.0`；`go get github.com/mangenotwork/beacon-tower/udp@v1.0.0`。
- 自 v1.0.0 起遵守 SemVer：`MAJOR` = 破坏性（线格式/导出 API/语义），`MINOR` = 兼容新增，`PATCH` = 修复。
- 线格式自带协议版本字段，**与库版本无关**；线格式变更一般意味着库 MAJOR 升级。

### 10.2 从 v0.0.3 升级

参考 [README](../README.md) 里的「迁移指南：v0.0.3 → v1.0.0」小节：线格式不兼容、必须双端同时升级；
`SetServersConf/SetClientConf` 改为 Option；`Run()` 不再接管信号；`Put` handler 需返回 `error`；
`secret` ≥16 字节；默认凭据构造即失败。

### 10.3 已知限制（简版）

- **至少一次、不保证顺序**（见 §3.4）。
- 单条消息上限 64KiB（可调 1MiB）；超 MTU 不静默丢，会明确返回错误。
- 分片丢失靠整条重发补齐，极端弱网会放大带宽；重组超时（默认 5s）后整条丢弃由上层重传。
- `Get`/`Ping` 可 Context 化；`Notice`/`NoticeAll` 暂不支持 Context 取消。
- RTT 是指数桶近似值，粗粒度时钟下可能为 0，只适合看量级。
- 仅 UDP，不提供 TCP，也不做传输抽象（决策见 [design-transport.md](./design-transport.md)）。
- 1,000 在线客户端的规模压测与长稳 soak 尚未完成（当前定位仍是监控/采集类中小规模场景）。

### 10.4 更多文档

| 想看什么 | 去哪 |
| --- | --- |
| 完整 API、协议设计、包头结构 | [README](../README.md) |
| 需求清单、缺陷审计（C1–C15）、迭代与验收 | [PLAN.md](../PLAN.md) |
| 性能基线、覆盖率与缺陷修复验证 | [bench-baseline.md](./bench-baseline.md) |
| 为什么不做 TCP / 传输抽象 | [design-transport.md](./design-transport.md) |
| 可运行示例（服务端/客户端/广播/安全/嵌入/指标） | [\_examples](../_examples) |
