# beacon-tower

**基于 UDP 传输层封装的应用层网络传输协议**，为 C/S（Client/Server）架构的数据传输提供开箱即用的可靠性与安全能力。

> 当前稳定实现为 **UDP 协议**（tag `v0.0.3`），TCP 版本规划中。项目使用 Go 1.19 编写，**零第三方依赖**，仅用标准库。

## 特性

- **轻量** — 协议头固定 15 字节，只依赖 Go 标准库
- **可靠** — 确认应答（ACK）、超时重传、离线积压、磁盘持久化
- **安全** — 连接认证、动态签名、DES 加密、防重放
- **实时** — 基于 UDP，无连接开销，天然支持一对多广播
- **易用** — 业务侧只需注册回调函数，`Get` 提供同步调用语义
- **可观测** — 内置日志、在线表、心跳时间轮

---

## 一、它解决什么问题

UDP 低延迟、无连接、开销小，非常适合实时通信、分布式节点上报、低功耗交互等场景。但它**不保证送达、不保证顺序、没有连接概念、明文传输**。

直接用裸 UDP 写业务，意味着每个项目都要重复造轮子：客户端在不在线？丢了包要不要重发？服务端宕机期间的数据怎么补回来？数据被抓包了怎么办？

`beacon-tower` 把这些共性工作固化在协议层，业务方只关注「收到数据后做什么」：

| 裸 UDP 的痛点 | 本项目提供的能力 |
| --- | --- |
| 无连接、不知道对端是否存活 | 连接认证 + 心跳 + 在线表 + 时间轮剔除 |
| 丢包无感知 | ACK 确认 + 超时重传 |
| 服务端宕机期间数据丢失 | 客户端本地积压 + 磁盘持久化 + 重连补发 |
| 明文传输、可被伪造 | 动态签名 + DES 加密 + 连接码校验 |
| 一对多要自己管理地址 | `name` 逻辑寻址 + `NoticeAll` 广播 |
| 异步 IO 写起来繁琐 | 回调注册 + 同步语义的 `Get` |

典型落地场景：实时数据上报、监控 Agent 与中心端通信（`website-monitor` 即基于本项目）、弱网环境下的节点采集。

---

## 二、设计总览

### 2.1 分层设计

```
┌─────────────────────────────────────────────┐
│  应用层    PutHandle / GetHandle / NoticeHandle   ← 业务只写这里
├─────────────────────────────────────────────┤
│  协议层    Packet 封包/解包 · 6 种指令          ← 定长头 + 负载
├─────────────────────────────────────────────┤
│  安全与可靠层  签名 · 加密 · 心跳 · ACK · 积压   ← 本项目的核心价值
├─────────────────────────────────────────────┤
│  传输层    UDP（net.UDPConn / net.DialUDP）      ← 标准库
└─────────────────────────────────────────────┘
```

### 2.2 设计主线

整个协议围绕三个问题展开，理解这三点就理解了全部设计：

1. **怎么在 UDP 上「建立连接」？** → 用 `Connect(code)` 握手 + 动态签名（见 [4.1](#41-连接与动态签名)）
2. **怎么知道对方收到了？** → 用 `Reply` 应答包携带消息 ID 做 ACK（见 [4.3 可靠传输机制](#43-可靠传输机制)）
3. **对方不在时数据怎么办？** → 本地积压 + 落盘 + 重连补发（见 [4.3 可靠传输机制](#43-可靠传输机制)）

---

## 三、协议设计

### 3.1 数据包格式

```
 0        1        8        15                              (字节偏移)
+--------+--------+--------+--------------------------------+
| Command|  name  |  sign  |              data             |
|  1 B   |  7 B   |  7 B   |         ≤ 540 B（密文）         |
+--------+--------+--------+--------------------------------+
└─────── 固定 15 字节明文头 ───────┘└──── 变长负载 ────┘
```

| 字段 | 长度 | 说明 |
| --- | --- | --- |
| `Command` | 1 B | 指令类型，区分 Connect / Put / Reply / Heartbeat / Notice / Get |
| `name` | 7 B | 逻辑节点名，空格补齐。**一个 name 可对应多个 IP**，是「指定节点广播」的基础 |
| `sign` | 7 B | 动态签名，随心跳轮换；连接包与心跳包不校验，其余包必须校验 |
| `data` | 变长 | 业务负载，先压缩再加密。建议 < 533 B，超出仅告警不丢弃，**不支持自动分包** |

### 3.2 指令集

```go
CommandConnect   = 0x0  // 首次连接，携带连接码确认身份
CommandPut       = 0x1  // 客户端发送数据
CommandReply     = 0x2  // 应答包（ACK），type 字段指明应答的是哪种指令
CommandHeartbeat = 0x3  // 心跳
CommandNotice    = 0x4  // 服务端下发通知
CommandGet       = 0x5  // 请求获取对端数据
```

`Reply` 包结构：`Type`（应答的指令）/ `CtxId`（对应消息 ID）/ `Data`（返回内容）/ `StateCode`（0 成功、1 认证失败、2 业务错误）。

### 3.3 封包与解包

```
封包 PacketEncoder:  装载数据 → Zlib 压缩 → DES-ECB 加密 → 拼接定长头
解包 PacketDecrypt:  切分头 → DES 解密 → Zlib 解压 → 匹配指令 → 验证签名
```

业务对象通过 JSON 序列化后放入 `data`（`ObjToByte` / `ByteToObj`）。代码里也保留了 `GzipCompress` 实现作为备选，但当前默认使用 Zlib。

> 为什么是「定长头 + 变长负载」？定长头让解包端可以无歧义地切分元数据，且头部只有指令、名称、签名这些路由与控制信息，真正的数据走压缩加密通道，兼顾解析效率与安全性。

---

## 四、关键机制

### 4.1 连接与动态签名

UDP 没有连接，本项目用一套轻量握手建立「逻辑连接」：

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Servers
    C->>S: ① Connect(connectCode)
    S->>S: ② 校验 code → clientJoin → 生成 7B 随机签名
    S-->>C: ③ Reply(Connect, sign)
    C->>C: ④ 存 sign，state=1，SendBacklog 冲刷积压
    Note over C,S: 每 5 秒
    C->>S: ⑤ Heartbeat(code)
    S-->>C: ⑥ 重新生成签名并下发
    C->>C: ⑦ 更新 sign
```

- **连接码（connectCode）**：服务端配发的静态凭据，握手时校验，是第一道门。
- **动态签名**：服务端每次收到连接/心跳都会生成新签名并以 `IP:Port` 为键存储；除连接包和心跳包外，所有包都验签。
- **为什么随心跳轮换**：即使攻击者抓到一个包，签名也会在下一个心跳（5s）后失效，无法长期重放。
- 签名失败时服务端回 `StateCode=1` 拒绝，客户端会持续请求签名直到恢复。

### 4.2 心跳与在线管理

| 参数 | 默认值 | 含义 |
| --- | --- | --- |
| `HeartbeatTime` | 5 s | 客户端发送心跳周期，发之前先把 `state` 置 0，只有收到服务端回包才重新置 1 |
| `ServersTimeWheel` | 2 s | 服务端时间轮检查周期 |
| `HeartbeatTimeLast` | 6 s | 超过该时间无心跳即从在线表剔除（必须大于心跳周期） |

服务端用时间轮扫描连接表，超时则 `ClientDiscard`，并通过 `OnLineTable()` 暴露在线状态供业务查询。这套机制同时承担「保活」和「签名刷新」两个职责。

### 4.3 可靠传输机制

可靠性按数据方向分为两条路径，设计取舍不同：

**路径 A：S → C（Notice 通知）— 确认 + 重传**

1. 服务端为每个目标注册一个 `NoticeData`（含唯一 ID 和确认 channel）。
2. 下发后等待客户端回 ACK；收到 ACK 则清除待确认项。
3. 超时未确认则按 `RetryTimer` 间隔重发，最多 `MaxRetry` 次。

> 为什么用重传：服务端是主动推送方，客户端在线时来回很快，重试几次即可覆盖偶发丢包。

**路径 B：C → S（Put 上报）— 积压 + 持久化**

1. 客户端每次 `Put` **先写入 `sync.Map` 积压队列**，只有连接就绪（`state=1`）才实际发包。
2. 服务端收到后执行对应 `PutHandle`，并回 `ReplyPut(id, 0)` 作为 ACK。
3. 客户端收到 ACK 才删除该条积压数据。
4. 积压超过 `10000` 条触发落盘为 `.udb` 行文件并清空内存；收到退出信号时全量落盘。
5. 重连成功后 `SendBacklog` 发送内存积压，`BacklogLoad` 加载磁盘数据补发。

> 为什么用积压而非简单重传：客户端上报时服务端可能整体宕机或长时间离线，单纯重试没有意义，必须在本地持久化「欠账」，等对方回来再补。
>
> 为什么回读限量：只有内存积压 < 5000 条时才加载磁盘数据，且每次只取约一半（5000 条），避免弱网恢复瞬间把流量再次打爆，形成二次雪崩。

---

## 五、通信模型与 API

### 5.1 四种交互

| 方向 | 方法 | 语义 | 特点 |
| --- | --- | --- | --- |
| C → S | `Put(label, data)` | 上报数据 | 无返回值，走积压 + ACK 删除，弱网可靠 |
| C ↔ S | `Get(label, param)` | 请求-响应 | 同步阻塞，超时报错；双端都可发起 |
| S → C | `Notice(name, label, data, retry)` | 下发通知 | 支持指定节点/广播、确认重传、无返回值 |
| S → C | `NoticeAll(label, data, retry)` | 广播通知 | 对所有在线 name 逐一 `Notice` |

`Get` 的实现是「发包 + `ctxChan` 等待 + `time.After` 超时」，把异步 UDP 包装成同步调用语义，业务里可以直接当 RPC 用。

### 5.2 Server API

```go
udp.NewServers(addr string, port int, conf ...ServersConf) (*Servers, error)
s.Run()                                                    // 启动接收循环 + 时间轮
s.PutHandleFunc(label, func(s *Servers, c *ClientInfo, body []byte))
s.GetHandleFunc(label, func(s *Servers, param []byte) (int, []byte))
s.Notice(name, label string, data []byte, retry *NoticeRetry) (string, error)
s.NoticeAll(label string, data []byte, retry *NoticeRetry)
s.SetNoticeRetry(maxRetry, retryTimer int) *NoticeRetry     // retryTimer 单位 ms
s.Get(label, name string, param []byte) ([]byte, error)
s.GetAtIP(label, name, ip string, param []byte) ([]byte, error)
s.GetAtNameTimeOut(timeOut int, label, name string, param []byte) ([]byte, error)
s.OnLineTable() map[string]*ClientConnInfo                  // 在线表
s.GetServersName() string
```

`ClientInfo`（Put 回调可拿到对端信息）：`Name` / `Addr *net.UDPAddr` / `Interactive` / `PacketSize`。

### 5.3 Client API

```go
udp.NewClient(host string, conf ...ClientConf) (*Client, error)   // host: "ip:port"
c.Run()                                                    // 启动心跳 + 接收循环
c.Put(label string, data []byte)
c.Get(label string, param []byte) ([]byte, error)
c.GetTimeOut(label string, param []byte, timeOut int) ([]byte, error)
c.GetHandleFunc(label, func(c *Client, param []byte) (int, []byte))
c.NoticeHandleFunc(label, func(c *Client, data []byte))
c.SendBacklog()                                            // 手动冲刷积压
c.Close()
```

---

## 六、快速开始

### 安装

```bash
go get github.com/mangenotwork/beacon-tower/udp
```

> `udp/` 是独立 Go module，导入路径为 `github.com/mangenotwork/beacon-tower/udp`。

### 服务端

```go
package main

import (
    "github.com/mangenotwork/beacon-tower/udp"
)

func main() {
    s, err := udp.NewServers("0.0.0.0", 12345)
    if err != nil { panic(err) }

    // 注册 Put 处理：客户端上报的数据会放到这里
    s.PutHandleFunc("report", func(s *udp.Servers, c *udp.ClientInfo, body []byte) {
        udp.Info("收到 ", c.Name, " 的数据: ", string(body))
    })

    // 注册 Get 处理：客户端 Get("hello") 时会调用这里
    s.GetHandleFunc("hello", func(s *udp.Servers, param []byte) (int, []byte) {
        return 0, []byte("hello from " + s.GetServersName())
    })

    s.Run() // 阻塞运行
}
```

### 客户端

```go
package main

import (
    "fmt"
    "time"
    "github.com/mangenotwork/beacon-tower/udp"
)

func main() {
    c, err := udp.NewClient("127.0.0.1:12345")
    if err != nil { panic(err) }

    // 注册通知处理：服务端 Notice("node1", ...) 时触发
    c.NoticeHandleFunc("cmd", func(c *udp.Client, data []byte) {
        udp.Info("收到通知: ", string(data))
    })

    go func() {
        for i := 0; ; i++ {
            time.Sleep(2 * time.Second)
            c.Put("report", []byte(fmt.Sprintf("第 %d 条数据", i+1)))
            rsp, err := c.Get("hello", nil)
            if err == nil { udp.Info("Get 返回: ", string(rsp)) }
        }
    }()

    c.Run()
}
```

### 启用安全配置

双端必须使用相同的 `connectCode` 和 8 字节 `secretKey`：

```go
// 服务端
s, _ := udp.NewServers("0.0.0.0", 12346,
    udp.SetServersConf("s1", "123456", "abc12345"))

// 客户端
c, _ := udp.NewClient("127.0.0.1:12346",
    udp.SetClientConf("node1", "123456", "abc12345"))
```

更多例子见 [`_examples/udp_base`](./_examples/udp_base)、[`_examples/udp_onemany`](./_examples/udp_onemany)、[`_examples/udp_security`](./_examples/udp_security)。

---

## 七、配置与调优

| 配置项 | 位置 | 默认值 | 说明 |
| --- | --- | --- | --- |
| 名称 `name` | `SetServersConf` / `SetClientConf` | `servers` / `client` | 最长 7 字节，不能含 `@`（`@` 用于在线表 key 拼接） |
| 连接码 | `SetConnectCode` / 配置 | `c` | 双端必须一致 |
| 密钥 `secretKey` | `SetSecretKey` / 配置 | `12345678` | **必须 8 字节**，双端必须一致 |
| Get 超时 | `GetTimeOut` / `GetAtNameTimeOut` | 1000 ms | 单位毫秒 |
| 通知重试 | `SetNoticeRetry(max, timer)` | 10 次 / 100 ms | 超时时间自动算作 `(max+1)×timer` |
| 积压阈值 | `backlogCountMax/Min`（源码常量） | 10000 / 5000 | 超过上限落盘，低于下限才回读 |
| 日志 | `udp.CloseLog()` / `udp.SetLogFile(name)` | 输出到 stdout | 前者关闭日志，后者写入带日期的日志文件 |

---

## 八、设计约束与已知限制

客观说明当前实现的边界，便于评估是否适合你的场景：

1. **数据包小且独立**：`data` 建议 < 533 B，协议**不支持自动分包**，大数据请在业务层拆分后分次传输。
2. **并发安全**：服务端 `CMap` / `onLineTable` / 处理器 map 目前是普通 `map`，而接收循环按包起 goroutine 处理。高并发场景建议自行加读写锁或等待后续版本加固；`GetDataMap` / `NoticeDataMap` 已使用 `sync.Map`。
3. **加密强度为「够用级」**：DES-ECB + 默认硬编码密钥 + `math/rand` 生成签名，适合内网或可信环境；公网高安全场景建议替换为 AES-GCM + 密码学随机源 + 配置化密钥。
4. **IP 黑白名单**：README 早期规划中的能力，当前代码仅有 `// TODO`，尚未实现。
5. **信号持久化**：`SIGKILL` 不可被进程捕获，因此该信号的落盘钩子实际不会触发；`SIGTERM` / `SIGINT` / `SIGHUP` / `SIGQUIT` 可正常落盘。
6. **签名全局存储**：`signMap` 为包级变量，同一进程内多个 `Servers` 实例会共享，且无过期清理。
7. **TCP 版本**：`tcp/` 目录目前只有版本文件，尚未实现。

---

## 九、项目结构

```
beacon-tower/
├── udp/                       # UDP 协议实现（独立 Go module）
│   ├── protocol.go            # 数据包编解码、压缩、加密
│   ├── commandCode.go         # 指令定义
│   ├── constant.go            # 常量与错误定义
│   ├── sign.go                # 签名生成与校验
│   ├── servers.go             # 服务端：接收循环、时间轮、Notice/Get/Reply
│   ├── client.go              # 客户端：心跳、Put/Get、积压冲刷
│   ├── backlog.go             # 积压队列与 .udb 持久化
│   ├── get.go / put.go / notice.go  # 交互数据结构与回调类型
│   ├── utils.go               # 日志、雪花 ID、工具函数
│   └── version.go
├── tcp/                       # TCP 协议（规划中）
├── _examples/                 # 基础 / 一对多 / 安全配置示例
├── go.mod
└── README.md
```

## 十、版本与路线图

| 版本 | 内容 |
| --- | --- |
| v0.0.1 | UDP 协议基础设计与实现、示例 |
| v0.0.2 | 打包发布、Put 回调增加 `ClientInfo` |
| v0.0.3 | 当前稳定版本（tag） |

规划中：S 端 `Set` 应答直达、Get 针对 `ClientInfo` 下发、Ping 探测工具、TCP 协议实现。完整清单见 [`TODOLIST.md`](./TODOLIST.md)。

## License

MIT，详见 [LICENSE](./LICENSE)。
